package execenv_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/execenv"
	"github.com/gardenlinux/gl/internal/log"
)

func TestMain(m *testing.M) {
	if os.Getenv("_GL_RUNNER") != "" {
		cmd.RunnerMain()
		execenv.RunnerMain()

		return
	}

	// The race detector lets a process sleep for 1 s when it exits, and these tests start hundreds of runner processes.
	if os.Getenv("GORACE") == "" {
		_ = os.Setenv("GORACE", "atexit_sleep_ms=0")
	}

	if os.Getenv("GOCOVERDIR") == "" {
		dir, err := os.MkdirTemp("", "execenv-cover-*")
		if err == nil {
			_ = os.Setenv("GOCOVERDIR", dir)
			defer func() { _ = os.RemoveAll(dir) }()
		}
	}

	m.Run()
}

func testCtx(t *testing.T) context.Context {
	t.Helper()

	return log.Setup(context.Background(), false, true, os.Stderr)
}

func startUserNS(ctx context.Context, t *testing.T) execenv.ExecEnv {
	t.Helper()
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = userNS.Stop(ctx) })

	return userNS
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

func TestUserNS_StartStop(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	err = userNS.Stop(ctx)
	require.NoError(t, err)
}

func TestUserNS_StopIdempotent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	err = userNS.Stop(ctx)
	require.NoError(t, err)
	err = userNS.Stop(ctx)
	require.NoError(t, err)
}

func TestUserNS_ExecStream(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	stdoutR, stdoutW, err := os.Pipe()
	require.NoError(t, err)

	userNS := startUserNS(ctx, t)

	err = userNS.Exec(ctx, &cmd.Opts{Stdout: stdoutW}, []string{"sh", "-c", "echo out"})
	_ = stdoutW.Close()
	require.NoError(t, err)

	stdout, err := io.ReadAll(stdoutR)
	require.NoError(t, err)
	require.Equal(t, "out", strings.TrimSpace(string(stdout)))
}

func TestUserNS_ExecExitCode(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, nil, []string{"sh", "-c", "exit 42"})
	require.EqualError(t, err, `"sh" failed: exit status 42`)
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sh", "-c", "exit 42"}, ExitStatus: 42})
}

func requireExitErrors(t *testing.T, err error, expected ...*cmd.ExitError) {
	t.Helper()
	require.Equal(t, append([]*cmd.ExitError{}, expected...), requireExecError(t, err).ExitErrs())
}

// requireExecError checks that err itself is an ExecError, and not only something that wraps one.
func requireExecError(t *testing.T, err error) *cmd.ExecError {
	t.Helper()
	//nolint:errorlint // Intentional exact error assertion.
	execErr, ok := err.(*cmd.ExecError)
	require.True(t, ok, "expected an ExecError, got %T", err)

	return execErr
}

func TestExec_ExitErrors(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	first := []string{"sh", "-c", "exit 3"}
	last := []string{"sh", "-c", "cat; exit 4"}

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := env.Exec(ctx, nil, first, []string{"cat"}, last)
			require.EqualError(t, err, "\"sh\" failed: exit status 3\n\"sh\" failed: exit status 4")
			requireExitErrors(t, err, &cmd.ExitError{Command: first, ExitStatus: 3}, &cmd.ExitError{Command: last, ExitStatus: 4})

			err = env.Exec(ctx, nil, []string{"cat"}, last)
			requireExitErrors(t, err, &cmd.ExitError{Command: last, ExitStatus: 4})

			err = env.Exec(ctx, nil, []string{"sh", "-c", "kill -KILL $$"})
			requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sh", "-c", "kill -KILL $$"}, ExitStatus: -1})

			err = env.Exec(ctx, nil, []string{"/does/not/exist"})
			require.ErrorContains(t, err, `cannot start "/does/not/exist"`)
			requireExitErrors(t, err)
		})
	}
}

// Whatever goes wrong, a caller gets the same type with the same list everywhere.
func TestExec_EveryErrorIsAnExecError(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	const missing = "/does/not/exist"
	failingReader := readerFunc(func([]byte) (int, error) { return 0, errors.New("connection is lost") })
	failingWriter := writerFunc(func([]byte) (int, error) { return 0, errors.New("disk is full") })
	writeAndFail := func(w io.Writer) error {
		_, err := w.Write([]byte("data"))

		return errors.Join(err, errors.New("blob is missing"))
	}
	readAndFail := func(r io.Reader) error {
		return errors.Join(readAll(r), errors.New("disk is full"))
	}

	cases := map[string]struct {
		opts     *cmd.Opts
		canceled bool
		commands [][]string
		errs     []string
	}{
		"negative limit": {
			opts: &cmd.Opts{Walk: dir, WalkDepthLimit: -1},
			errs: []string{"invalid options: WalkDepthLimit -1 must be non-negative"},
		},
		"two inputs": {
			opts: &cmd.Opts{Walk: dir, FileIn: file},
			errs: []string{"invalid options: Walk, FileIn, Stdin, and StdinFunc are mutually exclusive"},
		},
		"two outputs": {
			opts: &cmd.Opts{FileOut: file, Stdout: os.Stdout},
			errs: []string{"invalid options: FileOut, Stdout, and StdoutFunc are mutually exclusive"},
		},
		"Quiet without a command": {
			opts: &cmd.Opts{Quiet: true},
			errs: []string{"invalid options: Dir, UID, GID, Umask, ClearEnv, Env, Quiet, and AfterStart require commands"},
		},
		"empty command": {commands: [][]string{{}}, errs: []string{"invalid command: must not be empty"}},
		"FileIn is missing": {
			opts:     &cmd.Opts{FileIn: missing},
			commands: [][]string{{"cat"}},
			errs:     []string{`cannot open "/does/not/exist": `},
		},
		"FileOut cannot be created": {
			opts:     &cmd.Opts{FileOut: missing + "/x"},
			commands: [][]string{{"cat"}},
			errs:     []string{`cannot create "/does/not/exist/x": `},
		},
		"canceled": {
			canceled: true,
			commands: [][]string{{"true"}},
			errs:     []string{`cannot start "true": context canceled`},
		},
		"command is missing": {commands: [][]string{{missing}}, errs: []string{`cannot start "/does/not/exist": `}},
		"one of three commands": {
			commands: [][]string{{"true"}, {"sh", "-c", "exit 3"}, {"true"}},
			errs:     []string{`"sh" failed: exit status 3`},
		},
		"two of three commands": {
			commands: [][]string{{"sh", "-c", "exit 3"}, {"cat"}, {"sh", "-c", "exit 4"}},
			errs:     []string{`"sh" failed: exit status 3`, `"sh" failed: exit status 4`},
		},
		"copy, FileIn is missing": {opts: &cmd.Opts{FileIn: missing}, errs: []string{`cannot open "/does/not/exist": `}},
		"copy, FileOut":           {opts: &cmd.Opts{FileOut: missing + "/x"}, errs: []string{`cannot create "/does/not/exist/x": `}},
		"copy, input fails":       {opts: &cmd.Opts{StdinFunc: writeAndFail}, errs: []string{"cannot write to stdin: blob is missing"}},
		"copy, input fails, FileOut": {
			opts: &cmd.Opts{StdinFunc: writeAndFail, FileOut: os.DevNull},
			errs: []string{"cannot write to stdin: blob is missing"},
		},
		"copy, output fails": {opts: &cmd.Opts{StdoutFunc: readAndFail}, errs: []string{"cannot read from stdout: disk is full"}},
		"copy, output fails, FileIn": {
			opts: &cmd.Opts{FileIn: file, StdoutFunc: readAndFail},
			errs: []string{"cannot read from stdout: disk is full"},
		},
		"copy, both fail": {
			opts: &cmd.Opts{StdinFunc: writeAndFail, StdoutFunc: readAndFail},
			errs: []string{"cannot write to stdin: blob is missing", "cannot read from stdout: disk is full"},
		},
		"copy, Walk fails": {
			opts: &cmd.Opts{Walk: missing, Stdout: io.Discard},
			errs: []string{"cannot write to stdin: cannot open root: "},
		},
		"everybody fails": {
			opts:     &cmd.Opts{StdinFunc: writeAndFail, StdoutFunc: readAndFail},
			commands: [][]string{{"sh", "-c", "cat; exit 3"}, {"sh", "-c", "cat; exit 4"}},
			errs: []string{
				"cannot write to stdin: blob is missing", `"sh" failed: exit status 3`, `"sh" failed: exit status 4`,
				"cannot read from stdout: disk is full",
			},
		},
		"reader and writer fail": {
			opts:     &cmd.Opts{Stdin: failingReader, Stdout: failingWriter},
			commands: [][]string{{"sh", "-c", "cat; echo; exit 3"}},
			errs: []string{
				"cannot write to stdin: connection is lost",
				`"sh" failed: exit status 3`,
				"cannot read from stdout: disk is full",
			},
		},
	}
	for name, env := range startEveryKind(ctx, t) {
		for caseName, test := range cases {
			t.Run(name+", "+caseName, func(t *testing.T) {
				t.Parallel()
				execCtx := ctx
				if test.canceled {
					execCtx = canceledCtx
				}
				var opts *cmd.Opts
				if test.opts != nil {
					optsCopy := *test.opts
					opts = &optsCopy
				}
				err := env.Exec(execCtx, opts, test.commands...)
				execErr := requireExecError(t, err)
				require.Len(t, execErr.Errs, len(test.errs), "%s", err)
				for i, failure := range execErr.Errs {
					require.True(t, strings.HasPrefix(failure.Error(), test.errs[i]), "%q must begin with %q", failure, test.errs[i])
					_, ok := errors.AsType[*cmd.ExitError](failure)
					require.Equal(t, strings.Contains(test.errs[i], "failed: exit status"), ok)
				}
			})
		}
	}
}

// Wrong options give the same error everywhere, and none of the caller's functions, readers, writers and commands has run by then.
func TestExec_WrongOptions(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	const (
		inputsErr   = "invalid options: Walk, FileIn, Stdin, and StdinFunc are mutually exclusive"
		outputsErr  = "invalid options: FileOut, Stdout, and StdoutFunc are mutually exclusive"
		commandsErr = "invalid options: Dir, UID, GID, Umask, ClearEnv, Env, Quiet, and AfterStart require commands"
		emptyErr    = "invalid command: must not be empty"
	)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			outFile, touched := filepath.Join(dir, "out"), filepath.Join(dir, "touched")
			var numRuns atomic.Int64
			type option func(*cmd.Opts)
			inputs := []option{
				func(o *cmd.Opts) { o.Walk = dir },
				func(o *cmd.Opts) { o.FileIn = os.DevNull },
				func(o *cmd.Opts) {
					o.Stdin = readerFunc(func([]byte) (int, error) {
						numRuns.Add(1)

						return 0, io.EOF
					})
				},
				func(o *cmd.Opts) {
					o.StdinFunc = func(io.Writer) error {
						numRuns.Add(1)

						return nil
					}
				},
			}
			outputs := []option{
				func(o *cmd.Opts) { o.FileOut = outFile },
				func(o *cmd.Opts) {
					o.Stdout = writerFunc(func(data []byte) (int, error) {
						numRuns.Add(1)

						return len(data), nil
					})
				},
				func(o *cmd.Opts) { o.Stdout = io.Discard },
				func(o *cmd.Opts) {
					o.StdoutFunc = func(io.Reader) error {
						numRuns.Add(1)

						return nil
					}
				},
			}
			needCommands := []option{
				func(o *cmd.Opts) { o.Dir = dir },
				func(o *cmd.Opts) { o.UID = new(0) },
				func(o *cmd.Opts) { o.GID = new(0) },
				func(o *cmd.Opts) { o.Umask = new(0) },
				func(o *cmd.Opts) { o.ClearEnv = true },
				func(o *cmd.Opts) { o.Env = []string{} },
				func(o *cmd.Opts) { o.Quiet = true },
				func(o *cmd.Opts) { o.AfterStart = func([]int) { numRuns.Add(1) } },
			}
			noOutput := func(*cmd.Opts) {}
			umask := func(o *cmd.Opts) { o.Umask = new(0o022) }
			touch := []string{"touch", touched}

			requireRefused := func(want string, commands [][]string, options ...option) {
				t.Helper()
				var opts cmd.Opts
				for _, set := range options {
					set(&opts)
				}
				err := env.Exec(ctx, &opts, commands...)
				require.EqualError(t, err, want)
				_ = requireExecError(t, err)
			}

			for i, input := range inputs {
				for _, output := range append(outputs, noOutput) {
					for _, need := range needCommands {
						requireRefused(commandsErr, nil, input, output, need)
					}
					for _, commands := range [][][]string{{{}}, {nil}, {touch, {}}, {{}, touch}, {{""}}, {touch, {""}}} {
						requireRefused(emptyErr, commands, input, output)
						requireRefused(emptyErr, commands, input, output, umask)
					}
					for _, id := range []int{-1, -5, 1<<32 - 1, 1 << 32} {
						idErr := fmt.Sprintf(" %d must be between 0 and 4294967294", id)
						setUID, setGID := func(o *cmd.Opts) { o.UID = &id }, func(o *cmd.Opts) { o.GID = &id }
						requireRefused("invalid options: UID"+idErr, [][]string{touch}, input, output, setUID)
						requireRefused("invalid options: UID"+idErr, [][]string{touch}, input, output, setUID, umask)
						requireRefused("invalid options: GID"+idErr, [][]string{touch}, input, output, setGID)
						requireRefused("invalid options: GID"+idErr, [][]string{touch}, input, output, setGID, umask)
					}
					for value, text := range map[int]string{-1: "-01", 0o1000: "01000"} {
						wrongUmask := func(o *cmd.Opts) { o.Umask = &value }
						umaskErr := "invalid options: Umask " + text + " must be between 0 and 0777"
						requireRefused(umaskErr, [][]string{touch}, input, output, wrongUmask)
					}
					for _, commands := range [][][]string{nil, {touch}} {
						limit := func(o *cmd.Opts) { o.WalkDepthLimit = -1 }
						requireRefused("invalid options: WalkDepthLimit -1 must be non-negative", commands, input, output, limit)
						for _, other := range inputs[i+1:] {
							requireRefused(inputsErr, commands, input, other, output)
						}
					}
				}
				for _, commands := range [][][]string{nil, {touch}} {
					for _, output := range outputs[1:] {
						requireRefused(outputsErr, commands, input, outputs[0], output)
					}
					for _, output := range outputs[1:3] {
						requireRefused(outputsErr, commands, input, output, outputs[3])
					}
				}
			}
			require.Zero(t, numRuns.Load())
			require.NoFileExists(t, outFile)
			require.NoFileExists(t, touched)

			err := env.Exec(ctx, nil, touch)
			require.NoError(t, err)
			require.FileExists(t, touched)
		})
	}
}

// The options belong to the caller, who can use them again, also for several commands at the same time.
func TestExec_SameOptionsAgain(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inFile, outFile := filepath.Join(t.TempDir(), "in"), filepath.Join(t.TempDir(), "out")
			require.NoError(t, os.WriteFile(inFile, []byte("content\n"), 0o644))
			write := func(w io.Writer) error {
				_, err := io.WriteString(w, "content\n")

				return err
			}
			var numReads atomic.Int64
			read := func(r io.Reader) error {
				data, err := io.ReadAll(r)
				if err != nil {
					return err
				}
				if string(data) != "content\n" {
					return fmt.Errorf("invalid content %q", data)
				}
				numReads.Add(1)

				return nil
			}
			cases := map[string]cmd.Opts{
				"FileIn":                {FileIn: inFile},
				"FileIn, FileOut":       {FileIn: inFile, FileOut: outFile},
				"FileIn, io.Discard":    {FileIn: inFile, Stdout: io.Discard},
				"FileIn, StdoutFunc":    {FileIn: inFile, StdoutFunc: read},
				"StdinFunc":             {StdinFunc: write},
				"StdinFunc, FileOut":    {StdinFunc: write, FileOut: outFile},
				"StdinFunc, io.Discard": {StdinFunc: write, Stdout: io.Discard},
				"StdinFunc, StdoutFunc": {StdinFunc: write, StdoutFunc: read},
			}
			for caseName, given := range cases {
				for commandName, commands := range map[string][][]string{"no command": nil, "cat": {{"cat"}}} {
					opts := given
					failures := make([]error, 8)
					var wg sync.WaitGroup
					for i := range failures {
						wg.Go(func() {
							for range 3 {
								failures[i] = errors.Join(failures[i], env.Exec(ctx, &opts, commands...))
							}
						})
					}
					wg.Wait()
					require.NoError(t, errors.Join(failures...), "%s, %s", caseName, commandName)
					require.Equal(t, given.FileIn, opts.FileIn)
					require.Equal(t, given.FileOut, opts.FileOut)
					require.Nil(t, opts.Stdin)
					require.Equal(t, given.Stdout, opts.Stdout)
				}
			}
			require.EqualValues(t, 2*2*8*3, numReads.Load())
			content, err := os.ReadFile(outFile)
			require.NoError(t, err)
			require.Equal(t, "content\n", string(content))
		})
	}
}

