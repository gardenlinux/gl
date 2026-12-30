package module_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/module"
)

// =====================================================================
// Config-type test fixtures — unique types so the global registry doesn't collide.
// =====================================================================

type keyLeaf struct {
	*module.Root
}

type keyLeafConfig struct {
	A string `mapstructure:"a"`
	B int    `mapstructure:"b"`
	// untagged field is ignored
	C string
	// dash-tagged field is ignored
	D string `mapstructure:"-"`
	// remain field has name "-"
	Rest map[string]any `mapstructure:"-,remain"` //nolint:revive,nolintlint // test fixture covering the remain edge-case
}

func (*keyLeaf) Configure(map[string]any) error       { return nil }
func (*keyLeaf) Configurables() []module.Configurable { return nil }
func newKeyLeaf() *keyLeaf {
	l := &keyLeaf{}
	l.Root = module.NewRoot(l)

	return l
}

type keyParent struct {
	*module.Root

	concreteChild *keyLeaf
}

type keyParentConfig struct {
	Child  module.Slot[*keyLeaf]     `mapstructure:"child"`
	Plugin module.Slot[keyImplIface] `mapstructure:"plugin"`
	Other  string                    `mapstructure:"other"`
}

func (*keyParent) Configure(map[string]any) error { return nil }
func (p *keyParent) Configurables() []module.Configurable {
	return []module.Configurable{p.concreteChild}
}

type keyImplIface interface {
	module.Module
	keyImplMarker()
}

type keyImplA struct{ *module.Base }

func (*keyImplA) Configure(map[string]any) error       { return nil }
func (*keyImplA) Configurables() []module.Configurable { return nil }
func (*keyImplA) Start(context.Context) error          { return nil }
func (*keyImplA) Stop(context.Context) error           { return nil }
func (*keyImplA) keyImplMarker()                       {}

type keyImplAConfig struct {
	X string `mapstructure:"x"`
}

type keyImplB struct{ *module.Base }

func (*keyImplB) Configure(map[string]any) error       { return nil }
func (*keyImplB) Configurables() []module.Configurable { return nil }
func (*keyImplB) Start(context.Context) error          { return nil }
func (*keyImplB) Stop(context.Context) error           { return nil }
func (*keyImplB) keyImplMarker()                       {}

type keyImplBConfig struct {
	Y int `mapstructure:"y"`
}

//nolint:gochecknoglobals // test fixture
var keyTestCategory = module.NewCategory[keyImplIface]("backend")

// keyCyclic registers itself as its own config type — Slot[*keyCyclic] inside
// keyCyclicConfig forms a type-level cycle the walker must detect.
type keyCyclic struct {
	*module.Root
}

type keyCyclicConfig struct {
	Self  module.Slot[*keyCyclic] `mapstructure:"self"`
	Other module.Slot[*keyCyclic] `mapstructure:"other"`
}

func (*keyCyclic) Configure(map[string]any) error       { return nil }
func (*keyCyclic) Configurables() []module.Configurable { return nil }
func newKeyCyclic() *keyCyclic {
	c := &keyCyclic{}
	c.Root = module.NewRoot(c)

	return c
}

// keySliceParent has both a concrete-typed and an interface-typed SliceSlot.
type keySliceParent struct {
	*module.Root
}

type keySliceParentConfig struct {
	Concrete module.SliceSlot[*keyLeaf]     `mapstructure:"concrete"`
	Plugins  module.SliceSlot[keyImplIface] `mapstructure:"plugins"`
}

func (*keySliceParent) Configure(map[string]any) error       { return nil }
func (*keySliceParent) Configurables() []module.Configurable { return nil }
func newKeySliceParent() *keySliceParent {
	p := &keySliceParent{}
	p.Root = module.NewRoot(p)

	return p
}

// keyUnregIface is a category interface with no NewCategory call, so a slot
// pointing at it has no registered selector key.
type keyUnregIface interface {
	module.Module
	keyUnregMarker()
}

// keyUnregParent has two such slots — walking it errors on the first and
// short-circuits on the second.
type keyUnregParent struct {
	*module.Root
}

type keyUnregParentConfig struct {
	First  module.Slot[keyUnregIface] `mapstructure:"first"`
	Second module.Slot[keyUnregIface] `mapstructure:"second"`
}

func (*keyUnregParent) Configure(map[string]any) error       { return nil }
func (*keyUnregParent) Configurables() []module.Configurable { return nil }
func newKeyUnregParent() *keyUnregParent {
	p := &keyUnregParent{}
	p.Root = module.NewRoot(p)

	return p
}

