package module_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/module"
)

func TestStart_SliceRefOrdering(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var deps []*configurableModule
	var memberA, memberB *configurableModule
	r.configureFn = func(map[string]any) error {
		mods, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*configurableModule]{
			ID: "group",
			Items: []map[string]any{
				{"type": "fake", "id": "a"},
				{"type": "fake", "id": "b"},
			},
		})
		if err != nil {
			return err
		}
		mods[0].h = h
		mods[1].h = h
		memberA = mods[0]
		memberB = mods[1]
		owner.children = []module.Configurable{memberA, memberB}

		return module.RegisterSliceRef(r.Base, owner, &deps, "group")
	}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, owner)
	require.NoError(t, err)

	// Both slice members must start before owner.
	require.NotZero(t, memberA.startedAt.Load())
	require.NotZero(t, memberB.startedAt.Load())
	require.Less(t, memberA.startedAt.Load(), owner.startedAt.Load())
	require.Less(t, memberB.startedAt.Load(), owner.startedAt.Load())

	require.NoError(t, stop(context.Background()))

	// Owner stops before members (reverse-dep order).
	require.Less(t, owner.stoppedAt.Load(), memberA.stoppedAt.Load())
	require.Less(t, owner.stoppedAt.Load(), memberB.stoppedAt.Load())
}

func TestStart_TypeRefOrdering(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var dep *configurableModule
	var target *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		target, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		target.h = h
		owner.children = []module.Configurable{target}

		return module.RegisterTypeRef(r.Base, owner, &dep)
	}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, owner)
	require.NoError(t, err)

	require.NotZero(t, target.startedAt.Load())
	require.Less(t, target.startedAt.Load(), owner.startedAt.Load())

	require.NoError(t, stop(context.Background()))

	require.Less(t, owner.stoppedAt.Load(), target.stoppedAt.Load())
}

func TestStart_SliceTypeRefOrdering(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var deps []*configurableModule
	var memberA, memberB *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		memberA, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		memberB, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		memberA.h = h
		memberB.h = h
		owner.children = []module.Configurable{memberA, memberB}

		return module.RegisterSliceTypeRef(r.Base, owner, &deps)
	}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, owner)
	require.NoError(t, err)

	require.NotZero(t, memberA.startedAt.Load())
	require.NotZero(t, memberB.startedAt.Load())
	require.Less(t, memberA.startedAt.Load(), owner.startedAt.Load())
	require.Less(t, memberB.startedAt.Load(), owner.startedAt.Load())

	require.NoError(t, stop(context.Background()))

	require.Less(t, owner.stoppedAt.Load(), memberA.stoppedAt.Load())
	require.Less(t, owner.stoppedAt.Load(), memberB.stoppedAt.Load())
}

func TestStart_NotConfigured(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	stop, err := r.Start(context.Background(), false, r)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not configured")
	require.Nil(t, stop)
}

func TestStart_NoTargets(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	require.NoError(t, r.Init(nil))
	stop, err := r.Start(context.Background(), false)
	require.NoError(t, err)
	require.NotNil(t, stop)
	require.NoError(t, stop(context.Background()))
}

func TestStart_SingleModule(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)
	require.Equal(t, int32(1), a.startedAt.Load())
	require.Equal(t, int32(0), a.stoppedAt.Load())

	require.NoError(t, stop(context.Background()))
	require.Equal(t, int32(2), a.stoppedAt.Load())
}

func TestStart_DependencyOrdering(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b", children: []module.Configurable{a}}

	r := newFakeRoot()
	r.children = []module.Configurable{b}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, b)
	require.NoError(t, err)

	// a starts before b
	require.Less(t, a.startedAt.Load(), b.startedAt.Load())

	require.NoError(t, stop(context.Background()))

	// b stops before a (reverse-dep order)
	require.Less(t, b.stoppedAt.Load(), a.stoppedAt.Load())
}