func TestExec_EmptyCommand(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "file")
			for _, commands := range [][][]string{{{}}, {nil}, {{"touch", file}, {}}, {{}, {"touch", file}}} {
				err := env.Exec(ctx, nil, commands...)
				require.EqualError(t, err, "invalid command: must not be empty")
				require.NoFileExists(t, file)
			}

			err := env.Exec(ctx, nil, []string{"touch", file})
			require.NoError(t, err)
			require.FileExists(t, file)
		})
	}
}

// Arguments, variables and file names are just bytes on Linux, so every environment has to pass them on as they are, and go on working.
func TestInvalidUTF8(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	const raw = "a\xffb"

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := pipelineOutput(ctx, env, nil, []string{"echo", raw})
			require.NoError(t, err)
			require.Equal(t, raw+"\n", string(out))

			out, err = pipelineOutput(ctx, env, &cmd.Opts{Env: []string{"X=" + raw}}, []string{"sh", "-c", `printf %s "$X"`})
			require.NoError(t, err)
			require.Equal(t, raw, string(out))

			command := []string{"sh", "-c", "exit 3", raw}
			err = env.Exec(ctx, nil, command)
			requireExitErrors(t, err, &cmd.ExitError{Command: command, ExitStatus: 3})

			dir := filepath.Join(t.TempDir(), raw)
			require.NoError(t, env.MakeDir(ctx, dir, 0o755, false))
			require.DirExists(t, dir)
			require.EqualError(t, env.MakeDir(ctx, dir, 0o755, false), "cannot make directory: mkdir "+dir+": file exists")
		})
	}
}

func TestPIDMountNS_StartStop(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	err = pmns.Stop(ctx)
	require.NoError(t, err)
}

func TestPIDMountNS_StopIdempotent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	err = pmns.Stop(ctx)
	require.NoError(t, err)
	err = pmns.Stop(ctx)
	require.NoError(t, err)
}

func TestPIDMountNS_Exec(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns.Stop(ctx) })

	out, err := pipelineOutput(ctx, pmns, nil, []string{"echo", "from-pidmountns"})
	require.NoError(t, err)
	require.Equal(t, "from-pidmountns", strings.TrimSpace(string(out)))
}

func TestPIDMountNS_IsPID1(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns.Stop(ctx) })

	out, err := pipelineOutput(ctx, pmns, nil, []string{"cat", "/proc/self/status"})
	require.NoError(t, err)
	require.Contains(t, string(out), "NSpid:")
}

func TestPIDMountNS_Nested3Levels(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns1, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns1.Stop(ctx) })

	out, err := pipelineOutput(ctx, pmns1, nil, []string{"echo", "level1"})
	require.NoError(t, err)
	require.Equal(t, "level1", strings.TrimSpace(string(out)))

	var pmns2 execenv.ExecEnv
	pmns2, err = pmns1.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns2.Stop(ctx) })

	out, err = pipelineOutput(ctx, pmns2, nil, []string{"echo", "level2"})
	require.NoError(t, err)
	require.Equal(t, "level2", strings.TrimSpace(string(out)))

	var pmns3 execenv.ExecEnv
	pmns3, err = pmns2.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns3.Stop(ctx) })

	out, err = pipelineOutput(ctx, pmns3, nil, []string{"echo", "level3"})
	require.NoError(t, err)
	require.Equal(t, "level3", strings.TrimSpace(string(out)))

	out, err = pipelineOutput(ctx, pmns3, nil, []string{"sh", "-c", "cat /proc/self/status | grep NSpid"})
	require.NoError(t, err)
	nspidFields := strings.Fields(strings.TrimSpace(string(out)))
	require.GreaterOrEqual(t, len(nspidFields), 4, "expected at least 4 NSpid fields at level 3")
}

func TestPIDMountNS_ReapCleanly(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	err = pmns.Exec(ctx, nil, []string{"echo", "done"})
	require.NoError(t, err)

	start := time.Now()
	err = pmns.Stop(ctx)
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second*5)
}

func TestPIDMountNS_ExecAfterStop(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	err = pmns.Stop(ctx)
	require.NoError(t, err)

	err = pmns.Exec(ctx, nil, []string{"echo", "should-fail"})
	require.Error(t, err)
}

func TestPIDMountNS_Nested3Levels_ReverseShutdown(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns1, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	var pmns2 execenv.ExecEnv
	pmns2, err = pmns1.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	var pmns3 execenv.ExecEnv
	pmns3, err = pmns2.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	err = pmns3.Exec(ctx, nil, []string{"true"})
	require.NoError(t, err)

	start := time.Now()
	err = pmns3.Stop(ctx)
	require.NoError(t, err)
	err = pmns2.Stop(ctx)
	require.NoError(t, err)
	err = pmns1.Stop(ctx)
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Second*10)
}

func TestPIDMountNS_StreamNested3Levels(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns1, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	var pmns2 execenv.ExecEnv
	pmns2, err = pmns1.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	var pmns3 execenv.ExecEnv
	pmns3, err = pmns2.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	stdoutR, stdoutW, err := os.Pipe()
	require.NoError(t, err)

	err = pmns3.Exec(ctx, &cmd.Opts{Stdout: stdoutW}, []string{"sh", "-c", "echo streamed_out"})
	_ = stdoutW.Close()
	require.NoError(t, err)

	out, err := pipelineOutput(ctx, pmns3, nil, []string{"echo", "capture_level3"})
	require.NoError(t, err)
	require.Equal(t, "capture_level3", strings.TrimSpace(string(out)))

	_ = pmns3.Stop(ctx)
	_ = pmns2.Stop(ctx)
	_ = pmns1.Stop(ctx)

	stdout, err := io.ReadAll(stdoutR)
	require.NoError(t, err)
	require.Equal(t, "streamed_out", strings.TrimSpace(string(stdout)))
}

func TestPIDMountNS_ConcurrentExec(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns.Stop(ctx) })

	const n = 3
	var wg sync.WaitGroup
	errs := make([]error, n)

	start := time.Now()
	for i := range n {
		wg.Go(func() {
			errs[i] = pmns.Exec(ctx, nil, []string{"sleep", "1"})
		})
	}
	wg.Wait()

	for i, e := range errs {
		require.NoError(t, e, "Exec %d failed", i)
	}
	require.Less(t, time.Since(start), time.Second*2)
}

func TestPIDMountNS_ZombieReaping(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns.Stop(ctx) })
	// Without a /proc of its own it would also see the zombies of every other program on this machine.
	require.NoError(t, pmns.Mount(ctx, "proc", "/proc", "proc", 0, ""))

	err = pmns.Exec(ctx, nil, []string{"sh", "-c", "sh -c 'sleep 0.1' &"})
	require.NoError(t, err)

	// Give the orphan time to finish and become a zombie before checking; then
	// poll until the runner has reaped it. Generous overall budget so the test
	// tolerates loaded systems where reaping is delayed past a fixed wait.
	time.Sleep(time.Millisecond * 200)

	const countZombies = "cat /proc/[0-9]*/status 2>/dev/null | grep -c '^State:.*Z' || true"
	require.Eventually(t, func() bool {
		out, inErr := pipelineOutput(ctx, pmns, nil, []string{"sh", "-c", countZombies})
		if inErr != nil {
			return false
		}

		return strings.TrimSpace(string(out)) == "0"
	}, time.Second*5, time.Millisecond*50, "expected zombies to be reaped")
}

func TestMountNS_StartStop(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	err = mns.Stop(ctx)
	require.NoError(t, err)
}

func TestMountNS_Exec(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mns.Stop(ctx) })

	out, err := pipelineOutput(ctx, mns, nil, []string{"echo", "from-mountns"})
	require.NoError(t, err)
	require.Equal(t, "from-mountns", strings.TrimSpace(string(out)))
}

func TestMountNS_NotPID1(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mns.Stop(ctx) })

	out, err := pipelineOutput(ctx, mns, nil, []string{"sh", "-c", "echo $$"})
	require.NoError(t, err)
	require.NotEqual(t, "1", strings.TrimSpace(string(out)))
}

func reexecAsRoot(t *testing.T, extraUnshareFlags ...string) bool {
	t.Helper()
	if os.Getuid() == 0 {
		return true
	}
	ctx := context.Background()
	args := append([]string{"--user", "--map-root-user"}, extraUnshareFlags...)
	args = append(args, "--", os.Args[0], "-test.run=^"+t.Name()+"$")
	coverDir := os.Getenv("GOCOVERDIR")
	if coverDir != "" && testing.CoverMode() != "" {
		args = append(args, "-test.coverprofile="+filepath.Join(coverDir, t.Name()+".out"))
	}

	unshare := exec.CommandContext(ctx, "unshare", args...) //nolint:gosec // test-only spawn of self with controlled args
	out, err := unshare.CombinedOutput()
	if err != nil {
		t.Fatalf("child process failed:\n%s", out)
	}

	return false
}

func startLocal(ctx context.Context, t *testing.T) execenv.ExecEnv {
	t.Helper()
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })

	return local
}

func TestLocal_Exec(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	out, err := pipelineOutput(ctx, d, nil, []string{"echo", "local"})
	require.NoError(t, err)
	require.Equal(t, "local", strings.TrimSpace(string(out)))
}

func TestLocal_SpawnPIDMount(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	pmns, err := d.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns.Stop(ctx) })

	out, err := pipelineOutput(ctx, pmns, nil, []string{"echo", "from-direct-pidmount"})
	require.NoError(t, err)
	require.Equal(t, "from-direct-pidmount", strings.TrimSpace(string(out)))
}

func TestLocal_SpawnMount(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	mns, err := d.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mns.Stop(ctx) })

	out, err := pipelineOutput(ctx, mns, nil, []string{"echo", "from-direct-mount"})
	require.NoError(t, err)
	require.Equal(t, "from-direct-mount", strings.TrimSpace(string(out)))
}

func TestUserNS_ExecWithDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{Dir: "/tmp"}, []string{"pwd"})
	require.NoError(t, err)
	require.Equal(t, "/tmp", strings.TrimSpace(string(out)))
}

func TestUserNS_ExecNonexistent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, nil, []string{"nonexistent_binary_xyz"})
	require.Error(t, err)
}

func TestUserNS_ExecLargeOutput(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, nil, []string{"sh", "-c", "dd if=/dev/zero bs=1024 count=100 2>/dev/null | base64"})
	require.NoError(t, err)
	require.Greater(t, len(out), 100000)
}

func TestPIDMountNS_MultipleSpawns(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	var namespaces [3]execenv.ExecEnv
	for i := range namespaces {
		ns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
		require.NoError(t, err)
		namespaces[i] = ns
	}

	for i, ns := range namespaces {
		out, err := pipelineOutput(ctx, ns, nil, []string{"echo", strings.Repeat("x", i+1)})
		require.NoError(t, err)
		require.Equal(t, strings.Repeat("x", i+1), strings.TrimSpace(string(out)))
	}

	for _, ns := range namespaces {
		err := ns.Stop(ctx)
		require.NoError(t, err)
	}
}

func TestPIDMountNS_ParentStopCascades(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	err = pmns.Exec(ctx, nil, []string{"true"})
	require.NoError(t, err)

	err = userNS.Stop(ctx)
	require.NoError(t, err)

	err = pmns.Exec(ctx, nil, []string{"true"})
	require.Error(t, err)
}

func TestMountNS_ExecExitCode(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mns.Stop(ctx) })

	err = mns.Exec(ctx, nil, []string{"sh", "-c", "exit 99"})
	requireExitErrors(t, err, &cmd.ExitError{Command: []string{"sh", "-c", "exit 99"}, ExitStatus: 99})
}

func TestMountNS_StopIdempotent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)

	err = mns.Stop(ctx)
	require.NoError(t, err)
	err = mns.Stop(ctx)
	require.NoError(t, err)
}

func TestLocal_StopIdempotent(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)

	d := startLocal(ctx, t)
	err := d.Stop(ctx)
	require.NoError(t, err)
	err = d.Stop(ctx)
	require.NoError(t, err)
}

func TestUserNS_MakeDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := filepath.Join(t.TempDir(), "testdir")
	err := userNS.MakeDir(ctx, dir, 0o755, false)
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestUserNS_MakeDir_AlreadyExists(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	err := userNS.MakeDir(ctx, dir, 0o755, false)
	require.Error(t, err)
}

func TestUserNS_MakeDir_Parents(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := filepath.Join(t.TempDir(), "a", "b", "c")
	err := userNS.MakeDir(ctx, dir, 0o755, true)
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestUserNS_MakeDir_Parents_AlreadyExists(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	err := userNS.MakeDir(ctx, dir, 0o755, true)
	require.NoError(t, err)
}

func TestUserNS_Remove_File(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	f := filepath.Join(t.TempDir(), "testfile")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	err = userNS.Remove(ctx, f, false, false)
	require.NoError(t, err)

	_, err = os.Stat(f)
	require.True(t, os.IsNotExist(err))
}

func TestUserNS_Mount_Tmpfs(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	defer func() { _ = mountNS.Stop(ctx) }()

	dir := filepath.Join(t.TempDir(), "mnt")
	err = mountNS.MakeDir(ctx, dir, 0o755, false)
	require.NoError(t, err)

	err = mountNS.Mount(ctx, "none", dir, "tmpfs", 0, "mode=0755")
	require.NoError(t, err)

	err = mountNS.Unmount(ctx, dir, false)
	require.NoError(t, err)
}

func TestUserNS_Mount_Bind_Readonly(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	defer func() { _ = mountNS.Stop(ctx) }()

	source := t.TempDir()
	err = os.WriteFile(filepath.Join(source, "file"), []byte("hello"), 0o644)
	require.NoError(t, err)

	target := filepath.Join(t.TempDir(), "mnt")
	err = mountNS.MakeDir(ctx, target, 0o755, false)
	require.NoError(t, err)

	err = mountNS.Mount(ctx, source, target, "", syscall.MS_BIND|syscall.MS_RDONLY, "")
	require.NoError(t, err)

	out, err := pipelineOutput(ctx, mountNS, nil, []string{"cat", filepath.Join(target, "file")})
	require.NoError(t, err)
	require.Equal(t, "hello", string(out))

	err = mountNS.Exec(ctx, &cmd.Opts{Quiet: true}, []string{"touch", filepath.Join(target, "newfile")})
	require.Error(t, err)

	err = mountNS.Unmount(ctx, target, false)
	require.NoError(t, err)
}

func TestUserNS_Mount_Bind_Readonly_PreservesFlags(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	defer func() { _ = mountNS.Stop(ctx) }()

	source := filepath.Join(t.TempDir(), "src")
	err = mountNS.MakeDir(ctx, source, 0o755, false)
	require.NoError(t, err)

	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV | syscall.MS_NOEXEC |
		syscall.MS_NOATIME | syscall.MS_NODIRATIME | syscall.MS_RELATIME)
	err = mountNS.Mount(ctx, "none", source, "tmpfs", flags, "")
	require.NoError(t, err)

	target := filepath.Join(t.TempDir(), "mnt")
	err = mountNS.MakeDir(ctx, target, 0o755, false)
	require.NoError(t, err)

	err = mountNS.Mount(ctx, source, target, "", syscall.MS_BIND|syscall.MS_RDONLY, "")
	require.NoError(t, err)

	err = mountNS.Unmount(ctx, target, false)
	require.NoError(t, err)
	err = mountNS.Unmount(ctx, source, false)
	require.NoError(t, err)
}

func TestSpawn_UnsupportedKind(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)
	for name, parent := range map[string]execenv.ExecEnv{"local": startLocal(ctx, t), "isolated": userNS} {
		for _, kind := range []execenv.SpawnKind{"", "other", "preexec"} {
			env, err := parent.Spawn(ctx, execenv.SpawnOpts{Kind: kind, Umask: new(-1)})
			require.EqualError(t, err, fmt.Sprintf("unsupported spawn kind %q", kind), name)
			require.Nil(t, env)
		}
	}

	env, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.EqualError(t, err, `cannot spawn child process: disallowed spawn kind "userns"`)
	require.Nil(t, env)
	err = userNS.Exec(ctx, nil, []string{"true"})
	require.NoError(t, err, "the runner process goes on")
}

