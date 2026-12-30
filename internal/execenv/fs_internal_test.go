package execenv

import (
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCopyTree_Basic(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	err := os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(src, "sub", "file.txt"), []byte("hello"), 0o644)
	require.NoError(t, err)
	err = os.Symlink("file.txt", filepath.Join(src, "sub", "link"))
	require.NoError(t, err)

	err = copyTree(src, dst)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dst, "sub", "file.txt"))
	require.NoError(t, err)
	require.Equal(t, []byte("hello"), content)

	linkTarget, err := os.Readlink(filepath.Join(dst, "sub", "link"))
	require.NoError(t, err)
	require.Equal(t, "file.txt", linkTarget)
}

func TestCopyTree_PreservesMode(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	err := os.WriteFile(filepath.Join(src, "exec"), []byte("#!/bin/sh"), 0o755) //nolint:gosec // verifying mode preservation
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(src, "data"), []byte("stuff"), 0o600)
	require.NoError(t, err)

	err = copyTree(src, dst)
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(dst, "exec"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())

	info, err = os.Stat(filepath.Join(dst, "data"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestCopyTree_RelativeSymlink(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	err := os.Mkdir(filepath.Join(src, "a"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(src, "a", "target"), []byte("x"), 0o644)
	require.NoError(t, err)
	err = os.Symlink("a/target", filepath.Join(src, "link"))
	require.NoError(t, err)

	err = copyTree(src, dst)
	require.NoError(t, err)

	linkTarget, err := os.Readlink(filepath.Join(dst, "link"))
	require.NoError(t, err)
	require.Equal(t, "a/target", linkTarget)
}

func TestCopyTree_EmptyDir(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	err := os.Mkdir(filepath.Join(src, "empty"), 0o750)
	require.NoError(t, err)

	err = copyTree(src, dst)
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(dst, "empty"))
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.Equal(t, os.FileMode(0o750), info.Mode().Perm())
}

func TestCopyTree_FIFO(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	err := syscall.Mkfifo(filepath.Join(src, "pipe"), 0o644)
	require.NoError(t, err)

	err = copyTree(src, dst)
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(dst, "pipe"))
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeNamedPipe, "expected FIFO at dst, got mode %v", info.Mode())
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

func TestCopyTree_SocketSkipped(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(src, "sock"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	err = os.WriteFile(filepath.Join(src, "real"), []byte("kept"), 0o644)
	require.NoError(t, err)

	err = copyTree(src, dst)
	require.NoError(t, err)

	_, err = os.Stat(filepath.Join(dst, "sock"))
	require.True(t, os.IsNotExist(err), "expected socket to be skipped, got %v", err)

	content, err := os.ReadFile(filepath.Join(dst, "real"))
	require.NoError(t, err)
	require.Equal(t, []byte("kept"), content)
}

func TestCopyTree_NonExistentSource(t *testing.T) {
	t.Parallel()
	dst := filepath.Join(t.TempDir(), "dst")

	err := copyTree(filepath.Join(t.TempDir(), "nonexistent"), dst)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open root")
}

func TestCopyTree_TargetExists(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	dst := t.TempDir() // pre-exists; copyTree's root-Mkdir fails

	err := copyTree(src, dst)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create directory")
}

func TestWalkRoot_NonExistent(t *testing.T) {
	t.Parallel()
	err := walkRoot(filepath.Join(t.TempDir(), "nonexistent"), false, func(*os.Root, string, fs.DirEntry) error {
		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open root")
}

func TestWalkRoot_CallbackError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "file"), []byte("data"), 0o644)
	require.NoError(t, err)

	numCalls := 0
	err = walkRoot(dir, false, func(*os.Root, string, fs.DirEntry) error {
		numCalls++
		if numCalls > 1 {
			return errors.New("stop here")
		}

		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stop here")
}

func TestWalkRoot_Order(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := os.Mkdir(filepath.Join(dir, "b"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "b", "x"), []byte(""), 0o644)
	require.NoError(t, err)
	err = os.Mkdir(filepath.Join(dir, "a"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "a", "y"), []byte(""), 0o644)
	require.NoError(t, err)

	var paths []string
	err = walkRoot(dir, false, func(_ *os.Root, p string, _ fs.DirEntry) error {
		paths = append(paths, p)

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{".", "a", "a/y", "b", "b/x"}, paths)
}

func TestWalkRoot_Reverse(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := os.Mkdir(filepath.Join(dir, "b"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "b", "x"), []byte(""), 0o644)
	require.NoError(t, err)
	err = os.Mkdir(filepath.Join(dir, "a"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "a", "y"), []byte(""), 0o644)
	require.NoError(t, err)

	var paths []string
	err = walkRoot(dir, true, func(_ *os.Root, p string, _ fs.DirEntry) error {
		paths = append(paths, p)

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"b/x", "b", "a/y", "a", "."}, paths)
}

func TestWalkRoot_Reverse_CallbackError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "file"), []byte("data"), 0o644)
	require.NoError(t, err)

	err = walkRoot(dir, true, func(_ *os.Root, p string, _ fs.DirEntry) error {
		if p == "file" {
			return errors.New("stop here")
		}

		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stop here")
}

func TestUnmount_NonRecursive_NotMounted(t *testing.T) {
	t.Parallel()
	err := unmount("/nonexistent/path", false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot unmount")
}

func TestMount_InvalidTarget(t *testing.T) {
	t.Parallel()
	err := mount("none", "/nonexistent/path", "tmpfs", 0, "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot mount")
}

func TestReadMountinfo_RootExists(t *testing.T) {
	t.Parallel()
	entries, err := readMountinfo(func(path string) bool {
		return path == "/"
	})
	require.NoError(t, err)
	require.NotEmpty(t, entries)
	require.Equal(t, "/", entries[0].path)
	require.NotEmpty(t, entries[0].options)
}

func TestReadMountinfo_NoMatch(t *testing.T) {
	t.Parallel()
	entries, err := readMountinfo(func(string) bool {
		return false
	})
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestChangeTimes_NonExistent(t *testing.T) {
	t.Parallel()
	err := changeTimes(filepath.Join(t.TempDir(), "nonexistent"), time.Unix(0, 0), false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot change times")
}

func TestOpenEditTmp_Success(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")

	tmp, err := openEdit(path)
	require.NoError(t, err)
	require.NoError(t, tmp.Close())

	_, err = os.Stat(path + ".tmp_edit")
	require.NoError(t, err)
}

func TestOpenEditTmp_FailsOnExisting(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path+".tmp_edit", []byte("stale"), 0o644))

	_, err := openEdit(path)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create temporary file")
}

func TestCommitEditTmp_RenamesOverTarget(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))
	require.NoError(t, os.WriteFile(path+".tmp_edit", []byte("new"), 0o644))

	require.NoError(t, commitEdit(path))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("new"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestDiscardEditTmp_RemovesTmp(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))
	require.NoError(t, os.WriteFile(path+".tmp_edit", []byte("would-clobber"), 0o644))

	require.NoError(t, discardEdit(path))

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("original"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestDiscardEditTmp_MissingTmpIsNoError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, discardEdit(path))
}

func TestEditFile_Commit(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

	err := editFile(path, func(r io.Reader, w io.Writer) error {
		buf, readErr := io.ReadAll(r)
		if readErr != nil {
			return readErr
		}
		_, writeErr := w.Write([]byte("edited:" + string(buf)))

		return writeErr
	})
	require.NoError(t, err)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("edited:original"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestEditFile_DiscardOnTransformError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

	sentinel := errors.New("transform failed")
	err := editFile(path, func(io.Reader, io.Writer) error {
		return sentinel
	})
	require.Error(t, err)
	require.ErrorIs(t, err, sentinel)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("original"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestEditFile_MissingSource(t *testing.T) {
	t.Parallel()
	err := editFile(filepath.Join(t.TempDir(), "nope"), func(io.Reader, io.Writer) error {
		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open source")
}

func TestEditFile_StaleTmpBlocks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))
	require.NoError(t, os.WriteFile(path+".tmp_edit", []byte("stale"), 0o644))

	err := editFile(path, func(io.Reader, io.Writer) error {
		return nil
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create temporary file")

	// Stale tmp is preserved (not our stale to clean up).
	content, err := os.ReadFile(path + ".tmp_edit")
	require.NoError(t, err)
	require.Equal(t, []byte("stale"), content)
}

func TestCommitEdit_MissingTmpErrors(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target")
	err := commitEdit(path)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot rename temporary file")
}

func TestDiscardEdit_PermissionErrorWraps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(path+".tmp_edit", []byte("stale"), 0o644))
	// Make the parent directory non-writable so Remove fails with EACCES.
	require.NoError(t, os.Chmod(dir, 0o555))       //nolint:gosec // test forces EACCES to exercise error branch
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) }) //nolint:gosec // test cleanup restores writable mode

	err := discardEdit(path)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot remove temporary file")
}
