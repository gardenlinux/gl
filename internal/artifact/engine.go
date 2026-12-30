package artifact

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/fxamacker/cbor/v2"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

//nolint:gochecknoinits // Required for automatic registration.
func init() {
	module.RegisterConfigType((*Engine)(nil), &engineConfig{})
}

// Engine builds artifacts, resolving dependencies through origins and caching results in CAS.
type Engine struct {
	*module.Base

	store    cas.CAS
	origins  []Origin
	registry *registry
	enc      cbor.EncMode
	dec      cbor.DecMode

	startedMtx       sync.Mutex
	startedResolvers map[Origin]struct{}
	startedProducers map[Origin]struct{}
}

// NewEngine returns an Engine that builds artifacts through origins.
func NewEngine(base *module.Base, origins ...Origin) (*Engine, error) {
	r := newRegistry()
	for _, origin := range origins {
		err := r.registerOrigin(origin)
		if err != nil {
			return nil, fmt.Errorf("cannot register origin: %w", err)
		}
	}

	enc, err := cbor.EncOptions{
		Sort: cbor.SortCoreDeterministic,
	}.EncMode()
	if err != nil {
		return nil, fmt.Errorf("cannot create CBOR encoder: %w", err)
	}

	var dec cbor.DecMode
	dec, err = cbor.DecOptions{
		UTF8: cbor.UTF8DecodeInvalid,
	}.DecMode()
	if err != nil {
		return nil, fmt.Errorf("cannot create CBOR decoder: %w", err)
	}

	return &Engine{
		Base:             base,
		origins:          origins,
		registry:         r,
		enc:              enc,
		dec:              dec,
		startedResolvers: make(map[Origin]struct{}),
		startedProducers: make(map[Origin]struct{}),
	}, nil
}

// Build builds all artifacts reachable from targets, skipping those already built.
func (e *Engine) Build(ctx context.Context, targets []string) error {
	return e.run(ctx, targets, "", false)
}

// BuildOne builds a single target, failing on any unbuilt dependency. Setting force rebuilds even if already built.
func (e *Engine) BuildOne(ctx context.Context, target string, force bool) error {
	return e.run(ctx, []string{target}, target, force)
}

type engineConfig struct {
	CAS module.Slot[cas.CAS] `mapstructure:"cas"`
}

// Configure configures the engine.
func (e *Engine) Configure(rawCfg map[string]any) error {
	var cfg engineConfig
	err := module.ParseConfig(rawCfg, &cfg)
	if err != nil {
		return err
	}

	if cfg.CAS == nil {
		return errors.New("missing CAS")
	}
	e.store, err = module.ConfigureModule(e.Base, cas.Category, cfg.CAS)
	if err != nil {
		return fmt.Errorf("cannot configure CAS: %w", err)
	}

	return nil
}

// Configurables returns configurable entities in support of the module system.
func (e *Engine) Configurables() []module.Configurable {
	configurables := make([]module.Configurable, 0, len(e.origins)+1)
	configurables = append(configurables, e.store)
	for _, origin := range e.origins {
		configurable, ok := origin.(module.Configurable)
		if ok {
			configurables = append(configurables, configurable)
		}
	}

	return configurables
}

// Start starts the engine.
func (*Engine) Start(context.Context) error {
	return nil
}

// Stop stops the engine.
func (e *Engine) Stop(context.Context) error {
	e.startedMtx.Lock()
	defer e.startedMtx.Unlock()

	clear(e.startedResolvers)
	clear(e.startedProducers)

	return nil
}

type run struct {
	engine    *Engine
	graph     *Graph
	oneTarget string
	force     bool

	manifests []Manifest
}

func (e *Engine) run(ctx context.Context, targets []string, oneTarget string, force bool) error {
	g, err := e.buildGraph(ctx, targets)
	if err != nil {
		return fmt.Errorf("cannot build artifact graph: %w", err)
	}

	r := &run{
		engine:    e,
		graph:     g,
		oneTarget: oneTarget,
		force:     force,
		manifests: make([]Manifest, len(g.keys)),
	}

	return concurrency.RunGraphSync(ctx, g.keys, func(key string) ([]string, error) {
		return g.prerequisites(key), nil
	}, r.buildOrGet, concurrency.FailureModeSkipDependents)
}

