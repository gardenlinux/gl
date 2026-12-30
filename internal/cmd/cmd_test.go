package cmd_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/log"
)

func ctx() context.Context {
	return log.Setup(context.Background(), false, true, os.Stderr)
}

func execOutput(ctx context.Context, env cmd.Execer, opts *cmd.Opts, bin string, args ...string) ([]byte, error) {
	return pipelineOutput(ctx, env, opts, append([]string{bin}, args...))
}

// pipelineOutput returns the output if the options don't say where it goes.
func pipelineOutput(ctx context.Context, env cmd.Execer, opts *cmd.Opts, commands ...[]string) ([]byte, error) {
	var optsCopy cmd.Opts
	if opts != nil {
		optsCopy = *opts
	}
	var out bytes.Buffer
	if optsCopy.FileOut == "" && optsCopy.Stdout == nil && optsCopy.StdoutFunc == nil {
		optsCopy.Stdout = &out
	}
	err := cmd.Pipeline(ctx, env, &optsCopy, commands...)

	return out.Bytes(), err
}

func TestNewExecError(t *testing.T) {
	t.Parallel()
	a, b := errors.New("a"), errors.New("b\nwith a second line")
	exitErr := &cmd.ExitError{Command: []string{"sh", "-c", "exit 3"}, ExitStatus: 3}

	require.NoError(t, cmd.NewExecError())
	require.NoError(t, cmd.NewExecError(nil, nil))
	require.Equal(t, &cmd.ExecError{Errs: []error{a}}, cmd.NewExecError(a))

	errs := []error{nil, a, nil, exitErr, b, nil}
	err := cmd.NewExecError(errs...)
	require.Equal(t, []error{nil, a, nil, exitErr, b, nil}, errs, "the list of the caller stays as it is")
	require.EqualError(t, err, errors.Join(errs...).Error())
	require.ErrorIs(t, err, b)

	execErr, ok := errors.AsType[*cmd.ExecError](fmt.Errorf("cannot build: %w", err))
	require.True(t, ok)
	require.Equal(t, []error{a, exitErr, b}, execErr.Errs)
	require.Equal(t, []*cmd.ExitError{exitErr}, execErr.ExitErrs())
}

// A function may use Exec itself. The commands in there are not commands of this pipeline.
func TestExecError_ExitErrs_OnlyOwnCommands(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{StdinFunc: func(io.Writer) error {
		return cmd.Exec(ctx(), nil, nil, "sh", "-c", "exit 1")
	}}, []string{"sh", "-c", "cat; exit 3"}, []string{"cat"}, []string{"sh", "-c", "cat; exit 4"})
	require.EqualError(t, err,
		"cannot write to stdin: \"sh\" failed: exit status 1\n\"sh\" failed: exit status 3\n\"sh\" failed: exit status 4",
	)
	requireExitErrors(t, err,
		&cmd.ExitError{Command: []string{"sh", "-c", "cat; exit 3"}, ExitStatus: 3},
		&cmd.ExitError{Command: []string{"sh", "-c", "cat; exit 4"}, ExitStatus: 4},
	)

	err = cmd.Exec(ctx(), nil, nil, "/does/not/exist")
	requireExitErrors(t, err)
}

func TestExec_Stdout(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	err := cmd.Exec(ctx(), nil, &cmd.Opts{Stdout: &out}, "echo", "hello", "world")
	require.NoError(t, err)
	require.Equal(t, "hello world\n", out.String())
}

func TestExec_ExitCode(t *testing.T) {
	t.Parallel()
	err := cmd.Exec(ctx(), nil, nil, "sh", "-c", "exit 7")
	require.EqualError(t, err, `"sh" failed: exit status 7`)
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sh", "-c", "exit 7"}, ExitStatus: 7})
}

func requireExitErrors(t *testing.T, err error, expected ...*cmd.ExitError) {
	t.Helper()
	//nolint:errorlint // Intentional exact error assertion.
	execErr, ok := err.(*cmd.ExecError)
	require.True(t, ok, "expected an ExecError, got %T", err)
	require.Equal(t, append([]*cmd.ExitError{}, expected...), execErr.ExitErrs())
}

func TestExec_WithDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, err := execOutput(ctx(), nil, &cmd.Opts{Dir: dir}, "pwd")
	require.NoError(t, err)
	require.Equal(t, dir, strings.TrimSpace(string(out)))
}

type mockBackend struct {
	err error

	called   bool
	commands [][]string
	stdout   bool
}

func (m *mockBackend) Exec(_ context.Context, opts *cmd.Opts, commands ...[]string) error {
	m.called = true
	m.commands = commands
	m.stdout = opts != nil && opts.Stdout != nil

	return m.err
}

func TestExec_WithBackend(t *testing.T) {
	t.Parallel()
	m := &mockBackend{err: errors.New("mock error")}
	err := cmd.Exec(ctx(), m, nil, "mybin", "arg1", "arg2")
	require.Equal(t, m.err, err)
	require.True(t, m.called)
	require.Equal(t, [][]string{{"mybin", "arg1", "arg2"}}, m.commands)
	require.False(t, m.stdout)
}

func TestExec_Stream_WithBackend(t *testing.T) {
	t.Parallel()
	m := &mockBackend{}
	err := cmd.Exec(ctx(), m, &cmd.Opts{Stdout: os.Stdout}, "mybin", "arg1")
	require.NoError(t, err)
	require.True(t, m.called)
	require.True(t, m.stdout)
}

func TestExec_AfterStart(t *testing.T) {
	t.Parallel()
	var gotPIDs []int
	opts := &cmd.Opts{
		AfterStart: func(pids []int) {
			gotPIDs = pids
		},
	}
	err := cmd.Exec(ctx(), nil, opts, "echo", "hi")
	require.NoError(t, err)
	require.Len(t, gotPIDs, 1)
	require.Positive(t, gotPIDs[0])
}

func TestExec_Stream(t *testing.T) {
	t.Parallel()
	err := cmd.Exec(ctx(), nil, &cmd.Opts{Stdout: os.Stdout}, "true")
	require.NoError(t, err)
}

func TestExec_Stream_ExitCode(t *testing.T) {
	t.Parallel()
	err := cmd.Exec(ctx(), nil, &cmd.Opts{Stdout: os.Stdout}, "sh", "-c", "exit 3")
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sh", "-c", "exit 3"}, ExitStatus: 3})
}

