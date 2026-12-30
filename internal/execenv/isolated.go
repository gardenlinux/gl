package execenv

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/log"
)

type isolatedExecEnv struct {
	reapTimeout time.Duration
	parent      runnerParent
	outerPID    int
	maxMsgSize  int
	enc         cbor.EncMode
	dec         cbor.DecMode

	sendMtx sync.Mutex
	socket  *net.UnixConn

	pendingMtx  sync.Mutex
	pendingMsgs map[string]chan *response

	readErr error

	runnerCtx    context.Context
	runnerCancel context.CancelFunc

	stoppedMtx sync.Mutex
	stopped    bool
}

type execParams struct {
	Commands        [][]string `mapstructure:"commands"`
	Dir             string     `mapstructure:"dir,omitzero"`
	UID             *int       `mapstructure:"uid,omitzero"`
	GID             *int       `mapstructure:"gid,omitzero"`
	Umask           *int       `mapstructure:"umask,omitzero"`
	ClearEnv        bool       `mapstructure:"clear_env,omitzero"`
	Env             []string   `mapstructure:"env,omitzero"`
	Walk            string     `mapstructure:"walk,omitzero"`
	WalkDepthLimit  int        `mapstructure:"walk_depth_limit,omitzero"`
	FileIn          string     `mapstructure:"file_in,omitzero"`
	Stdin           bool       `mapstructure:"stdin,omitzero"`
	FileOut         string     `mapstructure:"file_out,omitzero"`
	Stdout          bool       `mapstructure:"stdout,omitzero"`
	AllowBrokenPipe bool       `mapstructure:"allow_broken_pipe,omitzero"`
	Quiet           bool       `mapstructure:"quiet,omitzero"`
}

type execResult struct {
	Errs []execResultErr `mapstructure:"errs,deep,omitzero"`
}

type execResultErr struct {
	Err        string   `mapstructure:"err,omitzero"`
	Command    []string `mapstructure:"command,omitzero"`
	ExitStatus int      `mapstructure:"exit_status,omitzero"`
}

