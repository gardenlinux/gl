package cas

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateHash_HappyPath(t *testing.T) {
	t.Parallel()
	require.NoError(t, validateHash("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"))
}

func TestValidateHash_TooShort(t *testing.T) {
	t.Parallel()
	err := validateHash("abc")
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be 64 chars")
}

func TestValidateHash_TooLong(t *testing.T) {
	t.Parallel()
	err := validateHash("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0")
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be 64 chars")
}

func TestValidateHash_Empty(t *testing.T) {
	t.Parallel()
	err := validateHash("")
	require.Error(t, err)
	require.Contains(t, err.Error(), "must be 64 chars")
}

func TestValidateHash_NonHex_Uppercase(t *testing.T) {
	t.Parallel()
	err := validateHash("0123456789ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef")
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-hex character")
}

func TestValidateHash_NonHex_OutOfRange(t *testing.T) {
	t.Parallel()
	err := validateHash("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdex")
	require.Error(t, err)
	require.Contains(t, err.Error(), "non-hex character")
	require.Contains(t, err.Error(), "63") // last position
}
