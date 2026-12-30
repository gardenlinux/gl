package module_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/module"
)

type harness struct {
	counter atomic.Int32
}

type fakeModule struct {
	module.Base

	h        *harness
	name     string
	children []module.Configurable

	configureErr error
	startErr     error
	stopErr      error

	configured atomic.Int32
	startedAt  atomic.Int32
	stoppedAt  atomic.Int32

	startBlock chan struct{} // if non-nil, Start blocks until closed

	configurablesFn func() []module.Configurable // override for dynamic Configurables
}

func (m *fakeModule) Configure(map[string]any) error {
	m.configured.Add(1)

	return m.configureErr
}

func (m *fakeModule) Configurables() []module.Configurable {
	if m.configurablesFn != nil {
		return m.configurablesFn()
	}

	return m.children
}

func (m *fakeModule) Start(context.Context) error {
	if m.startBlock != nil {
		<-m.startBlock
	}
	m.startedAt.Store(m.h.counter.Add(1))

	return m.startErr
}

func (m *fakeModule) Stop(context.Context) error {
	m.stoppedAt.Store(m.h.counter.Add(1))

	return m.stopErr
}

type fakeRoot struct {
	*module.Root

	children     []module.Configurable
	configureErr error
	configureFn  func(raw map[string]any) error // optional; called instead of recording
}

func newFakeRoot() *fakeRoot {
	r := &fakeRoot{}
	r.Root = module.NewRoot(r)

	return r
}

func (r *fakeRoot) Configure(rawCfg map[string]any) error {
	if r.configureFn != nil {
		return r.configureFn(rawCfg)
	}

	return r.configureErr
}

func (r *fakeRoot) Configurables() []module.Configurable { return r.children }

// fakeConfigurable is a Configurable that is NOT a Module — used to exercise ref ownership
// from non-Module nodes (e.g. an organizational subsystem like Publisher).
type fakeConfigurable struct {
	module.Base

	children []module.Configurable
}

func (*fakeConfigurable) Configure(map[string]any) error         { return nil }
func (c *fakeConfigurable) Configurables() []module.Configurable { return c.children }

// =====================================================================
// ParseConfig
// =====================================================================

func TestParseConfig_HappyPath(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Name string `mapstructure:"name"`
		Port int    `mapstructure:"port"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"name": "foo",
		"port": 42,
	}, &got)
	require.NoError(t, err)
	require.Equal(t, cfg{Name: "foo", Port: 42}, got)
}

func TestParseConfig_DecodeError(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Port int `mapstructure:"port"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"port": "not-an-int",
	}, &got)
	require.Error(t, err)
	require.Contains(t, err.Error(), "decoding failed")
}

func TestParseConfig_StringToInt(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Port int `mapstructure:"port"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"port": "8080",
	}, &got)
	require.NoError(t, err)
	require.Equal(t, 8080, got.Port)
}

func TestParseConfig_StringToInt64(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Big int64 `mapstructure:"big"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"big": "9223372036854775807",
	}, &got)
	require.NoError(t, err)
	require.Equal(t, int64(9223372036854775807), got.Big)
}

func TestParseConfig_StringToUint(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Count uint `mapstructure:"count"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"count": "42",
	}, &got)
	require.NoError(t, err)
	require.Equal(t, uint(42), got.Count)
}

func TestParseConfig_IntToStringStillFails(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Name string `mapstructure:"name"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"name": 12345,
	}, &got)
	require.Error(t, err)
	require.Contains(t, err.Error(), "decoding failed")
}

func TestParseConfig_StringToUnsupportedKind(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Ratio float64 `mapstructure:"ratio"`
	}
	var got cfg
	// Hook does not convert string to float; mapstructure rejects the decode.
	err := module.ParseConfig(map[string]any{
		"ratio": "3.14",
	}, &got)
	require.Error(t, err)
}