// An environment lives until its Stop, whatever happens to the context that it was started with.
func TestSpawn_OutlivesItsContext(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	startCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	local, err := execenv.StartLocal(startCtx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	userNS, err := local.Spawn(startCtx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	mountNS, err := userNS.Spawn(startCtx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)

	cancel()
	// The processes would not end at once.
	for range 20 {
		for _, env := range []execenv.ExecEnv{userNS, mountNS} {
			err = env.Exec(ctx, nil, []string{"true"})
			require.NoError(t, err)
		}
		time.Sleep(time.Millisecond)
	}

	require.NoError(t, mountNS.Stop(ctx))
	require.NoError(t, userNS.Stop(ctx))
	require.NoError(t, local.Stop(ctx))
}

func TestSpawn_CanceledContext(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local := startLocal(ctx, t)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	_, err := local.Spawn(canceledCtx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.ErrorIs(t, err, context.Canceled)

	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	require.NoError(t, userNS.Stop(ctx))
}

// childPIDs returns the PIDs of all children of a process, also of those that have ended and wait to be reaped.
func childPIDs(parent string) []string {
	files, _ := filepath.Glob("/proc/[0-9]*/stat")
	var pids []string
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		// The name of the program is in parentheses and can contain anything. After it come the state and the PID of the parent.
		fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
		if len(fields) > 1 && fields[1] == parent {
			pids = append(pids, filepath.Base(filepath.Dir(f)))
		}
	}

	return pids
}

// Without an environment nobody can call Stop, so Spawn itself has to make sure that the runner process is gone.
//
//nolint:paralleltest,tparallel // silenceStderr mutates os.Stderr
func TestSpawn_FailureLeavesNoProcess(t *testing.T) {
	silenceStderr(t)
	ctx := testCtx(t)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	envs := startEveryKind(ctx, t)
	delete(envs, "local")

	for name, env := range envs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := pipelineOutput(ctx, env, nil, []string{"cut", "-d ", "-f4", "/proc/self/stat"})
			require.NoError(t, err)
			runner := strings.TrimSpace(string(out))
			before := childPIDs(runner)

			for _, spawnCtx := range []context.Context{ctx, canceledCtx} {
				// The runner process ends during its setup, because an empty directory has no /proc to mount on.
				//nolint:contextcheck // both contexts come from ctx
				_, err = env.Spawn(spawnCtx, execenv.SpawnOpts{
					Kind: execenv.SpawnKindContainer,
					Dir:  t.TempDir(),
				})
				require.ErrorContains(t, err, "cannot initialize runner")
				require.Equal(t, before, childPIDs(runner))
			}

			require.NoError(t, env.Exec(ctx, nil, []string{"true"}))
		})
	}
}

// Whoever starts a runner process waits for it from the start, so it never stays a zombie until somebody calls Stop.
func TestSpawn_EndedRunnerProcessIsReaped(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			kind := execenv.SpawnKindMountNS
			if name == "local" {
				kind = execenv.SpawnKindUserNS
			}
			nested, err := env.Spawn(ctx, execenv.SpawnOpts{Kind: kind})
			require.NoError(t, err)
			out, err := pipelineOutput(ctx, nested, nil, []string{"cut", "-d ", "-f4", "/proc/self/stat"})
			require.NoError(t, err)
			runner, err := strconv.Atoi(strings.TrimSpace(string(out)))
			require.NoError(t, err)

			require.NoError(t, syscall.Kill(runner, syscall.SIGKILL))
			require.Eventually(t, func() bool {
				_, inErr := os.Stat(fmt.Sprintf("/proc/%d", runner))

				return errors.Is(inErr, os.ErrNotExist)
			}, time.Second*20, time.Millisecond*5)

			require.ErrorContains(t, nested.Stop(ctx), "runner process failed: signal: killed")
			require.NoError(t, env.Exec(ctx, nil, []string{"true"}))
		})
	}
}

// Inside of a PID namespace two of them look for processes that have ended. Only the right one may reap a nested runner process,
// otherwise its exit status is lost and Stop reports an error that isn't one.
func TestPIDMountNS_StopOfNestedReportsNoFalseError(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	pidMountNS, err := startUserNS(ctx, t).Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pidMountNS.Stop(ctx) })

	for range 200 {
		nested, inErr := pidMountNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
		require.NoError(t, inErr)
		require.NoError(t, nested.Stop(ctx))
	}
}

// A runner process is an extension of gl. So a cancel has to do the same in all of these, with the same errors.
func startEveryKind(ctx context.Context, t *testing.T) map[string]execenv.ExecEnv {
	t.Helper()
	userNS := startUserNS(ctx, t)
	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })
	pidMountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pidMountNS.Stop(ctx) })

	return map[string]execenv.ExecEnv{
		"local":                   startLocal(ctx, t),
		"user namespace":          userNS,
		"mount namespace":         mountNS,
		"PID and mount namespace": pidMountNS,
	}
}

//nolint:gochecknoglobals // counter of newSleepTime, shared by all parallel tests
var numSleeps atomic.Int64

// newSleepTime returns a time to sleep that no other process on this machine sleeps for, so it identifies the command.
func newSleepTime() string {
	return fmt.Sprintf("1000.%d%04d", os.Getpid(), numSleeps.Add(1))
}

func isRunning(sleepTime string) bool {
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range files {
		cmdline, _ := os.ReadFile(f)
		if strings.HasPrefix(string(cmdline), "sleep\x00"+sleepTime) {
			return true
		}
	}

	return false
}

// startCommand runs a script with a context of its own, and returns once the script has got as far as its sleep.
func startCommand(ctx context.Context, t *testing.T, env execenv.ExecEnv, script, sleepTime string) (context.CancelFunc, <-chan error) {
	t.Helper()
	cmdCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		err := env.Exec(cmdCtx, nil, []string{"sh", "-c", script, sleepTime})
		done <- err
	}()
	require.Eventually(t, func() bool { return isRunning(sleepTime) }, time.Second*20, time.Millisecond*5)

	return cancel, done
}

func TestExec_Cancel(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sleepTime, otherSleepTime := newSleepTime(), newSleepTime()
			cancel, done := startCommand(ctx, t, env, `exec sleep "$0"`, sleepTime)
			otherCancel, otherDone := startCommand(ctx, t, env, `exec sleep "$0"`, otherSleepTime)

			cancel()
			require.EqualError(t, <-done, `"sh" failed: exit status -1`)
			require.False(t, isRunning(sleepTime), "the command must be gone when Exec returns")
			require.True(t, isRunning(otherSleepTime), "a command with another context must go on")

			otherCancel()
			require.EqualError(t, <-otherDone, `"sh" failed: exit status -1`)
			require.False(t, isRunning(otherSleepTime))
		})
	}
}

func TestExec_CancelCommandThatIgnoresSIGTERM(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sleepTime := newSleepTime()
			cancel, done := startCommand(ctx, t, env, `trap "" TERM; exec sleep "$0"`, sleepTime)

			cancel()
			require.EqualError(t, <-done, `"sh" failed: exit status -1`)
			require.False(t, isRunning(sleepTime))
		})
	}
}

func readAll(r io.Reader) error {
	_, err := io.Copy(io.Discard, r)

	return err
}

// A command that has to be killed takes its children with it. The function gets their output too, so Exec would wait for one that stays.
func TestExec_CancelKillsChildren(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmdCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			sleepTime := newSleepTime()
			done := make(chan error, 1)
			go func() {
				err := env.Exec(cmdCtx, &cmd.Opts{StdoutFunc: readAll}, []string{"sh", "-c", `trap "" TERM; sleep "$0"; :`, sleepTime})
				done <- err
			}()
			require.Eventually(t, func() bool { return isRunning(sleepTime) }, time.Second*20, time.Millisecond*5)

			cancel()
			select {
			case err := <-done:
				require.EqualError(t, err, `"sh" failed: exit status -1`)
			case <-time.After(time.Second * 20):
				t.Fatal("Exec waits for the child")
			}
			require.False(t, isRunning(sleepTime), "the child must be gone when Exec returns")
		})
	}
}

const (
	// cleanupScript needs a moment to clean up after a SIGTERM, and then it writes a file.
	cleanupScript = `trap "sleep 0.3; echo finished > \"$0\"; exit" TERM; echo ready > "$0.ready"; while :; do sleep 0.01; done 2>/dev/null`

	// exitScript exits with 0 after a SIGTERM. So after a cancel, waiting for it fails.
	exitScript = `trap "exit 0" TERM; echo ready > "$0.ready"; while :; do sleep 0.01; done 2>/dev/null`
)

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool { return fileExists(path) }, time.Second*20, time.Millisecond*5)
}

// A command that ends by itself is responsible for its children. So they get the time that they need, although Exec does not wait for them.
func TestExec_CancelLetsChildrenFinish(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmdCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			file := filepath.Join(t.TempDir(), "file")
			done := make(chan error, 1)
			go func() {
				err := env.Exec(cmdCtx, &cmd.Opts{FileOut: os.DevNull}, []string{"sh", "-c", `sh -c "$1" "$0"; :`, file, cleanupScript})
				done <- err
			}()
			awaitFile(t, file+".ready")

			cancel()
			require.EqualError(t, <-done, `"sh" failed: exit status -1`)
			awaitFile(t, file)
		})
	}
}

// If one command of a pipeline fails, Exec asks the others to end, and waits until they have done so.
func TestPipeline_FailureLetsCommandsFinish(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name+", a command cannot be started", func(t *testing.T) {
			t.Parallel()
			for range 50 {
				file := filepath.Join(t.TempDir(), "file")
				commands := slices.Concat([][]string{{"sh", "-c", cleanupScript, file}}, slices.Repeat([][]string{{"cat"}}, 20))
				err := env.Exec(ctx, nil, append(commands, []string{"/does/not/exist"})...)
				require.ErrorContains(t, err, `cannot start "/does/not/exist"`)

				// If the script was not that far yet, the SIGTERM has ended it at once.
				if fileExists(file + ".ready") {
					require.FileExists(t, file, "the script must have finished its cleanup when Exec returns")

					return
				}
			}
			t.Fatal("the script never started in time")
		})

		t.Run(name+", a command exits with 0 after a cancel", func(t *testing.T) {
			t.Parallel()
			cmdCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			file := filepath.Join(t.TempDir(), "file")
			done := make(chan error, 1)
			go func() {
				err := env.Exec(cmdCtx, nil, []string{"sh", "-c", exitScript, file + "_first"}, []string{"sh", "-c", cleanupScript, file})
				done <- err
			}()
			awaitFile(t, file+"_first.ready")
			awaitFile(t, file+".ready")

			cancel()
			// The second one exits with 0 or 143, that depends on what it does when the signal comes.
			require.ErrorContains(t, <-done, `cannot wait "sh": context canceled`)
			require.FileExists(t, file, "the script must have finished its cleanup when Exec returns")
		})
	}
}

// If a command cannot be started, another one can take its time to end. Nothing else may have to wait for that.
func TestPipeline_FailedStartHoldsNothingBack(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 50 {
				sleepTime := newSleepTime()
				first := []string{"sh", "-c", `trap "" TERM; sleep "$0"; :`, sleepTime}
				commands := slices.Concat([][]string{first}, slices.Repeat([][]string{{"cat"}}, 20))
				done := make(chan error, 1)
				go func() {
					err := env.Exec(ctx, nil, append(commands, []string{"/does/not/exist"})...)
					done <- err
				}()
				for len(done) == 0 && !isRunning(sleepTime) {
					time.Sleep(time.Millisecond * 5)
				}
				if len(done) > 0 {
					// The shell was not that far yet, so the SIGTERM has ended it at once.
					continue
				}

				err := env.Exec(ctx, nil, []string{"true"})
				require.NoError(t, err)
				require.Empty(t, done, "another command must not have to wait")
				require.ErrorContains(t, <-done, `cannot start "/does/not/exist"`)

				return
			}
			t.Fatal("the shell never started in time")
		})
	}
}

// If one command of a pipeline fails, the others have to end, and everything that they have started has to go as well.
func TestPipeline_FailureEndsChildren(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name+", a command cannot be started", func(t *testing.T) {
			t.Parallel()
			sleepTime := newSleepTime()
			// Until every cat has started, the shell has started its child.
			commands := slices.Concat([][]string{{"sh", "-c", `sleep "$0"; :`, sleepTime}}, slices.Repeat([][]string{{"cat"}}, 20))
			err := env.Exec(ctx, nil, append(commands, []string{"/does/not/exist"})...)
			require.ErrorContains(t, err, `cannot start "/does/not/exist"`)
			require.Eventually(t, func() bool { return !isRunning(sleepTime) }, time.Second*5, time.Millisecond*5)
		})

		t.Run(name+", a command exits with 0 after a cancel", func(t *testing.T) {
			t.Parallel()
			cmdCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			file := filepath.Join(t.TempDir(), "file")
			sleepTime := newSleepTime()
			done := make(chan error, 1)
			go func() {
				err := env.Exec(cmdCtx, &cmd.Opts{StdoutFunc: readAll},
					[]string{"sh", "-c", exitScript, file}, []string{"sh", "-c", `trap "" TERM; sleep "$0"; :`, sleepTime})
				done <- err
			}()
			awaitFile(t, file+".ready")
			require.Eventually(t, func() bool { return isRunning(sleepTime) }, time.Second*20, time.Millisecond*5)

			cancel()
			select {
			case err := <-done:
				require.EqualError(t, err, "cannot wait \"sh\": context canceled\n\"sh\" failed: exit status -1")
			case <-time.After(time.Second * 20):
				t.Fatal("Exec waits for the child")
			}
			require.False(t, isRunning(sleepTime), "the child must be gone when Exec returns")
		})
	}
}

// A child process inherits an ignored signal, and then for example the test suite of a package can fail.
func TestExec_NoIgnoredSignals(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	envs := startEveryKind(ctx, t)
	// Here it depends on how the tests were started.
	delete(envs, "local")

	for name, env := range envs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, err := pipelineOutput(ctx, env, nil, []string{"sed", "-n", `s/^SigIgn:\s*//p`, "/proc/self/status"})
			require.NoError(t, err)
			ignored, err := strconv.ParseUint(strings.TrimSpace(string(out)), 16, 64)
			require.NoError(t, err)
			for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
				require.Zero(t, ignored&(1<<(sig-1)), "a command must not ignore %s", sig)
			}
		})
	}
}

// Whatever runs in an environment must be over when its Stop returns.
func TestStop_EndsRunningCommand(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	kinds := map[string]execenv.SpawnKind{
		"user namespace":          execenv.SpawnKindUserNS,
		"mount namespace":         execenv.SpawnKindMountNS,
		"PID and mount namespace": execenv.SpawnKindPIDMountNS,
	}
	scripts := map[string]string{
		"command":                      `exec sleep "$0"`,
		"command that ignores SIGTERM": `trap "" TERM; exec sleep "$0"`,
	}

	for kindName, kind := range kinds {
		for scriptName, script := range scripts {
			t.Run(kindName+", "+scriptName, func(t *testing.T) {
				t.Parallel()
				env := startUserNS(ctx, t)
				if kind != execenv.SpawnKindUserNS {
					var err error
					env, err = env.Spawn(ctx, execenv.SpawnOpts{Kind: kind})
					require.NoError(t, err)
				}
				sleepTime := newSleepTime()
				_, done := startCommand(ctx, t, env, script, sleepTime)

				require.NoError(t, env.Stop(ctx))
				require.False(t, isRunning(sleepTime), "the command must be gone when Stop returns")
				require.Error(t, <-done)
			})
		}
	}
}

// If only an outer environment is stopped, the ones inside it must end as if they had been stopped first.
func TestStop_EndsNestedEnvironments(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for i, stopped := range []string{"local", "user namespace", "mount namespace"} {
		t.Run(stopped, func(t *testing.T) {
			t.Parallel()
			kinds := []execenv.SpawnKind{execenv.SpawnKindUserNS, execenv.SpawnKindMountNS, execenv.SpawnKindPIDMountNS}
			envs := make([]execenv.ExecEnv, 0, len(kinds)+1)
			envs = append(envs, startLocal(ctx, t))
			for _, kind := range kinds {
				env, err := envs[len(envs)-1].Spawn(ctx, execenv.SpawnOpts{Kind: kind})
				require.NoError(t, err)
				envs = append(envs, env)
			}

			type command struct {
				sleepTime string
				file      string
				done      <-chan error
			}
			endingEnvs := envs[max(i, 1):]
			commands := make([]command, 0, len(endingEnvs))
			for _, env := range endingEnvs {
				c := command{
					sleepTime: newSleepTime(),
					file:      filepath.Join(t.TempDir(), "file"),
				}
				_, c.done = startCommand(ctx, t, env, `trap "echo stopped > '`+c.file+`'; exit" TERM; sleep "$0" & wait`, c.sleepTime)
				commands = append(commands, c)
			}

			require.NoError(t, envs[i].Stop(ctx))
			for _, c := range commands {
				require.False(t, isRunning(c.sleepTime))
				require.FileExists(t, c.file, "the command must be asked to stop, not killed together with its namespace")
				require.Error(t, <-c.done)
			}

			require.Error(t, envs[len(envs)-1].Exec(ctx, nil, []string{"true"}))
		})
	}
}

const (
	envkPlayedGLDir        = "_GL_TEST_DIR"
	envkPlayedGLSleepTimes = "_GL_TEST_SLEEP_TIMES"
)

// playGL does the same as gl in a build. It runs commands in nested environments until a signal comes, and then it cleans up.
func playGL(t *testing.T) {
	t.Helper()
	ctx, stop := signal.NotifyContext(testCtx(t), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	cleanupCtx := context.WithoutCancel(ctx)

	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	rootfsDir := filepath.Join(os.Getenv(envkPlayedGLDir), "rootfs")
	require.NoError(t, userNS.MakeDir(ctx, rootfsDir, 0o755, false))
	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	pidMountNS, err := mountNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)

	sleepTimes := strings.Split(os.Getenv(envkPlayedGLSleepTimes), ",")
	var commands sync.WaitGroup
	for i, env := range []execenv.ExecEnv{userNS, pidMountNS} {
		commands.Go(func() {
			_ = env.Exec(ctx, nil, []string{"sleep", sleepTimes[i]})
		})
	}
	commands.Wait()
	require.Error(t, ctx.Err())

	require.NoError(t, pidMountNS.Stop(cleanupCtx))
	require.NoError(t, mountNS.Stop(cleanupCtx))
	require.NoError(t, userNS.Remove(cleanupCtx, rootfsDir, false, true))
	require.NoError(t, userNS.Stop(cleanupCtx))
	require.NoError(t, local.Stop(cleanupCtx))
}

