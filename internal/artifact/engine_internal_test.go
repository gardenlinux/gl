package artifact

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/module"
)

const (
	manifestHexA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	manifestHexB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func testEngine(t *testing.T) *Engine {
	t.Helper()

	e, err := NewEngine(nil)
	require.NoError(t, err)

	return e
}

// nopRoot is a minimal configured root for engines that start origin modules in tests.
type nopRoot struct {
	*module.Root
}

func (*nopRoot) Configure(map[string]any) error { return nil }

func (*nopRoot) Configurables() []module.Configurable { return nil }

// NewEngineWithStore builds an engine and injects store directly, bypassing config-driven CAS construction.
// A nil base is rooted in a fresh configured root so the engine can start origin modules.
func NewEngineWithStore(base *module.Base, store cas.CAS, origins ...Origin) (*Engine, error) {
	if base == nil {
		nr := &nopRoot{}
		nr.Root = module.NewRoot(nr)
		err := nr.Init(nil)
		if err != nil {
			return nil, err
		}
		base = nr.Base
	}

	e, err := NewEngine(base, origins...)
	if err != nil {
		return nil, err
	}
	e.store = store

	return e, nil
}

// TaskError returns the error of the only task that failed in a build. The build must return its tasks error unwrapped.
func TaskError(t *testing.T, err error) error {
	t.Helper()

	type multiUnwrapper interface {
		Unwrap() []error
	}
	tasksErr, ok := err.(multiUnwrapper)
	require.True(t, ok, "expected a tasks error, got %T", err)
	require.Len(t, tasksErr.Unwrap(), 1)

	return tasksErr.Unwrap()[0]
}

func TestWriteReadManifest_RoundTrip(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	m := Manifest{
		Blobs: []Blob{
			{
				Name: "control:libc6",
				Hash: manifestHexB,
			},
			{
				Name: "libc6.deb",
				Hash: manifestHexA,
			},
		},
	}

	var buf bytes.Buffer
	err := e.writeManifest(&buf, m)
	require.NoError(t, err)

	got, err := e.readManifest(&buf)
	require.NoError(t, err)
	require.Equal(t, m, got)
}

// A Go string can hold any bytes, and a manifest that can be written has to be readable again.
func TestWriteReadManifest_InvalidUTF8(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	m := Manifest{
		Blobs: []Blob{
			{
				Name: "a\xffb",
				Hash: manifestHexA,
			},
		},
	}

	var buf bytes.Buffer
	err := e.writeManifest(&buf, m)
	require.NoError(t, err)

	got, err := e.readManifest(&buf)
	require.NoError(t, err)
	require.Equal(t, m, got)
}

func TestWriteReadManifest_Empty(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	var buf bytes.Buffer
	err := e.writeManifest(&buf, Manifest{})
	require.NoError(t, err)

	got, err := e.readManifest(&buf)
	require.NoError(t, err)
	require.Empty(t, got.Blobs)
}

func TestWriteReadManifest_Single(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	m := Manifest{
		Blobs: []Blob{
			{
				Name: "only",
				Hash: manifestHexA,
			},
		},
	}

	var buf bytes.Buffer
	err := e.writeManifest(&buf, m)
	require.NoError(t, err)

	got, err := e.readManifest(&buf)
	require.NoError(t, err)
	require.Equal(t, m, got)
}

func TestReadManifest_GarbageFails(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	_, err := e.readManifest(strings.NewReader("not cbor at all"))
	require.Error(t, err)
}

func TestReadManifest_UnsupportedVersionFails(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	var buf bytes.Buffer
	err := e.enc.NewEncoder(&buf).Encode(manifest{
		Version: 2,
		Blobs: []Blob{
			{
				Name: "only",
				Hash: manifestHexA,
			},
		},
	})
	require.NoError(t, err)

	_, err = e.readManifest(&buf)
	require.ErrorContains(t, err, "unsupported manifest version 2")
}

func TestReadManifest_DuplicateBlobFails(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	var buf bytes.Buffer
	err := e.enc.NewEncoder(&buf).Encode(manifest{
		Version: 1,
		Blobs: []Blob{
			{
				Name: "dup",
				Hash: manifestHexA,
			},
			{
				Name: "dup",
				Hash: manifestHexB,
			},
		},
	})
	require.NoError(t, err)

	_, err = e.readManifest(&buf)
	require.ErrorContains(t, err, `invalid manifest: duplicate blob "dup"`)
}

func TestReadManifest_UnsortedBlobsFails(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	var buf bytes.Buffer
	err := e.enc.NewEncoder(&buf).Encode(manifest{
		Version: 1,
		Blobs: []Blob{
			{
				Name: "zebra",
				Hash: manifestHexA,
			},
			{
				Name: "alpha",
				Hash: manifestHexB,
			},
		},
	})
	require.NoError(t, err)

	_, err = e.readManifest(&buf)
	require.ErrorContains(t, err, `invalid manifest: blob "alpha" out of order`)
}

func TestWriteManifest_EmptyAndNilEncodeIdentically(t *testing.T) {
	t.Parallel()
	e := testEngine(t)

	nilForm := Manifest{
		Blobs: nil,
	}
	emptyForm := Manifest{
		Blobs: []Blob{},
	}

	var nilBuf, emptyBuf bytes.Buffer
	err := e.writeManifest(&nilBuf, nilForm)
	require.NoError(t, err)
	err = e.writeManifest(&emptyBuf, emptyForm)
	require.NoError(t, err)

	require.Equal(t, nilBuf.Bytes(), emptyBuf.Bytes(), "empty and nil manifests must encode to identical bytes for reproducibility")
}

type buildFake struct {
	key     string
	ownHash string
	build   func(context.Context, cas.CAS, BlobHashes) (Manifest, error)
}

func (f *buildFake) Key() string           { return f.key }
func (f *buildFake) Hash() (string, error) { return f.ownHash, nil }
func (*buildFake) Depends() []string       { return nil }
func (*buildFake) Includes() []string      { return nil }

func (f *buildFake) Build(ctx context.Context, store cas.CAS, inputs BlobHashes) (Manifest, error) {
	return f.build(ctx, store, inputs)
}

func internalTestCAS(t *testing.T) cas.CAS {
	t.Helper()

	store := cas.NewLocalFS(module.NewRoot(nil).Base)
	err := store.Configure(map[string]any{
		"dir": filepath.Join(t.TempDir(), "cas"),
	})
	require.NoError(t, err)
	err = store.Start(context.Background())
	require.NoError(t, err)

	return store
}

func TestBuild_SortsBlobsByName(t *testing.T) {
	t.Parallel()
	store := internalTestCAS(t)
	ctx := context.Background()

	a := &buildFake{
		key:     "n:a",
		ownHash: "a-own",
		build: func(ctx context.Context, store cas.CAS, _ BlobHashes) (Manifest, error) {
			hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte("x")), false)
			if err != nil {
				return Manifest{}, err
			}

			// Returned in reverse-sorted order; the engine must store them sorted.
			return Manifest{
				Blobs: []Blob{
					{Name: "zebra", Hash: hash},
					{Name: "alpha", Hash: hash},
				},
			}, nil
		},
	}

	e, err := NewEngineWithStore(nil, store, &fakeOrigin{nodes: map[string]Artifact{"n:a": a}})
	require.NoError(t, err)

	g, err := e.buildGraph(ctx, []string{"n:a"})
	require.NoError(t, err)

	err = e.Build(ctx, []string{"n:a"})
	require.NoError(t, err)

	manifestHash, err := store.GetRef(ctx, g.identity("n:a"))
	require.NoError(t, err)

	var stored Manifest
	err = cas.Get(ctx, store, manifestHash, func(r io.Reader) error {
		var inErr error
		stored, inErr = e.readManifest(r)

		return inErr
	})
	require.NoError(t, err)
	require.Equal(t, []string{"alpha", "zebra"}, []string{stored.Blobs[0].Name, stored.Blobs[1].Name})
}

