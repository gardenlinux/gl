package cas

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/module"
)

func newLocalForTest(t *testing.T) *localFS {
	t.Helper()
	b, ok := NewLocalFS(module.NewRoot(nil).Base).(*localFS)
	require.True(t, ok)
	err := b.Configure(map[string]any{"dir": filepath.Join(t.TempDir(), "cas")})
	require.NoError(t, err)
	require.NoError(t, b.Start(context.Background()))

	return b
}

// closeTempFile pre-closes the writer's underlying tempfile so the next
// Close call returns "file already closed" deterministically.
func closeTempFile(t *testing.T, pw *localFSPutWriter) {
	t.Helper()
	require.NoError(t, pw.tmpFile.Close())
}

func TestPutWriter_Hash_TmpCloseError(t *testing.T) {
	t.Parallel()
	b := newLocalForTest(t)

	pwIface, err := b.Put(context.Background(), false)
	require.NoError(t, err)
	pw, ok := pwIface.(*localFSPutWriter)
	require.True(t, ok)

	closeTempFile(t, pw)

	hash, err := pw.Hash()
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "cannot close temporary file")
}

func TestPutWriter_Release_TmpCloseError(t *testing.T) {
	t.Parallel()
	b := newLocalForTest(t)

	pwIface, err := b.Put(context.Background(), false)
	require.NoError(t, err)
	pw, ok := pwIface.(*localFSPutWriter)
	require.True(t, ok)

	closeTempFile(t, pw)

	err = pw.Release()
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot close temporary file")
}

func TestPutWriter_Release_TmpRemoveError(t *testing.T) {
	t.Parallel()
	b := newLocalForTest(t)

	pwIface, err := b.Put(context.Background(), false)
	require.NoError(t, err)
	pw, ok := pwIface.(*localFSPutWriter)
	require.True(t, ok)

	// Make blobDir non-writable so os.Remove of the tempfile fails with EACCES.
	require.NoError(t, os.Chmod(b.blobDir, 0o500)) //nolint:gosec // directory mode
	t.Cleanup(func() {
		_ = os.Chmod(b.blobDir, 0o700) //nolint:gosec // restore for t.TempDir cleanup
	})

	err = pw.Release()
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot remove temporary file")
}

func TestPutWriter_Release_TmpAlreadyRemoved(t *testing.T) {
	t.Parallel()
	b := newLocalForTest(t)

	pwIface, err := b.Put(context.Background(), false)
	require.NoError(t, err)
	pw, ok := pwIface.(*localFSPutWriter)
	require.True(t, ok)

	// Remove the tempfile out from under the writer; Release must treat
	// ENOENT as benign.
	require.NoError(t, os.Remove(pw.tmpFile.Name()))

	require.NoError(t, pw.Release())
}