// startSelf runs the current test once more, in a process and a process group of its own.
func startSelf(t *testing.T, env ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	t.Cleanup(cancel)

	testName, _, _ := strings.Cut(t.Name(), "/")
	self := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+testName+"$") //nolint:gosec // test-only spawn of self with controlled args
	self.Env = append(os.Environ(), env...)
	self.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	require.NoError(t, self.Start())

	return self
}

// startPlayedGL runs playGL in a process group of its own, and returns once both of its commands are running.
func startPlayedGL(t *testing.T) (*exec.Cmd, string, []string) {
	t.Helper()
	dir := t.TempDir()
	sleepTimes := []string{newSleepTime(), newSleepTime()}

	gl := startSelf(t, envkPlayedGLDir+"="+dir, envkPlayedGLSleepTimes+"="+strings.Join(sleepTimes, ","))
	for _, sleepTime := range sleepTimes {
		require.Eventually(t, func() bool { return isRunning(sleepTime) }, time.Second*20, time.Millisecond*5)
	}

	return gl, dir, sleepTimes
}

// A terminal, a shell or a service manager sends a signal not only to gl, but also to its runner processes.
func TestSignal_CleanupWorks(t *testing.T) {
	t.Parallel()
	if os.Getenv(envkPlayedGLDir) != "" {
		playGL(t)

		return
	}

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		for receiver, sign := range map[string]int{
			"gl":                1,
			"the process group": -1,
		} {
			t.Run(sig.String()+" to "+receiver, func(t *testing.T) {
				t.Parallel()
				gl, dir, sleepTimes := startPlayedGL(t)

				require.NoError(t, syscall.Kill(sign*gl.Process.Pid, sig))
				require.NoError(t, gl.Wait(), "a step of the cleanup has failed")
				require.NoDirExists(t, filepath.Join(dir, "rootfs"))
				for _, sleepTime := range sleepTimes {
					require.False(t, isRunning(sleepTime))
				}
			})
		}
	}
}

// Without gl nobody needs the commands any more, and only the lost connections are left to tell the runner processes.
func TestSignal_DeadGLLeavesNoCommand(t *testing.T) {
	t.Parallel()
	if os.Getenv(envkPlayedGLDir) != "" {
		playGL(t)

		return
	}

	for name, kill := range map[string]func(pid int) error{
		"SIGKILL to gl": func(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) },
		// This is what Ctrl-\ does.
		"SIGQUIT to the process group": func(pid int) error { return syscall.Kill(-pid, syscall.SIGQUIT) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gl, _, sleepTimes := startPlayedGL(t)

			require.NoError(t, kill(gl.Process.Pid))
			require.Error(t, gl.Wait())
			for _, sleepTime := range sleepTimes {
				require.Eventually(t, func() bool { return !isRunning(sleepTime) }, time.Second*20, time.Millisecond*5)
			}
		})
	}
}

// The functions use the context and the variables of the caller, so they must be over when Exec returns, also if it fails.
func TestExec_FailureWaitsForFunctions(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	type testCase struct {
		commands [][]string
		err      string
	}
	cases := map[string]testCase{
		"first command is missing": {
			commands: [][]string{{"/does/not/exist"}, {"cat"}},
			err:      `cannot start "/does/not/exist"`,
		},
		"second command is missing": {
			commands: [][]string{{"sleep", "1000"}, {"/does/not/exist"}},
			err:      `cannot start "/does/not/exist"`,
		},
		"command exits with 0 after a cancel": {
			commands: [][]string{{"sh", "-c", `trap "exit 0" TERM; echo ready; while :; do sleep 0.01; done 2>/dev/null`}},
			err:      `cannot wait "sh": context canceled`,
		},
	}

	for name, env := range startEveryKind(ctx, t) {
		for failure, test := range cases {
			t.Run(name+", "+failure, func(t *testing.T) {
				t.Parallel()
				cmdCtx, cancel := context.WithCancel(ctx)
				defer cancel()

				var numFinished atomic.Int32
				err := env.Exec(cmdCtx, &cmd.Opts{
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
				}, test.commands...)
				require.EqualValues(t, 2, numFinished.Load(), "both functions must be over when Exec returns")
				require.ErrorContains(t, err, test.err)
			})
		}
	}
}

// A copy without a command starts no process, so nothing that does may have to wait for it.
func TestExec_CopyHoldsNothingBack(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "file")
			finish := make(chan struct{})
			finishCopy := sync.OnceFunc(func() { close(finish) })
			defer finishCopy()

			copyDone := make(chan error, 1)
			go func() {
				err := env.Exec(ctx, &cmd.Opts{
					StdinFunc: func(w io.Writer) error {
						_, inErr := w.Write([]byte("begin"))
						if inErr != nil {
							return inErr
						}
						<-finish
						_, inErr = w.Write([]byte(" end"))

						return inErr
					},
					FileOut: file,
				})
				copyDone <- err
			}()
			require.Eventually(t, func() bool {
				content, err := os.ReadFile(file)

				return err == nil && string(content) == "begin"
			}, time.Second*20, time.Millisecond*5)

			othersDone := make(chan error, 1)
			go func() {
				othersDone <- func() error {
					err := env.Exec(ctx, nil, []string{"true"}, []string{"true"})
					if err != nil {
						return fmt.Errorf("cannot run commands: %w", err)
					}
					err = env.Exec(ctx, &cmd.Opts{Stdin: strings.NewReader("other"), FileOut: file + "_other"})
					if err != nil {
						return fmt.Errorf("cannot copy: %w", err)
					}
					if name == "local" {
						return nil
					}

					inner, err := env.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
					if err != nil {
						return err
					}

					return inner.Stop(ctx)
				}()
			}()
			select {
			case err := <-othersDone:
				require.NoError(t, err)
			case <-time.After(time.Second * 10):
				t.Fatal("something waits for the copy")
			}

			finishCopy()
			require.NoError(t, <-copyDone)
			content, err := os.ReadFile(file)
			require.NoError(t, err)
			require.Equal(t, "begin end", string(content))
		})
	}
}

// Opening a FIFO waits for its other end, and that can be a command in the same environment.
func TestExec_FIFOBetweenCommands(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		for _, option := range []string{"FileIn", "FileOut"} {
			t.Run(name+", "+option, func(t *testing.T) {
				t.Parallel()
				fifo := filepath.Join(t.TempDir(), "fifo")
				require.NoError(t, syscall.Mkfifo(fifo, 0o600))
				opts, command, otherCommand := &cmd.Opts{FileIn: fifo}, []string{"cat"}, []string{"sh", "-c", `echo content > "$0"`, fifo}
				if option == "FileOut" {
					opts, command, otherCommand = &cmd.Opts{FileOut: fifo}, []string{"echo", "content"}, []string{"cat", fifo}
				}

				type result struct {
					out []byte
					err error
				}
				results := make(chan result, 2)
				go func() {
					out, err := pipelineOutput(ctx, env, opts, command)
					results <- result{out: out, err: err}
				}()
				// Nothing shows from outside that the first one waits for the other end by now.
				time.Sleep(time.Millisecond * 200)
				go func() {
					out, err := pipelineOutput(ctx, env, nil, otherCommand)
					results <- result{out: out, err: err}
				}()

				var out string
				for range 2 {
					select {
					case r := <-results:
						require.NoError(t, r.err)
						out += string(r.out)
					case <-time.After(time.Second * 10):
						// Whoever waits goes on if both ends are open. They stay open, otherwise the environments could not be stopped.
						_, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
						require.NoError(t, err)
						t.Fatal("the commands wait for each other")
					}
				}
				require.Equal(t, "content\n", out)
			})
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("disk is full")
}

// Everybody says for themselves if they have succeeded, and Exec returns the errors of all who have not.
func TestPipeline_ReaderStopsEarly(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	dir := t.TempDir()
	for i := range 1000 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%0200d", i)), nil, 0o600))
	}
	write := func(w io.Writer) error {
		_, err := w.Write(make([]byte, 1000000))

		return err
	}
	const brokenPipe = "write |1: broken pipe"

	cases := map[string]struct {
		opts     cmd.Opts
		commands [][]string
		err      string
		exitErrs []*cmd.ExitError
	}{
		"function writes": {
			opts:     cmd.Opts{StdinFunc: write},
			commands: [][]string{{"head", "-c", "5"}},
			err:      "cannot write to stdin: " + brokenPipe,
		},
		"function writes and does not mind": {
			opts: cmd.Opts{StdinFunc: func(w io.Writer) error {
				err := write(w)
				if errors.Is(err, syscall.EPIPE) {
					return nil
				}

				return err
			}},
			commands: [][]string{{"head", "-c", "5"}},
		},
		"function writes, command fails": {
			opts:     cmd.Opts{StdinFunc: write},
			commands: [][]string{{"sh", "-c", "exit 3"}},
			err:      "cannot write to stdin: " + brokenPipe + "\n\"sh\" failed: exit status 3",
			exitErrs: []*cmd.ExitError{{Command: []string{"sh", "-c", "exit 3"}, ExitStatus: 3}},
		},
		"tree walk writes": {
			opts:     cmd.Opts{Walk: dir},
			commands: [][]string{{"head", "-c", "5"}},
			err:      "cannot write to stdin: cannot walk directory: cannot write path: " + brokenPipe,
		},
		"tree walk writes, command fails": {
			opts:     cmd.Opts{Walk: dir},
			commands: [][]string{{"sh", "-c", "exit 3"}},
			err:      "cannot write to stdin: cannot walk directory: cannot write path: " + brokenPipe + "\n\"sh\" failed: exit status 3",
			exitErrs: []*cmd.ExitError{{Command: []string{"sh", "-c", "exit 3"}, ExitStatus: 3}},
		},
		"gl copies a reader": {
			opts:     cmd.Opts{Stdin: bytes.NewReader(make([]byte, 1000000))},
			commands: [][]string{{"head", "-c", "5"}},
		},
		"command writes": {
			commands: [][]string{{"yes"}, {"head", "-n", "1"}},
			err:      `"yes" failed: exit status -1`,
			exitErrs: []*cmd.ExitError{{Command: []string{"yes"}, ExitStatus: -1}},
		},
		"command and function fail": {
			opts: cmd.Opts{StdoutFunc: func(r io.Reader) error {
				_ = readAll(r)

				return errors.New("disk is full")
			}},
			commands: [][]string{{"sh", "-c", "echo; exit 3"}},
			err:      "\"sh\" failed: exit status 3\ncannot read from stdout: disk is full",
			exitErrs: []*cmd.ExitError{{Command: []string{"sh", "-c", "echo; exit 3"}, ExitStatus: 3}},
		},
	}

	for name, env := range startEveryKind(ctx, t) {
		for caseName, test := range cases {
			t.Run(name+", "+caseName, func(t *testing.T) {
				t.Parallel()
				opts := test.opts
				if opts.Stdin != nil {
					opts.Stdin = bytes.NewReader(make([]byte, 1000000))
				}
				err := env.Exec(ctx, &opts, test.commands...)
				if test.err == "" {
					require.NoError(t, err)

					return
				}
				require.EqualError(t, err, test.err)
				requireExitErrors(t, err, test.exitErrs...)
			})
		}
	}
}

// Without a command, gl sometimes has to copy the data itself. Nobody knows about that copy, so it does not mind if the reader stops early.
func TestExec_ReaderStopsEarly(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, make([]byte, 1000000), 0o600))
	dir := t.TempDir()
	for i := range 1000 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%0200d", i)), nil, 0o600))
	}

	// Each one is more than fits into a pipe.
	inputs := map[string]func(*cmd.Opts){
		"FileIn": func(opts *cmd.Opts) { opts.FileIn = file },
		"Stdin":  func(opts *cmd.Opts) { opts.Stdin = bytes.NewReader(make([]byte, 1000000)) },
		"StdinFunc": func(opts *cmd.Opts) {
			opts.StdinFunc = func(w io.Writer) error {
				_, err := w.Write(make([]byte, 1000000))

				return err
			}
		},
		"Walk": func(opts *cmd.Opts) { opts.Walk = dir },
	}
	readers := map[string]struct {
		opts cmd.Opts
		err  string
	}{
		"function fails": {
			opts: cmd.Opts{StdoutFunc: func(io.Reader) error { return errors.New("disk is full") }},
			err:  "disk is full",
		},
		"function needs only the beginning": {
			opts: cmd.Opts{StdoutFunc: func(r io.Reader) error {
				_, err := io.ReadFull(r, make([]byte, 5))

				return err
			}},
		},
		"writer fails": {
			opts: cmd.Opts{Stdout: failingWriter{}},
			err:  "disk is full",
		},
	}

	for name, env := range startEveryKind(ctx, t) {
		for inputName, setInput := range inputs {
			for readerName, reader := range readers {
				t.Run(name+", "+inputName+", "+readerName, func(t *testing.T) {
					t.Parallel()
					opts := reader.opts
					setInput(&opts)
					err := env.Exec(ctx, &opts)
					functionWrites := inputName == "StdinFunc" || inputName == "Walk"
					if reader.err == "" && !functionWrites {
						require.NoError(t, err)

						return
					}
					require.ErrorContains(t, err, reader.err)
					switch {
					case !functionWrites:
						require.NotContains(t, err.Error(), "broken pipe")
					case reader.opts.StdoutFunc != nil:
						require.ErrorContains(t, err, "cannot write to stdin: ")
						require.ErrorContains(t, err, "broken pipe")
					}
				})
			}
		}
	}
}

// These are errors of the one who writes, so they have to be reported.
func TestExec_CopyFails(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, make([]byte, 1000000), 0o600))

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name+", nobody reads from a pipe of the caller", func(t *testing.T) {
			t.Parallel()
			r, w, err := os.Pipe()
			require.NoError(t, err)
			require.NoError(t, r.Close())
			defer func() { _ = w.Close() }()
			err = env.Exec(ctx, &cmd.Opts{FileIn: file, Stdout: w})
			require.ErrorContains(t, err, "broken pipe")
		})

		t.Run(name+", the file cannot be read", func(t *testing.T) {
			t.Parallel()
			err := env.Exec(ctx, &cmd.Opts{FileIn: t.TempDir(), StdoutFunc: readAll})
			require.ErrorContains(t, err, "is a directory")
		})
	}
}

// make sets O_APPEND on the stdout it has inherited from gl and leaves it set. The kernel doesn't copy into such a file.
func TestExec_AppendSetLater(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	inFile := filepath.Join(t.TempDir(), "input")
	require.NoError(t, os.WriteFile(inFile, []byte("copied\n"), 0o600))

	inputs := map[string]func(opts *cmd.Opts, r *os.File){
		"FileIn": func(opts *cmd.Opts, _ *os.File) { opts.FileIn = inFile },
		"Stdin":  func(opts *cmd.Opts, r *os.File) { opts.Stdin = r },
		"StdinFunc": func(opts *cmd.Opts, r *os.File) {
			opts.StdinFunc = func(w io.Writer) error {
				_, err := io.Copy(w, r)

				return err
			}
		},
	}
	noFlush := func() error { return nil }
	targets := map[string]func(w *os.File) (io.Writer, func() error){
		"file":          func(w *os.File) (io.Writer, func() error) { return w, noFlush },
		"embedded file": func(w *os.File) (io.Writer, func() error) { return embeddedFile{w}, noFlush },
		"bufio.Writer": func(w *os.File) (io.Writer, func() error) {
			bw := bufio.NewWriter(w)

			return bw, bw.Flush
		},
	}

	for name, env := range startEveryKind(ctx, t) {
		for inputName, setInput := range inputs {
			for targetName, wrap := range targets {
				for commandName, commands := range map[string][][]string{"no command": nil, "cat": {{"cat"}}} {
					t.Run(name+", "+inputName+", "+targetName+", "+commandName, func(t *testing.T) {
						t.Parallel()
						r, err := os.Open(inFile)
						require.NoError(t, err)
						defer func() { _ = r.Close() }()
						outFile := filepath.Join(t.TempDir(), "output")
						w, err := os.Create(outFile)
						require.NoError(t, err)
						defer func() { _ = w.Close() }()
						err = env.Exec(ctx, &cmd.Opts{Stdout: w}, []string{"echo", "before"})
						require.NoError(t, err)
						_, err = unix.FcntlInt(w.Fd(), unix.F_SETFL, unix.O_APPEND)
						require.NoError(t, err)

						stdout, flush := wrap(w)
						opts := &cmd.Opts{Stdout: stdout}
						setInput(opts, r)
						err = env.Exec(ctx, opts, commands...)
						require.NoError(t, err)
						require.NoError(t, flush())

						content, err := os.ReadFile(outFile)
						require.NoError(t, err)
						require.Equal(t, "before\ncopied\n", string(content))
					})
				}
			}
		}
	}
}

type embeddedFile struct {
	*os.File
}

type writerTo func(w io.Writer) (int64, error)

func (writerTo) Read([]byte) (int, error) {
	return 0, errors.New("WriteTo has to be used")
}

func (write writerTo) WriteTo(w io.Writer) (int64, error) {
	return write(w)
}

