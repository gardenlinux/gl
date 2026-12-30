package execenv

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAllocateMap_Success(t *testing.T) {
	t.Parallel()
	subIDs := []idRange{
		{Start: 100000, Count: 65536},
	}
	procIDMap := []idMap{
		{Inner: 0, Outer: 100000, Count: 65536},
	}
	requested := []idRange{
		{Start: 1, Count: 1000},
	}

	result, err := allocateMap(subIDs, procIDMap, requested, false)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, 1, result[0].Inner)
	require.Equal(t, 100000, result[0].Outer)
	require.Equal(t, 1000, result[0].Count)
}

func TestAllocateMap_NoOverlap(t *testing.T) {
	t.Parallel()
	subIDs := []idRange{
		{Start: 100000, Count: 65536},
	}
	procIDMap := []idMap{
		{Inner: 0, Outer: 200000, Count: 65536},
	}
	requested := []idRange{
		{Start: 1, Count: 100},
	}

	_, err := allocateMap(subIDs, procIDMap, requested, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no usable subordinate UID ranges")
}

func TestAllocateMap_NoOverlap_GID(t *testing.T) {
	t.Parallel()
	subIDs := []idRange{
		{Start: 100000, Count: 65536},
	}
	procIDMap := []idMap{
		{Inner: 0, Outer: 200000, Count: 65536},
	}
	requested := []idRange{
		{Start: 1, Count: 100},
	}

	_, err := allocateMap(subIDs, procIDMap, requested, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no usable subordinate GID ranges")
}

func TestAllocateMap_NotEnoughIDs(t *testing.T) {
	t.Parallel()
	subIDs := []idRange{
		{Start: 100000, Count: 50},
	}
	procIDMap := []idMap{
		{Inner: 0, Outer: 100000, Count: 50},
	}
	requested := []idRange{
		{Start: 1, Count: 1000},
	}

	_, err := allocateMap(subIDs, procIDMap, requested, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not enough subordinate IDs")
}

func TestAllocateMap_MultipleRanges(t *testing.T) {
	t.Parallel()
	subIDs := []idRange{
		{Start: 100000, Count: 500},
		{Start: 200000, Count: 500},
	}
	procIDMap := []idMap{
		{Inner: 0, Outer: 100000, Count: 65536},
		{Inner: 0, Outer: 200000, Count: 65536},
	}
	requested := []idRange{
		{Start: 1, Count: 800},
	}

	result, err := allocateMap(subIDs, procIDMap, requested, false)
	require.NoError(t, err)
	require.Greater(t, len(result), 1)

	total := 0
	for _, m := range result {
		total += m.Count
	}
	require.Equal(t, 800, total)
}

func TestAllocateMap_PartialOverlap(t *testing.T) {
	t.Parallel()
	subIDs := []idRange{
		{Start: 100000, Count: 1000},
	}
	procIDMap := []idMap{
		{Inner: 0, Outer: 100500, Count: 1000},
	}
	requested := []idRange{
		{Start: 1, Count: 100},
	}

	result, err := allocateMap(subIDs, procIDMap, requested, false)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, 100500, result[0].Outer)
	require.Equal(t, 100, result[0].Count)
}

func TestGetOwnIDMap_UID(t *testing.T) {
	t.Parallel()
	maps, err := getOwnIDMap(false)
	require.NoError(t, err)
	require.NotEmpty(t, maps)
	require.Positive(t, maps[0].Count)
}

func TestGetOwnIDMap_GID(t *testing.T) {
	t.Parallel()
	maps, err := getOwnIDMap(true)
	require.NoError(t, err)
	require.NotEmpty(t, maps)
	require.Positive(t, maps[0].Count)
}

func TestComputeMap_UnknownUser(t *testing.T) { //nolint:paralleltest // silenceStderr mutates os.Stderr
	silenceStderr(t)
	// "getsubids" exits non-zero for an unknown username.
	_, err := computeMap(
		context.Background(),
		"definitely-not-a-real-user-xyz-999",
		[]idRange{{Start: 1, Count: 100}},
		false,
	)
	require.Error(t, err)
	// Error wraps either "cannot get subordinate IDs" (getsubids fails)
	// or "no subordinate UID ranges" (getsubids returns empty).
	require.Contains(t, err.Error(), "subordinate")
}

func TestComputeMap_UnknownUser_GID(t *testing.T) { //nolint:paralleltest // silenceStderr mutates os.Stderr
	silenceStderr(t)
	_, err := computeMap(
		context.Background(),
		"definitely-not-a-real-user-xyz-999",
		[]idRange{{Start: 1, Count: 100}},
		true,
	)
	require.Error(t, err)
	require.Contains(t, err.Error(), "subordinate")
}

func silenceStderr(t *testing.T) {
	t.Helper()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = devNull
	t.Cleanup(func() {
		os.Stderr = origStderr
		_ = devNull.Close()
	})
}
