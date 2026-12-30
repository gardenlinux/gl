package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func silenceOutput(t *testing.T) {
	t.Helper()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	origStdout := os.Stdout
	origStderr := os.Stderr
	os.Stdout = devNull
	os.Stderr = devNull
	t.Cleanup(func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
		_ = devNull.Close()
	})
}

func TestVersion(t *testing.T) {
	t.Parallel()
	require.Equal(t, "dev", version)
}

func TestRun_Glacial(t *testing.T) { //nolint:paralleltest // mutates os.Args + silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	// build_pkg with no config triggers PreRunE (which reads --glacial), then gl.New fails.
	os.Args = []string{"gl", "--glacial", "adv", "build_pkg", "target"}
	code := run()
	require.Equal(t, 1, code)
}

func TestRun_NoArgs(t *testing.T) { //nolint:paralleltest // mutates os.Args + silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	os.Args = []string{"gl"}
	code := run()
	require.Equal(t, 1, code)
}

func TestRun_Help(t *testing.T) { //nolint:paralleltest // mutates os.Args + silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	os.Args = []string{"gl", "--help"}
	code := run()
	require.Equal(t, 0, code)
}

func TestRun_Version(t *testing.T) { //nolint:paralleltest // mutates os.Args + silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	os.Args = []string{"gl", "--version"}
	code := run()
	require.Equal(t, 0, code)
}

// captureStderr redirects os.Stderr and returns a function that reads what has been written so far.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	f, err := os.Create(path)
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = f
	t.Cleanup(func() {
		os.Stderr = origStderr
		_ = f.Close()
	})

	return func() string {
		content, _ := os.ReadFile(path)

		return string(content)
	}
}

// interruptAtRead waits until gl reads the named pipe, interrupts it, and lets the read finish once gl has logged the signal.
// Later reads get the same content from a normal file.
func interruptAtRead(pipePath, content string, stderr func() string) error {
	pipe, err := os.OpenFile(pipePath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() {
		_ = pipe.Close()
	}()

	err = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	if err != nil {
		return err
	}

	for range 10_000 {
		if strings.Contains(stderr(), "Stopping") {
			err = os.Remove(pipePath)
			if err != nil {
				return err
			}
			err = os.WriteFile(pipePath, []byte(content), 0o600)
			if err != nil {
				return err
			}
			_, err = pipe.WriteString(content)

			return err
		}
		time.Sleep(time.Millisecond)
	}

	return errors.New("the signal was not logged in time")
}

// runInterrupted runs gl build and interrupts it while it reads its only package, whose build.yml has the given content.
// It returns the exit code and what gl has logged.
func runInterrupted(t *testing.T, buildYML string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	debianDir := filepath.Join(dir, "pkgs/p/src/debian")
	require.NoError(t, os.MkdirAll(debianDir, 0o755))
	control := "Source: p\nSection: misc\nPriority: optional\nMaintainer: x <x@example.org>\n\nPackage: p\nArchitecture: any\nDescription: p\n p\n"
	require.NoError(t, os.WriteFile(filepath.Join(debianDir, "control"), []byte(control), 0o600))
	changelog := "p (1.0-1) unstable; urgency=medium\n\n  * x\n\n -- x <x@example.org>  Mon, 01 Jan 2024 00:00:00 +0000\n"
	require.NoError(t, os.WriteFile(filepath.Join(debianDir, "changelog"), []byte(changelog), 0o600))
	pipePath := filepath.Join(dir, "pkgs/p/build.yml")
	require.NoError(t, syscall.Mkfifo(pipePath, 0o600))

	cfgPath := filepath.Join(dir, "gl.yaml")
	cfg := fmt.Sprintf("cas:\n  backend: LocalFS\n  dir: %s/cas\nbuilder:\n  packages: %s/pkgs\n", dir, dir)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfg), 0o600))
	t.Setenv("GL_CONFIG_FILE", cfgPath)

	stderr := captureStderr(t)
	interrupted := make(chan error, 1)
	go func() {
		interrupted <- interruptAtRead(pipePath, buildYML, stderr)
	}()

	os.Args = []string{"gl", "build", "pkg:p:amd64"}
	exited := make(chan int, 1)
	go func() {
		exited <- run()
	}()
	var code int
	select {
	case code = <-exited:
	case <-time.After(time.Second * 10):
		require.Fail(t, "gl hung", "stderr: %s", stderr())
	}
	select {
	case err := <-interrupted:
		require.NoError(t, err)
	case <-time.After(time.Second * 10):
		require.Fail(t, "gl did not read the package", "stderr: %s", stderr())
	}

	return code, stderr()
}

//nolint:paralleltest // mutates os.Args + captureStderr mutates os.Stderr
func TestRun_SignalIsLoggedOnce(t *testing.T) {
	code, logged := runInterrupted(t, "not a mapping")
	require.Equal(t, 1, code)

	// The signal is logged when it arrives and is not part of any error.
	require.Equal(t, 1, strings.Count(logged, "Stopping"), "stderr: %s", logged)
	require.Equal(t, 1, strings.Count(logged, "terminated signal received"), "stderr: %s", logged)
	require.Contains(t, logged, "cannot start origin *builder.Builder: 1 of")
}

//nolint:paralleltest // mutates os.Args + captureStderr mutates os.Stderr
func TestRun_SignalStopsNextStep(t *testing.T) {
	code, logged := runInterrupted(t, "depends: []\n")
	require.Equal(t, 1, code)
	require.Equal(t, 1, strings.Count(logged, "Stopping"), "stderr: %s", logged)
	require.Equal(t, 1, strings.Count(logged, "cannot start task: context canceled"), "stderr: %s", logged)
	require.Contains(t, logged, "cannot build artifacts: 1 of 1 tasks failed")
}

func TestRun_NoSignalIsNotLogged(t *testing.T) {
	t.Setenv("GL_CONFIG_FILE", "")
	stderr := captureStderr(t)
	os.Args = []string{"gl", "adv", "build_pkg", "target"}
	require.Equal(t, 1, run())
	require.Contains(t, stderr(), "invalid configuration")
	require.NotContains(t, stderr(), "Stopping")
}