func (r *run) buildOrGet(ctx context.Context, key string) (concurrency.ResultSyncFunc, error) {
	identity := r.graph.identity(key)

	manifestHash, err := r.engine.store.GetRef(ctx, identity)
	_, ok := errors.AsType[*cas.NotPresentError](err)
	if err != nil && !ok {
		return nil, fmt.Errorf("cannot get manifest ref: %w", err)
	}
	alreadyBuilt := err == nil

	var build bool
	switch {
	case r.oneTarget == "":
		build = !alreadyBuilt

	case key != r.oneTarget:
		if !alreadyBuilt {
			return nil, fmt.Errorf("dependency %q not built", key)
		}

		build = false

	case r.force:
		build = true

	default:
		build = !alreadyBuilt
	}

	var m Manifest
	if build {
		var origin Origin
		origin, err = r.engine.registry.origin(key)
		if err != nil {
			return nil, fmt.Errorf("cannot determine origin for %q: %w", key, err)
		}

		err = r.engine.ensureStarted(ctx, r.engine.startedProducers, origin, origin.Producer)
		if err != nil {
			return nil, err
		}

		log.Info(ctx, "Building", "artifact", key)
		start := time.Now()
		m, manifestHash, err = r.build(ctx, key, identity)
		if err != nil {
			return nil, err
		}
		log.Info(ctx, "Built", "artifact", key, "hash", manifestHash, "elapsed", time.Since(start))
	} else {
		err = cas.Get(ctx, r.engine.store, manifestHash, func(reader io.Reader) error {
			var inErr error
			m, inErr = r.engine.readManifest(reader)

			return inErr
		})
		if err != nil {
			return nil, fmt.Errorf("cannot get manifest: %w", err)
		}
		log.Info(ctx, "Reusing", "artifact", key, "hash", manifestHash)
	}

	return func() error {
		r.manifests[r.graph.keyIndices[key]] = m

		return nil
	}, nil
}

func (r *run) build(ctx context.Context, key, identity string) (Manifest, string, error) {
	inputs, err := r.resolveInputs(key)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("cannot resolve inputs: %w", err)
	}

	var m Manifest
	m, err = r.graph.artifact(key).Build(ctx, r.engine.store, inputs)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("cannot build artifact: %w", err)
	}

	slices.SortFunc(m.Blobs, func(a, b Blob) int {
		return cmp.Compare(a.Name, b.Name)
	})

	for i, blob := range m.Blobs {
		if blob.Name == "" {
			return Manifest{}, "", errors.New("invalid build output: missing blob name")
		}

		if i > 0 && blob.Name == m.Blobs[i-1].Name {
			return Manifest{}, "", fmt.Errorf("invalid build output: duplicate blob %q", blob.Name)
		}
	}

	var manifestHash string
	manifestHash, err = cas.Put(ctx, r.engine.store, false, func(w io.Writer) error {
		return r.engine.writeManifest(w, m)
	})
	if err != nil {
		return Manifest{}, "", fmt.Errorf("cannot put manifest: %w", err)
	}

	err = r.engine.store.SetRef(ctx, identity, manifestHash, false)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("cannot set manifest ref: %w", err)
	}

	return m, manifestHash, nil
}

func (r *run) resolveInputs(key string) (BlobHashes, error) {
	prerequisites := r.graph.prerequisites(key)
	if len(prerequisites) == 0 {
		return nil, nil
	}

	inputs := make(BlobHashes)
	for _, prerequisite := range prerequisites {
		for _, blob := range r.manifests[r.graph.keyIndices[prerequisite]].Blobs {
			existingHash, ok := inputs[blob.Name]
			if ok && existingHash != blob.Hash {
				return nil, fmt.Errorf("blob %q has different hashes across prerequisites", blob.Name)
			}

			inputs[blob.Name] = blob.Hash
		}
	}

	return inputs, nil
}

type manifest struct {
	Version int    `cbor:"version"`
	Blobs   []Blob `cbor:"blobs"`
}

func (e *Engine) writeManifest(w io.Writer, m Manifest) error {
	var blobs []Blob
	if len(m.Blobs) > 0 {
		blobs = m.Blobs
	}

	err := e.enc.NewEncoder(w).Encode(manifest{
		Version: 1,
		Blobs:   blobs,
	})
	if err != nil {
		return fmt.Errorf("cannot write manifest: %w", err)
	}

	return nil
}

func (e *Engine) readManifest(r io.Reader) (Manifest, error) {
	var m manifest
	err := e.dec.NewDecoder(r).Decode(&m)
	if err != nil {
		return Manifest{}, fmt.Errorf("cannot read manifest: %w", err)
	}

	if m.Version != 1 {
		return Manifest{}, fmt.Errorf("unsupported manifest version %d", m.Version)
	}

	for i, blob := range m.Blobs {
		if i == 0 {
			continue
		}

		if blob.Name < m.Blobs[i-1].Name {
			return Manifest{}, fmt.Errorf("invalid manifest: blob %q out of order", blob.Name)
		}
		if blob.Name == m.Blobs[i-1].Name {
			return Manifest{}, fmt.Errorf("invalid manifest: duplicate blob %q", blob.Name)
		}
	}

	return Manifest{
		Blobs: m.Blobs,
	}, nil
}

func (e *Engine) ensureStarted(ctx context.Context, started map[Origin]struct{}, origin Origin, target func() module.Module) error {
	e.startedMtx.Lock()
	defer e.startedMtx.Unlock()

	_, ok := started[origin]
	if ok {
		return nil
	}

	err := e.StartAttached(ctx, false, target())
	if err != nil {
		return fmt.Errorf("cannot start origin %T: %w", origin, err)
	}

	started[origin] = struct{}{}

	return nil
}