func TestExec_Env_Append(t *testing.T) {
	t.Parallel()
	require.NotEmpty(t, os.Getenv("HOME"))
	out, err := execOutput(ctx(), nil, &cmd.Opts{
		Env: []string{"GL_TEST_VAR=appended"},
	}, "sh", "-c", "echo home=$HOME var=$GL_TEST_VAR")
	require.NoError(t, err)
	require.Contains(t, string(out), os.Getenv("HOME"))
	require.Contains(t, string(out), "var=appended")
}

func TestExec_Env_Replace(t *testing.T) {
	t.Parallel()
	out, err := execOutput(ctx(), nil, &cmd.Opts{
		ClearEnv: true,
		Env:      []string{"GL_TEST_VAR=replaced"},
	}, "sh", "-c", "echo home=$HOME var=$GL_TEST_VAR")
	require.NoError(t, err)
	require.Equal(t, "home= var=replaced", strings.TrimSpace(string(out)))
}

func TestExec_Env_ClearEmpty(t *testing.T) {
	t.Parallel()
	out, err := execOutput(ctx(), nil, &cmd.Opts{
		ClearEnv: true,
	}, "sh", "-c", "echo home=$HOME")
	require.NoError(t, err)
	require.Equal(t, "home=", strings.TrimSpace(string(out)))
}

func TestExec_ContextCancel(t *testing.T) {
	t.Parallel()
	c, cancel := context.WithCancel(ctx())
	go func() {
		time.Sleep(time.Millisecond * 50)
		cancel()
	}()
	err := cmd.Exec(c, nil, nil, "sleep", "10")
	require.Error(t, err)
}

// A command closes its output when it ends, so a cancel at that moment mostly comes when it is already gone.
func TestExec_CancelAsCommandEnds(t *testing.T) {
	t.Parallel()
	for range 100 {
		c, cancel := context.WithCancel(ctx())
		err := cmd.Exec(c, nil, &cmd.Opts{
			StdoutFunc: func(r io.Reader) error {
				defer cancel()
				_, inErr := io.Copy(io.Discard, r)

				return inErr
			},
		}, "true")
		if err != nil {
			require.EqualError(t, err, `cannot wait "true": context canceled`, "only possible if the cancel was a little earlier")
		}
	}
}

const envkLeaveGroup = "_GL_TEST_LEAVE_GROUP"

// leaveGroup plays a command that goes on in the process group of its parent, so nothing is left in its own one.
func leaveGroup(duration string) {
	d, err := time.ParseDuration(duration)
	if err != nil {
		return
	}
	pgid, err := syscall.Getpgid(os.Getppid())
	if err != nil {
		return
	}
	err = syscall.Setpgid(0, pgid)
	if err != nil {
		return
	}
	_, _ = os.Stdout.WriteString("left")
	time.Sleep(d)
}

// If a cancel finds no process, the command's own result counts.
func TestExec_CancelFindsNoProcess(t *testing.T) {
	t.Parallel()
	c, cancel := context.WithCancel(ctx())
	defer cancel()
	err := cmd.Exec(c, nil, &cmd.Opts{
		Env: []string{envkLeaveGroup + "=200ms", "GORACE=atexit_sleep_ms=0"},
		StdoutFunc: func(r io.Reader) error {
			_, inErr := io.ReadFull(r, make([]byte, len("left")))
			cancel()

			return inErr
		},
	}, "/proc/self/exe")
	require.NoError(t, err)
}

// No signal to its process group reaches a command that has left it, but it has to end as well if another one fails.
func TestPipeline_FailureEndsCommandWithoutGroup(t *testing.T) {
	t.Parallel()
	c, cancel := context.WithCancel(ctx())
	defer cancel()
	ready := filepath.Join(t.TempDir(), "ready")
	var canceled time.Time
	err := cmd.Pipeline(c, nil, &cmd.Opts{
		Env: []string{envkLeaveGroup + "=60s", "GORACE=atexit_sleep_ms=0"},
		StdoutFunc: func(r io.Reader) error {
			_, inErr := io.ReadFull(r, make([]byte, len("left")))
			for inErr == nil {
				_, statErr := os.Stat(ready)
				if statErr == nil {
					break
				}
				time.Sleep(time.Millisecond * 5)
			}
			canceled = time.Now()
			cancel()

			return inErr
		},
	}, []string{"sh", "-c", `trap "exit 0" TERM; echo > "$0"; while :; do sleep 0.01; done 2>/dev/null`, ready}, []string{"/proc/self/exe"})
	require.EqualError(t, err, "cannot wait \"sh\": context canceled\n\"/proc/self/exe\" failed: exit status -1")
	require.Less(t, time.Since(canceled), time.Second*20)
}

func TestPipeline_AfterStart_FailedStart(t *testing.T) {
	t.Parallel()
	var numCalls int
	var running []bool
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		AfterStart: func(pids []int) {
			numCalls++
			for _, pid := range pids {
				running = append(running, syscall.Kill(pid, 0) == nil)
			}
		},
	}, []string{"sleep", "1000"}, []string{"sleep", "1000"}, []string{"/does/not/exist"})
	require.ErrorContains(t, err, `cannot start "/does/not/exist"`)
	require.Equal(t, 1, numCalls)
	require.Equal(t, []bool{true, true}, running, "it gets the commands that have started, while they are still running")

	err = cmd.Pipeline(ctx(), nil, &cmd.Opts{
		AfterStart: func([]int) { numCalls++ },
	}, []string{"/does/not/exist"}, []string{"sleep", "1000"})
	require.ErrorContains(t, err, `cannot start "/does/not/exist"`)
	require.Equal(t, 1, numCalls, "nothing has started")
}

// If somebody else has reaped a command, nobody can say how it ended, and there is nothing left to wait for.
func TestExec_CommandAlreadyReaped(t *testing.T) {
	t.Parallel()
	c, cancel := context.WithCancel(ctx())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := cmd.Exec(c, nil, &cmd.Opts{
			AfterStart: func(pids []int) {
				_, _ = syscall.Wait4(pids[0], nil, 0, nil)
			},
		}, "true")
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, syscall.ECHILD)
	case <-time.After(time.Second * 10):
		t.Fatal("Exec waits for a command that is gone")
	}
}

func TestExec_NonexistentBinary(t *testing.T) {
	t.Parallel()
	err := cmd.Exec(ctx(), nil, nil, "nonexistent_binary_xyz_123")
	require.ErrorContains(t, err, `cannot start "nonexistent_binary_xyz_123"`)
	requireExitErrors(t, err)
}

