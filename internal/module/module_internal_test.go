package module

import (
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWrapCycleErr_Passthrough(t *testing.T) {
	t.Parallel()
	// Non-CycleError pass through unchanged.
	in := errors.New("not a cycle")
	out := (&Root{}).wrapCycleErr(in, "anything")
	require.Same(t, in, out)
}

// ifaceFieldConfig has fields whose types are the framework's own slot-marker
// interfaces. reflect reports them as implementing anySlot/anySliceSlot, but a
// zero value of an interface type is nil, so the comma-ok assertions in
// fieldEntries fail and the fields are skipped.
type ifaceFieldConfig struct {
	Slot      anySlot      `mapstructure:"slot"`
	SliceSlot anySliceSlot `mapstructure:"sliceslot"`
	Plain     string       `mapstructure:"plain"`
}

func TestFieldEntries_InterfaceTypedSlotFieldsSkipped(t *testing.T) {
	t.Parallel()
	c := &keyCollector{
		cache: make(map[reflect.Type][]fieldEntry),
	}
	entries := c.fieldEntries(reflect.TypeFor[ifaceFieldConfig]())
	require.Len(t, entries, 1)
	require.Equal(t, "plain", entries[0].name)
}

// noItemsSlot satisfies anySliceSlot (via sliceSlotType) but is a struct with no
// Items field, so decodeBareSliceSlot must pass the data through untouched.
type noItemsSlot struct{}

func (noItemsSlot) sliceSlotType() reflect.Type {
	return reflect.TypeFor[int]()
}

func TestDecodeBareSliceSlot_NoItemsFieldPassesThrough(t *testing.T) {
	t.Parallel()
	data := []any{"x"}
	out, err := decodeBareSliceSlot(reflect.TypeOf(data), reflect.TypeFor[noItemsSlot](), data)
	require.NoError(t, err)
	require.Equal(t, data, out)
}
