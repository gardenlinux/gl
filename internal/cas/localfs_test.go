package cas_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/module"
)

const (
	hexA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hexB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hex0 = "0000000000000000000000000000000000000000000000000000000000000000"
)

func testLocal(t *testing.T) cas.CAS {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "cas")

	b := cas.NewLocalFS(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"dir": dir,
	})
	require.NoError(t, err)
	err = b.Start(context.Background())
	require.NoError(t, err)

	return b
}

func putBlob(t *testing.T, b cas.CAS, content []byte, pinned bool) string {
	t.Helper()
	hash, err := cas.PutFrom(context.Background(), b, bytes.NewReader(content), pinned)
	require.NoError(t, err)

	return hash
}

func blobPath(t *testing.T, b cas.CAS, hash string) string {
	t.Helper()

	return filepath.Join(b.Dir(), "blob", hash[:2], hash[2:])
}

func refFilePath(t *testing.T, b cas.CAS) string {
	t.Helper()

	return filepath.Join(b.Dir(), "ref", hexA[:2], hexA[2:])
}

func TestLocal_Dir(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	require.True(t, filepath.IsAbs(b.Dir()))
	require.Contains(t, b.Dir(), "cas")
}

func TestLocal_Configure_AbsolutizesPaths(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	require.NoError(t, err)

	b := cas.NewLocalFS(module.NewRoot(nil).Base)
	err = b.Configure(map[string]any{
		"dir": "rel/cas",
	})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(cwd, "rel/cas"), b.Dir())
}

func TestLocal_Configure_MissingDir(t *testing.T) {
	t.Parallel()
	b := cas.NewLocalFS(module.NewRoot(nil).Base)
	err := b.Configure(make(map[string]any))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing dir")
}

func TestLocal_Configure_BadConfig(t *testing.T) {
	t.Parallel()
	b := cas.NewLocalFS(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"dir": []int{1, 2, 3},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "decoding failed")
}

func TestLocal_Stop(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	require.NoError(t, b.Stop(context.Background()))
}

func TestLocal_Start_CreatesBlobAndRefDirs(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	for _, sub := range []string{"blob", "ref"} {
		info, err := os.Stat(filepath.Join(b.Dir(), sub))
		require.NoError(t, err)
		require.True(t, info.IsDir())
	}
}

func TestLocal_Configurables(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	require.Nil(t, b.Configurables())
}

func TestLocal_Start_MkdirError(t *testing.T) {
	t.Parallel()
	parentFile := filepath.Join(t.TempDir(), "not-a-dir")
	err := os.WriteFile(parentFile, []byte("blocker"), 0o600)
	require.NoError(t, err)

	b := cas.NewLocalFS(module.NewRoot(nil).Base)
	err = b.Configure(map[string]any{
		"dir": filepath.Join(parentFile, "cas"),
	})
	require.NoError(t, err)
	err = b.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create blob dir")
}

func TestLocal_Start_RefDirError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := os.MkdirAll(filepath.Join(dir, "blob"), 0o700)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "ref"), []byte("blocker"), 0o600)
	require.NoError(t, err)

	b := cas.NewLocalFS(module.NewRoot(nil).Base)
	err = b.Configure(map[string]any{
		"dir": dir,
	})
	require.NoError(t, err)
	err = b.Start(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create ref dir")
}

func TestLocal_Has_NotPresent(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	ok, err := b.Has(context.Background(), hex0)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestLocal_Has_Present(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("present"), false)

	ok, err := b.Has(context.Background(), hash)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestLocal_Has_InvalidHash(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	ok, err := b.Has(context.Background(), "not-64-chars")
	require.Error(t, err)
	require.False(t, ok)
	require.Contains(t, err.Error(), "invalid hash")
}

func TestLocal_Has_StatError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("stat-err"), false)

	shard := filepath.Join(b.Dir(), "blob", hash[:2])
	err := os.Chmod(shard, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(shard, 0o700) //nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
	})

	ok, err := b.Has(context.Background(), hash)
	require.Error(t, err)
	require.False(t, ok)
	require.Contains(t, err.Error(), "cannot stat blob")
}

