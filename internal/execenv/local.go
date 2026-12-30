package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/log"
)

type localExecEnv struct {
	enc         cbor.EncMode
	dec         cbor.DecMode
	ambientCaps []uintptr

	runnersMtx sync.Mutex
	runners    map[int]*runnerProcess
}

// StartLocal returns an ExecEnv that wraps the current process.
func StartLocal(context.Context) (ExecEnv, error) {
	enc, dec, err := newCBORCodecs()
	if err != nil {
		return nil, err
	}

	caps := make([]uintptr, unix.CAP_LAST_CAP+1)
	for i := range caps {
		caps[i] = uintptr(i)
	}

	return &localExecEnv{
		enc:         enc,
		dec:         dec,
		ambientCaps: caps,
		runners:     make(map[int]*runnerProcess),
	}, nil
}

func (*localExecEnv) Exec(ctx context.Context, opts *cmd.Opts, commands ...[]string) error {
	return cmd.Pipeline(ctx, nil, opts, commands...)
}

func (*localExecEnv) MakeDir(_ context.Context, path string, mode os.FileMode, parents bool) error {
	return makeDir(path, mode, parents)
}

func (*localExecEnv) MakeTempDir(_ context.Context, dir, pattern string) (string, error) {
	return makeTempDir(dir, pattern)
}

func (*localExecEnv) MakeTempFile(_ context.Context, dir, pattern string) (string, error) {
	return makeTempFile(dir, pattern)
}

func (*localExecEnv) Symlink(_ context.Context, target, link string) error {
	return symlink(target, link)
}

func (*localExecEnv) CopyTree(_ context.Context, source, target string) error {
	return copyTree(source, target)
}

func (*localExecEnv) EditFile(_ context.Context, path string, edit func(io.Reader, io.Writer) error) error {
	return editFile(path, edit)
}

func (*localExecEnv) ChangeOwner(_ context.Context, path string, uid, gid int, recursive bool) error {
	return changeOwner(path, uid, gid, recursive)
}

func (*localExecEnv) ChangeMode(_ context.Context, path string, mode os.FileMode) error {
	return changeMode(path, mode)
}

func (*localExecEnv) ChangeTimes(_ context.Context, path string, t time.Time, recursive bool) error {
	return changeTimes(path, t, recursive)
}

func (*localExecEnv) Remove(_ context.Context, path string, allowMissing, recursive bool) error {
	return remove(path, allowMissing, recursive)
}

func (*localExecEnv) Mount(_ context.Context, source, target, fsType string, flags uintptr, data string) error {
	return mount(source, target, fsType, flags, data)
}

func (*localExecEnv) Unmount(_ context.Context, target string, recursive bool) error {
	return unmount(target, recursive)
}

func (le *localExecEnv) Spawn(ctx context.Context, opts SpawnOpts) (ExecEnv, error) {
	return spawn(ctx, le, opts)
}

func (le *localExecEnv) spawnRunner(ctx context.Context, kind SpawnKind, dir string, umask *int, env []string) (*isolatedExecEnv, error) {
	var initialize func(ctx context.Context, pid int) error
	if kind == SpawnKindUserNS {
		initialize = func(ctx context.Context, pid int) error {
			inErr := applyMap(ctx, pid, 65536)
			if inErr != nil {
				return fmt.Errorf("cannot apply UID/GID map: %w", inErr)
			}

			return nil
		}
	}

	child, runnerCmd, runnerCancel, err := le.startRunner(ctx, kind, dir, umask, env, time.Second*7, initialize)
	if err != nil {
		return nil, fmt.Errorf("cannot start runner: %w", err)
	}

	var registered bool
	defer func() {
		if registered {
			return
		}

		runnerCancel()
		_ = runnerCmd.Wait()
	}()

	func() {
		le.runnersMtx.Lock()
		defer le.runnersMtx.Unlock()

		if le.runners == nil {
			err = errors.New("stopped")

			return
		}

		le.runners[child.outerPID] = newRunnerProcess(runnerCmd, runnerCancel, nil)

		registered = true
	}()
	if err != nil {
		return nil, fmt.Errorf("cannot register runner: %w", err)
	}

	return child, nil
}

