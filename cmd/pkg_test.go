package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestPkgCmd(t *testing.T) {
	t.Parallel()
	c := pkgCmd()
	require.Equal(t, "pkg", c.Use)

	fetch, _, err := c.Find([]string{"fetch"})
	require.NoError(t, err)
	require.Equal(t, "["+runtime.GOARCH+"]", fetch.Flags().Lookup("arch").DefValue)
	importCmd, _, err := c.Find([]string{"import"})
	require.NoError(t, err)
	require.Error(t, importCmd.Args(importCmd, nil), "without a name there is nothing to import")
}

func TestFetchPkgs_ConfigError(t *testing.T) {
	t.Parallel()
	require.ErrorContains(t, fetchPkgs(t.Context(), viper.New(), nil), "invalid configuration")
	require.ErrorContains(t, importPkgs(t.Context(), viper.New(), nil), "invalid configuration")
	require.ErrorContains(t, lockPkgs(t.Context(), viper.New(), nil), "invalid configuration")
}

// writePkgConfig writes a configuration with an empty directory of packages and an archive that nobody serves, and makes gl use it.
func writePkgConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "pkgs"), 0o755))
	path := filepath.Join(dir, "gl.yaml")
	require.NoError(t, os.WriteFile(path, []byte("cas:\n  backend: LocalFS\n  dir: "+dir+"/cas\nbuilder:\n  packages: "+dir+"/pkgs\ndebian:\n  archive_url: http://127.0.0.1:1/debian\n  snapshot_url: http://127.0.0.1:1\n  keyring: "+dir+"/keyring.gpg\n  suite: testing\n  snapshot: 20260611T120000Z\n"), 0o600))
	t.Setenv("GL_CONFIG_FILE", path)

	return dir
}

func TestRun_PkgFetch(t *testing.T) {
	dir := writePkgConfig(t)
	stderr := captureStderr(t)
	os.Args = []string{"gl", "pkg", "fetch"}
	require.Equal(t, 0, run(), "stderr: %s", stderr())
	require.Contains(t, stderr(), "All inputs are in the CAS")

	require.NoError(t, os.Mkdir(filepath.Join(dir, "pkgs/pp"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pkgs/pp/build_tools.yml"), []byte("tools: []\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pkgs/pp/build_deps.yml"), []byte("amd64: x\n"), 0o600))
	os.Args = []string{"gl", "pkg", "fetch", "--arch", "arm64,riscv64", "pp"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), `has no entry for arch \"arm64\"`)
}

func TestRun_PkgImportAndLock(t *testing.T) {
	writePkgConfig(t)
	stderr := captureStderr(t)
	os.Args = []string{"gl", "pkg", "import", "--version", "1", "--suite", "sid", "pkg", "other"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), "a version needs exactly one package")

	os.Args = []string{"gl", "pkg", "import", "--snapshot", "bad-1", "pkg"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), `invalid snapshot \"bad-1\"`)

	os.Args = []string{"gl", "pkg", "lock", "--arch", "arm64", "--snapshot", "bad-2", "pkg"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), `invalid snapshot \"bad-2\"`)

	os.Args = []string{"gl", "pkg", "lock"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), "nothing to lock")

	os.Args = []string{"gl", "pkg", "lock", "--rootfs"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), "missing rootfs_deps in the configuration")
}