func (ie *isolatedExecEnv) Exec(ctx context.Context, opts *cmd.Opts, commands ...[]string) error {
	err := cmd.ValidateOpts(opts, commands)
	if err != nil {
		return cmd.NewExecError(err)
	}
	if opts != nil && opts.AfterStart != nil {
		return cmd.NewExecError(errors.New("invalid options: AfterStart is not supported in a namespace"))
	}

	var dir string
	var uid, gid, umask *int
	var clearEnv bool
	var env []string
	var walk string
	var walkDepthLimit int
	var fileIn, fileOut string
	var quiet bool
	if opts != nil {
		dir = opts.Dir
		uid = opts.UID
		gid = opts.GID
		umask = opts.Umask
		clearEnv = opts.ClearEnv
		env = slices.Clone(opts.Env)
		walk = opts.Walk
		walkDepthLimit = opts.WalkDepthLimit
		fileIn = opts.FileIn
		fileOut = opts.FileOut
		quiet = opts.Quiet
	}

	var fds []int
	var stdinR, stdinW, stdoutR, stdoutW *os.File
	var stdin, stdout, allowBrokenPipe bool
	var ioWG sync.WaitGroup

	var success bool
	defer func() {
		if success {
			return
		}

		for _, fd := range fds {
			_ = unix.Close(fd)
		}
		if stdinR != nil {
			_ = stdinR.Close()
		}
		if stdinW != nil {
			_ = stdinW.Close()
		}
		if stdoutR != nil {
			_ = stdoutR.Close()
		}
		if stdoutW != nil {
			_ = stdoutW.Close()
		}

		ioWG.Wait()
	}()

	if opts != nil {
		if opts.Stdin != nil || opts.StdinFunc != nil {
			stdin = true
			f, ok := opts.Stdin.(*os.File)
			if ok {
				var dup int
				dup, err = unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot dup stdin: %w", err))
				}
				fds = append(fds, dup)
			} else {
				stdinR, stdinW, err = os.Pipe()
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot create stdin pipe: %w", err))
				}

				var dup int
				dup, err = unix.FcntlInt(stdinR.Fd(), unix.F_DUPFD_CLOEXEC, 0)
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot dup stdin pipe: %w", err))
				}
				fds = append(fds, dup)

				err = stdinR.Close()
				stdinR = nil
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot close stdin pipe read end: %w", err))
				}
			}
		}

		if opts.Stdout != nil || opts.StdoutFunc != nil {
			f, ok := opts.Stdout.(*os.File)

			switch {
			case opts.Stdout == io.Discard:

			case ok:
				stdout = true
				var dup int
				dup, err = unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot dup stdout: %w", err))
				}
				fds = append(fds, dup)

			default:
				stdout = true
				allowBrokenPipe = len(commands) == 0 && opts.Walk == ""
				stdoutR, stdoutW, err = os.Pipe()
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot create stdout pipe: %w", err))
				}

				var dup int
				dup, err = unix.FcntlInt(stdoutW.Fd(), unix.F_DUPFD_CLOEXEC, 0)
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot dup stdout pipe: %w", err))
				}
				fds = append(fds, dup)

				err = stdoutW.Close()
				stdoutW = nil
				if err != nil {
					return cmd.NewExecError(fmt.Errorf("cannot close stdout pipe write end: %w", err))
				}
			}
		}
	}

	var rawExecParams map[string]any
	rawExecParams, err = toPayload(&execParams{
		Commands:        commands,
		Dir:             dir,
		UID:             uid,
		GID:             gid,
		Umask:           umask,
		ClearEnv:        clearEnv,
		Env:             env,
		Walk:            walk,
		WalkDepthLimit:  walkDepthLimit,
		FileIn:          fileIn,
		Stdin:           stdin,
		FileOut:         fileOut,
		Stdout:          stdout,
		AllowBrokenPipe: allowBrokenPipe,
		Quiet:           quiet,
	})
	if err != nil {
		return cmd.NewExecError(fmt.Errorf("cannot encode exec params: %w", err))
	}

	var stdinErr, stdoutErr error

	if stdinW != nil {
		ioWG.Add(1)
		go func(w *os.File) {
			defer func() {
				_ = w.Close()
				ioWG.Done()
			}()

			if opts.StdinFunc != nil {
				stdinErr = opts.StdinFunc(w)
			} else {
				stdinErr = cmd.CopyAllowingBrokenPipe(w, opts.Stdin)
			}
		}(stdinW)
		stdinW = nil
	}

	if stdoutR != nil {
		ioWG.Add(1)
		go func(r *os.File) {
			defer func() {
				_ = r.Close()
				ioWG.Done()
			}()

			if opts.StdoutFunc != nil {
				stdoutErr = opts.StdoutFunc(r)
			} else {
				_, stdoutErr = io.Copy(opts.Stdout, r)
			}
		}(stdoutR)
		stdoutR = nil
	}

	invokeFDs := fds
	fds = nil

	var resp *response
	resp, err = ie.invoke(ctx, &request{
		Type:    "exec",
		Payload: rawExecParams,
		fds:     invokeFDs,
	})

	ioWG.Wait()
	if stdinErr != nil {
		stdinErr = fmt.Errorf("cannot write to stdin: %w", stdinErr)
	}
	if stdoutErr != nil {
		stdoutErr = fmt.Errorf("cannot read from stdout: %w", stdoutErr)
	}
	if err != nil {
		return cmd.NewExecError(stdinErr, err, stdoutErr)
	}

	var execRes *execResult
	execRes, err = fromPayload[execResult](resp.Payload)
	if err != nil {
		return cmd.NewExecError(stdinErr, fmt.Errorf("invalid exec result: %w", err), stdoutErr)
	}

	errs := []error{stdinErr}
	for _, resultErr := range execRes.Errs {
		if len(resultErr.Command) > 0 {
			errs = append(errs, &cmd.ExitError{
				Command:    resultErr.Command,
				ExitStatus: resultErr.ExitStatus,
			})
		} else {
			errs = append(errs, errors.New(resultErr.Err))
		}
	}
	errs = append(errs, stdoutErr)

	err = cmd.NewExecError(errs...)
	if err != nil {
		return err
	}
	success = true

	return nil
}

