package artifact

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/module"
)

type fake struct {
	key        string
	ownHash    string
	ownHashErr error
	deps       []*fake
	incs       []*fake
}

func (f *fake) Key() string           { return f.key }
func (f *fake) Hash() (string, error) { return f.ownHash, f.ownHashErr }
func (f *fake) Depends() []string     { return fakeKeys(f.deps) }
func (f *fake) Includes() []string    { return fakeKeys(f.incs) }

func (*fake) Build(context.Context, cas.CAS, BlobHashes) (Manifest, error) {
	return Manifest{}, nil
}

func fakeKeys(fakes []*fake) []string {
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

// rawEdges returns its edge slices verbatim, so a test can feed buildGraph non-canonical edges.
type rawEdges struct {
	key      string
	depends  []string
	includes []string
}

func (r *rawEdges) Key() string         { return r.key }
func (*rawEdges) Hash() (string, error) { return "", nil }
func (r *rawEdges) Depends() []string   { return r.depends }
func (r *rawEdges) Includes() []string  { return r.includes }

func (*rawEdges) Build(context.Context, cas.CAS, BlobHashes) (Manifest, error) {
	return Manifest{}, nil
}

// fakeOrigin resolves the keys of the fakes it is given. All fake keys carry the "n:" prefix so the registry accepts them.
type fakeOrigin struct {
	prefixes      []string
	nodes         map[string]Artifact
	provisionFn   func(context.Context) error
	deprovisionFn func(context.Context) error

	resolver *fakeOriginModule
	producer *fakeOriginModule
}

func (o *fakeOrigin) Prefixes() []string {
	if o.prefixes != nil {
		return o.prefixes
	}

	return []string{"n:"}
}

func (o *fakeOrigin) Resolver() module.Module {
	if o.resolver == nil {
		o.resolver = &fakeOriginModule{startFn: o.provisionFn, stopFn: o.deprovisionFn}
	}

	return o.resolver
}

func (o *fakeOrigin) Producer() module.Module {
	if o.producer == nil {
		o.producer = &fakeOriginModule{}
	}

	return o.producer
}

func (o *fakeOrigin) Artifact(key string) (Artifact, error) {
	node, ok := o.nodes[key]
	if !ok {
		return nil, fmt.Errorf("unknown artifact %q", key)
	}

	return node, nil
}

type fakeOriginModule struct {
	module.Base

	startFn func(context.Context) error
	stopFn  func(context.Context) error
}

func (*fakeOriginModule) Configure(map[string]any) error { return nil }

func (*fakeOriginModule) Configurables() []module.Configurable { return nil }

func (m *fakeOriginModule) Start(ctx context.Context) error {
	if m.startFn != nil {
		return m.startFn(ctx)
	}

	return nil
}

func (m *fakeOriginModule) Stop(ctx context.Context) error {
	if m.stopFn != nil {
		return m.stopFn(ctx)
	}

	return nil
}

// newGraph registers the closure of fakes reachable from targets and builds a graph over the target keys.
func newGraph(t *testing.T, targets ...*fake) (*Graph, error) {
	t.Helper()

	nodes := make(map[string]Artifact)
	var collect func(f *fake)
	collect = func(f *fake) {
		_, ok := nodes[f.key]
		if ok {
			return
		}
		nodes[f.key] = f

		for _, dep := range f.deps {
			collect(dep)
		}
		for _, inc := range f.incs {
			collect(inc)
		}
	}

	keys := make([]string, 0, len(targets))
	for _, target := range targets {
		collect(target)
		keys = append(keys, target.key)
	}

	return graphFor(t, &fakeOrigin{nodes: nodes}, keys...)
}

// graphFor builds a graph over keys through a throwaway engine, exercising the real resolver-start walk.
func graphFor(t *testing.T, origin Origin, keys ...string) (*Graph, error) {
	t.Helper()

	e, err := NewEngineWithStore(nil, nil, origin)
	require.NoError(t, err)

	return e.buildGraph(context.Background(), keys)
}

func keySet(g *Graph) map[string]struct{} {
	out := make(map[string]struct{}, len(g.keys))
	for _, k := range g.keys {
		out[k] = struct{}{}
	}

	return out
}

func TestNewGraph_Single(t *testing.T) {
	t.Parallel()
	a := &fake{
		key: "n:a",
	}

	g, err := newGraph(t, a)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"n:a": {}}, keySet(g))
	require.Same(t, a, g.artifact("n:a"))
}

