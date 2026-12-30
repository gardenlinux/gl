package artifact_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/module"
)

// fakeArtifact is a minimal test-only implementation of artifact.Artifact. It proves the interface is satisfiable from a
// separate package and lets the engine tests exercise the build pipeline. Edges are wired as objects; the key-valued
// Depends/Includes are derived from them. All keys carry the "n:" prefix so the registry accepts them.
type fakeArtifact struct {
	key     string
	ownHash string
	deps    []*fakeArtifact
	incs    []*fakeArtifact
	blobs   []artifact.Blob
	build   func(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error)
}

func (a *fakeArtifact) Key() string           { return a.key }
func (a *fakeArtifact) Hash() (string, error) { return a.ownHash, nil }
func (a *fakeArtifact) Depends() []string     { return fakeKeys(a.deps) }
func (a *fakeArtifact) Includes() []string    { return fakeKeys(a.incs) }

func (a *fakeArtifact) Build(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
	if a.build != nil {
		return a.build(ctx, store, inputs)
	}

	return artifact.Manifest{
		Blobs: a.blobs,
	}, nil
}

var _ artifact.Artifact = (*fakeArtifact)(nil)

func fakeKeys(fakes []*fakeArtifact) []string {
	if len(fakes) == 0 {
		return nil
	}

	keys := make([]string, 0, len(fakes))
	for _, f := range fakes {
		keys = append(keys, f.key)
	}
	slices.Sort(keys)

	return slices.Compact(keys)
}

type mapOrigin struct {
	nodes map[string]artifact.Artifact

	resolver *mapOriginModule
	producer *mapOriginModule
}

func newMapOrigin(nodes map[string]artifact.Artifact, provisionFn func(context.Context) error) *mapOrigin {
	return &mapOrigin{
		nodes:    nodes,
		resolver: &mapOriginModule{startFn: provisionFn},
		producer: &mapOriginModule{},
	}
}

func (*mapOrigin) Prefixes() []string { return []string{"n:"} }

func (o *mapOrigin) Resolver() module.Module { return o.resolver }

func (o *mapOrigin) Producer() module.Module { return o.producer }

func (o *mapOrigin) Artifact(key string) (artifact.Artifact, error) {
	node, ok := o.nodes[key]
	if !ok {
		return nil, fmt.Errorf("unknown artifact %q", key)
	}

	return node, nil
}

type mapOriginModule struct {
	module.Base

	startFn func(context.Context) error
}

func (*mapOriginModule) Configure(map[string]any) error { return nil }

func (*mapOriginModule) Configurables() []module.Configurable { return nil }

func (m *mapOriginModule) Start(ctx context.Context) error {
	if m.startFn != nil {
		return m.startFn(ctx)
	}

	return nil
}

func (*mapOriginModule) Stop(context.Context) error { return nil }

// newOrigin registers the closure of fakes reachable from targets and returns an origin over them plus the target keys.
func newOrigin(t *testing.T, targets ...*fakeArtifact) (artifact.Origin, []string) {
	t.Helper()

	nodes := make(map[string]artifact.Artifact)
	var collect func(a *fakeArtifact)
	collect = func(a *fakeArtifact) {
		_, ok := nodes[a.key]
		if ok {
			return
		}
		nodes[a.key] = a

		for _, dep := range a.deps {
			collect(dep)
		}
		for _, inc := range a.incs {
			collect(inc)
		}
	}

	keys := make([]string, 0, len(targets))
	for _, target := range targets {
		collect(target)
		keys = append(keys, target.key)
	}

	return newMapOrigin(nodes, nil), keys
}

func TestArtifact_InterfaceMethods(t *testing.T) {
	t.Parallel()

	dep := &fakeArtifact{
		key: "n:dep",
	}
	inc := &fakeArtifact{
		key: "n:inc",
	}
	a := &fakeArtifact{
		key:     "n:node",
		ownHash: "abc123",
		deps:    []*fakeArtifact{dep},
		incs:    []*fakeArtifact{inc},
		blobs: []artifact.Blob{
			{
				Name: "node-out",
				Hash: "def456",
			},
		},
	}

	require.Equal(t, "n:node", a.Key())

	ownHash, err := a.Hash()
	require.NoError(t, err)
	require.Equal(t, "abc123", ownHash)

	require.Equal(t, []string{"n:dep"}, a.Depends())
	require.Equal(t, []string{"n:inc"}, a.Includes())

	result, err := a.Build(context.Background(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, []artifact.Blob{{Name: "node-out", Hash: "def456"}}, result.Blobs)
}