type mkdirParams struct {
	Path    string `mapstructure:"path"`
	Mode    uint32 `mapstructure:"mode"`
	Parents bool   `mapstructure:"parents,omitzero"`
}

func (ie *isolatedExecEnv) MakeDir(ctx context.Context, path string, mode os.FileMode, parents bool) error {
	rawParams, err := toPayload(&mkdirParams{
		Path:    path,
		Mode:    uint32(mode),
		Parents: parents,
	})
	if err != nil {
		return fmt.Errorf("cannot encode make_dir params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "make_dir",
		Payload: rawParams,
	})

	return err
}

type mkdirTempParams struct {
	Dir     string `mapstructure:"dir,omitzero"`
	Pattern string `mapstructure:"pattern,omitzero"`
}

type mkdirTempResult struct {
	Path string `mapstructure:"path"`
}

func (ie *isolatedExecEnv) MakeTempDir(ctx context.Context, dir, pattern string) (string, error) {
	rawParams, err := toPayload(&mkdirTempParams{
		Dir:     dir,
		Pattern: pattern,
	})
	if err != nil {
		return "", fmt.Errorf("cannot encode make_temp_dir params: %w", err)
	}

	var resp *response
	resp, err = ie.invoke(ctx, &request{
		Type:    "make_temp_dir",
		Payload: rawParams,
	})
	if err != nil {
		return "", err
	}

	var res *mkdirTempResult
	res, err = fromPayload[mkdirTempResult](resp.Payload)
	if err != nil {
		return "", fmt.Errorf("invalid make_temp_dir result: %w", err)
	}

	return res.Path, nil
}

type mkfileTempParams struct {
	Dir     string `mapstructure:"dir,omitzero"`
	Pattern string `mapstructure:"pattern,omitzero"`
}

type mkfileTempResult struct {
	Path string `mapstructure:"path"`
}

func (ie *isolatedExecEnv) MakeTempFile(ctx context.Context, dir, pattern string) (string, error) {
	rawParams, err := toPayload(&mkfileTempParams{
		Dir:     dir,
		Pattern: pattern,
	})
	if err != nil {
		return "", fmt.Errorf("cannot encode make_temp_file params: %w", err)
	}

	var resp *response
	resp, err = ie.invoke(ctx, &request{
		Type:    "make_temp_file",
		Payload: rawParams,
	})
	if err != nil {
		return "", err
	}

	var res *mkfileTempResult
	res, err = fromPayload[mkfileTempResult](resp.Payload)
	if err != nil {
		return "", fmt.Errorf("invalid make_temp_file result: %w", err)
	}

	return res.Path, nil
}

type symlinkParams struct {
	Target string `mapstructure:"target"`
	Link   string `mapstructure:"link"`
}

func (ie *isolatedExecEnv) Symlink(ctx context.Context, target, link string) error {
	rawParams, err := toPayload(&symlinkParams{
		Target: target,
		Link:   link,
	})
	if err != nil {
		return fmt.Errorf("cannot encode symlink params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "symlink",
		Payload: rawParams,
	})

	return err
}

type copyTreeParams struct {
	Source string `mapstructure:"source"`
	Target string `mapstructure:"target"`
}

func (ie *isolatedExecEnv) CopyTree(ctx context.Context, source, target string) error {
	rawParams, err := toPayload(&copyTreeParams{
		Source: source,
		Target: target,
	})
	if err != nil {
		return fmt.Errorf("cannot encode copy_tree params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "copy_tree",
		Payload: rawParams,
	})

	return err
}

type editFileBeginParams struct {
	Path string `mapstructure:"path"`
}

type editFileFinalizeParams struct {
	Path   string `mapstructure:"path"`
	Commit bool   `mapstructure:"commit,omitzero"`
}