// gl copies a Stdin that is no file. Only the broken pipe of its own write may be ignored, never an error of the reader.
func TestExec_StdinReader(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, r.Close())
	_, otherPipeErr := w.WriteString("data")
	require.EqualError(t, otherPipeErr, "write |1: broken pipe")
	require.NoError(t, w.Close())
	failWith := func(readErr error) func() io.Reader {
		return func() io.Reader { return io.MultiReader(strings.NewReader("data"), iotest.ErrReader(readErr)) }
	}

	cases := map[string]struct {
		stdin   func() io.Reader
		command []string
		err     string
	}{
		"command stops reading": {
			stdin:   func() io.Reader { return struct{ io.Reader }{bytes.NewReader(make([]byte, 1000000))} },
			command: []string{"head", "-c", "5"},
		},
		"command stops reading, the reader wraps the error": {
			stdin: func() io.Reader {
				return writerTo(func(w io.Writer) (int64, error) {
					n, inErr := w.Write(make([]byte, 1000000))

					return int64(n), fmt.Errorf("cannot stream: %w", inErr)
				})
			},
			command: []string{"head", "-c", "5"},
		},
		"command stops reading, then the reader fails": {
			stdin: func() io.Reader {
				return writerTo(func(w io.Writer) (int64, error) {
					_, _ = w.Write(make([]byte, 1000000))

					return 0, errors.New("checksum is wrong")
				})
			},
			command: []string{"head", "-c", "5"},
			err:     "cannot write to stdin: checksum is wrong",
		},
		"connection of the reader breaks": {
			stdin:   failWith(&net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}),
			command: []string{"cat"},
			err:     "cannot write to stdin: write tcp: broken pipe",
		},
		"pipe of the reader breaks": {
			stdin:   failWith(otherPipeErr),
			command: []string{"cat"},
			err:     "cannot write to stdin: write |1: broken pipe",
		},
	}

	for name, env := range startEveryKind(ctx, t) {
		for caseName, test := range cases {
			t.Run(name+", "+caseName, func(t *testing.T) {
				t.Parallel()
				inErr := env.Exec(ctx, &cmd.Opts{Stdin: test.stdin()}, test.command)
				if test.err == "" {
					require.NoError(t, inErr)

					return
				}
				require.EqualError(t, inErr, test.err)
			})
		}
	}
}

type readerFunc func(data []byte) (int, error)

func (read readerFunc) Read(data []byte) (int, error) {
	return read(data)
}

type writerFunc func(data []byte) (int, error)

func (write writerFunc) Write(data []byte) (int, error) {
	return write(data)
}

// failures remembers who has failed and with what.
type failures struct {
	errsMtx sync.Mutex
	errs    []string
}

func (f *failures) fail(text string) error {
	f.errsMtx.Lock()
	defer f.errsMtx.Unlock()

	f.errs = append(f.errs, text)

	return errors.New(text)
}

// Whoever fails in Exec, the input, a command or the output, all of their errors have to come back, the same in every environment. This
// goes through all combinations, and everybody who fails is remembered.
func TestExec_AllErrorsComeBack(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file"), []byte("data"), 0o600))

	type part struct {
		set      func(opts *cmd.Opts, f *failures)
		commands [][]string
		errs     []string
		// A pattern for the error of somebody who only fails because another one has failed first.
		optional string
	}
	inputs := map[string]part{
		"no input": {},
		"FileIn":   {set: func(opts *cmd.Opts, _ *failures) { opts.FileIn = filepath.Join(dir, "file") }},
		"Stdin":    {set: func(opts *cmd.Opts, _ *failures) { opts.Stdin = strings.NewReader("data") }},
		"Stdin fails": {set: func(opts *cmd.Opts, f *failures) {
			opts.Stdin = io.MultiReader(strings.NewReader("data"), readerFunc(func([]byte) (int, error) {
				return 0, f.fail("connection is lost")
			}))
		}},
		"StdinFunc": {set: func(opts *cmd.Opts, f *failures) {
			opts.StdinFunc = func(w io.Writer) error {
				_, err := w.Write([]byte("data"))
				if err != nil {
					return f.fail(err.Error())
				}

				return nil
			}
		}},
		"StdinFunc fails": {set: func(opts *cmd.Opts, f *failures) {
			opts.StdinFunc = func(w io.Writer) error {
				_, err := w.Write([]byte("data"))
				if err != nil {
					return f.fail(err.Error())
				}

				return f.fail("blob is missing")
			}
		}},
		"Walk": {
			set:      func(opts *cmd.Opts, _ *failures) { opts.Walk = dir },
			optional: `cannot write to stdin: cannot walk directory: cannot write path: write \S+: broken pipe`,
		},
		"Walk fails": {
			set:  func(opts *cmd.Opts, _ *failures) { opts.Walk = "/does/not/exist" },
			errs: []string{"cannot write to stdin: cannot open root: open /does/not/exist: no such file or directory"},
		},
	}
	const cannotStart = `cannot start "/does/not/exist": fork/exec /does/not/exist: no such file or directory`
	commandLines := map[string]part{
		"no command": {},
		"cat":        {commands: [][]string{{"cat"}}},
		"command fails": {
			commands: [][]string{{"sh", "-c", "cat; exit 3"}},
			errs:     []string{`"sh" failed: exit status 3`},
		},
		"command is missing": {
			commands: [][]string{{"/does/not/exist"}},
			errs:     []string{cannotStart},
		},
		"both commands fail": {
			commands: [][]string{{"sh", "-c", "cat; exit 3"}, {"bash", "-c", "cat; exit 4"}},
			errs:     []string{`"sh" failed: exit status 3`, `"bash" failed: exit status 4`},
		},
		"second command is missing": {
			commands: [][]string{{"cat"}, {"/does/not/exist"}},
			errs:     []string{cannotStart},
			optional: `"cat" failed: exit status -1`,
		},
		"first command never ends, second one is missing": {
			commands: [][]string{{"sleep", "1000"}, {"/does/not/exist"}},
			errs:     []string{cannotStart, `"sleep" failed: exit status -1`},
		},
	}
	outputs := map[string]part{
		"no output": {},
		"FileOut":   {set: func(opts *cmd.Opts, _ *failures) { opts.FileOut = os.DevNull }},
		"Stdout":    {set: func(opts *cmd.Opts, _ *failures) { opts.Stdout = &bytes.Buffer{} }},
		"Stdout fails": {
			set: func(opts *cmd.Opts, f *failures) {
				opts.Stdout = writerFunc(func([]byte) (int, error) { return 0, f.fail("disk is full") })
			},
			optional: `"cat" failed: exit status -1`,
		},
		"StdoutFunc": {set: func(opts *cmd.Opts, f *failures) {
			opts.StdoutFunc = func(r io.Reader) error {
				err := readAll(r)
				if err != nil {
					return f.fail(err.Error())
				}

				return nil
			}
		}},
		"StdoutFunc fails": {set: func(opts *cmd.Opts, f *failures) {
			opts.StdoutFunc = func(r io.Reader) error {
				err := readAll(r)
				if err != nil {
					return f.fail(err.Error())
				}

				return f.fail("disk is full")
			}
		}},
	}

	for name, env := range startEveryKind(ctx, t) {
		for inputName, input := range inputs {
			for commandLineName, commandLine := range commandLines {
				for outputName, output := range outputs {
					t.Run(name+", "+inputName+", "+commandLineName+", "+outputName, func(t *testing.T) {
						t.Parallel()
						opts := &cmd.Opts{}
						var f failures
						for _, p := range []part{input, output} {
							if p.set != nil {
								p.set(opts, &f)
							}
						}
						err := env.Exec(ctx, opts, commandLine.commands...)

						failed := slices.Concat(input.errs, commandLine.errs, f.errs)
						if err == nil {
							require.Empty(t, failed)

							return
						}
						for _, text := range failed {
							require.ErrorContains(t, err, text)
						}
						for line := range strings.Lines(err.Error()) {
							line = strings.TrimSuffix(line, "\n")
							known := slices.ContainsFunc(failed, func(text string) bool { return strings.Contains(line, text) })
							for _, pattern := range []string{input.optional, commandLine.optional, output.optional} {
								known = known || pattern != "" && regexp.MustCompile("^"+pattern+"$").MatchString(line)
							}
							require.True(t, known, "nobody has failed with %q", line)
						}

						var failedCommands, exitErrs []string
						for line := range strings.Lines(err.Error()) {
							if strings.Contains(line, " failed: exit status ") {
								failedCommands = append(failedCommands, strings.TrimSuffix(line, "\n"))
							}
						}
						for _, failure := range requireExecError(t, err).Errs {
							require.NotContains(t, failure.Error(), "\n", "everybody has an error of their own")
							exitErr, ok := errors.AsType[*cmd.ExitError](failure)
							if ok {
								require.Contains(t, commandLine.commands, exitErr.Command)
								exitErrs = append(exitErrs, failure.Error())
							}
						}
						require.Equal(t, failedCommands, exitErrs)
					})
				}
			}
		}
	}
}

func TestExec_CanceledContext(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			file := filepath.Join(t.TempDir(), "file")
			err := env.Exec(canceledCtx, nil, []string{"touch", file})
			require.EqualError(t, err, `cannot start "touch": context canceled`)
			require.NoFileExists(t, file)

			err = env.Exec(ctx, nil, []string{"touch", file})
			require.NoError(t, err)
			require.FileExists(t, file)
		})
	}
}

// Nothing but a command looks at its context.
func TestFileOperations_CanceledContext(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "dir")
			file := filepath.Join(dir, "file")
			require.NoError(t, env.MakeDir(canceledCtx, dir, 0o755, false))
			tempDir, err := env.MakeTempDir(canceledCtx, dir, "temp_*")
			require.NoError(t, err)
			require.DirExists(t, tempDir)
			tempFile, err := env.MakeTempFile(canceledCtx, dir, "temp_*")
			require.NoError(t, err)
			require.FileExists(t, tempFile)
			require.NoError(t, env.Symlink(canceledCtx, "file", filepath.Join(dir, "link")))
			err = env.Exec(canceledCtx, &cmd.Opts{Stdin: strings.NewReader("content"), FileOut: file})
			require.NoError(t, err)
			require.NoError(t, env.EditFile(canceledCtx, file, func(r io.Reader, w io.Writer) error {
				content, inErr := io.ReadAll(r)
				if inErr != nil {
					return inErr
				}
				_, inErr = w.Write(append(content, " changed"...))

				return inErr
			}))
			require.NoError(t, env.ChangeMode(canceledCtx, file, 0o600))
			require.NoError(t, env.ChangeTimes(canceledCtx, dir, time.Unix(0, 0), true))
			require.NoError(t, env.CopyTree(canceledCtx, dir, dir+"_copy"))

			for _, path := range []string{filepath.Join(dir, "link"), filepath.Join(dir+"_copy", "link")} {
				content, inErr := os.ReadFile(path)
				require.NoError(t, inErr)
				require.Equal(t, "content changed", string(content))
			}

			require.NoError(t, env.Remove(canceledCtx, dir, false, true))
			require.NoDirExists(t, dir)
		})
	}
}

func TestEditFile_Cancel(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

			editCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			require.NoError(t, env.EditFile(editCtx, path, func(r io.Reader, w io.Writer) error {
				_, _ = io.ReadAll(r)
				cancel()
				time.Sleep(time.Millisecond * 50)
				_, inErr := w.Write([]byte("first"))

				return inErr
			}))
			require.NoFileExists(t, path+".tmp_edit")

			failedCtx, cancelFailed := context.WithCancel(ctx)
			defer cancelFailed()
			require.ErrorContains(t, env.EditFile(failedCtx, path, func(r io.Reader, _ io.Writer) error {
				_, _ = io.ReadAll(r)
				cancelFailed()

				return errors.New("boom")
			}), "boom")
			require.NoFileExists(t, path+".tmp_edit")

			require.NoError(t, env.EditFile(ctx, path, func(r io.Reader, w io.Writer) error {
				content, _ := io.ReadAll(r)
				_, inErr := w.Write(append(content, " second"...))

				return inErr
			}))
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "first second", string(content))
		})
	}
}

// The function decides how much of the file it reads, and only its own error counts. The large file doesn't fit into a pipe.
func TestEditFile_FunctionStopsReading(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		for _, size := range []int{100, 1000000} {
			for _, numRead := range []int{0, 5, size} {
				for _, funcErr := range []error{nil, errors.New("boom")} {
					t.Run(fmt.Sprintf("%s, %d of %d bytes, %v", name, numRead, size, funcErr), func(t *testing.T) {
						t.Parallel()
						path := filepath.Join(t.TempDir(), "file")
						original := bytes.Repeat([]byte("x"), size)
						require.NoError(t, os.WriteFile(path, original, 0o644))

						err := env.EditFile(ctx, path, func(r io.Reader, w io.Writer) error {
							_, inErr := io.ReadFull(r, make([]byte, numRead))
							if inErr != nil {
								return inErr
							}
							_, inErr = w.Write([]byte("changed"))
							if inErr != nil {
								return inErr
							}

							return funcErr
						})
						expected := []byte("changed")
						if funcErr == nil {
							require.NoError(t, err)
						} else {
							require.EqualError(t, err, "cannot edit: boom")
							expected = original
						}
						content, err := os.ReadFile(path)
						require.NoError(t, err)
						require.True(t, bytes.Equal(expected, content), "got %d bytes", len(content))
						require.NoFileExists(t, path+".tmp_edit")
					})
				}
			}
		}
	}
}

// A directory can be opened, but not read. A function that stops reading is fine, a file that can't be read is not.
func TestEditFile_ReadError(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "dir")
			require.NoError(t, os.Mkdir(path, 0o755))

			err := env.EditFile(ctx, path, func(r io.Reader, _ io.Writer) error {
				_, inErr := io.ReadAll(r)

				return inErr
			})
			require.ErrorContains(t, err, "read "+path+": is a directory")
			require.NoFileExists(t, path+".tmp_edit")
		})
	}
}

// Whoever has run and failed says so. If the request can't begin, the function has only run in an isolated environment.
func TestEditFile_AllErrorsComeBack(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	type testCase struct {
		needsMount bool
		prepare    func(t *testing.T, env execenv.ExecEnv, path string)
		err        string
	}
	cases := map[string]testCase{
		"file is missing": {
			prepare: func(*testing.T, execenv.ExecEnv, string) {},
			err:     "cannot open source: open PATH: no such file or directory",
		},
		"temporary file exists": {
			prepare: func(t *testing.T, _ execenv.ExecEnv, path string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))
				require.NoError(t, os.WriteFile(path+".tmp_edit", nil, 0o644))
			},
			err: "cannot create temporary file: open PATH.tmp_edit: file exists",
		},
		"disk is full": {
			needsMount: true,
			prepare: func(t *testing.T, env execenv.ExecEnv, path string) {
				t.Helper()
				require.NoError(t, env.Mount(ctx, "tmpfs", filepath.Dir(path), "tmpfs", 0, "size=65536"))
				t.Cleanup(func() { _ = env.Unmount(ctx, filepath.Dir(path), false) })
				err := env.Exec(ctx, &cmd.Opts{Stdin: strings.NewReader("original"), FileOut: path})
				require.NoError(t, err)
			},
			err: "cannot receive result: write PATH.tmp_edit: no space left on device",
		},
	}

	for name, env := range startEveryKind(ctx, t) {
		for failure, test := range cases {
			if test.needsMount && !strings.HasSuffix(name, "mount namespace") {
				continue
			}
			for reaction, react := range map[string]func(writeErr error) error{
				"returns its broken pipe":       func(writeErr error) error { return writeErr },
				"ignores its broken pipe":       func(error) error { return nil },
				"fails for a reason of its own": func(error) error { return errors.New("boom") },
			} {
				t.Run(name+", "+failure+", function "+reaction, func(t *testing.T) {
					t.Parallel()
					path := filepath.Join(t.TempDir(), "file")
					test.prepare(t, env, path)

					var funcErr error
					err := env.EditFile(ctx, path, func(_ io.Reader, w io.Writer) error {
						var writeErr error
						for writeErr == nil {
							_, writeErr = w.Write(make([]byte, 10000))
						}
						funcErr = react(writeErr)

						return funcErr
					})
					expected := strings.ReplaceAll(test.err, "PATH", path)
					if funcErr != nil {
						require.ErrorIs(t, err, funcErr)
						expected += "\ncannot edit: " + funcErr.Error()
					}
					require.EqualError(t, err, expected)
				})
			}
		}
	}
}

// A file can't be renamed over a directory. Without that directory, the next edit has to work again.
func TestEditFile_RenameFails(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "file")
			require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

			err := env.EditFile(ctx, path, func(r io.Reader, _ io.Writer) error {
				_, inErr := io.ReadAll(r)

				return errors.Join(inErr, os.Remove(path), os.Mkdir(path, 0o755))
			})
			require.EqualError(t, err, fmt.Sprintf("cannot rename temporary file: rename %[1]s.tmp_edit %[1]s: file exists", path))
			require.NoFileExists(t, path+".tmp_edit")

			require.NoError(t, os.Remove(path))
			require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))
			require.NoError(t, env.EditFile(ctx, path, func(_ io.Reader, w io.Writer) error {
				_, inErr := w.Write([]byte("changed"))

				return inErr
			}))
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "changed", string(content))
		})
	}
}