func TestLocal_HasRef_NotPresent(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	ok, err := b.HasRef(context.Background(), hexA)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestLocal_HasRef_Present(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, false)
	require.NoError(t, err)

	ok, err := b.HasRef(ctx, hexA)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestLocal_HasRef_InvalidRef(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	ok, err := b.HasRef(context.Background(), "not-64-chars")
	require.Error(t, err)
	require.False(t, ok)
	require.Contains(t, err.Error(), "invalid ref")
}

func TestLocal_HasRef_StatError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, false)
	require.NoError(t, err)

	shard := filepath.Join(b.Dir(), "ref", hexA[:2])
	err = os.Chmod(shard, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(shard, 0o700) //nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
	})

	ok, err := b.HasRef(ctx, hexA)
	require.Error(t, err)
	require.False(t, ok)
	require.Contains(t, err.Error(), "cannot stat ref")
}

func TestLocal_GetRef_InvalidRef(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	hash, err := b.GetRef(context.Background(), "not-64-chars")
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "invalid ref")
}

func TestLocal_GetRef_PermissionDenied(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, false)
	require.NoError(t, err)

	refFile := refFilePath(t, b)
	err = os.Chmod(refFile, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(refFile, 0o600)
	})

	hash, err := b.GetRef(ctx, hexA)
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "cannot read ref")
}

func TestLocal_GetRef_InvalidStoredHash(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	refDir := filepath.Join(b.Dir(), "ref", hexA[:2])
	err := os.MkdirAll(refDir, 0o700)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(refDir, hexA[2:]), []byte("not-a-valid-hash"), 0o600)
	require.NoError(t, err)

	hash, err := b.GetRef(context.Background(), hexA)
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "invalid stored hash")
}

func TestLocal_GetRef_NotFound(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash, err := b.GetRef(context.Background(), hexA)
	var notPresentErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentErr)
	require.Empty(t, hash)
}

func TestLocal_SetRef_And_GetRef_Roundtrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, false)
	require.NoError(t, err)

	hash, err := b.GetRef(ctx, hexA)
	require.NoError(t, err)
	require.Equal(t, hexB, hash)
}

func TestLocal_SetRef_InvalidRef(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	err := b.SetRef(context.Background(), "not-64-chars", hexA, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid ref")
}

func TestLocal_SetRef_InvalidHash(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	err := b.SetRef(context.Background(), hexA, "not-64-chars", false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid hash")
}

func TestLocal_SetRef_CreateTempError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	refDir := filepath.Join(b.Dir(), "ref")
	err := os.Chmod(refDir, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(refDir, 0o700) //nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
	})

	err = b.SetRef(context.Background(), hexA, hexB, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create temporary file")
}

func TestLocal_SetRef_PinError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	pinDir := refFilePath(t, b) + ".pin"
	err := os.MkdirAll(pinDir, 0o700)
	require.NoError(t, err)

	err = b.SetRef(context.Background(), hexA, hexB, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "pin")
}

func TestLocal_Get_NonExistentHash(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	r, err := b.Get(context.Background(), hex0)
	var notPresentErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentErr)
	require.Nil(t, r)
}

func TestLocal_Get_InvalidHash(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	r, err := b.Get(context.Background(), "not-64-chars")
	require.Error(t, err)
	require.Nil(t, r)
	require.Contains(t, err.Error(), "invalid hash")
}

func TestLocal_Get_PermissionDenied(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("perm-denied content"), false)

	lfs, ok := b.(cas.LocalFS)
	require.True(t, ok)

	err := os.Chmod(lfs.Path(hash), 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(lfs.Path(hash), 0o600)
	})

	r, err := b.Get(context.Background(), hash)
	require.Error(t, err)
	require.Nil(t, r)
	require.Contains(t, err.Error(), "cannot open blob")
}

func TestLocal_Get_Roundtrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("hello world")
	hash := putBlob(t, b, content, false)

	r, err := b.Get(ctx, hash)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	got, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, content, got)

	require.NoError(t, r.Close())
}

func TestLocal_Put_CreateTempError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	blobDir := filepath.Join(b.Dir(), "blob")
	err := os.Chmod(blobDir, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(blobDir, 0o700) //nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
	})

	pw, err := b.Put(context.Background(), false)
	require.Error(t, err)
	require.Nil(t, pw)
	require.Contains(t, err.Error(), "cannot create temporary file")
}