func (ie *isolatedExecEnv) EditFile(ctx context.Context, path string, edit func(io.Reader, io.Writer) error) error {
	beginParams, err := toPayload(&editFileBeginParams{
		Path: path,
	})
	if err != nil {
		return fmt.Errorf("cannot encode edit_file_begin params: %w", err)
	}

	var fds []int
	var sourceR, sourceW, resultR, resultW *os.File
	var active bool

	var success bool
	defer func() {
		if success {
			return
		}

		for _, fd := range fds {
			_ = unix.Close(fd)
		}

		if sourceR != nil {
			_ = sourceR.Close()
		}
		if sourceW != nil {
			_ = sourceW.Close()
		}
		if resultR != nil {
			_ = resultR.Close()
		}
		if resultW != nil {
			_ = resultW.Close()
		}

		if active {
			finalizeParams, inErr := toPayload(&editFileFinalizeParams{
				Path: path,
			})
			if inErr == nil {
				_, _ = ie.invoke(context.WithoutCancel(ctx), &request{
					Type:    "edit_file_finalize",
					Payload: finalizeParams,
				})
			}
		}
	}()

	sourceR, sourceW, err = os.Pipe()
	if err != nil {
		return fmt.Errorf("cannot create source pipe: %w", err)
	}

	var dup int
	dup, err = unix.FcntlInt(sourceW.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("cannot dup source pipe: %w", err)
	}
	fds = append(fds, dup)

	err = sourceW.Close()
	sourceW = nil
	if err != nil {
		return fmt.Errorf("cannot close source pipe write end: %w", err)
	}

	resultR, resultW, err = os.Pipe()
	if err != nil {
		return fmt.Errorf("cannot create result pipe: %w", err)
	}

	dup, err = unix.FcntlInt(resultR.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("cannot dup result pipe: %w", err)
	}
	fds = append(fds, dup)

	err = resultR.Close()
	resultR = nil
	if err != nil {
		return fmt.Errorf("cannot close result pipe read end: %w", err)
	}

	var editErr error
	var editWG sync.WaitGroup

	editWG.Add(1)
	go func(r, w *os.File) {
		defer func() {
			_ = r.Close()
			_ = w.Close()
			editWG.Done()
		}()

		editErr = edit(r, w)
	}(sourceR, resultW)
	sourceR = nil
	resultW = nil

	invokeFDs := fds
	fds = nil

	_, err = ie.invoke(ctx, &request{
		Type:    "edit_file_begin",
		Payload: beginParams,
		fds:     invokeFDs,
	})
	active = err == nil

	editWG.Wait()
	if editErr != nil {
		err = errors.Join(err, fmt.Errorf("cannot edit: %w", editErr))
	}
	if err != nil {
		return err
	}

	var finalizeParams map[string]any
	finalizeParams, err = toPayload(&editFileFinalizeParams{
		Path:   path,
		Commit: true,
	})
	if err != nil {
		return fmt.Errorf("cannot encode edit_file_finalize params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "edit_file_finalize",
		Payload: finalizeParams,
	})
	active = false
	if err != nil {
		return err
	}

	success = true

	return nil
}

type chownParams struct {
	Path      string `mapstructure:"path"`
	UID       int    `mapstructure:"uid"`
	GID       int    `mapstructure:"gid"`
	Recursive bool   `mapstructure:"recursive,omitzero"`
}

func (ie *isolatedExecEnv) ChangeOwner(ctx context.Context, path string, uid, gid int, recursive bool) error {
	rawParams, err := toPayload(&chownParams{
		Path:      path,
		UID:       uid,
		GID:       gid,
		Recursive: recursive,
	})
	if err != nil {
		return fmt.Errorf("cannot encode change_owner params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "change_owner",
		Payload: rawParams,
	})

	return err
}

type chmodParams struct {
	Path string `mapstructure:"path"`
	Mode uint32 `mapstructure:"mode"`
}

func (ie *isolatedExecEnv) ChangeMode(ctx context.Context, path string, mode os.FileMode) error {
	rawParams, err := toPayload(&chmodParams{
		Path: path,
		Mode: uint32(mode),
	})
	if err != nil {
		return fmt.Errorf("cannot encode change_mode params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "change_mode",
		Payload: rawParams,
	})

	return err
}

type chtimesParams struct {
	Path      string `mapstructure:"path"`
	T         int64  `mapstructure:"t"`
	Recursive bool   `mapstructure:"recursive,omitzero"`
}

