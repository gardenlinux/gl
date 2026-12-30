package linux_test

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/linux"
)

func getFlags(t *testing.T, target syscall.Conn) int {
	t.Helper()
	conn, err := target.SyscallConn()
	require.NoError(t, err)
	var flags int
	var flagsErr error
	err = conn.Control(func(fd uintptr) {
		flags, flagsErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
	})
	require.NoError(t, err)
	require.NoError(t, flagsErr)

	return flags
}

// setAppend does what make does with its inherited stdout. The *os.File exists already, so Go doesn't notice.
func setAppend(t *testing.T, target syscall.Conn) {
	t.Helper()
	flags := getFlags(t, target)
	conn, err := target.SyscallConn()
	require.NoError(t, err)
	var flagsErr error
	err = conn.Control(func(fd uintptr) {
		_, flagsErr = unix.FcntlInt(fd, unix.F_SETFL, flags|unix.O_APPEND)
	})
	require.NoError(t, err)
	require.NoError(t, flagsErr)
}

func newSocketPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	require.NoError(t, err)
	conns := make([]net.Conn, 0, 2)
	for _, fd := range fds {
		unix.CloseOnExec(fd)
		f := os.NewFile(uintptr(fd), "socket")
		var conn net.Conn
		conn, err = net.FileConn(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		t.Cleanup(func() { _ = conn.Close() })
		conns = append(conns, conn)
	}

	return conns[0], conns[1]
}

type embeddedFile struct {
	*os.File
}

type appendTarget struct {
	w      io.Writer
	hidden bool
	finish func() []byte
}

func newFileTarget(t *testing.T, flag int, wrap func(f *os.File) (io.Writer, func() error)) appendTarget {
	t.Helper()
	path := filepath.Join(t.TempDir(), "target")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|flag, 0o600)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	w, flush := wrap(f)

	return appendTarget{
		w: w,
		finish: func() []byte {
			require.NoError(t, flush())
			require.NoError(t, f.Close())
			got, inErr := os.ReadFile(path)
			require.NoError(t, inErr)

			return got
		},
	}
}

func readAllFrom(r io.ReadCloser, w io.WriteCloser) func() []byte {
	received := make(chan []byte, 1)
	go func() {
		got, _ := io.ReadAll(r)
		_ = r.Close()
		received <- got
	}()

	return func() []byte {
		_ = w.Close()

		return <-received
	}
}