func TestStart_FailureRollsBack(t *testing.T) {
	t.Parallel()
	h := &harness{}
	startErr := errors.New("boom")
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b", children: []module.Configurable{a}, startErr: startErr}

	r := newFakeRoot()
	r.children = []module.Configurable{b}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, b)
	require.EqualError(t, err, "1 of 2 tasks failed", "a successful rollback must not show up in the error")
	require.ErrorIs(t, err, startErr)
	require.Nil(t, stop)

	// a started successfully but rolled back.
	require.NotEqual(t, int32(0), a.startedAt.Load())
	require.NotEqual(t, int32(0), a.stoppedAt.Load())
	// b never finished start
	require.Equal(t, int32(0), b.stoppedAt.Load())
}

// ctxModule keeps the context it is started with, and notices whether the contexts work while it starts and stops.
type ctxModule struct {
	fakeModule

	startCtx    context.Context
	startCtxErr error
	stopCtxErr  error
}

func (m *ctxModule) Start(ctx context.Context) error {
	m.startCtx = ctx
	m.startCtxErr = ctx.Err()

	return m.fakeModule.Start(ctx)
}

func (m *ctxModule) Stop(ctx context.Context) error {
	m.stopCtxErr = ctx.Err()

	return m.fakeModule.Stop(ctx)
}

// The context of Start ends as soon as the start is over, although the caller's goes on. So a module that leaves something running on it
// breaks right away, in every test that starts it. Stop always gets a context that works, also in a rollback.
func TestStart_ContextEndsWithTheStart(t *testing.T) {
	t.Parallel()

	for _, startErr := range []error{nil, errors.New("boom")} {
		h := &harness{}
		a := &ctxModule{h: h, name: "a"}
		b := &fakeModule{h: h, name: "b", children: []module.Configurable{a}, startErr: startErr}

		r := newFakeRoot()
		r.children = []module.Configurable{b}
		require.NoError(t, r.Init(nil))

		stop, err := r.Start(context.Background(), false, b)
		require.Equal(t, startErr == nil, err == nil)
		require.NoError(t, a.startCtxErr)
		require.ErrorIs(t, a.startCtx.Err(), context.Canceled)
		if stop != nil {
			require.NoError(t, stop(context.Background()))
		}
		require.NotZero(t, a.stoppedAt.Load())
		require.NoError(t, a.stopCtxErr)
	}
}

func TestStart_FailedRollbackIsReported(t *testing.T) {
	t.Parallel()
	h := &harness{}
	startErr := errors.New("boom")
	stopErr := errors.New("stop-failed")
	a := &fakeModule{h: h, name: "a", stopErr: stopErr}
	b := &fakeModule{h: h, name: "b", children: []module.Configurable{a}, startErr: startErr}

	r := newFakeRoot()
	r.children = []module.Configurable{b}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, b)
	require.EqualError(t, err, "1 of 2 tasks failed\ncannot stop: 1 of 2 tasks failed")
	require.ErrorIs(t, err, startErr)
	require.ErrorIs(t, err, stopErr)
	require.Nil(t, stop)
}

func TestStart_DependentSkipsOnDepFailure(t *testing.T) {
	t.Parallel()
	h := &harness{}
	startErr := errors.New("a-failed")
	a := &fakeModule{h: h, name: "a", startErr: startErr}
	b := &fakeModule{h: h, name: "b", children: []module.Configurable{a}}

	r := newFakeRoot()
	r.children = []module.Configurable{b}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, b)
	require.EqualError(t, err, "1 of 2 tasks failed, 1 skipped")
	require.ErrorIs(t, err, startErr)
	require.Nil(t, stop)

	// b's Start was never called because a failed.
	require.Equal(t, int32(0), b.startedAt.Load())
}

func TestStart_StopReturnsError(t *testing.T) {
	t.Parallel()
	h := &harness{}
	stopErr := errors.New("stop-failed")
	a := &fakeModule{h: h, name: "a", stopErr: stopErr}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)

	err = stop(context.Background())
	require.ErrorIs(t, err, stopErr)
}

func TestStart_StopIdempotent(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)

	require.NoError(t, stop(context.Background()))
	stoppedFirst := a.stoppedAt.Load()
	require.NoError(t, stop(context.Background())) // second call is a no-op
	require.Equal(t, stoppedFirst, a.stoppedAt.Load())
}