func (ie *isolatedExecEnv) ChangeTimes(ctx context.Context, path string, t time.Time, recursive bool) error {
	rawParams, err := toPayload(&chtimesParams{
		Path:      path,
		T:         t.UnixNano(),
		Recursive: recursive,
	})
	if err != nil {
		return fmt.Errorf("cannot encode change_times params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "change_times",
		Payload: rawParams,
	})

	return err
}

type removeParams struct {
	Path         string `mapstructure:"path"`
	AllowMissing bool   `mapstructure:"allow_missing,omitzero"`
	Recursive    bool   `mapstructure:"recursive,omitzero"`
}

func (ie *isolatedExecEnv) Remove(ctx context.Context, path string, allowMissing, recursive bool) error {
	rawParams, err := toPayload(&removeParams{
		Path:         path,
		AllowMissing: allowMissing,
		Recursive:    recursive,
	})
	if err != nil {
		return fmt.Errorf("cannot encode remove params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "remove",
		Payload: rawParams,
	})

	return err
}

type mountParams struct {
	Source string `mapstructure:"source"`
	Target string `mapstructure:"target"`
	FSType string `mapstructure:"fstype,omitzero"`
	Flags  uint64 `mapstructure:"flags,omitzero"`
	Data   string `mapstructure:"data,omitzero"`
}

func (ie *isolatedExecEnv) Mount(ctx context.Context, source, target, fsType string, flags uintptr, data string) error {
	rawParams, err := toPayload(&mountParams{
		Source: source,
		Target: target,
		FSType: fsType,
		Flags:  uint64(flags),
		Data:   data,
	})
	if err != nil {
		return fmt.Errorf("cannot encode mount params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "mount",
		Payload: rawParams,
	})

	return err
}

type unmountParams struct {
	Target    string `mapstructure:"target"`
	Recursive bool   `mapstructure:"recursive,omitzero"`
}

func (ie *isolatedExecEnv) Unmount(ctx context.Context, target string, recursive bool) error {
	rawParams, err := toPayload(&unmountParams{
		Target:    target,
		Recursive: recursive,
	})
	if err != nil {
		return fmt.Errorf("cannot encode unmount params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "unmount",
		Payload: rawParams,
	})

	return err
}

func (ie *isolatedExecEnv) Spawn(ctx context.Context, opts SpawnOpts) (ExecEnv, error) {
	return spawn(ctx, ie, opts)
}

type initParams struct {
	ReapTimeoutMS int  `mapstructure:"reap_timeout_ms,omitzero"`
	Umask         *int `mapstructure:"umask,omitzero"`
}

type spawnRunnerParams struct {
	Kind SpawnKind `mapstructure:"kind"`
	Dir  string    `mapstructure:"dir,omitzero"`
	Env  []string  `mapstructure:"env,omitzero"`
}

type spawnRunnerResult struct {
	PID int `mapstructure:"pid"`
}

