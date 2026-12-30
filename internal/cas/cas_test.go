package cas_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cas"
)

// hashOf returns the hex sha256 of content.
func hashOf(content []byte) string {
	h := sha256.Sum256(content)

	return hex.EncodeToString(h[:])
}

func TestNotPresentError_Error(t *testing.T) {
	t.Parallel()
	e := &cas.NotPresentError{}
	require.Equal(t, "not present", e.Error())
}

// --- cas.Get (closure form) ---

func TestGet_Roundtrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("closure get")
	hash := putBlob(t, b, content, false)

	var got []byte
	err := cas.Get(ctx, b, hash, func(r io.Reader) error {
		var inErr error
		got, inErr = io.ReadAll(r)

		return inErr
	})
	require.NoError(t, err)
	require.Equal(t, content, got)
}

func TestGet_NotPresent(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	called := false
	err := cas.Get(context.Background(), b, hex0, func(io.Reader) error {
		called = true

		return nil
	})
	var notPresentErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentErr)
	require.False(t, called, "fn must not run when the blob is missing")
}

func TestGet_FnErrorPropagates(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	hash := putBlob(t, b, []byte("payload"), false)

	sentinel := errors.New("fn failed")
	err := cas.Get(context.Background(), b, hash, func(io.Reader) error {
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
}

// --- cas.GetInto (writer-passing form) ---

func TestGetInto_Roundtrip(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	content := []byte("into writer")
	hash := putBlob(t, b, content, false)

	var buf bytes.Buffer
	err := cas.GetInto(context.Background(), b, hash, &buf)
	require.NoError(t, err)
	require.Equal(t, content, buf.Bytes())
}

func TestGetInto_NotPresent(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	var buf bytes.Buffer
	err := cas.GetInto(context.Background(), b, hex0, &buf)
	var notPresentErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentErr)
	require.Empty(t, buf.Bytes())
}

func TestGetInto_AppendDestination(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	content := []byte("hello append")
	hash := putBlob(t, b, content, false)

	for name, setLater := range map[string]bool{"O_APPEND from the start": false, "O_APPEND set later": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dst := filepath.Join(t.TempDir(), "out.bin")
			flag := os.O_CREATE | os.O_WRONLY
			if !setLater {
				flag |= os.O_APPEND
			}
			f, err := os.OpenFile(dst, flag, 0o600)
			require.NoError(t, err)
			t.Cleanup(func() { _ = f.Close() })
			if setLater {
				_, err = unix.FcntlInt(f.Fd(), unix.F_SETFL, unix.O_APPEND)
				require.NoError(t, err)
			}

			err = cas.GetInto(context.Background(), b, hash, f)
			require.NoError(t, err)
			require.NoError(t, f.Close())

			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			require.Equal(t, content, got)
		})
	}
}

// Nobody reads from the pipe, so the write is stuck until somebody closes the pipe.
func TestGetInto_StuckWriteEnds(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	hash := putBlob(t, b, make([]byte, 1_000_000), false)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = r.Close() }()

	ended := make(chan error, 1)
	go func() { ended <- cas.GetInto(context.Background(), b, hash, w) }()
	time.Sleep(time.Millisecond * 50)
	require.NoError(t, w.Close())
	select {
	case err = <-ended:
		require.ErrorIs(t, err, os.ErrClosed)

	case <-time.After(time.Second * 20):
		require.Fail(t, "the write is still stuck")
	}
}

func TestGetInto_ToOSFile(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	content := []byte("file destination roundtrip")
	hash := putBlob(t, b, content, false)

	dst := filepath.Join(t.TempDir(), "out.bin")
	f, err := os.Create(dst)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	err = cas.GetInto(context.Background(), b, hash, f)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, content, got)
}

// --- cas.Put (closure form) ---

func TestPut_Roundtrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("closure put")
	hash, err := cas.Put(ctx, b, false, func(w io.Writer) error {
		_, inErr := w.Write(content)

		return inErr
	})
	require.NoError(t, err)
	require.Equal(t, hashOf(content), hash)

	ok, err := b.Has(ctx, hash)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestPut_FnErrorAbandons(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("would-be blob")
	expectedHash := hashOf(content)

	sentinel := errors.New("producer failed")
	hash, err := cas.Put(ctx, b, false, func(w io.Writer) error {
		_, _ = w.Write(content)

		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	require.Empty(t, hash)

	ok, err := b.Has(ctx, expectedHash)
	require.NoError(t, err)
	require.False(t, ok, "fn-error must not finalize the blob")
}

func TestPut_Pinned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("pinned via Put closure")
	hash, err := cas.Put(ctx, b, true, func(w io.Writer) error {
		_, inErr := w.Write(content)

		return inErr
	})
	require.NoError(t, err)

	_, err = os.Stat(blobPath(t, b, hash) + ".pin")
	require.NoError(t, err)
}

// --- cas.PutFrom (reader-passing form) ---

func TestPutFrom_Roundtrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("from reader")
	hash, err := cas.PutFrom(ctx, b, bytes.NewReader(content), false)
	require.NoError(t, err)
	require.Equal(t, hashOf(content), hash)
}