// The function replaces the directory with a file, so neither the rename nor the deletion can work.
func TestEditFile_RenameAndDeletionFail(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "dir")
			path := filepath.Join(dir, "file")
			require.NoError(t, os.Mkdir(dir, 0o755))
			require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

			err := env.EditFile(ctx, path, func(r io.Reader, _ io.Writer) error {
				_, inErr := io.ReadAll(r)

				return errors.Join(inErr, os.Rename(dir, dir+"2"), os.WriteFile(dir, nil, 0o644))
			})
			require.EqualError(t, err, fmt.Sprintf("cannot rename temporary file: rename %[1]s.tmp_edit %[1]s: not a directory\n"+
				"cannot remove temporary file: remove %[1]s.tmp_edit: not a directory", path))
		})
	}
}

// If gl dies, its ends of the pipes get closed as if the function were done. What it has written so far must not become the file.
func TestEditFile_DeadGL(t *testing.T) {
	t.Parallel()
	if os.Getenv(envkPlayedGLDir) != "" {
		ctx := testCtx(t)
		path := filepath.Join(os.Getenv(envkPlayedGLDir), "file")
		_ = startUserNS(ctx, t).EditFile(ctx, path, func(_ io.Reader, w io.Writer) error {
			_, _ = w.Write([]byte("only a part"))
			//nolint:gosec // the path comes from the test itself
			_ = os.WriteFile(path+".written", nil, 0o644)
			time.Sleep(time.Minute)

			return nil
		})

		return
	}

	for _, size := range []int{100, 1000000} {
		t.Run(strconv.Itoa(size)+" bytes", func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "file")
			original := bytes.Repeat([]byte("x"), size)
			require.NoError(t, os.WriteFile(path, original, 0o644))

			gl := startSelf(t, envkPlayedGLDir+"="+filepath.Dir(path))
			awaitFile(t, path+".written")
			awaitFile(t, path+".tmp_edit")
			require.NoError(t, syscall.Kill(gl.Process.Pid, syscall.SIGKILL))
			require.Error(t, gl.Wait())

			require.Eventually(t, func() bool { return !fileExists(path + ".tmp_edit") }, time.Second*20, time.Millisecond*5)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.True(t, bytes.Equal(original, content), "got %d bytes", len(content))
		})
	}
}

func TestUserNS_Unmount_Recursive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	defer func() { _ = mountNS.Stop(ctx) }()

	base := filepath.Join(t.TempDir(), "base")
	err = mountNS.MakeDir(ctx, base, 0o755, false)
	require.NoError(t, err)

	err = mountNS.Mount(ctx, "none", base, "tmpfs", 0, "")
	require.NoError(t, err)

	sub := filepath.Join(base, "sub")
	err = mountNS.MakeDir(ctx, sub, 0o755, false)
	require.NoError(t, err)

	err = mountNS.Mount(ctx, "none", sub, "tmpfs", 0, "")
	require.NoError(t, err)

	err = mountNS.Unmount(ctx, base, true)
	require.NoError(t, err)
}

func TestUserNS_ChangeTimes(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "file"), []byte("hello"), 0o644)
	require.NoError(t, err)

	epoch := time.Unix(0, 0)
	err = userNS.ChangeTimes(ctx, dir, epoch, true)
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(dir, "file"))
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(epoch))

	info, err = os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(epoch))
}

func TestUserNS_ChangeTimes_NonRecursive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	f := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	epoch := time.Unix(0, 0)
	err = userNS.ChangeTimes(ctx, f, epoch, false)
	require.NoError(t, err)

	info, err := os.Stat(f)
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(epoch))
}

func TestUserNS_ChangeTimes_Symlink(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	err := os.Symlink("/nonexistent/target", filepath.Join(dir, "link"))
	require.NoError(t, err)

	epoch := time.Unix(0, 0)
	err = userNS.ChangeTimes(ctx, dir, epoch, true)
	require.NoError(t, err)

	info, err := os.Lstat(filepath.Join(dir, "link"))
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(epoch))
}

func TestUserNS_ChangeTimes_Nanoseconds(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	f := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	ts := time.Unix(1000, 123456789)
	err = userNS.ChangeTimes(ctx, f, ts, false)
	require.NoError(t, err)

	info, err := os.Stat(f)
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(ts))
}

func TestUserNS_ChangeMode(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	f := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(f, []byte("#!/bin/sh"), 0o644)
	require.NoError(t, err)

	err = userNS.ChangeMode(ctx, f, 0o700)
	require.NoError(t, err)

	info, err := os.Stat(f)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestUserNS_CopyTree(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")

	err := os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(src, "sub", "file"), []byte("content"), 0o755) //nolint:gosec // verifying mode preservation
	require.NoError(t, err)
	err = os.Symlink("file", filepath.Join(src, "sub", "link"))
	require.NoError(t, err)

	err = userNS.CopyTree(ctx, src, dst)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dst, "sub", "file"))
	require.NoError(t, err)
	require.Equal(t, []byte("content"), content)

	info, err := os.Stat(filepath.Join(dst, "sub", "file"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())

	linkTarget, err := os.Readlink(filepath.Join(dst, "sub", "link"))
	require.NoError(t, err)
	require.Equal(t, "file", linkTarget)
}

func TestUserNS_EditFile_Commit(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

	err := userNS.EditFile(ctx, path, func(r io.Reader, w io.Writer) error {
		buf, readErr := io.ReadAll(r)
		if readErr != nil {
			return readErr
		}
		_, writeErr := w.Write([]byte("transformed:" + string(buf)))

		return writeErr
	})
	require.NoError(t, err)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("transformed:original"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestUserNS_EditFile_DiscardsOnTransformError(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

	sentinel := errors.New("transform failed")
	err := userNS.EditFile(ctx, path, func(r io.Reader, _ io.Writer) error {
		_, _ = io.ReadAll(r)

		return sentinel
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "transform failed")

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("original"), content, "target must be unchanged when transform errors")

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err), "tmp file must be discarded when transform errors")
}

func TestUserNS_EditFile_MissingSource(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.EditFile(ctx, filepath.Join(t.TempDir(), "nope"), func(r io.Reader, w io.Writer) error {
		_, _ = io.ReadAll(r)
		_, _ = w.Write([]byte("would-not-matter"))

		return nil
	})
	require.Error(t, err)
}

// TestUserNS_EditFile_ConcurrentFDOwnership stresses invoke's FD-ownership discipline:
// EditFile hands invoke SCM_RIGHTS pipe FDs that invoke must close exactly once, and
// only those it owns. Many concurrent EditFile calls run alongside each other's runner
// fork/execs, so any regression that double-closes or closes a not-owned FD corrupts a
// concurrent operation's runtime FD (surfacing as a spurious error), rather than staying
// a rare shuffle-only flake. A correct implementation completes every edit.
func TestUserNS_EditFile_ConcurrentFDOwnership(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	const workers = 8
	const perWorker = 12

	var wg sync.WaitGroup
	errs := make([]error, workers)
	for w := range workers {
		wg.Go(func() {
			for i := range perWorker {
				path := filepath.Join(t.TempDir(), "target")
				setupErr := os.WriteFile(path, []byte("original"), 0o644)
				if setupErr != nil {
					errs[w] = setupErr

					return
				}

				editErr := userNS.EditFile(ctx, path, func(r io.Reader, out io.Writer) error {
					buf, readErr := io.ReadAll(r)
					if readErr != nil {
						return readErr
					}
					_, writeErr := out.Write(buf)

					return writeErr
				})
				if editErr != nil {
					errs[w] = fmt.Errorf("worker %d iteration %d: %w", w, i, editErr)

					return
				}
			}
		})
	}
	wg.Wait()

	for _, err := range errs {
		require.NoError(t, err)
	}
}

func TestLocal_EditFile_Commit(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

	err := d.EditFile(ctx, path, func(r io.Reader, w io.Writer) error {
		buf, readErr := io.ReadAll(r)
		if readErr != nil {
			return readErr
		}
		_, writeErr := w.Write([]byte("transformed:" + string(buf)))

		return writeErr
	})
	require.NoError(t, err)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("transformed:original"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestLocal_EditFile_DiscardsOnTransformError(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	path := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(path, []byte("original"), 0o644))

	sentinel := errors.New("transform failed")
	err := d.EditFile(ctx, path, func(r io.Reader, _ io.Writer) error {
		_, _ = io.ReadAll(r)

		return sentinel
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "transform failed")

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, []byte("original"), content)

	_, err = os.Stat(path + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestLocal_EditFile_MissingSource(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	err := d.EditFile(ctx, filepath.Join(t.TempDir(), "nope"), func(io.Reader, io.Writer) error {
		return nil
	})
	require.Error(t, err)
}

func TestUserNS_Remove_EmptyDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := filepath.Join(t.TempDir(), "emptydir")
	err := os.Mkdir(dir, 0o755)
	require.NoError(t, err)

	err = userNS.Remove(ctx, dir, false, false)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err))
}

func TestUserNS_Remove_NonExistent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Remove(ctx, filepath.Join(t.TempDir(), "nonexistent"), false, false)
	require.Error(t, err)
}

func TestUserNS_Remove_AllowMissing(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Remove(ctx, filepath.Join(t.TempDir(), "nonexistent"), true, false)
	require.NoError(t, err)
}

func TestLocal_Remove_AllowMissing(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	err := d.Remove(ctx, filepath.Join(t.TempDir(), "nonexistent"), true, false)
	require.NoError(t, err)
}

func TestLocal_MakeDir(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := filepath.Join(t.TempDir(), "testdir")
	err := d.MakeDir(ctx, dir, 0o755, false)
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestLocal_Remove(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t) {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	f := filepath.Join(t.TempDir(), "testfile")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	err = d.Remove(ctx, f, false, false)
	require.NoError(t, err)

	_, err = os.Stat(f)
	require.True(t, os.IsNotExist(err))
}

// Giving no output is the same as io.Discard. The last command writes into /dev/null itself, so nobody waits for a child that keeps it
// open. Without a command, the whole input still gets read.
func TestExec_DroppedOutput(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		for outputName, given := range map[string]*cmd.Opts{"no options": nil, "no output": {}, "io.Discard": {Stdout: io.Discard}} {
			t.Run(name+", "+outputName, func(t *testing.T) {
				t.Parallel()
				file := filepath.Join(t.TempDir(), "stdout")
				start := time.Now()
				err := env.Exec(ctx, given,
					[]string{"echo"}, []string{"sh", "-c", `sleep 5 2>/dev/null & readlink /proc/self/fd/3 3>&1 >"$0"`, file})
				require.NoError(t, err)
				require.Less(t, time.Since(start), time.Second*3)
				target, err := os.ReadFile(file)
				require.NoError(t, err)
				require.Equal(t, "/dev/null\n", string(target))

				if given == nil {
					return
				}

				const size = 1 << 20
				var n int
				opts := *given
				opts.StdinFunc = func(w io.Writer) error {
					var inErr error
					n, inErr = w.Write(make([]byte, size))

					return inErr
				}
				require.NoError(t, env.Exec(ctx, &opts))
				require.Equal(t, size, n)

				reader := bytes.NewReader(make([]byte, size))
				opts = *given
				opts.Stdin = reader
				require.NoError(t, env.Exec(ctx, &opts))
				require.Zero(t, reader.Len())

				opts = *given
				opts.FileIn = "/proc/self/status"
				require.NoError(t, env.Exec(ctx, &opts))

				opts = *given
				opts.Walk = "/proc/self/fdinfo"
				require.NoError(t, env.Exec(ctx, &opts))

				opts.Walk = "/does/not/exist"
				require.ErrorContains(t, env.Exec(ctx, &opts), "cannot write to stdin: cannot open root: ")
			})
		}
	}
}

// The command writes its stderr into /dev/null itself, so nobody waits for a child that keeps it open.
func TestExec_Quiet(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const script = "sleep 5 >/dev/null & readlink /proc/self/fd/2"
			var out bytes.Buffer
			start := time.Now()
			err := env.Exec(ctx, &cmd.Opts{Stdout: &out, Quiet: true}, []string{"sh", "-c", script})
			require.NoError(t, err)
			require.Less(t, time.Since(start), time.Second*3)
			require.Equal(t, "/dev/null\n", out.String())
		})
	}
}

func TestUserNS_Exec_StdoutWriter(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	var buf bytes.Buffer
	err := userNS.Exec(ctx, &cmd.Opts{Stdout: &buf}, []string{"echo", "hello"})
	require.NoError(t, err)
	require.Equal(t, "hello\n", buf.String())
}

func TestUserNS_Exec_StdinReader(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{Stdin: strings.NewReader("hello from stdin\n")}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "hello from stdin\n", string(out))
}

func TestUserNS_Exec_StdinFile(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	tmpFile := filepath.Join(t.TempDir(), "input")
	err := os.WriteFile(tmpFile, []byte("file content\n"), 0o644)
	require.NoError(t, err)

	f, err := os.Open(tmpFile)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{Stdin: f}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "file content\n", string(out))
}

func TestUserNS_Exec_Quiet(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{Quiet: true}, []string{"sh", "-c", "echo stderr >&2"})
	require.NoError(t, err)
}

func TestUserNS_Exec_Env_Append(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		Env: []string{"GL_TEST_VAR=appended"},
	}, []string{"sh", "-c", "echo home=$HOME var=$GL_TEST_VAR"})
	require.NoError(t, err)
	require.Contains(t, string(out), os.Getenv("HOME"))
	require.Contains(t, string(out), "var=appended")
}

func TestUserNS_Exec_Env_Replace(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		ClearEnv: true,
		Env:      []string{"GL_TEST_VAR=replaced"},
	}, []string{"sh", "-c", "echo home=$HOME var=$GL_TEST_VAR"})
	require.NoError(t, err)
	require.Equal(t, "home= var=replaced", strings.TrimSpace(string(out)))
}

func TestUserNS_Pipeline(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, nil, []string{"echo", "hello world"}, []string{"tr", " ", "\n"})
	require.NoError(t, err)
	require.Equal(t, "hello\nworld\n", string(out))
}

func TestLocal_MakeDir_NoRoot(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := filepath.Join(t.TempDir(), "testdir")
	err := d.MakeDir(ctx, dir, 0o755, false)
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestLocal_MakeDir_AlreadyExists(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := t.TempDir()
	err := d.MakeDir(ctx, dir, 0o755, false)
	require.Error(t, err)
}

func TestLocal_MakeDir_Parents(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := filepath.Join(t.TempDir(), "a", "b", "c")
	err := d.MakeDir(ctx, dir, 0o755, true)
	require.NoError(t, err)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestLocal_MakeDir_Parents_AlreadyExists(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := t.TempDir()
	err := d.MakeDir(ctx, dir, 0o755, true)
	require.NoError(t, err)
}

func TestLocal_Remove_NoRoot(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	f := filepath.Join(t.TempDir(), "testfile")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	err = d.Remove(ctx, f, false, false)
	require.NoError(t, err)

	_, err = os.Stat(f)
	require.True(t, os.IsNotExist(err))
}

func TestLocal_Remove_Recursive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o644)
	require.NoError(t, err)

	err = d.Remove(ctx, dir, false, true)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err))
}

func TestLocal_Remove_NonExistent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	err := d.Remove(ctx, filepath.Join(t.TempDir(), "nope"), false, false)
	require.Error(t, err)
}

func TestUserNS_MakeDir_InvalidPath(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.MakeDir(ctx, "/nonexistent/parent/dir", 0o755, false)
	require.Error(t, err)
}

func TestUserNS_Remove_Recursive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := filepath.Join(t.TempDir(), "mydir")
	err := userNS.MakeDir(ctx, dir, 0o755, false)
	require.NoError(t, err)

	f := filepath.Join(dir, "file")
	err = os.WriteFile(f, []byte("x"), 0o644)
	require.NoError(t, err)

	err = userNS.Remove(ctx, dir, false, true)
	require.NoError(t, err)

	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err))
}

func TestUserNS_ChangeOwner(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	f := filepath.Join(t.TempDir(), "testfile")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	err = userNS.ChangeOwner(ctx, f, 1000, 1000, false)
	require.NoError(t, err)
}

func TestUserNS_ChangeOwner_Recursive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := filepath.Join(t.TempDir(), "mydir")
	err := os.Mkdir(dir, 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "file1"), []byte("a"), 0o644)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "file2"), []byte("b"), 0o644)
	require.NoError(t, err)

	err = userNS.ChangeOwner(ctx, dir, 1000, 1000, true)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = userNS.Remove(ctx, dir, false, true)
	})
}

func TestUserNS_ChangeOwner_NonExistent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.ChangeOwner(ctx, filepath.Join(t.TempDir(), "nonexistent"), 1000, 1000, false)
	require.Error(t, err)
}

func TestUserNS_ChangeOwner_SymlinkSafety(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	tmp := t.TempDir()
	targetFile := filepath.Join(tmp, "outside")
	err := os.WriteFile(targetFile, []byte("secret"), 0o644)
	require.NoError(t, err)

	dir := filepath.Join(tmp, "root")
	err = os.Mkdir(dir, 0o755)
	require.NoError(t, err)

	err = os.WriteFile(filepath.Join(dir, "inside"), []byte("data"), 0o644)
	require.NoError(t, err)

	err = os.Symlink(targetFile, filepath.Join(dir, "escape"))
	require.NoError(t, err)

	beforeInfo, err := os.Lstat(targetFile)
	require.NoError(t, err)

	err = userNS.ChangeOwner(ctx, dir, 1000, 1000, true)
	require.NoError(t, err)

	afterInfo, err := os.Lstat(targetFile)
	require.NoError(t, err)
	require.Equal(t, beforeInfo.Sys(), afterInfo.Sys())

	err = userNS.Remove(ctx, dir, false, true)
	require.NoError(t, err)
}