func TestResolver_StartsOncePerOrigin(t *testing.T) {
	t.Parallel()

	var provisions int
	origin := &fakeOrigin{
		nodes: map[string]Artifact{
			"n:a": &fake{key: "n:a"},
			"n:b": &fake{key: "n:b"},
		},
		provisionFn: func(context.Context) error {
			provisions++

			return nil
		},
	}

	e, err := NewEngineWithStore(nil, nil, origin)
	require.NoError(t, err)

	_, err = e.buildGraph(context.Background(), []string{"n:a", "n:b"})
	require.NoError(t, err)
	require.Equal(t, 1, provisions)
}

func TestEngine_ConfigureBuildsCAS(t *testing.T) {
	t.Parallel()

	e, err := NewEngine(module.NewRoot(nil).Base)
	require.NoError(t, err)

	err = e.Configure(map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     filepath.Join(t.TempDir(), "cas"),
		},
	})
	require.NoError(t, err)

	cs := e.Configurables()
	require.Len(t, cs, 1)
	_, ok := cs[0].(cas.CAS)
	require.True(t, ok, "expected the engine's sole configurable to be its CAS")
}

type configurableOrigin struct {
	fakeOrigin
	module.Base
}

func (*configurableOrigin) Configure(map[string]any) error { return nil }