type failingReader struct {
	err error
}

func (r *failingReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestPutFrom_ReaderError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	sentinel := errors.New("read failed")
	hash, err := cas.PutFrom(context.Background(), b, &failingReader{err: sentinel}, false)
	require.ErrorIs(t, err, sentinel)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "cannot copy blob")
}

// --- PutWriter state machine ---

func TestPutWriter_HashIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("idempotent hash")
	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	_, err = pw.Write(content)
	require.NoError(t, err)

	hash1, err := pw.Hash()
	require.NoError(t, err)
	require.Equal(t, hashOf(content), hash1)

	hash2, err := pw.Hash()
	require.NoError(t, err)
	require.Equal(t, hash1, hash2, "second Hash returns the cached value")
}

func TestPutWriter_ReleaseAfterHashIsNoop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	_, err = pw.Write([]byte("release-after-hash"))
	require.NoError(t, err)

	hash, err := pw.Hash()
	require.NoError(t, err)

	require.NoError(t, pw.Release())
	require.NoError(t, pw.Release())

	ok, err := b.Has(ctx, hash)
	require.NoError(t, err)
	require.True(t, ok, "blob must still be stored after post-Hash Release calls")
}

func TestPutWriter_WriteAfterHashErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	_, err = pw.Write([]byte("ok"))
	require.NoError(t, err)

	_, err = pw.Hash()
	require.NoError(t, err)

	n, err := pw.Write([]byte("late"))
	require.Error(t, err)
	require.Zero(t, n)
}

func TestPutWriter_WriteAfterReleaseErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	require.NoError(t, pw.Release())

	n, err := pw.Write([]byte("late"))
	require.Error(t, err)
	require.Zero(t, n)
}

func TestPutWriter_HashAfterReleaseErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	_, err = pw.Write([]byte("abandoned"))
	require.NoError(t, err)

	require.NoError(t, pw.Release())

	hash, err := pw.Hash()
	require.Error(t, err)
	require.Empty(t, hash)
}

func TestPutWriter_ReleaseAbandons(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	content := []byte("would-be blob via Release")
	expectedHash := hashOf(content)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	_, err = pw.Write(content)
	require.NoError(t, err)

	require.NoError(t, pw.Release())

	ok, err := b.Has(ctx, expectedHash)
	require.NoError(t, err)
	require.False(t, ok, "Release without Hash must abandon the blob")
}

func TestPutWriter_ReleaseLeavesNoTempfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	_, err = pw.Write([]byte("temp"))
	require.NoError(t, err)

	require.NoError(t, pw.Release())

	entries, err := os.ReadDir(filepath.Join(b.Dir(), "blob"))
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, len(entry.Name()) > 4 && entry.Name()[:4] == "blob", "tempfile %q must not survive Release", entry.Name())
	}
}

func TestPutWriter_ReleaseIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)

	require.NoError(t, pw.Release())
	require.NoError(t, pw.Release())
	require.NoError(t, pw.Release())
}

// --- Hash error branches ---

func TestPutWriter_Hash_MkdirShardError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	// Block the shard dir creation by writing a regular file at the shard
	// path. Use the known sha256 of "blocked-shard" to predict the path.
	const blockedHash = "1656053696b762ce4322f997057c2a5ee0b5072249337b1ac6a78e83ed10dc3f"
	shardPath := filepath.Join(b.Dir(), "blob", blockedHash[:2])
	require.NoError(t, os.WriteFile(shardPath, []byte("blocker"), 0o600))

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)
	defer func() { _ = pw.Release() }()

	_, err = pw.Write([]byte("blocked-shard"))
	require.NoError(t, err)

	hash, err := pw.Hash()
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "cannot create shard directory")
}

func TestPutWriter_Hash_RenameError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	// Pre-create a non-empty directory at the destination blob path. os.Rename
	// of a regular file over a non-empty directory fails with ENOTDIR/EISDIR.
	const blockedHash = "1656053696b762ce4322f997057c2a5ee0b5072249337b1ac6a78e83ed10dc3f"
	blockingDir := filepath.Join(b.Dir(), "blob", blockedHash[:2], blockedHash[2:])
	require.NoError(t, os.MkdirAll(blockingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(blockingDir, "occupant"), []byte("x"), 0o600))

	pw, err := b.Put(ctx, false)
	require.NoError(t, err)
	defer func() { _ = pw.Release() }()

	_, err = pw.Write([]byte("blocked-shard"))
	require.NoError(t, err)

	hash, err := pw.Hash()
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "cannot rename temporary file")
}