func TestLocal_ChangeOwner_NoRoot(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	f := filepath.Join(t.TempDir(), "testfile")
	err := os.WriteFile(f, []byte("hello"), 0o644)
	require.NoError(t, err)

	err = d.ChangeOwner(ctx, f, os.Getuid(), os.Getgid(), false)
	require.NoError(t, err)
}

func TestLocal_ChangeOwner_Recursive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := t.TempDir()
	err := os.WriteFile(filepath.Join(dir, "a"), []byte("aaa"), 0o644)
	require.NoError(t, err)
	err = os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	require.NoError(t, err)
	err = os.WriteFile(filepath.Join(dir, "sub", "b"), []byte("bbb"), 0o644)
	require.NoError(t, err)

	err = d.ChangeOwner(ctx, dir, os.Getuid(), os.Getgid(), true)
	require.NoError(t, err)
}

// The output goes to gl through a pipe and not in a message, so it can be larger than a message.
func TestExec_LargeOutput(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	file := filepath.Join(t.TempDir(), "file")
	content := bytes.Repeat([]byte("0123456789abcdef\n"), 300_000)
	require.NoError(t, os.WriteFile(file, content, 0o644))

	for name, env := range startEveryKind(ctx, t) {
		for commandName, commands := range map[string][][]string{"no command": nil, "cat": {{"cat"}}, "two commands": {{"cat"}, {"cat"}}} {
			t.Run(name+", "+commandName, func(t *testing.T) {
				t.Parallel()
				var out bytes.Buffer
				err := env.Exec(ctx, &cmd.Opts{FileIn: file, Stdout: &out}, commands...)
				require.NoError(t, err)
				require.True(t, bytes.Equal(content, out.Bytes()))
			})
		}
	}
}

// An error text is part of the response. If that makes it larger than a message, there is a short error in its place.
func TestExec_ErrorTooLong(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	bin := strings.Repeat("x", 110_000)

	for name, env := range startEveryKind(ctx, t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := env.Exec(ctx, nil, []string{bin})
			if strings.HasPrefix(err.Error(), "cannot start") {
				require.ErrorContains(t, err, bin)
				require.Equal(t, "local", name)
			} else {
				require.Regexp(t, `^invalid response: length \d+ exceeds limit of \d+ bytes$`, err.Error())
			}

			out, err := pipelineOutput(ctx, env, nil, []string{"echo", "still works"})
			require.NoError(t, err)
			require.Equal(t, "still works\n", string(out))
		})
	}
}

func TestUserNS_Exec_EmptyCommand(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, nil)
	require.NoError(t, err)
}

func TestUserNS_Exec_StdinAndStdout(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	var buf bytes.Buffer
	err := userNS.Exec(ctx, &cmd.Opts{
		Stdin:  strings.NewReader("hello\n"),
		Stdout: &buf,
	}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "hello\n", buf.String())
}

func TestUserNS_Exec_StdoutFile(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	outFile := filepath.Join(t.TempDir(), "output")
	f, err := os.Create(outFile)
	require.NoError(t, err)

	err = userNS.Exec(ctx, &cmd.Opts{Stdout: f}, []string{"echo", "to file"})
	require.NoError(t, err)
	_ = f.Close()

	data, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "to file\n", string(data))
}

func TestUserNS_Exec_StdinFunc(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		StdinFunc: func(w io.Writer) error {
			_, inErr := w.Write([]byte("from func\n"))

			return inErr
		},
	}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "from func\n", string(out))
}

func TestUserNS_Exec_StdoutFunc(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	var captured []byte
	err := userNS.Exec(ctx, &cmd.Opts{
		StdoutFunc: func(r io.Reader) error {
			var inErr error
			captured, inErr = io.ReadAll(r)

			return inErr
		},
	}, []string{"echo", "hello"})
	require.NoError(t, err)
	require.Equal(t, "hello\n", string(captured))
}

func TestUserNS_Exec_StdinFunc_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		Stdin: strings.NewReader("data"),
		StdinFunc: func(io.Writer) error {
			return nil
		},
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestUserNS_Exec_StdoutFunc_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	var buf bytes.Buffer
	err := userNS.Exec(ctx, &cmd.Opts{
		Stdout: &buf,
		StdoutFunc: func(io.Reader) error {
			return nil
		},
	}, []string{"echo", "hello"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestUserNS_Exec_StdinFunc_EPIPE(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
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

func TestUserNS_Exec_Walk(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "file"), []byte(""), 0o644))

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		Walk: dir,
	}, []string{"cat"})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	require.Equal(t, []string{".", "sub", "sub/file"}, paths)
}

func TestUserNS_Exec_Walk_NoCommands(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte(""), 0o644))

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		Walk: dir,
	})
	require.NoError(t, err)

	paths := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
	require.Equal(t, []string{".", "a"}, paths)
}

func TestUserNS_Exec_Walk_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		Walk:  "/tmp",
		Stdin: strings.NewReader("data"),
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestUserNS_Exec_Walk_NonExistent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		Walk: filepath.Join(t.TempDir(), "nonexistent"),
	}, []string{"cat"})
	require.Error(t, err)
}

func TestUserNS_Exec_Walk_DepthLimit(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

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
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
				Walk:           dir,
				WalkDepthLimit: tc.limit,
			})
			require.NoError(t, err)
			paths := strings.Split(strings.TrimRight(string(out), "\x00"), "\x00")
			require.Equal(t, tc.want, paths)
		})
	}
}

func TestUserNS_Exec_Walk_DepthLimit_Negative(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		Walk:           t.TempDir(),
		WalkDepthLimit: -1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "WalkDepthLimit")
}

func TestUserNS_Exec_FileOut(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	outFile := filepath.Join(t.TempDir(), "output")
	err := userNS.Exec(ctx, &cmd.Opts{
		FileOut: outFile,
	}, []string{"echo", "hello from fileout"})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "hello from fileout\n", string(content))
}

func TestUserNS_Exec_FileIn(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	inFile := filepath.Join(t.TempDir(), "input")
	err := os.WriteFile(inFile, []byte("hello from filein\n"), 0o644)
	require.NoError(t, err)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		FileIn: inFile,
	}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "hello from filein\n", string(out))
}

func TestUserNS_Exec_FileIn_FileOut(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	inFile := filepath.Join(dir, "input")
	outFile := filepath.Join(dir, "output")
	err := os.WriteFile(inFile, []byte("copy me\n"), 0o644)
	require.NoError(t, err)

	err = userNS.Exec(ctx, &cmd.Opts{
		FileIn:  inFile,
		FileOut: outFile,
	}, []string{"cat"})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "copy me\n", string(content))
}

func TestUserNS_Exec_FileIn_FileOut_ZeroCommands(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	dir := t.TempDir()
	inFile := filepath.Join(dir, "input")
	outFile := filepath.Join(dir, "output")
	err := os.WriteFile(inFile, []byte("zero-command copy\n"), 0o644)
	require.NoError(t, err)

	err = userNS.Exec(ctx, &cmd.Opts{
		FileIn:  inFile,
		FileOut: outFile,
	})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "zero-command copy\n", string(content))
}

func TestUserNS_Exec_FileOut_Stdin(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	outFile := filepath.Join(t.TempDir(), "output")
	err := userNS.Exec(ctx, &cmd.Opts{
		Stdin:   strings.NewReader("stdin to file\n"),
		FileOut: outFile,
	}, []string{"cat"})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "stdin to file\n", string(content))
}

func TestUserNS_Exec_FileOut_ZeroCommands(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	outFile := filepath.Join(t.TempDir(), "output")
	err := userNS.Exec(ctx, &cmd.Opts{
		Stdin:   strings.NewReader("direct write\n"),
		FileOut: outFile,
	})
	require.NoError(t, err)

	content, err := os.ReadFile(outFile)
	require.NoError(t, err)
	require.Equal(t, "direct write\n", string(content))
}

func TestUserNS_Exec_FileIn_NonExistent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		FileIn: filepath.Join(t.TempDir(), "nonexistent"),
	}, []string{"cat"})
	require.Error(t, err)
}

func TestUserNS_Exec_FileOut_InvalidPath(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		FileOut: filepath.Join(t.TempDir(), "nonexistent", "output"),
	}, []string{"echo", "fail"})
	require.Error(t, err)
}

func TestUserNS_Exec_FileIn_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		FileIn: "/dev/null",
		Stdin:  strings.NewReader("data"),
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestUserNS_Exec_FileOut_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	var buf bytes.Buffer
	err := userNS.Exec(ctx, &cmd.Opts{
		FileOut: "/dev/null",
		Stdout:  &buf,
	}, []string{"echo", "fail"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestUserNS_Exec_FileIn_Pipeline(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	inFile := filepath.Join(t.TempDir(), "input")
	err := os.WriteFile(inFile, []byte("hello world\n"), 0o644)
	require.NoError(t, err)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{
		FileIn: inFile,
	}, []string{"cat"}, []string{"tr", " ", "\n"})
	require.NoError(t, err)
	require.Equal(t, "hello\nworld\n", string(out))
}

func TestUserNS_Exec_AfterStart_Rejected(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		AfterStart: func([]int) {},
	}, []string{"true"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "AfterStart is not supported")
}

func TestUserNS_Exec_StdinFunc_Error(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		StdinFunc: func(io.Writer) error {
			return errors.New("stdin func failed")
		},
	}, []string{"cat"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdin func failed")
}

func TestUserNS_Exec_StdoutFunc_Error(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Exec(ctx, &cmd.Opts{
		StdoutFunc: func(io.Reader) error {
			return errors.New("stdout func failed")
		},
	}, []string{"echo", "hello"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "stdout func failed")
}

func TestUserNS_Exec_BinaryOutput(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	out, err := pipelineOutput(ctx, userNS, nil, []string{"printf", `\x80\xff\x00\x01`})
	require.NoError(t, err)
	require.Equal(t, []byte{0x80, 0xff, 0x00, 0x01}, out)
}

func TestUserNS_Exec_CallerFileNotClosed(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	f, err := os.CreateTemp(t.TempDir(), "stdin-*")
	require.NoError(t, err)
	_, err = f.WriteString("hello via caller file\n")
	require.NoError(t, err)
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)

	out, err := pipelineOutput(ctx, userNS, &cmd.Opts{Stdin: f}, []string{"cat"})
	require.NoError(t, err)
	require.Equal(t, "hello via caller file\n", string(out))

	// Caller's file should still be usable after Exec — invoke must not have closed
	// the underlying FD.
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err, "caller-supplied *os.File must remain usable after Exec")

	err = f.Close()
	require.NoError(t, err, "caller-supplied *os.File must be closable by the caller after Exec")
}

func TestUserNS_Exec_CallerFileForBothStdinAndStdout(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	in, err := os.CreateTemp(t.TempDir(), "stdin-*")
	require.NoError(t, err)
	_, err = in.WriteString("payload from caller\n")
	require.NoError(t, err)
	_, err = in.Seek(0, io.SeekStart)
	require.NoError(t, err)

	out, err := os.CreateTemp(t.TempDir(), "stdout-*")
	require.NoError(t, err)

	err = userNS.Exec(ctx, &cmd.Opts{Stdin: in, Stdout: out}, []string{"cat"})
	require.NoError(t, err)

	// Both caller files must remain usable after Exec.
	_, err = in.Seek(0, io.SeekStart)
	require.NoError(t, err, "caller-supplied Stdin file must remain usable after Exec")

	_, err = out.Seek(0, io.SeekStart)
	require.NoError(t, err, "caller-supplied Stdout file must remain usable after Exec")

	// Verify stdout captured the payload.
	captured, err := io.ReadAll(out)
	require.NoError(t, err)
	require.Equal(t, "payload from caller\n", string(captured))

	// Both must still be closable by the caller.
	require.NoError(t, in.Close())
	require.NoError(t, out.Close())
}

func TestLocal_ChangeMode(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	f := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(f, []byte("data"), 0o644)
	require.NoError(t, err)

	err = d.ChangeMode(ctx, f, 0o600)
	require.NoError(t, err)

	info, err := os.Stat(f)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestLocal_ChangeTimes(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	f := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(f, []byte("data"), 0o644)
	require.NoError(t, err)

	epoch := time.Unix(0, 0)
	err = d.ChangeTimes(ctx, f, epoch, false)
	require.NoError(t, err)

	info, err := os.Stat(f)
	require.NoError(t, err)
	require.True(t, info.ModTime().Equal(epoch))
}

func TestLocal_CopyTree(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	src := t.TempDir()
	dst := filepath.Join(t.TempDir(), "dst")
	err := os.WriteFile(filepath.Join(src, "file"), []byte("payload"), 0o644)
	require.NoError(t, err)

	err = d.CopyTree(ctx, src, dst)
	require.NoError(t, err)

	content, err := os.ReadFile(filepath.Join(dst, "file"))
	require.NoError(t, err)
	require.Equal(t, []byte("payload"), content)
}

func TestLocal_Mount_Unmount(t *testing.T) {
	t.Parallel()
	if !reexecAsRoot(t, "--mount") {
		return
	}
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	dir := filepath.Join(t.TempDir(), "mnt")
	err := os.Mkdir(dir, 0o755)
	require.NoError(t, err)

	err = d.Mount(ctx, "none", dir, "tmpfs", 0, "mode=0755")
	require.NoError(t, err)

	err = d.Unmount(ctx, dir, false)
	require.NoError(t, err)
}

func TestUserNS_MakeTempDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	parent := t.TempDir()
	path, err := userNS.MakeTempDir(ctx, parent, "gl-*")
	require.NoError(t, err)
	require.NotEmpty(t, path)
	require.True(t, strings.HasPrefix(path, parent))
	require.Contains(t, filepath.Base(path), "gl-")

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestUserNS_MakeTempDir_DefaultDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	path, err := userNS.MakeTempDir(ctx, "", "gl-*")
	require.NoError(t, err)
	require.NotEmpty(t, path)
	t.Cleanup(func() { _ = os.Remove(path) })

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestUserNS_MakeTempDir_Unique(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	parent := t.TempDir()
	a, err := userNS.MakeTempDir(ctx, parent, "gl-*")
	require.NoError(t, err)
	b, err := userNS.MakeTempDir(ctx, parent, "gl-*")
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestUserNS_MakeTempDir_InvalidParent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	_, err := userNS.MakeTempDir(ctx, filepath.Join(t.TempDir(), "nonexistent"), "gl-*")
	require.Error(t, err)
}

func TestLocal_MakeTempDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	parent := t.TempDir()
	path, err := d.MakeTempDir(ctx, parent, "gl-*")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(path, parent))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir())
}

func TestUserNS_MakeTempFile(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	parent := t.TempDir()
	path, err := userNS.MakeTempFile(ctx, parent, "gl-*.tmp")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(path, parent))
	require.Contains(t, filepath.Base(path), "gl-")
	require.True(t, strings.HasSuffix(path, ".tmp"))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
	require.Equal(t, int64(0), info.Size())
}

func TestUserNS_MakeTempFile_DefaultDir(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	path, err := userNS.MakeTempFile(ctx, "", "gl-*")
	require.NoError(t, err)
	require.NotEmpty(t, path)
	t.Cleanup(func() { _ = os.Remove(path) })

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
}

func TestUserNS_MakeTempFile_Unique(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	parent := t.TempDir()
	a, err := userNS.MakeTempFile(ctx, parent, "gl-*")
	require.NoError(t, err)
	b, err := userNS.MakeTempFile(ctx, parent, "gl-*")
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestUserNS_MakeTempFile_InvalidParent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	_, err := userNS.MakeTempFile(ctx, filepath.Join(t.TempDir(), "nonexistent"), "gl-*")
	require.Error(t, err)
}

func TestLocal_MakeTempFile(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	parent := t.TempDir()
	path, err := d.MakeTempFile(ctx, parent, "gl-*")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(path, parent))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular())
}

func TestUserNS_Symlink(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	target := "/some/target/path"
	link := filepath.Join(t.TempDir(), "link")
	err := userNS.Symlink(ctx, target, link)
	require.NoError(t, err)

	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)

	resolved, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, target, resolved)
}

func TestUserNS_Symlink_DanglingTarget(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	link := filepath.Join(t.TempDir(), "dangling")
	err := userNS.Symlink(ctx, "/no/such/target", link)
	require.NoError(t, err)

	_, err = os.Lstat(link)
	require.NoError(t, err)
}

func TestUserNS_Symlink_AlreadyExists(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	link := filepath.Join(t.TempDir(), "link")
	err := os.WriteFile(link, []byte("existing"), 0o644)
	require.NoError(t, err)

	err = userNS.Symlink(ctx, "/target", link)
	require.Error(t, err)
}

func TestUserNS_Symlink_InvalidParent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	err := userNS.Symlink(ctx, "/target", filepath.Join(t.TempDir(), "nonexistent", "link"))
	require.Error(t, err)
}