func TestExec_EmptyCommand(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	for _, commands := range [][][]string{{{}}, {nil}, {{"touch", file}, {}}, {{}, {"touch", file}}} {
		err := cmd.Pipeline(ctx(), nil, nil, commands...)
		require.EqualError(t, err, "invalid command: must not be empty")
		require.NoFileExists(t, file)
	}
}

func TestExec_NilOpts(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	err := cmd.Exec(ctx(), nil, nil, "touch", file)
	require.NoError(t, err)
	require.FileExists(t, file)
}

func TestPipeline(t *testing.T) {
	t.Parallel()
	out, err := pipelineOutput(ctx(), nil, nil, []string{"echo", "hello world"}, []string{"tr", " ", "\n"})
	require.NoError(t, err)
	require.Equal(t, "hello\nworld", strings.TrimSpace(string(out)))
}

func TestPipeline_ExitCode(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, nil, []string{"echo", "hi"}, []string{"sh", "-c", "cat; exit 5"})
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sh", "-c", "cat; exit 5"}, ExitStatus: 5})
}

func TestPipeline_AfterStart(t *testing.T) {
	t.Parallel()
	var gotPIDs []int
	opts := &cmd.Opts{
		AfterStart: func(pids []int) {
			gotPIDs = pids
		},
	}
	err := cmd.Pipeline(ctx(), nil, opts, []string{"echo", "hello"}, []string{"cat"})
	require.NoError(t, err)
	require.Len(t, gotPIDs, 2)
	require.Positive(t, gotPIDs[0])
	require.Positive(t, gotPIDs[1])
}

// Every command is waited for from the start, so a command that has ended is no zombie until the ones before it have ended too.
func TestPipeline_EndedCommandIsReapedAtOnce(t *testing.T) {
	t.Parallel()
	cancelCtx, cancel := context.WithCancel(ctx())
	defer cancel()
	pidsCh := make(chan []int, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Pipeline(cancelCtx, nil, &cmd.Opts{
			Quiet:      true,
			AfterStart: func(pids []int) { pidsCh <- pids },
		}, []string{"sleep", "1000"}, []string{"true"}, []string{"sh", "-c", "exit 3"})
	}()
	pids := <-pidsCh
	for _, pid := range pids[1:] {
		require.Eventually(t, func() bool {
			_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))

			return errors.Is(err, os.ErrNotExist)
		}, time.Second*20, time.Millisecond*5)
	}
	require.NoError(t, unix.Kill(pids[0], 0), "the first command is still running")

	cancel()
	execErr, ok := errors.AsType[*cmd.ExecError](<-errCh)
	require.True(t, ok)
	require.Equal(t, []error{
		&cmd.ExitError{
			Command:    []string{"sleep", "1000"},
			ExitStatus: -1,
		},
		&cmd.ExitError{
			Command:    []string{"sh", "-c", "exit 3"},
			ExitStatus: 3,
		},
	}, execErr.Errs, "true had succeeded before the cancel")
}

func TestPipeline_ErrorsInTheOrderOfTheCommands(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, nil,
		[]string{"sh", "-c", "sleep 0.3; exit 1"},
		[]string{"sh", "-c", "exit 2"},
		[]string{"sh", "-c", "sleep 0.1; exit 3"},
	)
	execErr, ok := errors.AsType[*cmd.ExecError](err)
	require.True(t, ok)
	exitErrs := execErr.ExitErrs()
	statuses := make([]int, 0, len(exitErrs))
	for _, exitErr := range exitErrs {
		statuses = append(statuses, exitErr.ExitStatus)
	}
	require.Equal(t, []int{1, 2, 3}, statuses)
}

func TestPipeline_MultipleFailures(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, nil, []string{"sh", "-c", "exit 1"}, []string{"cat"}, []string{"sh", "-c", "exit 2"})
	require.EqualError(t, err, "\"sh\" failed: exit status 1\n\"sh\" failed: exit status 2")
	requireExitErrors(t, err,
		&cmd.ExitError{Command: []string{"sh", "-c", "exit 1"}, ExitStatus: 1},
		&cmd.ExitError{Command: []string{"sh", "-c", "exit 2"}, ExitStatus: 2},
	)
}

// With a umask, the command runs through a helper process. The error must not show that.
func TestPipeline_ExitErrorShowsTheCommandOfTheCaller(t *testing.T) {
	t.Parallel()
	umask := 0o022
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{Umask: &umask}, []string{"/bin/sh", "-c", "exit 1"}, []string{"/bin/cat"})
	require.EqualError(t, err, `"/bin/sh" failed: exit status 1`)
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"/bin/sh", "-c", "exit 1"}, ExitStatus: 1})
}

func TestExec_NoCommands(t *testing.T) {
	t.Parallel()
	require.NoError(t, cmd.Pipeline(ctx(), nil, nil))
	require.NoError(t, cmd.Pipeline(ctx(), nil, &cmd.Opts{}))
}

func TestExec_NoCommands_StdinStdout(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin:  strings.NewReader("copy me"),
		Stdout: &buf,
	})
	require.NoError(t, err)
	require.Equal(t, "copy me", buf.String())
}

func TestExec_NoCommands_StdinStdoutFunc(t *testing.T) {
	t.Parallel()
	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin: strings.NewReader("to func"),
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	})
	require.NoError(t, err)
	require.Equal(t, "to func", string(captured))
}

func TestExec_NoCommands_StdinFuncStdout(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			_, inErr := w.Write([]byte("to writer"))

			return inErr
		},
		Stdout: &buf,
	})
	require.NoError(t, err)
	require.Equal(t, "to writer", buf.String())
}

func TestExec_NoCommands_StdinFuncStdoutFunc(t *testing.T) {
	t.Parallel()
	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			_, inErr := w.Write([]byte("piped"))

			return inErr
		},
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	})
	require.NoError(t, err)
	require.Equal(t, "piped", string(captured))
}

func TestExec_NoCommands_StdoutFuncNoSource(t *testing.T) {
	t.Parallel()
	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	})
	require.NoError(t, err)
	require.Empty(t, captured)
}

func TestExec_NoCommands_StdoutNoSource(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdout: &buf,
	})
	require.NoError(t, err)
	require.Empty(t, buf.String())
}

func TestPipeline_Stdin(t *testing.T) {
	t.Parallel()
	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		Stdin: strings.NewReader("pipe input\n"),
	}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "pipe input\n", string(out))
}