func TestStart_OverlappingRefcount(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop1, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)
	startedAfterFirst := a.startedAt.Load()
	require.NotEqual(t, int32(0), startedAfterFirst)

	stop2, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)
	// Already started, so Start was NOT re-invoked on a.
	require.Equal(t, startedAfterFirst, a.startedAt.Load())

	// First stop: refcount drops to 1, Stop NOT yet called.
	require.NoError(t, stop1(context.Background()))
	require.Equal(t, int32(0), a.stoppedAt.Load())

	// Second stop: refcount drops to 0, Stop fires.
	require.NoError(t, stop2(context.Background()))
	require.NotEqual(t, int32(0), a.stoppedAt.Load())
}

func TestStart_ConcurrentStops(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop1, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)
	stop2, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Go(func() {
		_ = stop1(context.Background())
	})
	wg.Go(func() {
		_ = stop2(context.Background())
	})
	wg.Wait()

	require.NotEqual(t, int32(0), a.stoppedAt.Load())
}

func TestStart_Configurable_FilteredFromModuleList(t *testing.T) {
	t.Parallel()
	// A pure Configurable (not a Module) in the closure should be silently filtered.
	// fakeRoot itself is a Configurable, not a Module — so passing r as target is the natural test.
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, r) // pass r (Configurable, not Module)
	require.NoError(t, err)

	// a (Module child of r) was started. r itself isn't a Module so no Start was attempted on it.
	require.NotEqual(t, int32(0), a.startedAt.Load())

	require.NoError(t, stop(context.Background()))
}

// lazyParent is a module that reports one child, used to prove a non-lazy child
// reached only through a lazy parent still starts.
type lazyParent struct {
	*module.Base

	child module.Configurable
}

func (*lazyParent) Configure(map[string]any) error { return nil }
func (p *lazyParent) Configurables() []module.Configurable {
	return []module.Configurable{p.child}
}
func (*lazyParent) Start(context.Context) error { return nil }
func (*lazyParent) Stop(context.Context) error  { return nil }

func TestStart_SkipsLazyModules(t *testing.T) {
	t.Parallel()
	h := &harness{}
	r := newFakeRoot()
	eager := newConfigurableModule(module.NewBase(r.Base, false))
	eager.h = h
	lazy := newConfigurableModule(module.NewBase(r.Base, true))
	lazy.h = h
	r.children = []module.Configurable{eager, lazy}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), true, r)
	require.NoError(t, err)
	require.NotZero(t, eager.startedAt.Load())
	require.Zero(t, lazy.startedAt.Load())

	require.NoError(t, stop(context.Background()))
	require.NotZero(t, eager.stoppedAt.Load())
	require.Zero(t, lazy.stoppedAt.Load())
}

func TestStart_StartsNonLazyDepReachedThroughLazy(t *testing.T) {
	t.Parallel()
	h := &harness{}
	r := newFakeRoot()
	child := &fakeModule{h: h, name: "child"}
	parent := &lazyParent{Base: module.NewBase(r.Base, true), child: child}
	r.children = []module.Configurable{parent}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), true, r)
	require.NoError(t, err)
	require.NotZero(t, child.startedAt.Load())

	require.NoError(t, stop(context.Background()))
}

func TestStart_StartsLazyModuleDirectly(t *testing.T) {
	t.Parallel()
	h := &harness{}
	r := newFakeRoot()
	lazy := newConfigurableModule(module.NewBase(r.Base, true))
	lazy.h = h
	r.children = []module.Configurable{lazy}
	require.NoError(t, r.Init(nil))

	// A lazy start leaves it down.
	skipStop, err := r.Start(context.Background(), true, r)
	require.NoError(t, err)
	require.Zero(t, lazy.startedAt.Load())
	require.NoError(t, skipStop(context.Background()))

	// A plain start targeting it brings it up, and its stop takes it down.
	stop, err := r.Start(context.Background(), false, lazy)
	require.NoError(t, err)
	require.NotZero(t, lazy.startedAt.Load())
	require.Zero(t, lazy.stoppedAt.Load())

	require.NoError(t, stop(context.Background()))
	require.NotZero(t, lazy.stoppedAt.Load())
}

