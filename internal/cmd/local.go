package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gardenlinux/gl/internal/linux"
)

type local struct{}

func (l local) Exec(ctx context.Context, opts *Opts, commands ...[]string) error {
	err := ValidateOpts(opts, commands)
	if err != nil {
		return NewExecError(err)
	}

	if len(commands) == 0 {
		return l.execWithoutCommands(opts)
	}

	var dir string
	var uid, gid, umask *int
	var clearEnv bool
	var envOverride []string
	var quiet bool
	if opts != nil {
		dir = opts.Dir
		uid = opts.UID
		gid = opts.GID
		umask = opts.Umask
		clearEnv = opts.ClearEnv
		envOverride = opts.Env
		quiet = opts.Quiet
	}

	if dir != "" {
		dir, err = filepath.Abs(dir)
		if err != nil {
			return NewExecError(fmt.Errorf("cannot resolve working directory: %w", err))
		}
	}

	env := make([]string, 0)
	if !clearEnv {
		env, err = l.inheritEnv(dir)
		if err != nil {
			return NewExecError(err)
		}
	}
	env = append(env, envOverride...)

	usePreexec := umask != nil
	useCredential := !usePreexec && (uid != nil || gid != nil)

	var preexecArgs []string
	if usePreexec {
		if uid != nil {
			preexecArgs = append(preexecArgs, "--uid="+strconv.Itoa(*uid))
		}
		if gid != nil {
			preexecArgs = append(preexecArgs, "--gid="+strconv.Itoa(*gid))
		}
		//nolint:govet // Nil check independent of usePreexec condition.
		if umask != nil {
			preexecArgs = append(preexecArgs, "--umask="+strconv.Itoa(*umask))
		}
		env = append(env, envkRunner+"="+runnerKindPreexec)
	}

	var cred *syscall.Credential
	if useCredential {
		if uid == nil {
			uid = new(os.Geteuid())
		}
		if gid == nil {
			gid = new(os.Getegid())
		}
		cred = &syscall.Credential{
			//nolint:gosec // uid fits in uint32 on Linux.
			Uid: uint32(*uid),
			//nolint:gosec // gid fits in uint32 on Linux.
			Gid: uint32(*gid),
		}
	}

	cmdsCtx, cmdsCancel := context.WithCancel(ctx)
	defer cmdsCancel()

	cmds := make([]*exec.Cmd, len(commands))
	for i, command := range commands {
		cmds[i] = exec.CommandContext(cmdsCtx, command[0], command[1:]...)
		if usePreexec {
			cmds[i].Args = slices.Concat([]string{"/proc/self/exe"}, preexecArgs, []string{"--", cmds[i].Path}, command)
			cmds[i].Path = "/proc/self/exe"
		}

		cmds[i].Dir = dir

		cmds[i].Env = env

		cmds[i].Stderr = os.Stderr
		if quiet {
			cmds[i].Stderr = nil
		}

		cmds[i].SysProcAttr = &syscall.SysProcAttr{
			Setpgid:    true,
			Credential: cred,
		}

		cmds[i].Cancel = func() error {
			inErr := syscall.Kill(-cmds[i].Process.Pid, syscall.SIGTERM)
			if errors.Is(inErr, syscall.ESRCH) {
				return os.ErrProcessDone
			}

			return inErr
		}

		cmds[i].WaitDelay = time.Second * 3
	}
	last := cmds[len(cmds)-1]

	pipes := make([]io.Closer, 0, 2*(len(commands)-1)+2)
	var numStartedCmds, numWaitedCmds int
	var fileIn, fileOut *os.File
	var stdinW, stdoutR *os.File
	var ioWG sync.WaitGroup

	var success bool
	defer func() {
		if success {
			return
		}

		cmdsCancel()
		_ = l.closePipes(pipes)
		if fileIn != nil {
			_ = fileIn.Close()
		}
		if fileOut != nil {
			_ = fileOut.Close()
		}
		if stdinW != nil {
			_ = stdinW.Close()
		}
		if stdoutR != nil {
			_ = stdoutR.Close()
		}
		for _, c := range cmds[numWaitedCmds:numStartedCmds] {
			_ = l.waitCmd(c)
		}

		ioWG.Wait()
	}()

	if opts != nil {
		if opts.FileIn != "" {
			fileIn, err = os.Open(opts.FileIn)
			if err != nil {
				return NewExecError(fmt.Errorf("cannot open %q: %w", opts.FileIn, err))
			}
			cmds[0].Stdin = fileIn
		}
		stdinFile, ok := opts.Stdin.(*os.File)
		if ok {
			cmds[0].Stdin = stdinFile
		}
		if opts.Walk != "" || (opts.Stdin != nil && !ok) || opts.StdinFunc != nil {
			var r, w *os.File
			r, w, err = os.Pipe()
			if err != nil {
				return NewExecError(fmt.Errorf("cannot create stdin pipe: %w", err))
			}
			cmds[0].Stdin = r
			pipes = append(pipes, r)
			stdinW = w
		}

		if opts.FileOut != "" {
			fileOut, err = os.OpenFile(opts.FileOut, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				return NewExecError(fmt.Errorf("cannot create %q: %w", opts.FileOut, err))
			}
			last.Stdout = fileOut
		}
		var stdoutFile *os.File
		stdoutFile, ok = opts.Stdout.(*os.File)
		switch {
		case opts.Stdout == io.Discard:

		case ok:
			last.Stdout = stdoutFile

		case opts.Stdout != nil || opts.StdoutFunc != nil:
			var r, w *os.File
			r, w, err = os.Pipe()
			if err != nil {
				return NewExecError(fmt.Errorf("cannot create stdout pipe: %w", err))
			}
			last.Stdout = w
			pipes = append(pipes, w)
			stdoutR = r
		}
	}

	for i := range len(commands) - 1 {
		var r, w *os.File
		r, w, err = os.Pipe()
		if err != nil {
			return NewExecError(fmt.Errorf("cannot create pipe: %w", err))
		}

		cmds[i].Stdout = w
		cmds[i+1].Stdin = r
		pipes = append(pipes, r, w)
	}

	var stdinErr, stdoutErr error

	if stdinW != nil {
		inW := stdinW
		stdinW = nil
		ioWG.Add(1)

		go func() {
			defer func() {
				_ = inW.Close()
				ioWG.Done()
			}()

			switch {
			case opts.Walk != "":
				stdinErr = l.walkToWriter(opts.Walk, opts.WalkDepthLimit, inW)

			case opts.StdinFunc != nil:
				stdinErr = opts.StdinFunc(inW)

			default:
				stdinErr = CopyAllowingBrokenPipe(inW, opts.Stdin)
			}
		}()
	}

	if stdoutR != nil {
		outR := stdoutR
		stdoutR = nil
		ioWG.Add(1)

		go func() {
			defer func() {
				_ = outR.Close()
				ioWG.Done()
			}()

			switch {
			case opts.StdoutFunc != nil:
				stdoutErr = opts.StdoutFunc(outR)

			default:
				_, stdoutErr = io.Copy(opts.Stdout, outR)
			}
		}()
	}

	var cmdErrs []error
	pids := make([]int, 0, len(cmds))
	for i, c := range cmds {
		err = c.Start()
		if err != nil {
			cmdErrs = append(cmdErrs, fmt.Errorf("cannot start %q: %w", commands[i][0], err))

			break
		}
		pids = append(pids, c.Process.Pid)
		numStartedCmds++
	}
	if opts != nil && opts.AfterStart != nil && len(pids) > 0 {
		opts.AfterStart(pids)
	}
	if len(cmdErrs) > 0 {
		cmdsCancel()
	}

	err = l.closePipes(pipes)
	pipes = nil
	if err != nil {
		cmdErrs = append(cmdErrs, fmt.Errorf("cannot close pipes: %w", err))
	}

	waitErrs := make([]error, numStartedCmds)
	var waitWG sync.WaitGroup
	for i, c := range cmds[:numStartedCmds] {
		numWaitedCmds++
		waitWG.Go(func() {
			inErr := l.waitCmd(c)
			exitErr, ok := errors.AsType[*exec.ExitError](inErr)
			canceledByExec := errors.Is(inErr, context.Canceled) && ctx.Err() == nil
			switch {
			case ok:
				waitErrs[i] = &ExitError{
					Command:    commands[i],
					ExitStatus: exitErr.ExitCode(),
				}

			case canceledByExec:

			case inErr != nil:
				waitErrs[i] = fmt.Errorf("cannot wait %q: %w", commands[i][0], inErr)
				cmdsCancel()
			}
		})
	}
	waitWG.Wait()
	cmdErrs = append(cmdErrs, waitErrs...)

	ioWG.Wait()
	if stdinErr != nil {
		stdinErr = fmt.Errorf("cannot write to stdin: %w", stdinErr)
	}
	if stdoutErr != nil {
		stdoutErr = fmt.Errorf("cannot read from stdout: %w", stdoutErr)
	}

	if fileIn != nil {
		err = fileIn.Close()
		fileIn = nil
		if err != nil {
			stdinErr = fmt.Errorf("cannot close %q: %w", opts.FileIn, err)
		}
	}
	if fileOut != nil {
		err = fileOut.Close()
		fileOut = nil
		if err != nil {
			stdoutErr = fmt.Errorf("cannot close %q: %w", opts.FileOut, err)
		}
	}

	err = NewExecError(slices.Concat([]error{stdinErr}, cmdErrs, []error{stdoutErr})...)
	if err != nil {
		return err
	}

	success = true

	return nil
}