func (*configurableOrigin) Configurables() []module.Configurable { return nil }

func TestEngine_ConfigurablesSurfacesConfigurableOrigins(t *testing.T) {
	t.Parallel()

	configurable := &configurableOrigin{}
	configurable.prefixes = []string{"a:"}
	plain := &fakeOrigin{prefixes: []string{"b:"}}

	e, err := NewEngine(module.NewRoot(nil).Base, configurable, plain)
	require.NoError(t, err)

	err = e.Configure(map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     filepath.Join(t.TempDir(), "cas"),
		},
	})
	require.NoError(t, err)

	cs := e.Configurables()
	require.Len(t, cs, 2, "the non-configurable origin must be skipped")
	surfaced, ok := cs[1].(*configurableOrigin)
	require.True(t, ok)
	require.Same(t, configurable, surfaced)
}

func TestEngine_ConfigureMissingCAS(t *testing.T) {
	t.Parallel()

	e, err := NewEngine(module.NewRoot(nil).Base)
	require.NoError(t, err)

	err = e.Configure(nil)
	require.ErrorContains(t, err, "missing CAS")
}

func TestEngine_ConfigureBadCAS(t *testing.T) {
	t.Parallel()

	e, err := NewEngine(module.NewRoot(nil).Base)
	require.NoError(t, err)

	err = e.Configure(map[string]any{
		"cas": map[string]any{
			"backend": "DoesNotExist",
		},
	})
	require.ErrorContains(t, err, "cannot configure CAS")
}

func TestEngine_StartNoop(t *testing.T) {
	t.Parallel()

	e, err := NewEngine(nil)
	require.NoError(t, err)

	require.NoError(t, e.Start(context.Background()))
}

func TestEnsureResolverStarted_ErrorPropagates(t *testing.T) {
	t.Parallel()

	startErr := errors.New("boom")
	origin := &fakeOrigin{
		provisionFn: func(context.Context) error {
			return startErr
		},
	}

	e, err := NewEngineWithStore(nil, nil, origin)
	require.NoError(t, err)

	_, err = e.buildGraph(context.Background(), []string{"n:a"})
	require.ErrorContains(t, err, "cannot start origin")
	require.ErrorIs(t, err, startErr)
	require.Empty(t, e.startedResolvers)
}

func TestBuildGraph_UnknownOriginErrors(t *testing.T) {
	t.Parallel()

	e, err := NewEngine(nil)
	require.NoError(t, err)

	_, err = e.buildGraph(context.Background(), []string{"x:missing"})
	require.ErrorContains(t, err, `cannot determine origin for "x:missing"`)
	require.ErrorContains(t, err, "no artifact origin")
}

func TestBuildGraph_StartsTransitiveOriginResolver(t *testing.T) {
	t.Parallel()

	var startedB bool
	depB := &fake{
		key: "b:dep",
	}
	originB := &fakeOrigin{
		prefixes: []string{"b:"},
		nodes:    map[string]Artifact{"b:dep": depB},
		provisionFn: func(context.Context) error {
			startedB = true

			return nil
		},
	}
	targetA := &fake{
		key:  "a:target",
		deps: []*fake{depB},
	}
	originA := &fakeOrigin{
		prefixes: []string{"a:"},
		nodes:    map[string]Artifact{"a:target": targetA},
	}

	e, err := NewEngineWithStore(nil, nil, originA, originB)
	require.NoError(t, err)

	_, err = e.buildGraph(context.Background(), []string{"a:target"})
	require.NoError(t, err)
	require.True(t, startedB, "transitive origin's resolver must start during the graph-build walk")
}