func TestLocal_Put_PinError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	// Pre-create a directory at the .pin path so WriteFile can't create a
	// regular file there. Use the known sha256 of "second" to predict the path.
	const secondHash = "16367aacb67a4a017c8da8ab95682ccb390863780f7114dda0a0e0c55644c7c4"
	shard := filepath.Join(b.Dir(), "blob", secondHash[:2])
	err := os.MkdirAll(shard, 0o700)
	require.NoError(t, err)
	pinDir := filepath.Join(shard, secondHash[2:]+".pin")
	err = os.MkdirAll(pinDir, 0o700)
	require.NoError(t, err)

	_, err = cas.PutFrom(ctx, b, bytes.NewReader([]byte("second")), true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "pin")

	// Pin happens before rename; on pin failure the blob must not have landed.
	_, statErr := os.Stat(filepath.Join(shard, secondHash[2:]))
	require.True(t, os.IsNotExist(statErr), "blob must not be stored when pin fails")
}

func TestLocal_Put_ConsistentHash(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	content := []byte("deterministic")
	hash1 := putBlob(t, b, content, false)
	hash2 := putBlob(t, b, content, false)
	require.Equal(t, hash1, hash2)
}

func TestLocal_Put_ExpendableLeavesNoMarker(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("expendable"), false)

	_, err := os.Stat(blobPath(t, b, hash) + ".pin")
	require.True(t, os.IsNotExist(err))
}

func TestLocal_Put_PinnedCreatesMarker(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("pinned"), true)

	info, err := os.Stat(blobPath(t, b, hash) + ".pin")
	require.NoError(t, err)
	require.Zero(t, info.Size(), "marker should be zero-byte")
}

func TestLocal_Put_PinIsSticky(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	content := []byte("sticky pin")
	hash := putBlob(t, b, content, true)
	hash2 := putBlob(t, b, content, false)
	require.Equal(t, hash, hash2)

	_, err := os.Stat(blobPath(t, b, hash) + ".pin")
	require.NoError(t, err, "expendable Put must not clear an existing marker")
}

func TestLocal_Put_PinIdempotent(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	content := []byte("idempotent pin")
	hash := putBlob(t, b, content, true)
	hash2 := putBlob(t, b, content, true)
	require.Equal(t, hash, hash2)

	_, err := os.Stat(blobPath(t, b, hash) + ".pin")
	require.NoError(t, err)
}

func TestLocal_SetRef_ExpendableLeavesNoMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, false)
	require.NoError(t, err)

	_, err = os.Stat(refFilePath(t, b) + ".pin")
	require.True(t, os.IsNotExist(err))
}

func TestLocal_SetRef_PinnedCreatesMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, true)
	require.NoError(t, err)

	_, err = os.Stat(refFilePath(t, b) + ".pin")
	require.NoError(t, err)
}

func TestLocal_SetRef_PinIsSticky(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	err := b.SetRef(ctx, hexA, hexB, true)
	require.NoError(t, err)

	err = b.SetRef(ctx, hexA, hex0, false)
	require.NoError(t, err)

	got, err := b.GetRef(ctx, hexA)
	require.NoError(t, err)
	require.Equal(t, hex0, got, "value updates should still apply across pinning")

	_, err = os.Stat(refFilePath(t, b) + ".pin")
	require.NoError(t, err, "expendable SetRef must not clear an existing marker")
}

func TestLocal_Clean_RemovesExpendable_PreservesPinned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	expendableHash := putBlob(t, b, []byte("expendable"), false)
	pinnedContent := []byte("pinned")
	pinnedHash := putBlob(t, b, pinnedContent, true)

	err := b.SetRef(ctx, hexA, expendableHash, false)
	require.NoError(t, err)
	err = b.SetRef(ctx, hexB, pinnedHash, true)
	require.NoError(t, err)

	err = b.Clean(ctx)
	require.NoError(t, err)

	r, err := b.Get(ctx, expendableHash)
	var notPresentErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentErr)
	require.Nil(t, r)

	var buf bytes.Buffer
	err = cas.GetInto(ctx, b, pinnedHash, &buf)
	require.NoError(t, err)
	require.Equal(t, pinnedContent, buf.Bytes())

	_, err = b.GetRef(ctx, hexA)
	var notPresentRefErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentRefErr)

	got, err := b.GetRef(ctx, hexB)
	require.NoError(t, err)
	require.Equal(t, pinnedHash, got)
}