func (le *localExecEnv) startRunner(ctx context.Context, kind SpawnKind, dir string, umask *int, env []string, reapTimeout time.Duration,
	initialize func(ctx context.Context, pid int) error) (*isolatedExecEnv, *exec.Cmd, context.CancelFunc, error,
) {
	ownFD := -1
	runnerFD := -1
	var ownSocket, runnerSocket *os.File
	var runnerCmd *exec.Cmd
	var runnerCancel context.CancelFunc
	var rawConn net.Conn

	var success bool
	defer func() {
		if success {
			return
		}

		if runnerCmd != nil && runnerCmd.Process != nil {
			_ = runnerCmd.Process.Kill()
			_ = runnerCmd.Wait()
		}
		if runnerCancel != nil {
			runnerCancel()
		}
		if rawConn != nil {
			_ = rawConn.Close()
		}
		if runnerSocket != nil {
			_ = runnerSocket.Close()
		} else if runnerFD >= 0 {
			_ = unix.Close(runnerFD)
		}
		if ownSocket != nil {
			_ = ownSocket.Close()
		} else if ownFD >= 0 {
			_ = unix.Close(ownFD)
		}
	}()

	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot create socket pair: %w", err)
	}
	ownFD = fds[0]
	runnerFD = fds[1]

	var maxMsgSize int
	maxMsgSize, err = unix.GetsockoptInt(ownFD, unix.SOL_SOCKET, unix.SO_SNDBUF)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot determine max message size: %w", err)
	}

	ownSocket = os.NewFile(uintptr(ownFD), string(kind)+"_own")
	if ownSocket == nil {
		return nil, nil, nil, errors.New("cannot create own socket")
	}
	ownFD = -1
	rawConn, err = net.FileConn(ownSocket)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot create connection: %w", err)
	}
	err = ownSocket.Close()
	ownSocket = nil
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot close own socket: %w", err)
	}
	conn, ok := rawConn.(*net.UnixConn)
	if !ok {
		return nil, nil, nil, fmt.Errorf("invalid connection type %T", rawConn)
	}

	runnerSocket = os.NewFile(uintptr(runnerFD), string(kind)+"_runner")
	if runnerSocket == nil {
		return nil, nil, nil, errors.New("cannot create runner socket")
	}
	runnerFD = -1

	var runnerCtx context.Context
	//nolint:govet // runnerCancel is called in the deferred cleanup.
	runnerCtx, runnerCancel = context.WithCancel(context.WithoutCancel(ctx))
	runnerCmd = exec.CommandContext(runnerCtx, "/proc/self/exe")
	runnerCmd.Env = slices.Concat(kind.baseEnv(), env, []string{envkRunner + "=" + string(kind)})
	runnerCmd.Dir = dir
	runnerCmd.Stdin = os.Stdin
	runnerCmd.Stdout = os.Stdout
	runnerCmd.Stderr = os.Stderr
	runnerCmd.ExtraFiles = []*os.File{runnerSocket}
	runnerCmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: kind.cloneFlags(),
	}
	if kind == SpawnKindUserNS {
		runnerCmd.SysProcAttr.AmbientCaps = le.ambientCaps
	}
	runnerCmd.Cancel = nil
	runnerCmd.WaitDelay = reapTimeout / 8 * 9

	err = runnerCmd.Start()
	if err != nil {
		//nolint:govet // runnerCancel is called in the deferred cleanup.
		return nil, nil, nil, fmt.Errorf("cannot start runner process: %w", err)
	}

	err = runnerSocket.Close()
	runnerSocket = nil
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot close runner socket: %w", err)
	}

	if initialize != nil {
		err = initialize(ctx, runnerCmd.Process.Pid)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("cannot initialize runner: %w", err)
		}
	}

	var child *isolatedExecEnv
	child, err = initNamespace(ctx, runnerCtx, runnerCancel, conn, umask, le, runnerCmd.Process.Pid, reapTimeout, le.enc, le.dec,
		maxMsgSize)
	if err != nil {
		return nil, nil, nil, err
	}

	log.Debug(ctx, "Runner started", "kind", kind, "pid", runnerCmd.Process.Pid)

	success = true

	return child, runnerCmd, runnerCancel, nil
}

func (le *localExecEnv) Stop(ctx context.Context) error {
	le.runnersMtx.Lock()
	defer le.runnersMtx.Unlock()

	for _, r := range le.runners {
		r.cancel()
	}

	var errs []error
	for pid, r := range le.runners {
		err := r.wait()
		if err != nil {
			errs = append(errs, fmt.Errorf("runner process failed: %w", err))
		}
		log.Debug(ctx, "Runner stopped", "pid", pid)
	}
	le.runners = nil

	return errors.Join(errs...)
}

func (le *localExecEnv) reapRunner(_ context.Context, pid int) error {
	var child *runnerProcess
	var ok bool
	func() {
		le.runnersMtx.Lock()
		defer le.runnersMtx.Unlock()

		child, ok = le.runners[pid]
		delete(le.runners, pid)
	}()
	if !ok {
		return fmt.Errorf("unknown child PID %d", pid)
	}

	child.cancel()
	err := child.wait()
	if err != nil {
		return fmt.Errorf("runner process failed: %w", err)
	}

	return nil
}