func (ie *isolatedExecEnv) spawnRunner(ctx context.Context, kind SpawnKind, dir string, umask *int, env []string) (*isolatedExecEnv, error,
) {
	ownFD := -1
	runnerFD := -1
	var ownSocket *os.File
	var runnerCancel context.CancelFunc
	var rawConn net.Conn
	var spawnNSRes *spawnRunnerResult

	var success bool
	defer func() {
		if success {
			return
		}

		if runnerCancel != nil {
			runnerCancel()
		}
		if rawConn != nil {
			_ = rawConn.Close()
		}
		if runnerFD >= 0 {
			_ = unix.Close(runnerFD)
		}
		if ownSocket != nil {
			_ = ownSocket.Close()
		} else if ownFD >= 0 {
			_ = unix.Close(ownFD)
		}
		if spawnNSRes != nil {
			_ = ie.reapRunner(context.WithoutCancel(ctx), spawnNSRes.PID)
		}
	}()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot create socket pair: %w", err)
	}
	ownFD = fds[0]
	runnerFD = fds[1]

	ownSocket = os.NewFile(uintptr(ownFD), string(kind)+"_own")
	if ownSocket == nil {
		return nil, errors.New("cannot create own socket")
	}
	ownFD = -1
	rawConn, err = net.FileConn(ownSocket)
	if err != nil {
		return nil, fmt.Errorf("cannot create connection: %w", err)
	}
	err = ownSocket.Close()
	ownSocket = nil
	if err != nil {
		return nil, fmt.Errorf("cannot close own socket: %w", err)
	}
	conn, ok := rawConn.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("invalid connection type %T", rawConn)
	}

	var rawSpawnNSParams map[string]any
	rawSpawnNSParams, err = toPayload(&spawnRunnerParams{
		Kind: kind,
		Dir:  dir,
		Env:  env,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot encode spawn_runner params: %w", err)
	}

	invokeFD := runnerFD
	runnerFD = -1

	var resp *response
	resp, err = ie.invoke(ctx, &request{
		Type:    "spawn_runner",
		Payload: rawSpawnNSParams,
		fds:     []int{invokeFD},
	})
	if err != nil {
		return nil, err
	}

	spawnNSRes, err = fromPayload[spawnRunnerResult](resp.Payload)
	if err != nil {
		return nil, fmt.Errorf("invalid spawn_runner result: %w", err)
	}

	var runnerCtx context.Context
	runnerCtx, runnerCancel = context.WithCancel(ie.runnerCtx)

	var child *isolatedExecEnv
	child, err = initNamespace(ctx, runnerCtx, runnerCancel, conn, umask, ie, spawnNSRes.PID, ie.reapTimeout/5*4, ie.enc, ie.dec,
		ie.maxMsgSize)
	if err != nil {
		return nil, err
	}

	log.Debug(ctx, "Namespace runner started", "kind", kind, "pid", spawnNSRes.PID)

	success = true

	return child, nil
}