// keyEmptyIface is a category registered with an empty selector key.
type keyEmptyIface interface {
	module.Module
	keyEmptyMarker()
}

type keyEmptyParent struct {
	*module.Root
}

type keyEmptyParentConfig struct {
	Plugin module.Slot[keyEmptyIface] `mapstructure:"plugin"`
}

func (*keyEmptyParent) Configure(map[string]any) error       { return nil }
func (*keyEmptyParent) Configurables() []module.Configurable { return nil }
func newKeyEmptyParent() *keyEmptyParent {
	p := &keyEmptyParent{}
	p.Root = module.NewRoot(p)

	return p
}

// keyNested models glci's ocmConfig shape: an intermediate plain struct that
// carries a scalar sibling field and a remain category slot in one block.
type keyNested struct {
	*module.Root
}

type keyNestedBlock struct {
	Label  string                    `mapstructure:"label"`
	Target module.Slot[keyImplIface] `mapstructure:"-,remain"` //nolint:revive,nolintlint // The remain tag overrides the -, which is necessary to avoid an implicit name.
}

type keyNestedConfig struct {
	Thing keyNestedBlock `mapstructure:"thing"`
	Flat  string         `mapstructure:"flat"`
}

func (*keyNested) Configure(map[string]any) error       { return nil }
func (*keyNested) Configurables() []module.Configurable { return nil }
func newKeyNested() *keyNested {
	n := &keyNested{}
	n.Root = module.NewRoot(n)

	return n
}

// keyOpaque holds a struct with no mapstructure-tagged fields and a slice of
// structs, both of which must stay single leaf keys rather than recurse.
type keyOpaque struct {
	*module.Root
}

type keyOpaqueConfig struct {
	When  time.Time        `mapstructure:"when"`
	Name  string           `mapstructure:"name"`
	Items []keyNestedBlock `mapstructure:"items"`
}

func (*keyOpaque) Configure(map[string]any) error       { return nil }
func (*keyOpaque) Configurables() []module.Configurable { return nil }
func newKeyOpaque() *keyOpaque {
	o := &keyOpaque{}
	o.Root = module.NewRoot(o)

	return o
}

//nolint:gochecknoinits // config-type registration must happen before walker runs
func init() {
	module.RegisterConfigType((*keyLeaf)(nil), &keyLeafConfig{})
	module.RegisterConfigType((*keyParent)(nil), &keyParentConfig{})
	module.RegisterConfigType((*keyImplA)(nil), &keyImplAConfig{})
	module.RegisterConfigType((*keyImplB)(nil), &keyImplBConfig{})
	module.RegisterConfigType((*keyCyclic)(nil), &keyCyclicConfig{})
	module.RegisterConfigType((*keySliceParent)(nil), &keySliceParentConfig{})
	module.RegisterConfigType((*keyUnregParent)(nil), &keyUnregParentConfig{})
	module.RegisterConfigType((*keyEmptyParent)(nil), &keyEmptyParentConfig{})
	module.RegisterConfigType((*keyNested)(nil), &keyNestedConfig{})
	module.RegisterConfigType((*keyOpaque)(nil), &keyOpaqueConfig{})

	// Registered with an empty selector key so the walker rejects it.
	module.NewCategory[keyEmptyIface]("")

	module.RegisterImpl(keyTestCategory, "A", func(b *module.Base) keyImplIface {
		return &keyImplA{Base: b}
	})
	module.RegisterImpl(keyTestCategory, "B", func(b *module.Base) keyImplIface {
		return &keyImplB{Base: b}
	})
}

// =====================================================================
// ConfigKeys
// =====================================================================

func TestConfigKeys_LeafOnly(t *testing.T) {
	t.Parallel()
	keys, err := module.ConfigKeys(newKeyLeaf(), 0)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{"a", "b"}, keys)
}

func TestConfigKeys_NoConfigTypeRegistered(t *testing.T) {
	t.Parallel()
	// fakeRoot has no RegisterConfigType call, so no keys come out.
	r := newFakeRoot()
	keys, err := module.ConfigKeys(r, 0)
	require.NoError(t, err)
	require.Empty(t, keys)
}