func TestHideAppendFile(t *testing.T) {
	t.Parallel()
	content := bytes.Repeat([]byte("0123456789abcdef"), 20_000)
	noFlush := func() error { return nil }
	asFile := func(f *os.File) (io.Writer, func() error) { return f, noFlush }
	asEmbeddedFile := func(f *os.File) (io.Writer, func() error) { return embeddedFile{f}, noFlush }
	asBufio := func(f *os.File) (io.Writer, func() error) {
		bw := bufio.NewWriter(f)

		return bw, bw.Flush
	}
	withAppend := func(t *testing.T, wrap func(f *os.File) (io.Writer, func() error)) appendTarget {
		t.Helper()
		target := newFileTarget(t, 0, func(f *os.File) (io.Writer, func() error) {
			setAppend(t, f)

			return wrap(f)
		})
		target.hidden = true

		return target
	}

	sources := map[string]func(t *testing.T) io.Reader{
		"file": func(t *testing.T) io.Reader {
			t.Helper()
			path := filepath.Join(t.TempDir(), "source")
			require.NoError(t, os.WriteFile(path, content, 0o600))
			f, err := os.Open(path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = f.Close() })

			return f
		},
		"socket": func(t *testing.T) io.Reader {
			t.Helper()
			r, w := newSocketPair(t)
			go func() {
				_, _ = w.Write(content)
				_ = w.Close()
			}()

			return r
		},
		"no descriptor": func(*testing.T) io.Reader { return bytes.NewReader(content) },
	}
	targets := map[string]func(t *testing.T) appendTarget{
		"file":          func(t *testing.T) appendTarget { t.Helper(); return newFileTarget(t, 0, asFile) },
		"embedded file": func(t *testing.T) appendTarget { t.Helper(); return newFileTarget(t, 0, asEmbeddedFile) },
		"file, opened with O_APPEND": func(t *testing.T) appendTarget {
			t.Helper()
			target := newFileTarget(t, os.O_APPEND, asFile)
			target.hidden = true

			return target
		},
		"file, O_APPEND set later":          func(t *testing.T) appendTarget { t.Helper(); return withAppend(t, asFile) },
		"embedded file, O_APPEND set later": func(t *testing.T) appendTarget { t.Helper(); return withAppend(t, asEmbeddedFile) },
		"bufio.Writer, O_APPEND set later":  func(t *testing.T) appendTarget { t.Helper(); return withAppend(t, asBufio) },
		"bufio.Writer": func(t *testing.T) appendTarget {
			t.Helper()
			target := newFileTarget(t, 0, asBufio)
			target.hidden = true

			return target
		},
		"pipe": func(t *testing.T) appendTarget {
			t.Helper()
			r, w, err := os.Pipe()
			require.NoError(t, err)

			return appendTarget{w: w, finish: readAllFrom(r, w)}
		},
		"socket": func(t *testing.T) appendTarget {
			t.Helper()
			r, w := newSocketPair(t)

			return appendTarget{w: w, finish: readAllFrom(r, w)}
		},
		"socket, O_APPEND set later": func(t *testing.T) appendTarget {
			t.Helper()
			r, w := newSocketPair(t)
			conn, ok := w.(syscall.Conn)
			require.True(t, ok)
			setAppend(t, conn)

			return appendTarget{w: w, hidden: true, finish: readAllFrom(r, w)}
		},
		"no descriptor": func(*testing.T) appendTarget {
			var buf bytes.Buffer

			return appendTarget{w: &buf, finish: buf.Bytes}
		},
	}

	for sourceName, newSource := range sources {
		for targetName, newTarget := range targets {
			t.Run(sourceName+" to "+targetName, func(t *testing.T) {
				t.Parallel()
				target := newTarget(t)
				w := linux.HideAppendFile(target.w)
				require.Equal(t, target.hidden, w != target.w)
				_, hasShortcut := w.(io.ReaderFrom)
				require.False(t, target.hidden && hasShortcut)

				n, err := io.Copy(w, newSource(t))
				require.NoError(t, err)
				require.Equal(t, int64(len(content)), n)
				require.True(t, bytes.Equal(content, target.finish()))
			})
		}
	}
}

// When this fails, Go has fixed the issue, and HideAppendFile can go.
func TestHideAppendFile_GoStillNeedsIt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("this is about the kernel copy on Linux")
	}
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, []byte("content"), 0o600))
	r, err := os.Open(source)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	w, err := os.Create(filepath.Join(t.TempDir(), "target"))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	setAppend(t, w)

	_, err = io.Copy(w, r)
	require.ErrorIs(t, err, syscall.EBADF, "https://go.dev/issue/79660 is fixed, remove HideAppendFile and use io.Copy directly")
}

// Go can only end a stuck write if the pipe stays in non-blocking mode. *os.File.Fd changes that.
func TestHideAppendFile_StuckWriteEnds(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	target := linux.HideAppendFile(w)
	require.NotZero(t, getFlags(t, w)&unix.O_NONBLOCK)

	ended := make(chan error, 1)
	go func() {
		_, inErr := io.Copy(target, bytes.NewReader(make([]byte, 1_000_000)))
		ended <- inErr
	}()
	time.Sleep(time.Millisecond * 50)
	require.NoError(t, w.Close())
	select {
	case err = <-ended:
		require.ErrorIs(t, err, os.ErrClosed)

	case <-time.After(time.Second * 20):
		require.Fail(t, "the write is still stuck")
	}
}

// If the flags can't be read, the copy itself has to report what's wrong.
func TestHideAppendFile_UnusableFile(t *testing.T) {
	t.Parallel()
	closed, err := os.Create(filepath.Join(t.TempDir(), "closed"))
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	_, err = io.Copy(linux.HideAppendFile(closed), bytes.NewReader([]byte("content")))
	require.ErrorIs(t, err, os.ErrClosed)

	var missing *os.File
	_, err = io.Copy(linux.HideAppendFile(missing), bytes.NewReader([]byte("content")))
	require.ErrorIs(t, err, os.ErrInvalid)

	require.Nil(t, linux.HideAppendFile(nil))
}