func TestNewGraph_LinearChain(t *testing.T) {
	t.Parallel()
	c := &fake{
		key: "n:c",
	}
	b := &fake{
		key:  "n:b",
		deps: []*fake{c},
	}
	a := &fake{
		key:  "n:a",
		deps: []*fake{b},
	}

	g, err := newGraph(t, a)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"n:a": {}, "n:b": {}, "n:c": {}}, keySet(g))
}

func TestNewGraph_Diamond(t *testing.T) {
	t.Parallel()
	d := &fake{
		key: "n:d",
	}
	b := &fake{
		key:  "n:b",
		deps: []*fake{d},
	}
	c := &fake{
		key:  "n:c",
		deps: []*fake{d},
	}
	a := &fake{
		key:  "n:a",
		deps: []*fake{b, c},
	}

	g, err := newGraph(t, a)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"n:a": {}, "n:b": {}, "n:c": {}, "n:d": {}}, keySet(g))
	require.Same(t, d, g.artifact("n:d"))
}

func TestNewGraph_IncludesReachable(t *testing.T) {
	t.Parallel()
	inc := &fake{
		key: "n:inc",
	}
	a := &fake{
		key:  "n:a",
		incs: []*fake{inc},
	}

	g, err := newGraph(t, a)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"n:a": {}, "n:inc": {}}, keySet(g))
}

func TestNewGraph_IncludesCycleTolerated(t *testing.T) {
	t.Parallel()
	a := &fake{
		key: "n:a",
	}
	b := &fake{
		key: "n:b",
	}
	a.incs = []*fake{b}
	b.incs = []*fake{a}

	g, err := newGraph(t, a)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"n:a": {}, "n:b": {}}, keySet(g))
}

func TestNewGraph_SameKeyReachedTwice(t *testing.T) {
	t.Parallel()
	shared := &fake{
		key: "n:shared",
	}
	a := &fake{
		key:  "n:a",
		deps: []*fake{shared, shared},
	}

	g, err := newGraph(t, a, shared)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"n:a": {}, "n:shared": {}}, keySet(g))
}

func TestNewGraph_UnknownKeyErrors(t *testing.T) {
	t.Parallel()
	_, err := graphFor(t, &fakeOrigin{nodes: map[string]Artifact{}}, "n:missing")
	require.ErrorContains(t, err, `cannot resolve "n:missing"`)
}

func TestNewGraph_OriginKeyMismatchErrors(t *testing.T) {
	t.Parallel()
	// The origin resolves key "n:a" to a node whose own Key() is "n:b".
	mismatched := &fake{
		key: "n:b",
	}

	_, err := graphFor(t, &fakeOrigin{nodes: map[string]Artifact{"n:a": mismatched}}, "n:a")
	require.ErrorContains(t, err, `invalid artifact key: expected "n:a", got "n:b"`)
}

func TestNewGraph_UnsortedDependsRejected(t *testing.T) {
	t.Parallel()
	bad := &rawEdges{
		key:     "n:bad",
		depends: []string{"n:b", "n:a"},
	}

	_, err := graphFor(t, &fakeOrigin{nodes: map[string]Artifact{"n:bad": bad}}, "n:bad")
	require.ErrorContains(t, err, "depends not a sorted set")
}

func TestNewGraph_DuplicateIncludesRejected(t *testing.T) {
	t.Parallel()
	bad := &rawEdges{
		key:      "n:bad",
		includes: []string{"n:a", "n:a"},
	}

	_, err := graphFor(t, &fakeOrigin{nodes: map[string]Artifact{"n:bad": bad}}, "n:bad")
	require.ErrorContains(t, err, "includes not a sorted set")
}

func TestNewGraph_DependsCycleErrors(t *testing.T) {
	t.Parallel()
	a := &fake{
		key: "n:a",
	}
	b := &fake{
		key: "n:b",
	}
	a.deps = []*fake{b}
	b.deps = []*fake{a}

	_, err := newGraph(t, a)
	require.ErrorContains(t, err, "cycle")
}

func TestNewGraph_OwnHashErrorPropagates(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("boom")
	a := &fake{
		key:        "n:a",
		ownHashErr: sentinel,
	}

	_, err := newGraph(t, a)
	require.ErrorIs(t, err, sentinel)
}