func (l local) execWithoutCommands(opts *Opts) error {
	if opts == nil {
		return nil
	}

	var fileIn, fileOut *os.File
	defer func() {
		if fileIn != nil {
			_ = fileIn.Close()
		}
		if fileOut != nil {
			_ = fileOut.Close()
		}
	}()

	stdin := opts.Stdin
	stdout := opts.Stdout
	if opts.FileIn != "" {
		var err error
		fileIn, err = os.Open(opts.FileIn)
		if err != nil {
			return NewExecError(fmt.Errorf("cannot open %q: %w", opts.FileIn, err))
		}
		stdin = fileIn
	}
	if opts.FileOut != "" {
		var err error
		fileOut, err = os.OpenFile(opts.FileOut, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return NewExecError(fmt.Errorf("cannot create %q: %w", opts.FileOut, err))
		}
		stdout = fileOut
	}
	if stdin == nil {
		stdin = bytes.NewReader(nil)
	}
	if stdout == nil {
		stdout = io.Discard
	}

	if opts.StdinFunc == nil && opts.Walk == "" {
		var stdoutErr error
		if opts.StdoutFunc != nil {
			stdoutErr = opts.StdoutFunc(stdin)
			if stdoutErr != nil {
				stdoutErr = fmt.Errorf("cannot read from stdout: %w", stdoutErr)
			}
		} else {
			_, stdoutErr = io.Copy(linux.HideAppendFile(stdout), stdin)
			if stdoutErr != nil {
				stdoutErr = fmt.Errorf("cannot copy stdin to stdout: %w", stdoutErr)
			}
		}

		closeErr := l.closeFiles(fileIn, fileOut)
		fileIn = nil
		fileOut = nil

		return NewExecError(stdoutErr, closeErr)
	}

	if opts.StdoutFunc == nil {
		var stdinErr error
		if opts.Walk != "" {
			stdinErr = l.walkToWriter(opts.Walk, opts.WalkDepthLimit, stdout)
		} else {
			stdinErr = opts.StdinFunc(linux.HideAppendFile(stdout))
		}
		if stdinErr != nil {
			stdinErr = fmt.Errorf("cannot write to stdin: %w", stdinErr)
		}

		closeErr := l.closeFiles(fileOut)
		fileOut = nil

		return NewExecError(stdinErr, closeErr)
	}

	r, w, err := os.Pipe()
	if err != nil {
		return NewExecError(fmt.Errorf("cannot create pipe: %w", err))
	}

	var ioWG sync.WaitGroup
	var stdinErr, stdoutErr error
	ioWG.Add(2)

	go func() {
		defer func() {
			_ = w.Close()
			ioWG.Done()
		}()

		if opts.Walk != "" {
			stdinErr = l.walkToWriter(opts.Walk, opts.WalkDepthLimit, w)
		} else {
			stdinErr = opts.StdinFunc(w)
		}
	}()

	go func() {
		defer func() {
			_ = r.Close()
			ioWG.Done()
		}()

		stdoutErr = opts.StdoutFunc(r)
	}()

	ioWG.Wait()
	if stdinErr != nil {
		stdinErr = fmt.Errorf("cannot write to stdin: %w", stdinErr)
	}
	if stdoutErr != nil {
		stdoutErr = fmt.Errorf("cannot read from stdout: %w", stdoutErr)
	}

	return NewExecError(stdinErr, stdoutErr)
}