func TestParseConfig_NamedStringTypeNotAssertedAsString(t *testing.T) {
	t.Parallel()
	// A value whose dynamic type has Kind String but is not `string` (a named
	// string type) reaches decodeStringToInteger with from.Kind()==String, but
	// the data.(string) assertion fails, so the hook passes it through untouched.
	type namedStr string
	type cfg struct {
		Name string `mapstructure:"name"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"name": namedStr("hi"),
	}, &got)
	require.NoError(t, err)
	require.Equal(t, "hi", got.Name)
}

func TestParseConfig_BareListAsSliceSlot(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Targets module.SliceSlot[*configurableModule] `mapstructure:"targets"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"targets": []any{
			map[string]any{"type": "X"},
			map[string]any{"type": "Y"},
		},
	}, &got)
	require.NoError(t, err)
	require.Empty(t, got.Targets.ID)
	require.Len(t, got.Targets.Items, 2)
	require.Equal(t, "X", got.Targets.Items[0]["type"])
	require.Equal(t, "Y", got.Targets.Items[1]["type"])
}

func TestParseConfig_NamedSliceSlot(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Targets module.SliceSlot[*configurableModule] `mapstructure:"targets"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"targets": map[string]any{
			"id": "group",
			"items": []any{
				map[string]any{"type": "X"},
			},
		},
	}, &got)
	require.NoError(t, err)
	require.Equal(t, "group", got.Targets.ID)
	require.Len(t, got.Targets.Items, 1)
}

func TestParseConfig_EmptyBareList(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Targets module.SliceSlot[*configurableModule] `mapstructure:"targets"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"targets": []any{},
	}, &got)
	require.NoError(t, err)
	require.Empty(t, got.Targets.ID)
	require.Empty(t, got.Targets.Items)
}

func TestParseConfig_BareListWithNonMapElements(t *testing.T) {
	t.Parallel()
	type cfg struct {
		Targets module.SliceSlot[*configurableModule] `mapstructure:"targets"`
	}
	var got cfg
	err := module.ParseConfig(map[string]any{
		"targets": []any{1, 2, 3},
	}, &got)
	require.Error(t, err)
}

// =====================================================================
// configurableModule — shared Module fixture used across the module,
// registry, and start test files.
// =====================================================================

type configurableModule struct {
	*module.Base

	h              *harness
	configureErr   error
	configuredWith map[string]any
	startedAt      atomic.Int32
	stoppedAt      atomic.Int32
}

func newConfigurableModule(b *module.Base) *configurableModule {
	return &configurableModule{
		Base: b,
	}
}

func (m *configurableModule) Configure(rawCfg map[string]any) error {
	m.configuredWith = rawCfg

	return m.configureErr
}
func (*configurableModule) Configurables() []module.Configurable { return nil }
func (m *configurableModule) Start(context.Context) error {
	if m.h != nil {
		m.startedAt.Store(m.h.counter.Add(1))
	}

	return nil
}

func (m *configurableModule) Stop(context.Context) error {
	if m.h != nil {
		m.stoppedAt.Store(m.h.counter.Add(1))
	}

	return nil
}

// Shared category fixtures. NewCategory and RegisterImpl write package-global
// state, so they must run at init before any t.Parallel test reads it.
//
//nolint:gochecknoglobals // shared category fixtures
var (
	configurableModuleCategory = module.NewCategory[*configurableModule]("type")
	backendModuleCategory      = module.NewCategory[*configurableModule]("backend")
	rejectingModuleCategory    = module.NewCategory[*configurableModule]("type")
)

//nolint:gochecknoinits // register impls before parallel tests read them
func init() {
	module.RegisterImpl(configurableModuleCategory, "fake", newConfigurableModule)
	module.RegisterImpl(backendModuleCategory, "fake", newConfigurableModule)
	module.RegisterImpl(rejectingModuleCategory, "fake", func(b *module.Base) *configurableModule {
		m := newConfigurableModule(b)
		m.configureErr = errors.New("impl rejects")

		return m
	})
}

// =====================================================================
// Base.Init
// =====================================================================

func TestInit_HappyPath_Empty(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	err := r.Init(nil)
	require.NoError(t, err)
}