func TestNewGraph_AllNodesHaveHashes(t *testing.T) {
	t.Parallel()
	inc := &fake{
		key:     "n:inc",
		ownHash: "inc-own",
	}
	dep := &fake{
		key:     "n:dep",
		ownHash: "dep-own",
	}
	a := &fake{
		key:     "n:a",
		ownHash: "a-own",
		deps:    []*fake{dep},
		incs:    []*fake{inc},
	}

	g, err := newGraph(t, a)
	require.NoError(t, err)
	for _, key := range g.keys {
		require.Len(t, g.identity(key), 64, "hash for %q", key)
	}
}

func TestNewGraph_DependContentRipples(t *testing.T) {
	t.Parallel()
	build := func(depOwn string) *Graph {
		dep := &fake{
			key:     "n:dep",
			ownHash: depOwn,
		}
		a := &fake{
			key:     "n:a",
			ownHash: "a-own",
			deps:    []*fake{dep},
		}
		g, err := newGraph(t, a)
		require.NoError(t, err)

		return g
	}

	before := build("dep-v1")
	after := build("dep-v2")
	require.NotEqual(t, before.identity("n:dep"), after.identity("n:dep"), "dep hash moves")
	require.NotEqual(t, before.identity("n:a"), after.identity("n:a"), "dependent hash ripples")
}

func TestNewGraph_IncludeContentDoesNotRipple(t *testing.T) {
	t.Parallel()
	build := func(incOwn string) string {
		inc := &fake{
			key:     "n:inc",
			ownHash: incOwn,
		}
		a := &fake{
			key:     "n:a",
			ownHash: "a-own",
			incs:    []*fake{inc},
		}
		g, err := newGraph(t, a)
		require.NoError(t, err)

		return g.identity("n:a")
	}

	// Includes fold by Key, not content: changing the include's OwnHash must not move the includer's hash.
	require.Equal(t, build("inc-v1"), build("inc-v2"))
}

func TestNewGraph_IncludeKeyRipples(t *testing.T) {
	t.Parallel()
	build := func(incKey string) string {
		inc := &fake{
			key: incKey,
		}
		a := &fake{
			key:     "n:a",
			ownHash: "a-own",
			incs:    []*fake{inc},
		}
		g, err := newGraph(t, a)
		require.NoError(t, err)

		return g.identity("n:a")
	}

	// Includes fold by Key: changing the include's Key does move the includer's hash.
	require.NotEqual(t, build("n:inc-x"), build("n:inc-y"))
}

func TestNewGraph_DependOrderInsensitive(t *testing.T) {
	t.Parallel()
	build := func(reversed bool) string {
		b := &fake{
			key:     "n:b",
			ownHash: "b-own",
		}
		c := &fake{
			key:     "n:c",
			ownHash: "c-own",
		}
		deps := []*fake{b, c}
		if reversed {
			deps = []*fake{c, b}
		}
		a := &fake{
			key:     "n:a",
			ownHash: "a-own",
			deps:    deps,
		}
		g, err := newGraph(t, a)
		require.NoError(t, err)

		return g.identity("n:a")
	}

	require.Equal(t, build(false), build(true))
}

func TestPrerequisites_IncludesClosure(t *testing.T) {
	t.Parallel()
	// b is included by a; c depends on a. c's build-deps must include both a and b.
	b := &fake{
		key: "n:b",
	}
	a := &fake{
		key:  "n:a",
		incs: []*fake{b},
	}
	c := &fake{
		key:  "n:c",
		deps: []*fake{a},
	}

	g, err := newGraph(t, c)
	require.NoError(t, err)

	deps := g.prerequisites("n:c")
	slices.Sort(deps)
	require.Equal(t, []string{"n:a", "n:b"}, deps)
}

func TestPrerequisites_ExcludesSelf(t *testing.T) {
	t.Parallel()
	// a depends on b, b includes a: a is reachable from its own depend via includes, but must not
	// appear in its own build-deps.
	a := &fake{
		key: "n:a",
	}
	b := &fake{
		key: "n:b",
	}
	a.deps = []*fake{b}
	b.incs = []*fake{a}

	g, err := newGraph(t, a)
	require.NoError(t, err)

	require.Equal(t, []string{"n:b"}, g.prerequisites("n:a"))
}