func TestConfigKeys_FullParent(t *testing.T) {
	t.Parallel()
	leaf := newKeyLeaf()
	p := &keyParent{
		concreteChild: leaf,
	}
	p.Root = module.NewRoot(p)

	keys, err := module.ConfigKeys(p, 0)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{
		"child.a", // keyLeaf via concrete slot
		"child.b",
		"other",          // direct leaf on parent
		"plugin.backend", // category slot selector key (custom word)
		"plugin.id",      // category slot id
		"plugin.x",       // keyImplA via Implements filter
		"plugin.y",       // keyImplB via Implements filter
	}, keys)
}

func TestConfigKeys_MapstructureTagFiltering(t *testing.T) {
	t.Parallel()
	// keyLeafConfig has untagged C, dash-tagged D, and "-,remain" Rest
	// — none should appear in collected keys.
	keys, err := module.ConfigKeys(newKeyLeaf(), 0)
	require.NoError(t, err)
	require.NotContains(t, keys, "C")
	require.NotContains(t, keys, "D")
	require.NotContains(t, keys, "Rest")
	require.NotContains(t, keys, "-")
}

func TestConfigKeys_Cycle(t *testing.T) {
	t.Parallel()
	// keyCyclicConfig holds a Slot[*keyCyclic] — the walker must detect
	// the type-level cycle and return an error rather than recursing forever.
	_, err := module.ConfigKeys(newKeyCyclic(), 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "config type cycle")
}

func TestConfigKeys_CategorySlotNotRegistered(t *testing.T) {
	t.Parallel()
	// keyUnregParentConfig has two Slot[keyUnregIface] fields, but no
	// NewCategory[keyUnregIface] was ever called. The walker errors on the
	// first slot and short-circuits on the second.
	_, err := module.ConfigKeys(newKeyUnregParent(), 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not registered")
}

func TestConfigKeys_CategorySlotEmptySelectorKey(t *testing.T) {
	t.Parallel()
	// keyEmptyCategory was registered via NewCategory[keyEmptyIface](""), so
	// the walker must reject the empty selector key rather than emit "plugin.".
	_, err := module.ConfigKeys(newKeyEmptyParent(), 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no selector key")
}

func TestConfigKeys_SliceSlotCapZero(t *testing.T) {
	t.Parallel()
	// With maxSliceLen=0, only the slice's own id key emits — no per-item keys.
	keys, err := module.ConfigKeys(newKeySliceParent(), 0)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{
		"concrete.id",
		"plugins.id",
	}, keys)
}

func TestConfigKeys_SliceSlotCapTwo(t *testing.T) {
	t.Parallel()
	// With maxSliceLen=2, the walker emits per-item keys for indices 0 and 1.
	keys, err := module.ConfigKeys(newKeySliceParent(), 2)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{
		"concrete.id",
		"concrete.items.0.a",
		"concrete.items.0.b",
		"concrete.items.1.a",
		"concrete.items.1.b",
		"plugins.id",
		"plugins.items.0.backend",
		"plugins.items.0.id",
		"plugins.items.0.x",
		"plugins.items.0.y",
		"plugins.items.1.backend",
		"plugins.items.1.id",
		"plugins.items.1.x",
		"plugins.items.1.y",
	}, keys)
}

func TestConfigKeys_NestedStructWithRemainSlot(t *testing.T) {
	t.Parallel()
	// keyNestedConfig.Thing is a plain intermediate struct carrying a scalar
	// sibling (label) and a remain category slot, mirroring glci's ocmConfig.
	// The walker recurses into the struct and emits the remain slot's keys at
	// the struct's own prefix, flat beside the sibling.
	keys, err := module.ConfigKeys(newKeyNested(), 0)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{
		"flat",
		"thing.backend",
		"thing.id",
		"thing.label",
		"thing.x",
		"thing.y",
	}, keys)
}

func TestConfigKeys_OpaqueStructAndSliceStayLeaves(t *testing.T) {
	t.Parallel()
	// A struct with no mapstructure-tagged fields (when) is an opaque leaf, and
	// a slice of structs (items) stays a single leaf — only a genuine nested
	// config struct recurses.
	keys, err := module.ConfigKeys(newKeyOpaque(), 0)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{
		"items",
		"name",
		"when",
	}, keys)
}

// =====================================================================
// MaxSliceLen
// =====================================================================

func TestMaxSliceLen_Empty(t *testing.T) {
	t.Parallel()
	require.Zero(t, module.MaxSliceLen(nil))
	require.Zero(t, module.MaxSliceLen(map[string]any{}))
	require.Zero(t, module.MaxSliceLen([]any{}))
	require.Zero(t, module.MaxSliceLen("scalar"))
	require.Zero(t, module.MaxSliceLen(42))
}