func TestBuild_StartsProducerBeforeBuild(t *testing.T) {
	t.Parallel()
	store := internalTestCAS(t)
	ctx := context.Background()

	var producerStarted bool
	var startedAtBuild bool
	a := &buildFake{
		key:     "n:a",
		ownHash: "a-own",
		build: func(context.Context, cas.CAS, BlobHashes) (Manifest, error) {
			startedAtBuild = producerStarted

			return Manifest{}, nil
		},
	}
	origin := &fakeOrigin{
		nodes: map[string]Artifact{"n:a": a},
		producer: &fakeOriginModule{
			startFn: func(context.Context) error {
				producerStarted = true

				return nil
			},
		},
	}

	e, err := NewEngineWithStore(nil, store, origin)
	require.NoError(t, err)

	require.NoError(t, e.Build(ctx, []string{"n:a"}))
	require.True(t, producerStarted)
	require.True(t, startedAtBuild)
}

// The producer lives until the engine stops, but the context of its start is over before anything gets built. So whatever it leaves running
// needs a context of its own.
func TestBuild_ProducerContextEndsWithItsStart(t *testing.T) {
	t.Parallel()

	var producerCtx context.Context
	var ctxErrAtBuild error
	a := &buildFake{
		key:     "n:a",
		ownHash: "a-own",
		build: func(context.Context, cas.CAS, BlobHashes) (Manifest, error) {
			ctxErrAtBuild = producerCtx.Err()

			return Manifest{}, nil
		},
	}
	origin := &fakeOrigin{
		nodes: map[string]Artifact{"n:a": a},
		producer: &fakeOriginModule{
			startFn: func(ctx context.Context) error {
				//nolint:fatcontext // the test looks at the context after the function has returned
				producerCtx = ctx

				return ctx.Err()
			},
		},
	}

	e, err := NewEngineWithStore(nil, internalTestCAS(t), origin)
	require.NoError(t, err)
	require.NoError(t, e.Build(context.Background(), []string{"n:a"}))
	require.ErrorIs(t, ctxErrAtBuild, context.Canceled)
}

func TestStop_ClearsStartState(t *testing.T) {
	t.Parallel()
	store := internalTestCAS(t)

	a := &buildFake{
		key:     "n:a",
		ownHash: "a-own",
		build: func(context.Context, cas.CAS, BlobHashes) (Manifest, error) {
			return Manifest{}, nil
		},
	}
	origin := &fakeOrigin{nodes: map[string]Artifact{"n:a": a}}

	e, err := NewEngineWithStore(nil, store, origin)
	require.NoError(t, err)

	// A build starts the origin's resolver (graph phase) and producer (build phase).
	require.NoError(t, e.Build(context.Background(), []string{"n:a"}))
	require.NotEmpty(t, e.startedResolvers)
	require.NotEmpty(t, e.startedProducers)

	// Stop clears that state so the engine can be started and built again.
	require.NoError(t, e.Stop(context.Background()))
	require.Empty(t, e.startedResolvers)
	require.Empty(t, e.startedProducers)
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("write boom") }

func TestNewEngine_DuplicatePrefixErrors(t *testing.T) {
	t.Parallel()

	_, err := NewEngine(nil, &fakeOrigin{prefixes: []string{"n:"}}, &fakeOrigin{prefixes: []string{"n:"}})
	require.ErrorContains(t, err, "cannot register origin")
}

func TestWriteManifest_WriteError(t *testing.T) {
	t.Parallel()

	e := testEngine(t)
	err := e.writeManifest(errWriter{}, Manifest{})
	require.ErrorContains(t, err, "cannot write manifest")
}

func TestBuild_ProducerStartError(t *testing.T) {
	t.Parallel()
	store := internalTestCAS(t)

	startErr := errors.New("producer boom")
	a := &buildFake{
		key:     "n:a",
		ownHash: "a-own",
		build: func(context.Context, cas.CAS, BlobHashes) (Manifest, error) {
			return Manifest{}, nil
		},
	}
	origin := &fakeOrigin{
		nodes: map[string]Artifact{"n:a": a},
		producer: &fakeOriginModule{
			startFn: func(context.Context) error {
				return startErr
			},
		},
	}

	e, err := NewEngineWithStore(nil, store, origin)
	require.NoError(t, err)

	err = e.Build(context.Background(), []string{"n:a"})
	require.ErrorContains(t, TaskError(t, err), "cannot start origin")
	require.ErrorIs(t, err, startErr)
}

func TestEngine_ConfigureBadEngineConfig(t *testing.T) {
	t.Parallel()

	e, err := NewEngine(module.NewRoot(nil).Base)
	require.NoError(t, err)

	err = e.Configure(map[string]any{"cas": 123})
	require.Error(t, err)
}