// The commands write their stderr into /dev/null themselves, so nobody waits for a child that keeps it open.
func TestPipeline_Quiet(t *testing.T) {
	t.Parallel()
	const script = `sleep 5 & readlink /proc/self/fd/2 >"$0"`
	files := []string{filepath.Join(t.TempDir(), "first"), filepath.Join(t.TempDir(), "last")}
	start := time.Now()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{Quiet: true}, []string{"sh", "-c", script, files[0]}, []string{"sh", "-c", script, files[1]})
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second*3)
	for _, file := range files {
		var target []byte
		target, err = os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, "/dev/null\n", string(target))
	}
}

// The first command has run and was ended, so it has an exit status. The second one never ran.
func TestPipeline_StartFailure(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, nil, []string{"sleep", "1000"}, []string{"nonexistent_binary_xyz"})
	require.ErrorContains(t, err, `cannot start "nonexistent_binary_xyz"`)
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sleep", "1000"}, ExitStatus: -1})
}

func TestPipeline_StdinFunc(t *testing.T) {
	t.Parallel()
	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			_, inErr := w.Write([]byte("from func\n"))

			return inErr
		},
	}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "from func\n", string(out))
}

func TestPipeline_StdoutFunc(t *testing.T) {
	t.Parallel()
	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	}, []string{"echo", "hello"})
	require.NoError(t, err)
	require.Equal(t, "hello\n", string(captured))
}

func TestPipeline_StdinFunc_Error(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(io.Writer) error {
			return errors.New("write failed")
		},
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "write failed")
}

func TestPipeline_StdoutFunc_Error(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdoutFunc: func(io.Reader) error {
			return errors.New("read failed")
		},
	}, []string{"echo", "hello"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "read failed")
}

func TestPipeline_StdinFunc_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin: strings.NewReader("data"),
		StdinFunc: func(io.Writer) error {
			return nil
		},
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_StdoutFunc_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdout: os.Stdout,
		StdoutFunc: func(io.Reader) error {
			return nil
		},
	}, []string{"echo", "hello"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_StdinFunc_EPIPE(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			for {
				_, inErr := w.Write([]byte("data\n"))
				if inErr != nil {
					return inErr
				}
			}
		},
	}, []string{"head", "-1"})
	require.EqualError(t, err, "cannot write to stdin: write |1: broken pipe", "the function says that it has failed")
}

func TestPipeline_FailureWaitsForFunctions(t *testing.T) {
	t.Parallel()

	for name, commands := range map[string][][]string{
		"first command is missing":            {{"/does/not/exist"}, {"cat"}},
		"second command is missing":           {{"sleep", "1000"}, {"/does/not/exist"}},
		"command exits with 0 after a cancel": {{"sh", "-c", `trap "exit 0" TERM; echo ready; while :; do sleep 0.01; done 2>/dev/null`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmdCtx, cancel := context.WithCancel(ctx())
			defer cancel()

			var numFinished atomic.Int32
			err := cmd.Pipeline(cmdCtx, nil, &cmd.Opts{
				StdinFunc: func(w io.Writer) error {
					defer numFinished.Add(1)
					var inErr error
					for inErr == nil {
						_, inErr = w.Write([]byte("data\n"))
					}
					time.Sleep(time.Millisecond * 200)

					return inErr
				},
				StdoutFunc: func(r io.Reader) error {
					defer numFinished.Add(1)
					_, inErr := io.ReadFull(r, make([]byte, len("ready\n")))
					if inErr == nil {
						cancel()
					}
					_, inErr = io.Copy(io.Discard, r)
					time.Sleep(time.Millisecond * 200)

					return inErr
				},
			}, commands...)
			require.Error(t, err)
			require.EqualValues(t, 2, numFinished.Load(), "both functions must be over when Pipeline returns")
		})
	}
}

func TestPipeline_StdinFunc_Pipeline(t *testing.T) {
	t.Parallel()
	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			_, inErr := w.Write([]byte("hello world\n"))

			return inErr
		},
	}, []string{"cat"}, []string{"tr", "a-z", "A-Z"})
	require.NoError(t, err)
	require.Equal(t, "HELLO WORLD\n", string(out))
}

func TestPipeline_Walk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file"), []byte(""), 0o644))

	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		Walk: dir,
	}, []string{"cat"})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	require.Equal(t, []string{".", "sub", "sub/file"}, paths)
}

func TestPipeline_Walk_Stdout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x"), []byte(""), 0o644))

	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk:   dir,
		Stdout: &buf,
	})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(buf.String(), "\x00"), "\x00")
	require.Equal(t, []string{".", "x"}, paths)
}

func TestPipeline_Walk_MutuallyExclusive_Stdin(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk:  "/tmp",
		Stdin: strings.NewReader("data"),
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_Walk_MutuallyExclusive_StdinFunc(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk: "/tmp",
		StdinFunc: func(io.Writer) error {
			return nil
		},
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_Walk_NonExistent(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk: filepath.Join(t.TempDir(), "nonexistent"),
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open root")
}

func TestPipeline_Walk_DepthLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte(""), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "b"), []byte(""), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "deep", "c"), []byte(""), 0o644))

	cases := []struct {
		name  string
		limit int
		want  []string
	}{
		{"Unlimited", 0, []string{".", "a", "sub", "sub/b", "sub/deep", "sub/deep/c"}},
		{"One", 1, []string{".", "a", "sub"}},
		{"Two", 2, []string{".", "a", "sub", "sub/b", "sub/deep"}},
		{"Three", 3, []string{".", "a", "sub", "sub/b", "sub/deep", "sub/deep/c"}},
		{"Beyond", 999, []string{".", "a", "sub", "sub/b", "sub/deep", "sub/deep/c"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
				Walk:           dir,
				WalkDepthLimit: tc.limit,
			})
			require.NoError(t, err)
			paths := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
			require.Equal(t, tc.want, paths)
		})
	}
}

func TestPipeline_Walk_DepthLimit_Negative(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk:           t.TempDir(),
		WalkDepthLimit: -1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "WalkDepthLimit")
}

func TestPipeline_Walk_DepthLimit_Command(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte(""), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "b"), []byte(""), 0o644))

	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		Walk:           dir,
		WalkDepthLimit: 1,
	}, []string{"cat"})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	require.Equal(t, []string{".", "a", "sub"}, paths)
}

func TestPipeline_Walk_DepthLimit_Stdout(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "child"), []byte(""), 0o644))

	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk:           dir,
		WalkDepthLimit: 1,
		Stdout:         &buf,
	})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(buf.String(), "\x00"), "\x00")
	require.Equal(t, []string{".", "sub"}, paths)
}