func (local) closeFiles(files ...*os.File) error {
	var errs []error
	for _, f := range files {
		if f == nil {
			continue
		}

		err := f.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot close %q: %w", f.Name(), err))
		}
	}

	return errors.Join(errs...)
}

func (local) inheritEnv(dir string) ([]string, error) {
	env := os.Environ()
	i := slices.IndexFunc(env, func(entry string) bool {
		return strings.HasPrefix(entry, "PWD=")
	})
	if i < 0 {
		return env, nil
	}

	pwd, err := filepath.Abs(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return slices.Delete(env, i, i+1), nil
		}

		return nil, fmt.Errorf("cannot resolve working directory: %w", err)
	}

	env[i] = "PWD=" + pwd

	return env, nil
}

func (local) closePipes(pipes []io.Closer) error {
	var errs []error
	for _, p := range pipes {
		err := p.Close()
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (local) waitCmd(c *exec.Cmd) error {
	err := c.Wait()
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return err
	}

	var status syscall.WaitStatus
	status, ok = exitErr.Sys().(syscall.WaitStatus)
	if ok && status.Signal() == syscall.SIGKILL {
		_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}

	return err
}

func (local) walkToWriter(path string, depthLimit int, w io.Writer) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("cannot open root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	err = fs.WalkDir(root.FS(), ".", func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("cannot read %q: %w", p, walkErr)
		}

		_, inErr := w.Write(append([]byte(p), 0))
		if inErr != nil {
			return fmt.Errorf("cannot write path: %w", inErr)
		}

		if depthLimit > 0 && entry.IsDir() {
			depth := 0
			if p != "." {
				depth = strings.Count(p, "/") + 1
			}
			if depth >= depthLimit {
				return fs.SkipDir
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("cannot walk directory: %w", err)
	}

	err = root.Close()
	if err != nil {
		return fmt.Errorf("cannot close root: %w", err)
	}

	return nil
}