func TestStart_OrderingThroughNonModuleBridge(t *testing.T) {
	t.Parallel()
	// a (Module) -> x (non-Module) -> b (Module). The bridge x has no lifecycle,
	// but b must still start before a and a must stop before b: the transitive
	// module ordering is preserved through the no-op bridge node.
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b"}
	x := &fakeConfigurable{children: []module.Configurable{b}}
	a.children = []module.Configurable{x}

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), false, a)
	require.NoError(t, err)

	// b starts before a, through the non-module bridge.
	require.NotZero(t, b.startedAt.Load())
	require.Less(t, b.startedAt.Load(), a.startedAt.Load())

	require.NoError(t, stop(context.Background()))

	// a stops before b (reverse-dep order), through the bridge.
	require.Less(t, a.stoppedAt.Load(), b.stoppedAt.Load())
}

func TestStartAttached_StoppedWithOwner(t *testing.T) {
	t.Parallel()
	h := &harness{}
	r := newFakeRoot()
	engine := newConfigurableModule(module.NewBase(r.Base, false))
	engine.h = h
	attached := newConfigurableModule(module.NewBase(r.Base, true))
	attached.h = h
	r.children = []module.Configurable{engine, attached}
	require.NoError(t, r.Init(nil))

	// Lazy start brings up the engine and skips the lazy attached module.
	stop, err := r.Start(context.Background(), true, r)
	require.NoError(t, err)
	require.NotZero(t, engine.startedAt.Load())
	require.Zero(t, attached.startedAt.Load())

	// The engine attaches a start during its life.
	require.NoError(t, engine.StartAttached(context.Background(), false, attached))
	require.NotZero(t, attached.startedAt.Load())

	// Stopping the engine tears the attached start down with it.
	require.NoError(t, stop(context.Background()))
	require.NotZero(t, attached.stoppedAt.Load())
	require.NotZero(t, engine.stoppedAt.Load())

	// Idempotent: a second stop does not re-run the attached stop.
	stoppedFirst := attached.stoppedAt.Load()
	require.NoError(t, stop(context.Background()))
	require.Equal(t, stoppedFirst, attached.stoppedAt.Load())
}

func TestStartAttached_StartErrorPropagates(t *testing.T) {
	t.Parallel()
	h := &harness{}
	r := newFakeRoot()
	engine := newConfigurableModule(module.NewBase(r.Base, false))
	engine.h = h
	r.children = []module.Configurable{engine}
	require.NoError(t, r.Init(nil))

	stop, err := r.Start(context.Background(), true, r)
	require.NoError(t, err)

	startErr := errors.New("boom")
	bad := &fakeModule{h: h, name: "bad", startErr: startErr}
	err = engine.StartAttached(context.Background(), false, bad)
	require.ErrorIs(t, err, startErr)

	require.NoError(t, stop(context.Background()))
}

func TestStartAttached_LazySkipsLazy(t *testing.T) {
	t.Parallel()
	h := &harness{}
	r := newFakeRoot()
	engine := newConfigurableModule(module.NewBase(r.Base, false))
	engine.h = h
	eagerDep := newConfigurableModule(module.NewBase(r.Base, false))
	eagerDep.h = h
	lazyDep := newConfigurableModule(module.NewBase(r.Base, true))
	lazyDep.h = h
	target := &fakeModule{h: h, name: "target", children: []module.Configurable{eagerDep, lazyDep}}
	r.children = []module.Configurable{engine, target}
	require.NoError(t, r.Init(nil))

	// A lazy attached start brings up the target and its non-lazy dependency, skipping the lazy one.
	require.NoError(t, engine.StartAttached(context.Background(), true, target))
	require.NotZero(t, target.startedAt.Load())
	require.NotZero(t, eagerDep.startedAt.Load())
	require.Zero(t, lazyDep.startedAt.Load())
}

func TestStartAttached_NotConfigured(t *testing.T) {
	t.Parallel()

	r := module.NewRoot(nil)
	err := r.StartAttached(context.Background(), false)
	require.ErrorContains(t, err, "not configured")
}