func TestPipeline_Walk_DepthLimit_StdoutFunc(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "child"), []byte(""), 0o644))

	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk:           dir,
		WalkDepthLimit: 1,
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(captured), "\x00"), "\x00")
	require.Equal(t, []string{".", "sub"}, paths)
}

func TestPipeline_Walk_StdoutFunc_NoCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte(""), 0o644))

	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk: dir,
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(captured), "\x00"), "\x00")
	require.Equal(t, []string{".", "f"}, paths)
}

func TestPipeline_Walk_StdoutFunc_WithCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte(""), 0o644))

	var captured []byte
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk: dir,
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	}, []string{"cat"})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(captured), "\x00"), "\x00")
	require.Equal(t, []string{".", "a"}, paths)
}

func TestExec_NoCommands_StdinFunc_StdoutFunc_Error(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(io.Writer) error {
			return errors.New("stdin failed")
		},
		StdoutFunc: func(r io.Reader) error {
			_, _ = io.ReadAll(r)

			return nil
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdin failed")
}

// If nobody reads any more, the function that writes must not wait forever for room in the pipe.
func TestExec_NoCommands_StdoutFuncStopsReading(t *testing.T) {
	t.Parallel()
	reads := map[string]struct {
		read func(io.Reader) error
		err  string
	}{
		"fails": {
			read: func(io.Reader) error { return errors.New("disk is full") },
			err:  "cannot write to stdin: write |1: broken pipe\ncannot read from stdout: disk is full",
		},
		"needs only the beginning": {
			read: func(r io.Reader) error {
				_, err := io.ReadFull(r, make([]byte, 5))

				return err
			},
			err: "cannot write to stdin: write |1: broken pipe",
		},
	}

	for readName, test := range reads {
		for _, blocking := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, writes in blocking mode %v", readName, blocking), func(t *testing.T) {
				t.Parallel()
				done := make(chan error, 1)
				go func() {
					err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
						StdinFunc: func(w io.Writer) error {
							f, ok := w.(*os.File)
							if blocking && ok {
								// This is what cas.GetInto does, and it puts the pipe into blocking mode.
								_ = f.Fd()
							}
							for {
								_, inErr := w.Write(make([]byte, 1000))
								if inErr != nil {
									return inErr
								}
							}
						},
						StdoutFunc: test.read,
					})
					done <- err
				}()
				select {
				case err := <-done:
					require.EqualError(t, err, test.err)
				case <-time.After(time.Second * 10):
					t.Fatal("Exec hangs")
				}
			})
		}
	}
}

func TestExec_NoCommands_StdinFunc_StdoutFunc_BothError(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(io.Writer) error {
			return errors.New("stdin failed")
		},
		StdoutFunc: func(io.Reader) error {
			return errors.New("stdout failed")
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdin failed")
	require.Contains(t, err.Error(), "stdout failed")
}

func TestPipeline_FileOut(t *testing.T) {
	t.Parallel()
	outFile := filepath.Join(t.TempDir(), "output")
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileOut: outFile,
	}, []string{"echo", "hello"})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "hello\n", string(content))
}

func TestPipeline_FileIn(t *testing.T) {
	t.Parallel()
	inFile := filepath.Join(t.TempDir(), "input")
	err := os.WriteFile(inFile, []byte("file input\n"), 0o644)
	require.NoError(t, err)

	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		FileIn: inFile,
	}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "file input\n", string(out))
}

func TestPipeline_FileIn_FileOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inFile := filepath.Join(dir, "input")
	outFile := filepath.Join(dir, "output")
	err := os.WriteFile(inFile, []byte("copy content\n"), 0o644)
	require.NoError(t, err)

	err = cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn:  inFile,
		FileOut: outFile,
	}, []string{"cat"})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "copy content\n", string(content))
}

func TestExec_NoCommands_FileOut(t *testing.T) {
	t.Parallel()
	outFile := filepath.Join(t.TempDir(), "output")
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin:   strings.NewReader("direct write\n"),
		FileOut: outFile,
	})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "direct write\n", string(content))
}

func TestExec_NoCommands_FileIn(t *testing.T) {
	t.Parallel()
	inFile := filepath.Join(t.TempDir(), "input")
	err := os.WriteFile(inFile, []byte("read me\n"), 0o644)
	require.NoError(t, err)

	out, err := pipelineOutput(ctx(), nil, &cmd.Opts{
		FileIn: inFile,
	})
	require.NoError(t, err)
	require.Equal(t, "read me\n", string(out))
}

func TestExec_NoCommands_FileIn_FileOut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inFile := filepath.Join(dir, "input")
	outFile := filepath.Join(dir, "output")
	err := os.WriteFile(inFile, []byte("zero-cmd copy\n"), 0o644)
	require.NoError(t, err)

	err = cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn:  inFile,
		FileOut: outFile,
	})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "zero-cmd copy\n", string(content))
}

// A command that inherits a file can set O_APPEND on it, make does that. Go doesn't notice, and the kernel then refuses to copy.
func TestExec_NoCommands_AppendSetLater(t *testing.T) {
	t.Parallel()
	inFile := filepath.Join(t.TempDir(), "input")
	require.NoError(t, os.WriteFile(inFile, []byte("copied\n"), 0o600))
	r, openErr := os.Open(inFile)
	require.NoError(t, openErr)
	t.Cleanup(func() { _ = r.Close() })

	for name, opts := range map[string]*cmd.Opts{
		"FileIn": {FileIn: inFile},
		"Stdin":  {Stdin: r},
		"StdinFunc": {StdinFunc: func(w io.Writer) error {
			f, inErr := os.Open(inFile)
			if inErr != nil {
				return inErr
			}
			defer func() { _ = f.Close() }()
			_, inErr = io.Copy(w, f)

			return inErr
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outFile := filepath.Join(t.TempDir(), "output")
			w, err := os.Create(outFile)
			require.NoError(t, err)
			defer func() { _ = w.Close() }()
			_, err = w.WriteString("before\n")
			require.NoError(t, err)
			_, err = unix.FcntlInt(w.Fd(), unix.F_SETFL, unix.O_APPEND)
			require.NoError(t, err)

			opts.Stdout = w
			err = cmd.Pipeline(ctx(), nil, opts)
			require.NoError(t, err)

			content, err := os.ReadFile(outFile)
			require.NoError(t, err)
			require.Equal(t, "before\ncopied\n", string(content))
		})
	}
}