func TestLocal_Symlink(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	d := startLocal(ctx, t)

	target := "/some/target"
	link := filepath.Join(t.TempDir(), "link")
	err := d.Symlink(ctx, target, link)
	require.NoError(t, err)

	resolved, err := os.Readlink(link)
	require.NoError(t, err)
	require.Equal(t, target, resolved)
}

// A runner process inherits the PWD of gl, but it may run in another directory.
func TestExec_PWD(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	mountNS, err := startUserNS(ctx, t).Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS, Dir: dir})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })

	for _, tc := range []struct {
		opts *cmd.Opts
		want string
	}{
		{nil, dir},
		{&cmd.Opts{Env: []string{"A=1"}}, dir},
		{&cmd.Opts{Env: []string{"A=1"}, Dir: "/usr"}, "/usr"},
		{&cmd.Opts{Env: []string{"PWD=/mine"}, Dir: "/usr"}, "/mine"},
	} {
		var out []byte
		out, err = execOutput(ctx, mountNS, tc.opts, "/usr/bin/printenv", "PWD")
		require.NoError(t, err)
		require.Equal(t, tc.want+"\n", string(out))
	}
}

func makeContainerRootfs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, sub := range []string{"proc", "sys", "dev", "run", "tmp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, sub), 0o755))
	}

	return dir
}

func TestContainer_StartStop(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })

	container, err := mountNS.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindContainer,
		Dir:  makeContainerRootfs(t),
	})
	require.NoError(t, err)
	require.NoError(t, container.Stop(ctx))
}

func TestContainer_StopIdempotent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })

	container, err := mountNS.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindContainer,
		Dir:  makeContainerRootfs(t),
	})
	require.NoError(t, err)
	require.NoError(t, container.Stop(ctx))
	require.NoError(t, container.Stop(ctx))
}

func TestContainer_PivotedView(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })

	rootfsDir := makeContainerRootfs(t)
	require.NoError(t, os.WriteFile(filepath.Join(rootfsDir, "marker"), []byte("hi"), 0o644))

	container, err := mountNS.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindContainer,
		Dir:  rootfsDir,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Stop(ctx) })

	got, err := os.ReadFile(filepath.Join(rootfsDir, "marker"))
	require.NoError(t, err)
	require.Equal(t, "hi", string(got))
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

func TestContainer_RequiresDir(t *testing.T) { //nolint:paralleltest // silenceStderr mutates os.Stderr
	silenceStderr(t)
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })

	_, err = mountNS.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindContainer,
	})
	require.Error(t, err)
}

// spawnContainerWithTools starts a container that has the programs of this machine.
func spawnContainerWithTools(ctx context.Context, t *testing.T, mountNS execenv.ExecEnv, opts execenv.SpawnOpts) execenv.ExecEnv {
	t.Helper()
	opts.Kind = execenv.SpawnKindContainer
	opts.Dir = makeContainerRootfs(t)
	usrDir := filepath.Join(opts.Dir, "usr")
	require.NoError(t, os.Mkdir(usrDir, 0o755))
	require.NoError(t, mountNS.Mount(ctx, "/usr", usrDir, "", syscall.MS_BIND|syscall.MS_REC, ""))
	for _, dir := range []string{"bin", "sbin", "lib", "lib64"} {
		target, err := os.Readlink("/" + dir)
		if err == nil {
			require.NoError(t, os.Symlink(target, filepath.Join(opts.Dir, dir)))
		}
	}
	container, err := mountNS.Spawn(ctx, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Stop(ctx) })

	return container
}

// readEnv returns the environment that a command gets, without the shell in between that would change it.
func readEnv(ctx context.Context, t *testing.T, env execenv.ExecEnv, opts *cmd.Opts) []string {
	t.Helper()
	out, err := pipelineOutput(ctx, env, opts, []string{"/usr/bin/env", "-0"})
	require.NoError(t, err)

	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func readUmask(ctx context.Context, t *testing.T, env execenv.ExecEnv, opts *cmd.Opts) string {
	t.Helper()
	out, err := pipelineOutput(ctx, env, opts, []string{"/usr/bin/sh", "-c", "umask"})
	require.NoError(t, err)

	return strings.TrimSpace(string(out))
}

// readNewDirMode returns the mode of a directory that the environment itself makes, so without any command.
func readNewDirMode(ctx context.Context, t *testing.T, env execenv.ExecEnv, dir string) string {
	t.Helper()
	require.NoError(t, env.MakeDir(ctx, dir, 0o777, false))
	out, err := pipelineOutput(ctx, env, nil, []string{"/usr/bin/stat", "-c", "%a", dir})
	require.NoError(t, err)

	return strings.TrimSpace(string(out))
}

func TestContainer_InheritsNothing(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	mountNS, err := startUserNS(ctx, t).Spawn(ctx, execenv.SpawnOpts{
		Kind:  execenv.SpawnKindMountNS,
		Umask: new(0o007),
		Env:   []string{"OUTSIDE=1", "LANG=outside", "SHELL=/outside", "PATH=/outside:" + os.Getenv("PATH")},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })
	require.Contains(t, readEnv(ctx, t, mountNS, nil), "OUTSIDE=1")
	require.Equal(t, "0007", readUmask(ctx, t, mountNS, nil))

	const defaultPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	cases := map[string]struct {
		opts    execenv.SpawnOpts
		env     []string
		umask   string
		dirMode string
	}{
		"no options": {env: []string{defaultPath}, umask: "0022", dirMode: "755"},
		"Env": {
			opts:    execenv.SpawnOpts{Env: []string{"LANG=C.UTF-8", "EMPTY="}},
			env:     []string{defaultPath, "LANG=C.UTF-8", "EMPTY="},
			umask:   "0022",
			dirMode: "755",
		},
		"own PATH": {
			opts:    execenv.SpawnOpts{Env: []string{"A=1", "PATH=/usr/bin"}},
			env:     []string{"A=1", "PATH=/usr/bin"},
			umask:   "0022",
			dirMode: "755",
		},
		"empty PATH": {opts: execenv.SpawnOpts{Env: []string{"PATH="}}, env: []string{"PATH="}, umask: "0022", dirMode: "755"},
		"twice": {
			opts:    execenv.SpawnOpts{Env: []string{"A=1", "A=2"}},
			env:     []string{defaultPath, "A=2"},
			umask:   "0022",
			dirMode: "755",
		},
		"no UTF-8": {
			opts:    execenv.SpawnOpts{Env: []string{"A=a\xffb"}},
			env:     []string{defaultPath, "A=a\xffb"},
			umask:   "0022",
			dirMode: "755",
		},
		"other runner": {
			opts:    execenv.SpawnOpts{Env: []string{"_GL_RUNNER=userns"}},
			env:     []string{defaultPath},
			umask:   "0022",
			dirMode: "755",
		},
		"Umask":   {opts: execenv.SpawnOpts{Umask: new(0o027)}, env: []string{defaultPath}, umask: "0027", dirMode: "750"},
		"Umask 0": {opts: execenv.SpawnOpts{Umask: new(0)}, env: []string{defaultPath}, umask: "0000", dirMode: "777"},
		"both": {
			opts:    execenv.SpawnOpts{Umask: new(0o077), Env: []string{"A=1"}},
			env:     []string{defaultPath, "A=1"},
			umask:   "0077",
			dirMode: "700",
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			container := spawnContainerWithTools(ctx, t, mountNS, test.opts)
			require.ElementsMatch(t, test.env, readEnv(ctx, t, container, nil))
			require.Equal(t, test.umask, readUmask(ctx, t, container, nil))
			require.Equal(t, test.dirMode, readNewDirMode(ctx, t, container, "/new"))

			// PID 1 keeps the environment that it was started with, and root in the container can read it.
			initial, inErr := pipelineOutput(ctx, container, nil, []string{"/usr/bin/cat", "/proc/1/environ"})
			require.NoError(t, inErr)
			require.ElementsMatch(t, append(slices.Clone(test.env), "_GL_RUNNER=container"),
				strings.Split(strings.TrimSuffix(string(initial), "\x00"), "\x00"))
		})
	}
}

// For a command, the environment and the umask of its container are what a shell's are for the commands that you type.
func TestContainer_CommandOptions(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	mountNS, err := startUserNS(ctx, t).Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })
	container := spawnContainerWithTools(ctx, t, mountNS, execenv.SpawnOpts{
		Umask: new(0o027),
		Env:   []string{"PATH=/usr/bin", "A=container", "B=container"},
	})

	cases := map[string]struct {
		opts  *cmd.Opts
		env   []string
		umask string
	}{
		"nothing": {env: []string{"PATH=/usr/bin", "A=container", "B=container"}, umask: "0027"},
		"Env": {
			opts:  &cmd.Opts{Env: []string{"A=command", "C=command"}},
			env:   []string{"PATH=/usr/bin", "A=command", "B=container", "C=command"},
			umask: "0027",
		},
		"ClearEnv":         {opts: &cmd.Opts{ClearEnv: true}, env: []string{""}, umask: "0027"},
		"ClearEnv and Env": {opts: &cmd.Opts{ClearEnv: true, Env: []string{"C=command"}}, env: []string{"C=command"}, umask: "0027"},
		"Umask": {
			opts:  &cmd.Opts{Umask: new(0o002)},
			env:   []string{"PATH=/usr/bin", "A=container", "B=container"},
			umask: "0002",
		},
		"Umask and ClearEnv": {
			opts:  &cmd.Opts{Umask: new(0o002), ClearEnv: true, Env: []string{"C=command"}},
			env:   []string{"C=command"},
			umask: "0002",
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.ElementsMatch(t, test.env, readEnv(ctx, t, container, test.opts))
			require.Equal(t, test.umask, readUmask(ctx, t, container, test.opts))
			require.ElementsMatch(t, []string{"PATH=/usr/bin", "A=container", "B=container"}, readEnv(ctx, t, container, nil))
			require.Equal(t, "0027", readUmask(ctx, t, container, nil))
		})
	}
}

// Every kind but the container starts with everything that its parent has.
func TestSpawn_EnvAndUmask(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local := startLocal(ctx, t)
	userNS := startUserNS(ctx, t)
	kinds := map[string]struct {
		parent execenv.ExecEnv
		kind   execenv.SpawnKind
	}{
		"user namespace":          {parent: local, kind: execenv.SpawnKindUserNS},
		"mount namespace":         {parent: userNS, kind: execenv.SpawnKindMountNS},
		"PID and mount namespace": {parent: userNS, kind: execenv.SpawnKindPIDMountNS},
	}
	for name, test := range kinds {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			outside, outsideUmask := readEnv(ctx, t, test.parent, nil), readUmask(ctx, t, test.parent, nil)
			home := "HOME=" + os.Getenv("HOME")
			require.Contains(t, outside, home)

			plain, err := test.parent.Spawn(ctx, execenv.SpawnOpts{Kind: test.kind})
			require.NoError(t, err)
			t.Cleanup(func() { _ = plain.Stop(ctx) })
			require.ElementsMatch(t, outside, readEnv(ctx, t, plain, nil))
			require.Equal(t, outsideUmask, readUmask(ctx, t, plain, nil))

			env, err := test.parent.Spawn(ctx, execenv.SpawnOpts{
				Kind:  test.kind,
				Umask: new(0o027),
				Env:   []string{"HOME=/given", "GIVEN=1"},
			})
			require.NoError(t, err)
			t.Cleanup(func() { _ = env.Stop(ctx) })
			isHome := func(entry string) bool { return entry == home }
			want := append(slices.DeleteFunc(slices.Clone(outside), isHome), "HOME=/given", "GIVEN=1")
			require.ElementsMatch(t, want, readEnv(ctx, t, env, nil))
			require.Equal(t, "0027", readUmask(ctx, t, env, nil))
			require.Equal(t, "750", readNewDirMode(ctx, t, env, filepath.Join(t.TempDir(), "new")))
			if test.kind == execenv.SpawnKindUserNS {
				inner, inErr := env.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
				require.NoError(t, inErr)
				t.Cleanup(func() { _ = inner.Stop(ctx) })
				require.ElementsMatch(t, want, readEnv(ctx, t, inner, nil))
				require.Equal(t, "0027", readUmask(ctx, t, inner, nil))
			}

			require.ElementsMatch(t, outside, readEnv(ctx, t, test.parent, nil), "the parent stays as it is")
			require.Equal(t, outsideUmask, readUmask(ctx, t, test.parent, nil), "the parent stays as it is")
		})
	}
}

func TestSpawn_InvalidUmask(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	for parentName, parent := range map[string]execenv.ExecEnv{"local": startLocal(ctx, t), "isolated": startUserNS(ctx, t)} {
		for value, text := range map[int]string{-1: "-01", 0o1000: "01000"} {
			for _, kind := range []execenv.SpawnKind{execenv.SpawnKindUserNS, execenv.SpawnKindMountNS, execenv.SpawnKindPIDMountNS, execenv.SpawnKindContainer} {
				env, err := parent.Spawn(ctx, execenv.SpawnOpts{Kind: kind, Umask: &value})
				require.EqualError(t, err, "invalid options: Umask "+text+" must be between 0 and 0777", parentName)
				require.Nil(t, env)
			}
		}
	}
}

// rootPropagation returns the propagation tag on env's root mount: "shared",
// "master", "master+shared", or "private" (parsed from /proc/self/mountinfo
// optional fields, which sit between field 6 and the " - " separator).
func rootPropagation(ctx context.Context, t *testing.T, env execenv.ExecEnv) string {
	t.Helper()
	out, err := pipelineOutput(ctx, env, nil, []string{"cat", "/proc/self/mountinfo"})
	require.NoError(t, err)

	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 7 || fields[4] != "/" {
			continue
		}
		var shared, master bool
		for _, f := range fields[6:] {
			if f == "-" {
				break
			}
			if strings.HasPrefix(f, "shared:") {
				shared = true
			}
			if strings.HasPrefix(f, "master:") {
				master = true
			}
		}
		switch {
		case shared && master:
			return "master+shared"
		case shared:
			return "shared"
		case master:
			return "master"
		default:
			return "private"
		}
	}
	t.Fatalf("no root mount line in mountinfo:\n%s", out)

	return ""
}

// TestSpawn_RootIsSharedMaster locks the design contract that every
// mount-namespaced runner ends with its root as a shared master. Each such env
// can spawn mount-flavored children (they are all isolatedExecEnv with Spawn),
// so its root must be a shared master for its bind mounts to propagate into a
// child that slaves off it. userNS is excluded: it has no mount namespace of
// its own (CLONE_NEWUSER only) and shares the host mount table. The container
// runs the same runMountNS tail after its pivot, but its bare test rootfs has
// no binary to exec, so its root state is asserted via the leak-free spawn in
// TestContainer_* plus the shared mountNS path it reuses.
func TestSpawn_RootIsSharedMaster(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	mountNS, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = mountNS.Stop(ctx) })
	require.Equal(t, "shared", rootPropagation(ctx, t, mountNS))

	pmns, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pmns.Stop(ctx) })
	require.Equal(t, "shared", rootPropagation(ctx, t, pmns))
}

// TestMountNS_NoMountLeakToSharedParent is the regression guard for the
// MS_PRIVATE reset in runMountNS. A fresh mount namespace inherits its parent's
// propagation; on a shared-root parent, make-shared alone is idempotent and
// leaves the child in the parent's peer group, so mounts made in the child leak
// out to the parent. The MS_PRIVATE reset severs that inherited membership so
// make-shared mints a fresh isolated peer group.
//
// The devcontainer root is private, so the leak cannot manifest against the
// real host. This reconstructs the shared-root precondition inside a spawned
// mountNS (parent), then spawns a child mountNS that runs the production
// runMountNS. A tmpfs mounted in the child must NOT appear in the parent.
// Deleting the MS_PRIVATE line makes the child inherit the parent's peer group
// and this assertion fails.
func TestMountNS_NoMountLeakToSharedParent(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)

	parent, err := userNS.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Stop(ctx) })

	// Simulate a shared-root host (e.g. systemd): make the parent's / shared so
	// the child inherits shared propagation at clone time.
	err = parent.Mount(ctx, "", "/", "", syscall.MS_REC|syscall.MS_SHARED, "")
	require.NoError(t, err)

	child, err := parent.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = child.Stop(ctx) })

	dir := filepath.Join(t.TempDir(), "leakprobe")
	err = child.MakeDir(ctx, dir, 0o755, false)
	require.NoError(t, err)
	err = child.Mount(ctx, "none", dir, "tmpfs", 0, "mode=0755")
	require.NoError(t, err)
	t.Cleanup(func() { _ = child.Unmount(ctx, dir, false) })

	out, err := pipelineOutput(ctx, parent, nil, []string{"cat", "/proc/self/mountinfo"})
	require.NoError(t, err)
	require.NotContains(t, string(out), dir,
		"mount made in child mountNS leaked into shared-root parent — MS_PRIVATE reset missing in runMountNS")
}

func TestLocal_StopCancelsLiveRunner(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	_, err = local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.NoError(t, err)
	// Stop the local env while its spawned runner is still registered, exercising the cancel+wait teardown loop.
	require.NoError(t, local.Stop(ctx))
}

func TestLocal_SpawnAfterStopFails(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	require.NoError(t, local.Stop(ctx))
	_, err = local.Spawn(ctx, execenv.SpawnOpts{Kind: execenv.SpawnKindUserNS})
	require.ErrorContains(t, err, "stopped")
}