func TestInit_RejectsNonLazyRefToLazy(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	lazy := newConfigurableModule(module.NewBase(r.Base, true))
	var ref *configurableModule
	r.children = []module.Configurable{lazy}
	r.configureFn = func(map[string]any) error {
		return module.RegisterTypeRef(r.Base, r, &ref)
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot reference lazy")
}

func TestInit_AllowsLazyOwnerRefToLazy(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	owner := newConfigurableModule(module.NewBase(r.Base, true))
	target := &keyImplA{Base: module.NewBase(r.Base, true)}
	var ref *keyImplA
	r.children = []module.Configurable{owner, target}
	r.configureFn = func(map[string]any) error {
		return module.RegisterTypeRef(r.Base, owner, &ref)
	}
	require.NoError(t, r.Init(nil))
	require.Same(t, target, ref)
}

func TestAllModules_ReturnsModulesExcludingNonModules(t *testing.T) {
	t.Parallel()
	h := &harness{}
	mod := &fakeModule{h: h, name: "mod"}
	nonModule := &fakeConfigurable{}

	r := newFakeRoot()
	r.children = []module.Configurable{mod, nonModule}
	require.NoError(t, r.Init(nil))

	modules, err := r.AllModules()
	require.NoError(t, err)
	require.Contains(t, modules, module.Module(mod))
	for _, m := range modules {
		require.NotSame(t, module.Configurable(nonModule), module.Configurable(m))
	}
}

func TestInit_RootConfigureError(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	r.configureErr = errors.New("rejected")
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
	require.Contains(t, err.Error(), "rejected")
}

func TestInit_DanglingRefError(t *testing.T) {
	t.Parallel()
	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr *fakeModule

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	r.configureFn = func(map[string]any) error {
		return module.RegisterRef(r.Base, owner, &ptr, "missing")
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `dangling ref to "missing"`)
}

func TestInit_RefTypeMismatch(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr *fakeModule // owner expects *fakeModule, but registered ID is *configurableModule

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "wrong-type",
		})
		if err != nil {
			return err
		}

		return module.RegisterRef(r.Base, owner, &ptr, "wrong-type")
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "wrong type")
}

func TestInit_OwnershipCycle(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b"}
	a.children = []module.Configurable{b}
	b.children = []module.Configurable{a} // cycle

	r := newFakeRoot()
	r.children = []module.Configurable{a}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "ownership cycle")
}

func TestInit_FlipsConfiguredFlag(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	err := r.Init(nil)
	require.NoError(t, err)

	// After Init, RegisterRef must be rejected.
	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr *fakeModule
	err = module.RegisterRef(r.Base, owner, &ptr, "any")
	require.Error(t, err)
	require.Contains(t, err.Error(), "already configured")
}

// =====================================================================
// RegisterRef
// =====================================================================

func TestRegisterRef_ResolvesPointer(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr *configurableModule
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "target",
		})
		if err != nil {
			return err
		}

		return module.RegisterRef(r.Base, owner, &ptr, "target")
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.NotNil(t, ptr)
}

// =====================================================================
// RegisterSliceRef
// =====================================================================

func TestRegisterSliceRef_Resolves(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*configurableModule
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*configurableModule]{
			ID: "group",
			Items: []map[string]any{
				{"type": "fake", "id": "a"},
				{"type": "fake", "id": "b"},
			},
		})
		if err != nil {
			return err
		}

		return module.RegisterSliceRef(r.Base, owner, &ptr, "group")
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.Len(t, ptr, 2)
}

func TestRegisterSliceRef_DanglingErr(t *testing.T) {
	t.Parallel()
	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr []*fakeModule

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	r.configureFn = func(map[string]any) error {
		return module.RegisterSliceRef(r.Base, owner, &ptr, "missing")
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `dangling slice ref to "missing"`)
}

func TestRegisterSliceRef_TypeMismatch(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr []*fakeModule // wrong element type

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*configurableModule]{
			ID:    "group",
			Items: []map[string]any{{"type": "fake"}},
		})
		if err != nil {
			return err
		}

		return module.RegisterSliceRef(r.Base, owner, &ptr, "group")
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "wrong type")
}

func TestRegisterSliceRef_RegisteredAfterConfigured(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	require.NoError(t, r.Init(nil))

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr []*fakeModule
	err := module.RegisterSliceRef(r.Base, owner, &ptr, "any")
	require.Error(t, err)
	require.Contains(t, err.Error(), "already configured")
}