func TestExec_NoCommands_FileIn_StdoutFunc(t *testing.T) {
	t.Parallel()
	inFile := filepath.Join(t.TempDir(), "input")
	err := os.WriteFile(inFile, []byte("func read\n"), 0o644)
	require.NoError(t, err)

	var buf bytes.Buffer
	err = cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn: inFile,
		StdoutFunc: func(r io.Reader) error {
			_, inErr := io.Copy(&buf, r)

			return inErr
		},
	})
	require.NoError(t, err)
	require.Equal(t, "func read\n", buf.String())
}

func TestExec_NoCommands_StdinFunc_FileOut(t *testing.T) {
	t.Parallel()
	outFile := filepath.Join(t.TempDir(), "output")
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			_, inErr := w.Write([]byte("func write\n"))

			return inErr
		},
		FileOut: outFile,
	})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "func write\n", string(content))
}

func TestPipeline_FileIn_MutuallyExclusive_Stdin(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn: "/dev/null",
		Stdin:  strings.NewReader("data"),
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_FileIn_MutuallyExclusive_StdinFunc(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn: "/dev/null",
		StdinFunc: func(io.Writer) error {
			return nil
		},
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_FileIn_MutuallyExclusive_Walk(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Walk:   "/tmp",
		FileIn: "/dev/null",
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_FileOut_MutuallyExclusive_Stdout(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileOut: "/dev/null",
		Stdout:  &buf,
	}, []string{"echo", "fail"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestPipeline_FileOut_MutuallyExclusive_StdoutFunc(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileOut: "/dev/null",
		StdoutFunc: func(io.Reader) error {
			return nil
		},
	}, []string{"echo", "fail"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestValidateOpts(t *testing.T) {
	t.Parallel()
	const (
		inputsErr   = "invalid options: Walk, FileIn, Stdin, and StdinFunc are mutually exclusive"
		outputsErr  = "invalid options: FileOut, Stdout, and StdoutFunc are mutually exclusive"
		commandsErr = "invalid options: Dir, UID, GID, Umask, ClearEnv, Env, Quiet, and AfterStart require commands"
		emptyErr    = "invalid command: must not be empty"
	)
	write := func(io.Writer) error { return nil }
	read := func(io.Reader) error { return nil }
	inputs := []cmd.Opts{{Walk: "/"}, {FileIn: "/x"}, {Stdin: strings.NewReader("")}, {StdinFunc: write}}
	outputs := []cmd.Opts{{FileOut: "/x"}, {Stdout: &bytes.Buffer{}}, {Stdout: io.Discard}, {StdoutFunc: read}}
	needCommands := []cmd.Opts{
		{Dir: "/"},
		{UID: new(0)},
		{GID: new(0)},
		{Umask: new(0)},
		{ClearEnv: true},
		{Env: []string{}},
		{Quiet: true},
		{AfterStart: func([]int) {}},
	}
	merge := func(all ...cmd.Opts) *cmd.Opts {
		var merged cmd.Opts
		target := reflect.ValueOf(&merged).Elem()
		for _, opts := range all {
			source := reflect.ValueOf(opts)
			for i := range source.NumField() {
				if !source.Field(i).IsZero() {
					target.Field(i).Set(source.Field(i))
				}
			}
		}

		return &merged
	}
	isStdout := func(opts cmd.Opts) bool { return opts.Stdout != nil }
	cat := [][]string{{"cat"}}

	require.NoError(t, cmd.ValidateOpts(nil, nil))
	require.NoError(t, cmd.ValidateOpts(nil, cat))
	require.NoError(t, cmd.ValidateOpts(nil, [][]string{{"echo", ""}}))
	require.NoError(t, cmd.ValidateOpts(&cmd.Opts{}, nil))
	require.EqualError(t, cmd.ValidateOpts(nil, [][]string{{}}), emptyErr)

	const maxID = 1<<32 - 2
	for _, value := range []int{math.MinInt, -(1 << 32), -5, -1, 0, 1000, 1 << 31, maxID, maxID + 1, 1 << 32, 1<<32 + 1000, math.MaxInt} {
		idErr := fmt.Sprintf("%d must be between 0 and 4294967294", value)
		for _, commands := range [][][]string{nil, cat} {
			uidErr, gidErr := cmd.ValidateOpts(&cmd.Opts{UID: &value}, commands), cmd.ValidateOpts(&cmd.Opts{GID: &value}, commands)
			switch {
			case value < 0 || value > maxID:
				require.EqualError(t, uidErr, "invalid options: UID "+idErr)
				require.EqualError(t, gidErr, "invalid options: GID "+idErr)

			case commands == nil:
				require.EqualError(t, uidErr, commandsErr)
				require.EqualError(t, gidErr, commandsErr)

			default:
				require.NoError(t, uidErr)
				require.NoError(t, gidErr)
			}
		}
	}
	for value, want := range map[int]string{-512: "-01000", -1: "-01", 0: "", 0o022: "", 0o777: "", 0o1000: "01000", 0o7777: "07777"} {
		err := cmd.ValidateOpts(&cmd.Opts{Umask: &value}, cat)
		if want == "" {
			require.NoError(t, err)
		} else {
			require.EqualError(t, err, "invalid options: Umask "+want+" must be between 0 and 0777")
		}
	}

	for i, input := range inputs {
		for j, output := range outputs {
			require.NoError(t, cmd.ValidateOpts(merge(input, output), nil))
			require.NoError(t, cmd.ValidateOpts(merge(append(slices.Clone(needCommands), input, output)...), cat))
			for _, need := range needCommands {
				require.EqualError(t, cmd.ValidateOpts(merge(input, output, need), nil), commandsErr)
			}
			for _, commands := range [][][]string{{{}}, {nil}, {{"cat"}, {}}, {{}, {"cat"}}, {{""}}, {{"", "x"}}, {{"cat"}, {""}}} {
				require.EqualError(t, cmd.ValidateOpts(merge(input, output), commands), emptyErr)
			}
			for _, commands := range [][][]string{nil, cat} {
				for _, otherInput := range inputs[i+1:] {
					require.EqualError(t, cmd.ValidateOpts(merge(input, otherInput, output), commands), inputsErr)
				}
				for _, otherOutput := range outputs[j+1:] {
					if isStdout(output) && isStdout(otherOutput) {
						continue
					}
					require.EqualError(t, cmd.ValidateOpts(merge(input, output, otherOutput), commands), outputsErr)
				}
				limit := cmd.Opts{WalkDepthLimit: -2}
				require.EqualError(t, cmd.ValidateOpts(merge(input, output, limit), commands),
					"invalid options: WalkDepthLimit -2 must be non-negative")
			}
		}
	}
}

// What a caller passes in belongs to the caller, so it's the same after every Exec.
func TestExec_OptionsStayTheSame(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inFile := filepath.Join(dir, "in")
	require.NoError(t, os.WriteFile(inFile, []byte("content\n"), 0o644))
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	defer func() { _ = devNull.Close() }()

	inputs := map[string]cmd.Opts{
		"nothing":   {},
		"Walk":      {Walk: dir},
		"FileIn":    {FileIn: inFile},
		"Stdin":     {Stdin: strings.NewReader("content\n")},
		"StdinFunc": {StdinFunc: func(w io.Writer) error { return cmd.CopyAllowingBrokenPipe(w, strings.NewReader("content\n")) }},
	}
	outputs := map[string]cmd.Opts{
		"nothing":    {},
		"FileOut":    {FileOut: filepath.Join(t.TempDir(), "out")},
		"writer":     {Stdout: &bytes.Buffer{}},
		"file":       {Stdout: devNull},
		"io.Discard": {Stdout: io.Discard},
		"StdoutFunc": {StdoutFunc: func(r io.Reader) error {
			_, inErr := io.Copy(io.Discard, r)

			return inErr
		}},
	}
	for inputName, input := range inputs {
		for outputName, output := range outputs {
			for commandName, commands := range map[string][][]string{"no command": nil, "cat": {{"cat"}}} {
				opts := input
				opts.FileOut, opts.Stdout, opts.StdoutFunc = output.FileOut, output.Stdout, output.StdoutFunc
				before := reflect.ValueOf(opts)
				for range 2 {
					name := inputName + ", " + outputName + ", " + commandName
					err = cmd.Pipeline(ctx(), nil, &opts, commands...)
					require.NoError(t, err, name)
					after := reflect.ValueOf(opts)
					for i := range after.NumField() {
						name += ", " + after.Type().Field(i).Name
						if after.Field(i).Kind() == reflect.Func {
							require.Equal(t, before.Field(i).Pointer(), after.Field(i).Pointer(), name)
						} else {
							require.Equal(t, before.Field(i).Interface(), after.Field(i).Interface(), name)
						}
					}
				}
			}
		}
	}
}

func TestExec_FileOutAndDiscard(t *testing.T) {
	t.Parallel()
	outFile := filepath.Join(t.TempDir(), "out")
	for _, commands := range [][][]string{nil, {{"echo", "hello"}}} {
		err := cmd.Pipeline(ctx(), nil, &cmd.Opts{FileOut: outFile, Stdout: io.Discard}, commands...)
		require.EqualError(t, err, "invalid options: FileOut, Stdout, and StdoutFunc are mutually exclusive")
		require.NoFileExists(t, outFile)
	}
}

func TestPipeline_FileIn_NonExistent(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn: filepath.Join(t.TempDir(), "nonexistent"),
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open")
}

func TestPipeline_FileOut_InvalidPath(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileOut: filepath.Join(t.TempDir(), "nonexistent", "output"),
	}, []string{"echo", "fail"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create")
}

func TestPipeline_FileOut_Pipeline(t *testing.T) {
	t.Parallel()
	outFile := filepath.Join(t.TempDir(), "output")
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin:   strings.NewReader("hello world\n"),
		FileOut: outFile,
	}, []string{"cat"}, []string{"tr", " ", "\n"})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "hello\nworld\n", string(content))
}

// Giving no output is the same as io.Discard.
func TestPipeline_DroppedOutput(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]*cmd.Opts{"no options": nil, "no output": {}, "io.Discard": {Stdout: io.Discard}} {
		t.Run(name+", the last command writes into /dev/null itself", func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "stdout")
			err := cmd.Pipeline(ctx(), nil, opts,
				[]string{"echo"}, []string{"sh", "-c", `readlink /proc/self/fd/3 3>&1 >"$0"`, file})
			require.NoError(t, err)
			target, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "/dev/null\n", string(target))
		})

		t.Run(name+", nobody waits for a child that keeps the output open", func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			err := cmd.Exec(ctx(), nil, opts, "sh", "-c", "sleep 5 2>/dev/null & echo dropped")
			require.NoError(t, err)
			require.Less(t, time.Since(start), time.Second*3)
		})
	}
}

