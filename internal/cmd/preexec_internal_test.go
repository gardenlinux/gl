package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func captureStderr(t *testing.T, run func()) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(path)
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = f
	run()
	os.Stderr = origStderr
	require.NoError(t, f.Close())
	text, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(text)
}

func TestRunnerMain_NoEnv(t *testing.T) {
	t.Setenv(envkRunner, "")
	_ = os.Unsetenv(envkRunner)

	RunnerMain()
}

// The same exit statuses as env, nice and chroot, and a message for each of them.
func TestRun_Failures(t *testing.T) { //nolint:paralleltest // captureStderr mutates os.Stderr
	dir := t.TempDir()
	notExecutable := filepath.Join(dir, "not_executable")
	require.NoError(t, os.WriteFile(notExecutable, []byte("#!/bin/sh\n"), 0o600))
	missingInterpreter := filepath.Join(dir, "missing_interpreter")
	require.NoError(t, os.WriteFile(missingInterpreter, []byte("#!/nonexistent/interpreter\n"), 0o600))
	//nolint:gosec // the script has to be executable
	require.NoError(t, os.Chmod(missingInterpreter, 0o700))

	cases := []struct {
		args   []string
		status int
		stderr string
	}{
		{nil, 125, "error: not enough arguments\n"},
		{[]string{"--", "/nonexistent/true"}, 125, "error: not enough arguments\n"},
		{[]string{"--uid=x", "/nonexistent/true", "true"}, 125, "error: invalid argument \"x\" for \"--uid\" flag: must be an integer\n"},
		{[]string{"--bogus", "/nonexistent/true", "true"}, 125, "error: unknown flag: --bogus\n"},
		{[]string{"--umask=01000", "/nonexistent/true", "true"}, 125, "error: invalid umask 01000\n"},
		{[]string{dir, "true"}, 126, "error: cannot exec \"" + dir + "\": permission denied\n"},
		{[]string{notExecutable, "true"}, 126, "error: cannot exec \"" + notExecutable + "\": permission denied\n"},
		{[]string{"/nonexistent/true", "true"}, 127, "error: cannot exec \"/nonexistent/true\": no such file or directory\n"},
		{[]string{missingInterpreter, "true"}, 127, "error: cannot exec \"" + missingInterpreter + "\": no such file or directory\n"},
		{[]string{"--", "--umask=01000", "true"}, 127, "error: cannot exec \"--umask=01000\": no such file or directory\n"},
		{[]string{"", "true"}, 127, "error: cannot exec \"\": no such file or directory\n"},
	}
	for _, tc := range cases {
		var status int
		stderr := captureStderr(t, func() {
			status = run(tc.args)
		})
		require.Equal(t, tc.stderr, stderr)
		require.Equal(t, tc.status, status, "%q", tc.args)
	}

	if os.Getuid() == 0 {
		return
	}
	for _, flag := range []string{"--uid=0", "--uid=1", "--gid=0", "--gid=1"} {
		var status int
		stderr := captureStderr(t, func() {
			status = run([]string{flag, "/nonexistent/true", "true"})
		})
		require.Equal(t, "error: cannot remove supplementary groups: operation not permitted\n", stderr)
		require.Equal(t, 125, status, flag)
	}
}

func TestRunnerMain_WrongKind(t *testing.T) {
	t.Setenv(envkRunner, "userns")
	RunnerMain()
	// RunnerMain should return without calling os.Exit when kind doesn't match.
	// If it called os.Exit, this test would never reach this line.
}