func TestPutWriter_Hash_RenameError_PinnedCleansUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	b := testLocal(t)

	// Same setup as TestPutWriter_Hash_RenameError, but with pinned=true.
	// On rename failure, the .pin sidecar written before rename must be cleaned
	// up so we don't leak a marker for a blob the user thought failed atomically.
	const blockedHash = "1656053696b762ce4322f997057c2a5ee0b5072249337b1ac6a78e83ed10dc3f"
	blockingDir := filepath.Join(b.Dir(), "blob", blockedHash[:2], blockedHash[2:])
	require.NoError(t, os.MkdirAll(blockingDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(blockingDir, "occupant"), []byte("x"), 0o600))

	pw, err := b.Put(ctx, true)
	require.NoError(t, err)
	defer func() { _ = pw.Release() }()

	_, err = pw.Write([]byte("blocked-shard"))
	require.NoError(t, err)

	hash, err := pw.Hash()
	require.Error(t, err)
	require.Empty(t, hash)
	require.Contains(t, err.Error(), "cannot rename temporary file")

	pinPath := filepath.Join(b.Dir(), "blob", blockedHash[:2], blockedHash[2:]+".pin")
	_, statErr := os.Stat(pinPath)
	require.True(t, os.IsNotExist(statErr), "pin marker must be cleaned up on rename failure")
}

// --- Wrapper error branches (using stubs that inject failures) ---

// stubCAS embeds a real CAS but lets each test override Get or Put.
type stubCAS struct {
	cas.CAS

	getFn func(ctx context.Context, hash string) (io.ReadCloser, error)
	putFn func(ctx context.Context, pinned bool) (cas.PutWriter, error)
}

func (s *stubCAS) Get(ctx context.Context, hash string) (io.ReadCloser, error) {
	if s.getFn != nil {
		return s.getFn(ctx, hash)
	}

	return s.CAS.Get(ctx, hash)
}

func (s *stubCAS) Put(ctx context.Context, pinned bool) (cas.PutWriter, error) {
	if s.putFn != nil {
		return s.putFn(ctx, pinned)
	}

	return s.CAS.Put(ctx, pinned)
}

type closeErrReader struct {
	io.Reader

	closeErr error
	closed   bool
}

func (c *closeErrReader) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true

	return c.closeErr
}

func TestGet_CloseErrorWraps(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	hash := putBlob(t, b, []byte("payload"), false)

	sentinel := errors.New("close failed")
	stub := &stubCAS{
		CAS: b,
		getFn: func(ctx context.Context, _ string) (io.ReadCloser, error) {
			r, err := b.Get(ctx, hash)
			if err != nil {
				return nil, err
			}

			return &closeErrReader{Reader: r, closeErr: sentinel}, nil
		},
	}

	err := cas.Get(context.Background(), stub, hash, func(io.Reader) error {
		return nil
	})
	require.ErrorIs(t, err, sentinel)
	require.Contains(t, err.Error(), "cannot close blob")
}

type failingWriter struct {
	err error
}

func (w *failingWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestGetInto_CopyError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	hash := putBlob(t, b, []byte("payload"), false)

	sentinel := errors.New("write failed")
	err := cas.GetInto(context.Background(), b, hash, &failingWriter{err: sentinel})
	require.ErrorIs(t, err, sentinel)
	require.Contains(t, err.Error(), "cannot copy blob")
}

type filePutWriter struct {
	*os.File
}

func (filePutWriter) Hash() (string, error) {
	return hex0, nil
}

func (filePutWriter) Release() error {
	return nil
}

// localFS doesn't do it, but a store may return a writer that has a file inside.
func TestPut_AppendSetLater(t *testing.T) {
	t.Parallel()
	b := testLocal(t)
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, []byte("content"), 0o600))

	for name, put := range map[string]func(store cas.CAS, r io.Reader) (string, error){
		"PutFrom": func(store cas.CAS, r io.Reader) (string, error) {
			return cas.PutFrom(context.Background(), store, r, false)
		},
		"Put": func(store cas.CAS, r io.Reader) (string, error) {
			return cas.Put(context.Background(), store, false, func(w io.Writer) error {
				_, inErr := io.Copy(w, r)

				return inErr
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, err := os.Open(source)
			require.NoError(t, err)
			defer func() { _ = r.Close() }()
			w, err := os.Create(filepath.Join(t.TempDir(), "blob"))
			require.NoError(t, err)
			defer func() { _ = w.Close() }()
			_, err = unix.FcntlInt(w.Fd(), unix.F_SETFL, unix.O_APPEND)
			require.NoError(t, err)

			hash, err := put(&stubCAS{
				CAS: b,
				putFn: func(context.Context, bool) (cas.PutWriter, error) {
					return filePutWriter{w}, nil
				},
			}, r)
			require.NoError(t, err)
			require.Equal(t, hex0, hash)
			got, err := os.ReadFile(w.Name())
			require.NoError(t, err)
			require.Equal(t, "content", string(got))
		})
	}
}

func TestPut_StoreError(t *testing.T) {
	t.Parallel()
	b := testLocal(t)

	sentinel := errors.New("put failed")
	stub := &stubCAS{
		CAS: b,
		putFn: func(context.Context, bool) (cas.PutWriter, error) {
			return nil, sentinel
		},
	}

	hash, err := cas.Put(context.Background(), stub, false, func(io.Writer) error {
		return nil
	})
	require.ErrorIs(t, err, sentinel)
	require.Empty(t, hash)
}