// Without a command, a dropped output still means that the whole input gets read.
func TestExec_NoCommands_DroppedOutput(t *testing.T) {
	t.Parallel()
	const size = 1 << 20
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, make([]byte, size), 0o644))
	boom := errors.New("boom")

	for name, output := range map[string]io.Writer{"no output": nil, "io.Discard": io.Discard} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in, err := os.Open(file)
			require.NoError(t, err)
			defer func() { _ = in.Close() }()
			require.NoError(t, cmd.Pipeline(ctx(), nil, &cmd.Opts{Stdin: in, Stdout: output}))
			offset, err := in.Seek(0, io.SeekCurrent)
			require.NoError(t, err)
			require.EqualValues(t, size, offset)

			reader := bytes.NewReader(make([]byte, size))
			require.NoError(t, cmd.Pipeline(ctx(), nil, &cmd.Opts{Stdin: reader, Stdout: output}))
			require.Zero(t, reader.Len())

			var n int
			require.NoError(t, cmd.Pipeline(ctx(), nil, &cmd.Opts{
				StdinFunc: func(w io.Writer) error {
					var inErr error
					n, inErr = w.Write(make([]byte, size))

					return inErr
				},
				Stdout: output,
			}))
			require.Equal(t, size, n)

			require.NoError(t, cmd.Pipeline(ctx(), nil, &cmd.Opts{FileIn: file, Stdout: output}))
			require.NoError(t, cmd.Pipeline(ctx(), nil, &cmd.Opts{Walk: dir, Stdout: output}))

			err = cmd.Pipeline(ctx(), nil, &cmd.Opts{Stdin: iotest.ErrReader(boom), Stdout: output})
			require.EqualError(t, err, "cannot copy stdin to stdout: boom")
			err = cmd.Pipeline(ctx(), nil, &cmd.Opts{StdinFunc: func(io.Writer) error { return boom }, Stdout: output})
			require.EqualError(t, err, "cannot write to stdin: boom")
			err = cmd.Pipeline(ctx(), nil, &cmd.Opts{Walk: filepath.Join(dir, "missing"), Stdout: output})
			require.ErrorContains(t, err, "cannot write to stdin: cannot open root: ")
		})
	}
}

