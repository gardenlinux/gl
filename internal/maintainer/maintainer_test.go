package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

const testSnapshot = "20260611T120000Z"

func testCtx(t *testing.T) context.Context {
	t.Helper()

	return log.Setup(context.Background(), false, true, os.Stderr)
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

func sha256Of(content string) string {
	sum := sha256.Sum256([]byte(content))

	return hex.EncodeToString(sum[:])
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(content)
}

// fakeServer serves files, records the requests, and first refuses as many requests for a path as refusals says.
type fakeServer struct {
	url string

	mtx      sync.Mutex
	files    map[string]string
	refusals map[string]int
	requests []string
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	s := &fakeServer{
		files:    make(map[string]string),
		refusals: make(map[string]int),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mtx.Lock()
		defer s.mtx.Unlock()

		s.requests = append(s.requests, r.URL.Path)
		content, ok := s.files[r.URL.Path]
		switch {
		case s.refusals[r.URL.Path] > 0:
			s.refusals[r.URL.Path]--
			w.WriteHeader(http.StatusServiceUnavailable)
		case !ok:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = io.WriteString(w, content)
		}
	}))
	t.Cleanup(server.Close)
	s.url = server.URL

	return s
}

func (s *fakeServer) add(path, content string) string {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.files[path] = content

	return s.url + path
}

func (s *fakeServer) popRequests() []string {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	requests := s.requests
	s.requests = nil

	return requests
}

func newStore(t *testing.T) cas.CAS {
	t.Helper()
	store := cas.NewLocalFS(module.NewRoot(nil).Base)
	require.NoError(t, store.Configure(map[string]any{"dir": t.TempDir()}))
	require.NoError(t, store.Start(testCtx(t)))

	return store
}

func requirePinned(t *testing.T, store cas.CAS, hash string) {
	t.Helper()
	local, ok := store.(cas.LocalFS)
	require.True(t, ok)
	require.FileExists(t, local.Path(hash))
	require.FileExists(t, local.Path(hash)+".pin")
}

func requireAbsent(t *testing.T, store cas.CAS, hash string) {
	t.Helper()
	present, err := store.Has(testCtx(t), hash)
	require.NoError(t, err)
	require.False(t, present)
}

func newTestMaintainer(t *testing.T, server *fakeServer) *Maintainer {
	t.Helper()
	root := t.TempDir()
	m := NewMaintainer(module.NewRoot(nil).Base, filepath.Join(root, "pkgs"), filepath.Join(root, "rootfs_deps.yml"))
	require.NoError(t, os.Mkdir(m.packages, 0o755))
	m.cfg = maintainerConfig{
		ArchiveURL:  server.url + "/debian",
		SnapshotURL: server.url,
		Suite:       "testing",
		Snapshot:    testSnapshot,
	}
	m.store = newStore(t)

	return m
}

type testTool struct {
	name    string
	arch    string
	control string
	content string
}

// newTestTool builds a package that contains nothing but its control file.
func newTestTool(t *testing.T, name, arch, extraFields string) testTool {
	t.Helper()
	control := "Package: " + name + "\nVersion: 1.0-1\nArchitecture: " + arch + "\nMaintainer: x <x@example.org>\n" + extraFields + "Description: a tool\n with a long description\n"
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "root/DEBIAN/control"), control)
	require.NoError(t, os.Chmod(filepath.Join(dir, "root/DEBIAN"), 0o755))
	out, err := exec.CommandContext(testCtx(t), "dpkg-deb", "--build", "--root-owner-group", filepath.Join(dir, "root"), filepath.Join(dir, "deb")).CombinedOutput()
	require.NoError(t, err, string(out))

	return testTool{
		name:    name,
		arch:    arch,
		control: control,
		content: readFile(t, filepath.Join(dir, "deb")),
	}
}

func (tt testTool) poolPath() string {
	return fmt.Sprintf("pool/main/%s/%s_1.0-1_%s.deb", tt.name, tt.name, tt.arch)
}

func (tt testTool) listEntry(url string) string {
	return fmt.Sprintf("    - name: %s\n      version: 1.0-1\n      files:\n        - arch: %s\n          sha256: %s\n          urls:\n            - %s\n",
		tt.name, tt.arch, sha256Of(tt.content), url)
}

func (tt testTool) stanza() string {
	return fmt.Sprintf("%sFilename: %s\nSize: %d\nSHA256: %s\n", tt.control, tt.poolPath(), len(tt.content), sha256Of(tt.content))
}