func initNamespace(ctx, runnerCtx context.Context, runnerCancel context.CancelFunc, conn *net.UnixConn, umask *int, parent runnerParent,
	outerPID int, reapTimeout time.Duration, enc cbor.EncMode, dec cbor.DecMode, maxMsgSize int,
) (*isolatedExecEnv, error) {
	env := &isolatedExecEnv{
		reapTimeout:  reapTimeout,
		parent:       parent,
		outerPID:     outerPID,
		maxMsgSize:   maxMsgSize,
		enc:          enc,
		dec:          dec,
		socket:       conn,
		pendingMsgs:  make(map[string]chan *response),
		runnerCtx:    runnerCtx,
		runnerCancel: runnerCancel,
	}
	context.AfterFunc(runnerCtx, func() {
		_ = conn.Close()
	})
	go env.receive()

	rawInitParams, err := toPayload(&initParams{
		ReapTimeoutMS: int(env.reapTimeout.Milliseconds()),
		Umask:         umask,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot encode init params: %w", err)
	}

	_, err = env.invoke(ctx, &request{
		Type:    "init",
		Payload: rawInitParams,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot initialize runner: %w", err)
	}

	return env, nil
}

func (ie *isolatedExecEnv) receive() {
	buf := make([]byte, ie.maxMsgSize)
	defer func() {
		ie.runnerCancel()

		ie.pendingMtx.Lock()
		defer ie.pendingMtx.Unlock()

		for _, ch := range ie.pendingMsgs {
			close(ch)
		}
		ie.pendingMsgs = nil
	}()

	for {
		n, _, flags, _, err := ie.socket.ReadMsgUnix(buf, nil)
		if err != nil {
			ie.readErr = err

			return
		}
		if n == 0 {
			ie.readErr = errors.New("connection is closed")

			return
		}
		if flags&unix.MSG_TRUNC != 0 {
			ie.readErr = fmt.Errorf("invalid response: exceeds limit of %d bytes", ie.maxMsgSize)

			return
		}

		var resp *response
		resp, err = unmarshalResponse(ie.dec, buf[:n])
		if err != nil {
			ie.readErr = fmt.Errorf("invalid response: %w", err)

			return
		}

		var respCh chan *response
		var ok bool
		func() {
			ie.pendingMtx.Lock()
			defer ie.pendingMtx.Unlock()

			respCh, ok = ie.pendingMsgs[resp.ID]
		}()
		if ok {
			respCh <- resp
		}
	}
}

func (ie *isolatedExecEnv) Stop(ctx context.Context) error {
	var stopped bool
	func() {
		ie.stoppedMtx.Lock()
		defer ie.stoppedMtx.Unlock()

		stopped = ie.stopped
		ie.stopped = true
	}()
	if stopped {
		return nil
	}

	closeErr := ie.socket.Close()
	ie.runnerCancel()
	reapErr := ie.parent.reapRunner(ctx, ie.outerPID)

	return errors.Join(closeErr, reapErr)
}

type reapRunnerParams struct {
	PID int `mapstructure:"pid"`
}

func (ie *isolatedExecEnv) reapRunner(ctx context.Context, pid int) error {
	rawReapNSParams, err := toPayload(&reapRunnerParams{
		PID: pid,
	})
	if err != nil {
		return fmt.Errorf("cannot encode reap_runner params: %w", err)
	}

	_, err = ie.invoke(ctx, &request{
		Type:    "reap_runner",
		Payload: rawReapNSParams,
	})

	return err
}

func (ie *isolatedExecEnv) invoke(ctx context.Context, req *request) (*response, error) {
	var success bool
	defer func() {
		if success {
			return
		}

		for _, fd := range req.fds {
			_ = unix.Close(fd)
		}
	}()

	var id [8]byte
	_, _ = rand.Read(id[:])
	req.ID = base64.RawURLEncoding.EncodeToString(id[:])
	req.Canceled = ctx.Err() != nil

	respCh := make(chan *response, 1)

	var err error
	func() {
		ie.pendingMtx.Lock()
		defer ie.pendingMtx.Unlock()

		if ie.pendingMsgs == nil {
			err = errors.New("connection is closed")

			return
		}
		ie.pendingMsgs[req.ID] = respCh
	}()
	if err != nil {
		return nil, err
	}

	defer func() {
		ie.pendingMtx.Lock()
		defer ie.pendingMtx.Unlock()

		delete(ie.pendingMsgs, req.ID)
	}()

	var rawReq []byte
	rawReq, err = marshalRequest(ie.enc, req)
	if err != nil {
		return nil, fmt.Errorf("invalid request: %w", err)
	}
	if len(rawReq) > ie.maxMsgSize {
		return nil, fmt.Errorf("invalid request: length %d exceeds limit of %d bytes", len(rawReq), ie.maxMsgSize)
	}
	var oob []byte
	if len(req.fds) > 0 {
		oob = unix.UnixRights(req.fds...)
	}

	func() {
		ie.sendMtx.Lock()
		defer ie.sendMtx.Unlock()

		_, _, err = ie.socket.WriteMsgUnix(rawReq, oob, nil)
	}()
	var closeErrs []error
	for _, fd := range req.fds {
		closeErr := unix.Close(fd)
		if closeErr != nil {
			closeErrs = append(closeErrs, fmt.Errorf("cannot close fd %d: %w", fd, closeErr))
		}
	}
	success = true
	if len(closeErrs) > 0 {
		err = errors.Join(append([]error{err}, closeErrs...)...)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot send request: %w", err)
	}

	var resp *response
	var ok bool
	select {
	case resp, ok = <-respCh:

	case <-ctx.Done():
		err = ie.cancel(req.ID)
		if err != nil {
			return nil, fmt.Errorf("cannot cancel request: %w", err)
		}

		resp, ok = <-respCh
	}
	if !ok {
		return nil, fmt.Errorf("connection is closed: %w", ie.readErr)
	}
	if resp.Error != "" {
		return nil, errors.New(resp.Error)
	}

	return resp, nil
}

func (ie *isolatedExecEnv) cancel(id string) error {
	rawReq, err := marshalRequest(ie.enc, &request{
		ID:   id,
		Type: "cancel",
	})
	if err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}

	ie.sendMtx.Lock()
	defer ie.sendMtx.Unlock()

	_, _, err = ie.socket.WriteMsgUnix(rawReq, nil, nil)

	return err
}