func TestExec_NoCommands_FileIn_NonExistent(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		FileIn: filepath.Join(t.TempDir(), "nonexistent"),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open")
}

func TestExec_NoCommands_FileOut_InvalidPath(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin:   strings.NewReader("data"),
		FileOut: filepath.Join(t.TempDir(), "nonexistent", "output"),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create")
}

func TestExec_NoCommands_StdoutFunc_Error(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		Stdin: strings.NewReader("data"),
		StdoutFunc: func(io.Reader) error {
			return errors.New("stdout func failed")
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdout func failed")
}

func TestExec_NoCommands_StdinFunc_Error_WithStdout(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{
		StdinFunc: func(io.Writer) error {
			return errors.New("stdin func failed")
		},
		Stdout: &buf,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdin func failed")
}

func TestExec_NoCommands_RejectsDir(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{Dir: "/tmp"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsUID(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{UID: new(0)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsGID(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{GID: new(0)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsUmask(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{Umask: new(0o022)})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsClearEnv(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{ClearEnv: true})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsEnv(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{Env: []string{"X=1"}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsQuiet(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{Quiet: true})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_NoCommands_RejectsAfterStart(t *testing.T) {
	t.Parallel()
	err := cmd.Pipeline(ctx(), nil, &cmd.Opts{AfterStart: func([]int) {}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "require commands")
}

func TestExec_Preexec_Umask(t *testing.T) {
	t.Parallel()
	out, err := execOutput(ctx(), nil, &cmd.Opts{
		Umask: new(0o123),
	}, "/usr/bin/sh", "-c", "umask")
	require.NoError(t, err)
	require.Equal(t, "0123", strings.TrimSpace(string(out)))
}

func TestExec_Preexec_Dir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	out, err := execOutput(ctx(), nil, &cmd.Opts{
		Dir:   dir,
		Umask: new(0o022),
	}, "/usr/bin/pwd")
	require.NoError(t, err)
	require.Equal(t, resolved, strings.TrimSpace(string(out)))
}

// Start with what gl has, with a right PWD, or with nothing, and then what the caller wants.
func TestExec_PWD(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	cwd, err = filepath.EvalSymlinks(cwd)
	require.NoError(t, err)
	t.Setenv("PWD", "/wrong")

	cases := []struct {
		opts cmd.Opts
		want string
	}{
		{cmd.Opts{}, "PWD=" + cwd + "\n"},
		{cmd.Opts{Dir: dir}, "PWD=" + dir + "\n"},
		{cmd.Opts{Env: []string{"A=1"}}, "PWD=" + cwd + "\n"},
		{cmd.Opts{Env: []string{"A=1"}, Dir: dir}, "PWD=" + dir + "\n"},
		{cmd.Opts{Env: []string{"PWD=/mine"}}, "PWD=/mine\n"},
		{cmd.Opts{Env: []string{"PWD=/mine"}, Dir: dir}, "PWD=/mine\n"},
		{cmd.Opts{Env: []string{"PWD="}, Dir: dir}, "PWD=\n"},
		{cmd.Opts{ClearEnv: true, Dir: dir}, ""},
		{cmd.Opts{ClearEnv: true, Env: []string{"A=1"}, Dir: dir}, ""},
		{cmd.Opts{ClearEnv: true, Env: []string{"PWD=/mine"}, Dir: dir}, "PWD=/mine\n"},
	}
	for _, tc := range cases {
		for _, umask := range []*int{nil, new(0o022)} {
			opts := tc.opts
			opts.Umask = umask
			var out []byte
			out, err = pipelineOutput(ctx(), nil, &opts, []string{"/usr/bin/env"}, []string{"/usr/bin/sed", "-n", "/^PWD=/p"})
			require.NoError(t, err)
			require.Equal(t, tc.want, string(out), "%+v", opts)
		}
	}
}

// Nobody can say what PWD should be, but the command can run.
func TestExec_PWD_DeletedDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "deleted")
	require.NoError(t, os.Mkdir(dir, 0o755))
	t.Chdir(dir)
	require.NoError(t, os.Remove(dir))
	t.Setenv("PWD", dir)

	for _, umask := range []*int{nil, new(0o022)} {
		out, err := execOutput(ctx(), nil, &cmd.Opts{
			Umask: umask,
		}, "/usr/bin/env")
		require.NoError(t, err)
		require.NotEmpty(t, out)
		require.NotContains(t, "\n"+string(out), "\nPWD=")

		err = cmd.Exec(ctx(), nil, &cmd.Opts{
			Dir:   "relative",
			Umask: umask,
		}, "/usr/bin/env")
		require.EqualError(t, err, "cannot resolve working directory: getwd: no such file or directory")
	}
}

// A path is only text, so the command runs where PWD says, and not where the kernel would go with a .. behind a symlink.
func TestExec_PWD_SymlinkInDir(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "real/sub"), 0o755))
	require.NoError(t, os.Symlink("real/sub", filepath.Join(dir, "link")))
	t.Chdir(dir)

	for _, umask := range []*int{nil, new(0o022)} {
		for given, want := range map[string]string{
			dir + "/link":    dir + "/link " + dir + "/real/sub\n",
			dir + "/link/..": dir + " " + dir + "\n",
			"link":           dir + "/link " + dir + "/real/sub\n",
			"link/..":        dir + " " + dir + "\n",
		} {
			var out []byte
			out, err = execOutput(ctx(), nil, &cmd.Opts{
				Dir:   given,
				Umask: umask,
			}, "/bin/sh", "-c", `echo "$PWD $(pwd -P)"`)
			require.NoError(t, err)
			require.Equal(t, want, string(out), given)
		}
	}
}

func TestExec_NilOpts_PWD(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	cwd, err = filepath.EvalSymlinks(cwd)
	require.NoError(t, err)
	t.Setenv("PWD", "/wrong")

	out, err := execOutput(ctx(), nil, nil, "/usr/bin/printenv", "PWD")
	require.NoError(t, err)
	require.Equal(t, cwd+"\n", string(out))
}

func TestExec_EnvNotMutated(t *testing.T) {
	t.Parallel()
	callerEnv := []string{"FOO=bar"}
	err := cmd.Exec(ctx(), nil, &cmd.Opts{
		ClearEnv: true,
		Env:      callerEnv,
		Umask:    new(0o022),
	}, "/usr/bin/sh", "-c", "true")
	require.NoError(t, err)
	require.Equal(t, []string{"FOO=bar"}, callerEnv)
}
