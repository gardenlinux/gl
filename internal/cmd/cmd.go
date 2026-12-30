package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"syscall"
)

// Opts is the configuration for command execution.
type Opts struct {
	Dir      string
	UID      *int
	GID      *int
	Umask    *int
	ClearEnv bool
	Env      []string

	Walk           string
	WalkDepthLimit int
	FileIn         string
	Stdin          io.Reader
	StdinFunc      func(io.Writer) error

	FileOut    string
	Stdout     io.Writer
	StdoutFunc func(io.Reader) error
	Quiet      bool

	AfterStart func(pids []int)
}

// Execer runs commands.
type Execer interface {
	Exec(ctx context.Context, opts *Opts, commands ...[]string) error
}

// Exec runs a single command.
func Exec(ctx context.Context, env Execer, opts *Opts, bin string, args ...string) error {
	if env == nil {
		env = local{}
	}

	return env.Exec(ctx, opts, append([]string{bin}, args...))
}

// Pipeline runs a series of commands connected by pipes.
func Pipeline(ctx context.Context, env Execer, opts *Opts, commands ...[]string) error {
	if env == nil {
		env = local{}
	}

	return env.Exec(ctx, opts, commands...)
}

// ValidateOpts returns an error if the options or the commands are invalid.
func ValidateOpts(opts *Opts, commands [][]string) error {
	if opts != nil {
		if opts.UID != nil && (*opts.UID < 0 || *opts.UID >= math.MaxUint32) {
			return fmt.Errorf("invalid options: UID %d must be between 0 and 4294967294", *opts.UID)
		}
		if opts.GID != nil && (*opts.GID < 0 || *opts.GID >= math.MaxUint32) {
			return fmt.Errorf("invalid options: GID %d must be between 0 and 4294967294", *opts.GID)
		}
		if opts.Umask != nil && (*opts.Umask < 0 || *opts.Umask > 0o777) {
			return fmt.Errorf("invalid options: Umask %#o must be between 0 and 0777", *opts.Umask)
		}

		if opts.WalkDepthLimit < 0 {
			return fmt.Errorf("invalid options: WalkDepthLimit %d must be non-negative", opts.WalkDepthLimit)
		}

		numInputs := 0
		if opts.Walk != "" {
			numInputs++
		}
		if opts.FileIn != "" {
			numInputs++
		}
		if opts.Stdin != nil {
			numInputs++
		}
		if opts.StdinFunc != nil {
			numInputs++
		}
		if numInputs > 1 {
			return errors.New("invalid options: Walk, FileIn, Stdin, and StdinFunc are mutually exclusive")
		}

		numOutputs := 0
		if opts.FileOut != "" {
			numOutputs++
		}
		if opts.Stdout != nil {
			numOutputs++
		}
		if opts.StdoutFunc != nil {
			numOutputs++
		}
		if numOutputs > 1 {
			return errors.New("invalid options: FileOut, Stdout, and StdoutFunc are mutually exclusive")
		}

		if len(commands) == 0 && (opts.Dir != "" || opts.UID != nil || opts.GID != nil || opts.Umask != nil || opts.ClearEnv ||
			opts.Env != nil || opts.Quiet || opts.AfterStart != nil) {
			return errors.New("invalid options: Dir, UID, GID, Umask, ClearEnv, Env, Quiet, and AfterStart require commands")
		}
	}

	for _, command := range commands {
		if len(command) == 0 || command[0] == "" {
			return errors.New("invalid command: must not be empty")
		}
	}

	return nil
}

type errWriter struct {
	w io.Writer

	err error
}

func (ew *errWriter) Write(data []byte) (int, error) {
	var n int
	n, ew.err = ew.w.Write(data)

	return n, ew.err
}

// CopyAllowingBrokenPipe copies r to the pipe w and stops without an error when nobody reads from the pipe any more.
func CopyAllowingBrokenPipe(w io.Writer, r io.Reader) error {
	ew := &errWriter{
		w: w,
	}
	_, err := io.Copy(ew, r)
	if errors.Is(ew.err, syscall.EPIPE) && errors.Is(err, ew.err) {
		return nil
	}

	return err
}

// ExitError is the error of one failed command.
type ExitError struct {
	Command    []string
	ExitStatus int
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("%q failed: exit status %d", e.Command[0], e.ExitStatus)
}

// ExecError holds the errors of everything that has failed in an Exec.
type ExecError struct {
	Errs []error
}

// NewExecError creates an ExecError from all errors that are not nil, and returns nil if there are none.
func NewExecError(errs ...error) error {
	var execErr ExecError
	for _, err := range errs {
		if err != nil {
			execErr.Errs = append(execErr.Errs, err)
		}
	}
	if len(execErr.Errs) == 0 {
		return nil
	}

	return &execErr
}

func (e *ExecError) Error() string {
	return errors.Join(e.Errs...).Error()
}

func (e *ExecError) Unwrap() []error {
	return e.Errs
}

// ExitErrs returns the errors of all failed commands in the order of the pipeline.
func (e *ExecError) ExitErrs() []*ExitError {
	exitErrs := make([]*ExitError, 0, len(e.Errs))
	for _, err := range e.Errs {
		exitErr, ok := err.(*ExitError) //nolint:errorlint // Intentional exact error assertion.
		if ok {
			exitErrs = append(exitErrs, exitErr)
		}
	}

	return exitErrs
}