func TestMaxSliceLen_FlatList(t *testing.T) {
	t.Parallel()
	require.Equal(t, 3, module.MaxSliceLen([]any{"a", "b", "c"}))
}

func TestMaxSliceLen_NestedInMap(t *testing.T) {
	t.Parallel()
	v := map[string]any{
		"k": []any{1, 2, 3, 4, 5},
	}
	require.Equal(t, 5, module.MaxSliceLen(v))
}

func TestMaxSliceLen_NestedInList(t *testing.T) {
	t.Parallel()
	v := []any{
		"first",
		[]any{1, 2, 3, 4, 5, 6, 7},
		"third",
	}
	// Outer is length 3; inner is 7; max is 7.
	require.Equal(t, 7, module.MaxSliceLen(v))
}

func TestMaxSliceLen_DeeplyNested(t *testing.T) {
	t.Parallel()
	v := map[string]any{
		"a": map[string]any{
			"b": map[string]any{
				"c": []any{1, 2, 3, 4, 5, 6, 7, 8, 9, 10},
			},
		},
	}
	require.Equal(t, 10, module.MaxSliceLen(v))
}

// =====================================================================
// ConfigureModules
// =====================================================================

type sliceImpl struct {
	*module.Base

	gotCfg  map[string]any
	cfgFail bool
}

func newSliceImpl(b *module.Base) *sliceImpl {
	return &sliceImpl{
		Base: b,
	}
}

func (s *sliceImpl) Configure(raw map[string]any) error {
	s.gotCfg = raw
	if s.cfgFail {
		return errors.New("rejected")
	}

	return nil
}
func (*sliceImpl) Configurables() []module.Configurable { return nil }
func (*sliceImpl) Start(context.Context) error          { return nil }
func (*sliceImpl) Stop(context.Context) error           { return nil }

//nolint:gochecknoglobals // shared category fixtures
var (
	sliceImplCategory    = module.NewCategory[*sliceImpl]("type")
	failingSliceCategory = module.NewCategory[*sliceImpl]("type")
)

//nolint:gochecknoinits // register impls before parallel tests read them
func init() {
	module.RegisterImpl(sliceImplCategory, "X", newSliceImpl)
	module.RegisterImpl(failingSliceCategory, "X", func(b *module.Base) *sliceImpl {
		s := newSliceImpl(b)
		s.cfgFail = true

		return s
	})
}

func TestConfigureModules_HappyPath(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		mods, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID: "slice-id",
			Items: []map[string]any{
				{"type": "X", "id": "first", "extra": "a"},
				{"type": "X", "id": "second", "extra": "b"},
			},
		})
		if err != nil {
			return err
		}
		require.Len(t, mods, 2)
		require.Equal(t, "a", mods[0].gotCfg["extra"])
		require.Equal(t, "b", mods[1].gotCfg["extra"])

		return nil
	}
	require.NoError(t, r.Init(nil))
}

func TestConfigureModules_AnonymousSliceNotReferenceable(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	h := &harness{}
	owner := &fakeModule{h: h, name: "owner"}

	r := newFakeRoot()
	r.children = []module.Configurable{owner}
	var ptr []*sliceImpl
	r.configureFn = func(map[string]any) error {
		// no id on the slot — anonymous
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			Items: []map[string]any{{"type": "X"}},
		})
		if err != nil {
			return err
		}

		// referencing an anonymous slice by any id should fail
		return module.RegisterSliceRef(r.Base, owner, &ptr, "")
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "dangling slice ref")
}

func TestConfigureModules_DuplicateSliceID(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID:    "dup",
			Items: []map[string]any{{"type": "X"}},
		})
		if err != nil {
			return err
		}
		_, err = module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID:    "dup",
			Items: []map[string]any{{"type": "X"}},
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `duplicate id "dup"`)
}

func TestConfigureModules_SliceIDCollidesWithModuleID(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		// First a single module claims "shared"
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "X",
			"id":   "shared",
		})
		if err != nil {
			return err
		}
		// Then a slice tries the same ID — must fail.
		_, err = module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID:    "shared",
			Items: []map[string]any{{"type": "X"}},
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `duplicate id "shared"`)
}

func TestConfigureModules_ModuleIDCollidesWithSliceID(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		// First slice claims "shared"
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID:    "shared",
			Items: []map[string]any{{"type": "X"}},
		})
		if err != nil {
			return err
		}
		// Then a single module tries the same ID — must fail.
		_, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "X",
			"id":   "shared",
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `duplicate id "shared"`)
}

