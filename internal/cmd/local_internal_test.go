package cmd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type errCloser struct{}

func (errCloser) Close() error {
	return errors.New("close failed")
}

type failAfterN struct {
	n       int
	written int
}

func (f *failAfterN) Write(p []byte) (int, error) {
	if f.written >= f.n {
		return 0, errors.New("write failed")
	}
	f.written++

	return len(p), nil
}

func TestWalk_NonExistent(t *testing.T) {
	t.Parallel()
	err := local{}.walkToWriter(filepath.Join(t.TempDir(), "nonexistent"), 0, io.Discard)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open root")
}

func TestWalk_WriteError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "file"), []byte("data"), 0o644)
	require.NoError(t, err)

	w := &failAfterN{n: 1}
	err = local{}.walkToWriter(dir, 0, w)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot walk directory")
	require.Contains(t, err.Error(), "cannot write path")
}

func TestClosePipes_Error(t *testing.T) {
	t.Parallel()
	pipes := []io.Closer{errCloser{}, errCloser{}}
	err := local{}.closePipes(pipes)
	require.Error(t, err)
	require.Contains(t, err.Error(), "close failed")
}

func TestClosePipes_Empty(t *testing.T) {
	t.Parallel()
	err := local{}.closePipes(nil)
	require.NoError(t, err)
}

func TestCloseFiles_Success(t *testing.T) {
	t.Parallel()
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)

	err = local{}.closeFiles(f)
	require.NoError(t, err)
}

func TestCloseFiles_Multiple(t *testing.T) {
	t.Parallel()
	f1, err := os.Open(os.DevNull)
	require.NoError(t, err)
	f2, err := os.Open(os.DevNull)
	require.NoError(t, err)

	err = local{}.closeFiles(f1, f2)
	require.NoError(t, err)
}

func TestCloseFiles_Nil(t *testing.T) {
	t.Parallel()
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)

	err = local{}.closeFiles(nil, f, nil)
	require.NoError(t, err)
}

func TestCloseFiles_Error(t *testing.T) {
	t.Parallel()
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	_ = f.Close()

	err = local{}.closeFiles(f)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot close")
}

func TestCloseFiles_MultipleErrors(t *testing.T) {
	t.Parallel()
	f1, err := os.Open(os.DevNull)
	require.NoError(t, err)
	_ = f1.Close()
	f2, err := os.Open(os.DevNull)
	require.NoError(t, err)
	_ = f2.Close()

	err = local{}.closeFiles(f1, f2)
	require.Error(t, err)
}

// A PWD that is there is right. It's removed if nobody can say what's right, and a missing one stays missing.
func TestInheritEnv(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(base, "real/sub/x"), 0o755))
	require.NoError(t, os.Symlink("real/sub", filepath.Join(base, "link")))
	t.Setenv("PWD", base)

	const missing = "missing"
	cases := []struct {
		name string
		cwd  string
		pwd  string
		dir  string
		want string
	}{
		{"right", "$B", "$B", "", "$B"},
		{"wrong", "$B", "/wrong", "", "$B"},
		{"another directory", "$B", "$B/real", "", "$B"},
		{"relative", "$B/real", "real", "", "$B/real"},
		{"empty", "$B", "", "", "$B"},
		{"missing", "$B", missing, "", missing},
		{"through a symlink", "$B/link", "$B/link", "", "$B/link"},
		{"real path of a symlink", "$B/link", "$B/real/sub", "", "$B/real/sub"},
		{"with dots", "$B/real", "$B/real/../real/.", "", "$B/real"},
		{"wrong behind a symlink", "$B/link", "/wrong", "", "$B/real/sub"},
		{"deleted", "$B/gone", "$B/gone", "", missing},
		{"no permission", "$B/forbidden", "$B/forbidden", "", missing},

		{"Dir", "$B", "$B", "$B/real", "$B/real"},
		{"Dir and wrong", "$B", "/wrong", "$B/real", "$B/real"},
		{"Dir and empty", "$B", "", "$B/real", "$B/real"},
		{"Dir and missing", "$B", missing, "$B/real", missing},
		{"Dir and deleted", "$B/gone", "$B/gone", "$B/real", "$B/real"},
		{"Dir is the same", "$B", "$B", "$B", "$B"},
		{"Dir isn't clean", "$B", "$B", "$B/./real//sub/", "$B/real/sub"},
		{"Dir is a symlink", "$B", "$B", "$B/link", "$B/link"},
		{"Dir behind a symlink", "$B", "$B", "$B/link/x", "$B/link/x"},
		{"Dir with ..", "$B", "$B", "$B/real/sub/..", "$B/real"},
		{"Dir with .. behind a symlink", "$B", "$B", "$B/link/..", "$B"},
		{"Dir with .. between symlinks", "$B", "$B", "$B/link/../link", "$B/link"},
		{"Dir doesn't exist", "$B", "$B", "$B/nonexistent", "$B/nonexistent"},
		{"relative Dir", "$B", "$B", "real", "$B/real"},
		{"relative Dir and wrong", "$B", "/wrong", "real", "$B/real"},
		{"relative Dir and symlink", "$B/link", "$B/link", "x", "$B/link/x"},
		{"relative Dir with ..", "$B/real/sub", "$B/real/sub", "..", "$B/real"},
		{"relative Dir with .. and symlink", "$B/link", "$B/link", "..", "$B"},
		{"relative Dir and deleted", "$B/gone", "$B/gone", "real", missing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replacer := strings.NewReplacer("$B", base)
			cwd := replacer.Replace(tc.cwd)
			require.NoError(t, os.MkdirAll(cwd, 0o755))
			t.Chdir(cwd)
			switch tc.cwd {
			case "$B/gone":
				require.NoError(t, os.Remove(cwd))

			case "$B/forbidden":
				if os.Getuid() == 0 {
					t.Skip("root has every permission")
				}
				require.NoError(t, os.Chmod(cwd, 0))
				t.Cleanup(func() {
					//nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
					_ = os.Chmod(cwd, 0o700)
				})
			}
			t.Setenv("PWD", replacer.Replace(tc.pwd))
			if tc.pwd == missing {
				require.NoError(t, os.Unsetenv("PWD"))
			}
			isPWD := func(entry string) bool {
				return strings.HasPrefix(entry, "PWD=")
			}
			others := slices.DeleteFunc(os.Environ(), isPWD)

			env, inErr := local{}.inheritEnv(replacer.Replace(tc.dir))
			require.NoError(t, inErr)
			if tc.want != missing {
				others = append(others, "PWD="+replacer.Replace(tc.want))
			}
			require.ElementsMatch(t, others, env)
		})
	}
}