func TestRegisterSliceRef_EmptySlice(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr []*configurableModule

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*configurableModule]{
			ID: "group",
		})
		if err != nil {
			return err
		}

		return module.RegisterSliceRef(r.Base, owner, &ptr, "group")
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.Empty(t, ptr)
}

// =====================================================================
// RegisterTypeRef
// =====================================================================

func TestRegisterTypeRef_Resolves(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr *configurableModule
	r.configureFn = func(map[string]any) error {
		target, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			// no id — unnamed singleton, still findable by type
		})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{target}

		return module.RegisterTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.NotNil(t, ptr)
}

func TestRegisterTypeRef_NoMatch(t *testing.T) {
	t.Parallel()
	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr *configurableModule

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	r.configureFn = func(map[string]any) error {
		return module.RegisterTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no module of type")
}

func TestRegisterTypeRef_MultiMatch(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr *configurableModule
	r.configureFn = func(map[string]any) error {
		a, err := module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		var b *configurableModule
		b, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{a, b}

		return module.RegisterTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "multiple modules of type")
}

func TestRegisterTypeRef_RegisteredAfterConfigured(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	require.NoError(t, r.Init(nil))

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr *fakeModule
	err := module.RegisterTypeRef(r.Base, owner, &ptr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already configured")
}

// =====================================================================
// RegisterSliceTypeRef
// =====================================================================

func TestRegisterSliceTypeRef_ResolvesAll(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*configurableModule
	r.configureFn = func(map[string]any) error {
		a, err := module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		var b *configurableModule
		b, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{a, b}

		return module.RegisterSliceTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.Len(t, ptr, 2)
}

func TestRegisterSliceTypeRef_Empty(t *testing.T) {
	t.Parallel()
	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*configurableModule
	r.configureFn = func(map[string]any) error {
		return module.RegisterSliceTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.Empty(t, ptr)
}

func TestRegisterSliceTypeRef_RegisteredAfterConfigured(t *testing.T) {
	t.Parallel()
	r := newFakeRoot()
	require.NoError(t, r.Init(nil))

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}
	var ptr []*fakeModule
	err := module.RegisterSliceTypeRef(r.Base, owner, &ptr)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already configured")
}

func TestRegisterSliceTypeRef_YAMLOrder(t *testing.T) {
	t.Parallel()
	// Members appear in DFS pre-order matching configure order.
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var got []*configurableModule
	var first, second, third *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		first, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake", "id": "first"})
		if err != nil {
			return err
		}
		second, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake", "id": "second"})
		if err != nil {
			return err
		}
		third, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake", "id": "third"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{first, second, third}

		return module.RegisterSliceTypeRef(r.Base, owner, &got)
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.Len(t, got, 3)
	require.Same(t, first, got[0])
	require.Same(t, second, got[1])
	require.Same(t, third, got[2])
}

// =====================================================================
// RegisterTypeRef + edge contribution
// =====================================================================

func TestRegisterTypeRef_ContributesEdge(t *testing.T) {
	t.Parallel()
	// owner is a fakeModule; target is a configurableModule. With a TypeRef edge in place,
	// target must Start before owner.
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var target *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		target, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		// owner directly owns target so the tree can reach it
		owner.children = []module.Configurable{target}
		var ptr *configurableModule

		return module.RegisterTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.NotNil(t, target)
}

func TestRegisterSliceTypeRef_CycleDetected(t *testing.T) {
	t.Parallel()
	// Build a cycle: a refs all *fakeModule by type; the matching set includes b; b owns a as child.
	// owner→{a, b} via type edges; b→a via Configurables; a→{a, b} via type edges. Cycle: a→a (self-edge).
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b", children: []module.Configurable{a}}

	r := newFakeRoot()
	r.children = []module.Configurable{a, b}
	var ptr []*fakeModule
	r.configureFn = func(map[string]any) error {
		// 'a' refs every *fakeModule in tree. That includes 'a' itself → self-loop → cycle.
		return module.RegisterSliceTypeRef(r.Base, a, &ptr)
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "reference cycle")
}

func TestRegisterSliceTypeRef_ContributesEdges(t *testing.T) {
	t.Parallel()
	// Two targets satisfy *configurableModule; owner gets a slice ref. After Init, the
	// dep graph from owner includes both targets as outgoing edges, so a cycle the other way
	// (target → owner) would be caught.
	cat := configurableModuleCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*configurableModule
	r.configureFn = func(map[string]any) error {
		a, err := module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		var b *configurableModule
		b, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{a, b}

		return module.RegisterSliceTypeRef(r.Base, owner, &ptr)
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.Len(t, ptr, 2)
}

// =====================================================================
// Configurable (non-Module) ref owners
// =====================================================================

func TestRegisterRef_ConfigurableOwner(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	owner := &fakeConfigurable{}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr *configurableModule
	r.configureFn = func(map[string]any) error {
		target, err := module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake", "id": "t"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{target}

		return module.RegisterRef(r.Base, owner, &ptr, "t")
	}
	require.NoError(t, r.Init(nil))
	require.NotNil(t, ptr)
}

func TestRegisterSliceRef_ConfigurableOwner(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	owner := &fakeConfigurable{}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*configurableModule
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*configurableModule]{
			ID: "group",
			Items: []map[string]any{
				{"type": "fake", "id": "a"},
				{"type": "fake", "id": "b"},
			},
		})
		if err != nil {
			return err
		}

		return module.RegisterSliceRef(r.Base, owner, &ptr, "group")
	}
	require.NoError(t, r.Init(nil))
	require.Len(t, ptr, 2)
}

func TestRegisterTypeRef_ConfigurableOwner(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	owner := &fakeConfigurable{}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr *configurableModule
	r.configureFn = func(map[string]any) error {
		target, err := module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{target}

		return module.RegisterTypeRef(r.Base, owner, &ptr)
	}
	require.NoError(t, r.Init(nil))
	require.NotNil(t, ptr)
}

func TestRegisterSliceTypeRef_ConfigurableOwner(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	owner := &fakeConfigurable{}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*configurableModule
	r.configureFn = func(map[string]any) error {
		a, err := module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		var b *configurableModule
		b, err = module.ConfigureModule(r.Base, cat, map[string]any{"type": "fake"})
		if err != nil {
			return err
		}
		owner.children = []module.Configurable{a, b}

		return module.RegisterSliceTypeRef(r.Base, owner, &ptr)
	}
	require.NoError(t, r.Init(nil))
	require.Len(t, ptr, 2)
}

// =====================================================================
// AppendConfigurables / AppendModules
// =====================================================================

func TestAppendConfigurables_NilDst(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b"}
	got := module.AppendConfigurables(nil, []*fakeModule{a, b})
	require.Len(t, got, 2)
	require.Same(t, module.Configurable(a), got[0])
	require.Same(t, module.Configurable(b), got[1])
}

func TestAppendConfigurables_NonNilDst(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b"}
	c := &fakeModule{h: h, name: "c"}
	dst := []module.Configurable{a}
	got := module.AppendConfigurables(dst, []*fakeModule{b, c})
	require.Len(t, got, 3)
}

func TestAppendConfigurables_EmptySrc(t *testing.T) {
	t.Parallel()
	got := module.AppendConfigurables(nil, []*fakeModule{})
	require.Empty(t, got)
}

func TestAppendModules_NilDst(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b"}
	got := module.AppendModules(nil, []*fakeModule{a, b})
	require.Len(t, got, 2)
	require.Same(t, module.Module(a), got[0])
	require.Same(t, module.Module(b), got[1])
}

func TestAppendModules_NonNilDst(t *testing.T) {
	t.Parallel()
	h := &harness{}
	a := &fakeModule{h: h, name: "a"}
	b := &fakeModule{h: h, name: "b"}
	c := &fakeModule{h: h, name: "c"}
	dst := []module.Module{a}
	got := module.AppendModules(dst, []*fakeModule{b, c})
	require.Len(t, got, 3)
}

func TestAppendModules_EmptySrc(t *testing.T) {
	t.Parallel()
	got := module.AppendModules(nil, []*fakeModule{})
	require.Empty(t, got)
}