func TestConfigureModules_ItemConfigError(t *testing.T) {
	t.Parallel()
	cat := failingSliceCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID:    "group",
			Items: []map[string]any{{"type": "X"}},
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "rejected")
}

func TestConfigureModules_UnknownType(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			Items: []map[string]any{{"type": "missing"}},
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown type")
}

func TestConfigureModule_HappyPath(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"key":  "value",
		})

		return err
	}
	err := r.Init(nil)
	require.NoError(t, err)
}

func TestConfigureModule_UnknownType(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory
	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "missing",
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unknown type")
}

func TestConfigureModule_MissingSelectorKey(t *testing.T) {
	t.Parallel()
	cat := backendModuleCategory
	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"id": "x",
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `missing "backend"`)
}

func TestConfigureModule_CustomSelectorKey(t *testing.T) {
	t.Parallel()
	cat := backendModuleCategory

	r := newFakeRoot()
	var stored *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		stored, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"backend": "fake",
			"extra":   "kept",
		})

		return err
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.NotNil(t, stored)
	// The selector key is consumed, not forwarded to Configure.
	require.NotContains(t, stored.configuredWith, "backend")
	require.Equal(t, "kept", stored.configuredWith["extra"])
}

func TestConfigureModule_ImplConfigureError(t *testing.T) {
	t.Parallel()
	cat := rejectingModuleCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), `cannot configure type "fake"`)
	require.Contains(t, err.Error(), "impl rejects")
}

func TestConfigureModule_RegistersIDForCrossRef(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	var stored *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		stored, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "myID",
		})

		return err
	}
	err := r.Init(nil)
	require.NoError(t, err)
	require.NotNil(t, stored)

	// A second Init/Configure that registers the same ID would fail; we test that path elsewhere.
}

func TestConfigureModule_DuplicateIDError(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "dup",
		})
		if err != nil {
			return err
		}
		_, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "dup",
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate id")
}

func TestConfigureModule_ParseError(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   12345, // id must be a string; mapstructure will reject
		})

		return err
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
}

func TestConfigureModule_ExposesID(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	var stored, resolved *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		stored, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "myID",
		})
		if err != nil {
			return err
		}

		return module.RegisterRef(r.Base, r, &resolved, "myID")
	}
	require.NoError(t, r.Init(nil))
	require.Same(t, stored, resolved)
}

func TestConfigureModule_NoIDNotRegistered(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	var resolved *configurableModule
	r.configureFn = func(map[string]any) error {
		_, err := module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
		})
		if err != nil {
			return err
		}

		return module.RegisterRef(r.Base, r, &resolved, "")
	}
	err := r.Init(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "dangling")
}

func TestConfigureModule_PerModuleIDIsolation(t *testing.T) {
	t.Parallel()
	cat := configurableModuleCategory

	r := newFakeRoot()
	var first, second, resolvedFirst, resolvedSecond *configurableModule
	r.configureFn = func(map[string]any) error {
		var err error
		first, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "first",
		})
		if err != nil {
			return err
		}
		second, err = module.ConfigureModule(r.Base, cat, map[string]any{
			"type": "fake",
			"id":   "second",
		})
		if err != nil {
			return err
		}
		err = module.RegisterRef(r.Base, r, &resolvedFirst, "first")
		if err != nil {
			return err
		}

		return module.RegisterRef(r.Base, r, &resolvedSecond, "second")
	}
	require.NoError(t, r.Init(nil))
	// Each id resolves to its own module, proving the id rides on a per-module Base.
	require.Same(t, first, resolvedFirst)
	require.Same(t, second, resolvedSecond)
}

func TestConfigureModules_ExposesItemIDs(t *testing.T) {
	t.Parallel()
	cat := sliceImplCategory

	r := newFakeRoot()
	var mods []*sliceImpl
	var resolved *sliceImpl
	r.configureFn = func(map[string]any) error {
		var err error
		mods, err = module.ConfigureModules(r.Base, cat, module.SliceSlot[*sliceImpl]{
			ID: "slice-id",
			Items: []map[string]any{
				{"type": "X", "id": "first"},
				{"type": "X"},
			},
		})
		if err != nil {
			return err
		}

		return module.RegisterRef(r.Base, r, &resolved, "first")
	}
	require.NoError(t, r.Init(nil))
	require.Len(t, mods, 2)
	require.Same(t, mods[0], resolved)
}