func TestLocal_Clean_KeepsMarkerWithoutBlob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("orphan-target"), true)

	err := os.Remove(blobPath(t, b, hash))
	require.NoError(t, err)

	err = b.Clean(ctx)
	require.NoError(t, err)

	_, err = os.Stat(blobPath(t, b, hash) + ".pin")
	require.NoError(t, err, "orphan markers must survive Clean so a future Put re-adopts the pin")
}

func TestLocal_Clean_PinIsSticky(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("re-adopted")
	hash := putBlob(t, b, content, true)

	err := b.Clean(ctx)
	require.NoError(t, err)

	hash2 := putBlob(t, b, content, false)
	require.Equal(t, hash, hash2)

	err = b.Clean(ctx)
	require.NoError(t, err)

	var buf bytes.Buffer
	err = cas.GetInto(ctx, b, hash, &buf)
	require.NoError(t, err, "expendable Put after a pinned predecessor must inherit the marker")
	require.Equal(t, content, buf.Bytes())
}

func TestLocal_Clean_EmptyStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	require.NoError(t, b.Clean(ctx))
}

func TestLocal_Clean_RebuildsAfter(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("x"), false)

	err := b.Clean(context.Background())
	require.NoError(t, err)

	hash2 := putBlob(t, b, []byte("x"), false)
	require.Equal(t, hash, hash2)
}

func TestLocal_Clean_BlobDirMissing(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	err := os.RemoveAll(filepath.Join(b.Dir(), "blob"))
	require.NoError(t, err)

	err = b.Clean(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot clean blob dir")
}

func TestLocal_Clean_RefDirMissing(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	err := os.RemoveAll(filepath.Join(b.Dir(), "ref"))
	require.NoError(t, err)

	err = b.Clean(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot clean ref dir")
}

func TestLocal_Clean_WalkError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	hash := putBlob(t, b, []byte("walk-err"), false)

	shard := filepath.Join(b.Dir(), "blob", hash[:2])
	err := os.Chmod(shard, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = os.Chmod(shard, 0o700) //nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
	})

	err = b.Clean(context.Background())
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot clean blob dir")
}

func TestLocal_ImplementsLocalFS(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	_, ok := b.(cas.LocalFS)
	require.True(t, ok, "local must implement cas.LocalFS")
}

func TestLocal_Path_Roundtrip(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	lfs, ok := b.(cas.LocalFS)
	require.True(t, ok)

	content := []byte("path roundtrip content")
	hash := putBlob(t, b, content, false)

	path := lfs.Path(hash)
	require.True(t, filepath.IsAbs(path))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, got)
}

func TestLocal_Path_DoesNotStat(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	lfs, ok := b.(cas.LocalFS)
	require.True(t, ok)

	path := lfs.Path(hex0)
	require.True(t, filepath.IsAbs(path))
	_, statErr := os.Stat(path)
	require.True(t, os.IsNotExist(statErr), "path for unstored hash should not exist on disk")
}

func TestLocal_SetRef_MkdirShardError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	// Block shard creation: write a regular file at the shard path.
	shardPath := filepath.Join(b.Dir(), "ref", hexA[:2])
	require.NoError(t, os.WriteFile(shardPath, []byte("blocker"), 0o600))

	err := b.SetRef(context.Background(), hexA, hexB, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create shard dir")
}

func TestLocal_SetRef_RenameError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	// Pre-create a non-empty directory at the destination ref path.
	blockingDir := filepath.Join(b.Dir(), "ref", hexA[:2], hexA[2:])
	require.NoError(t, os.MkdirAll(blockingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(blockingDir, "occupant"), []byte("x"), 0o600))

	err := b.SetRef(context.Background(), hexA, hexB, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot rename temporary file")
}
