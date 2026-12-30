package execenv

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/fxamacker/cbor/v2"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cmd"
)

// envkRunner is the environment variable that triggers a runner of the given SpawnKind at startup.
const envkRunner = "_GL_RUNNER"

//nolint:gochecknoinits // Runner re-exec detection must run before main.
func init() {
	if testing.Testing() {
		return
	}

	RunnerMain()
}

// RunnerMain runs the runner loop when this process is a reexeced execenv runner.
func RunnerMain() {
	kind := SpawnKind(os.Getenv(envkRunner))
	switch kind {
	case SpawnKindUserNS, SpawnKindMountNS, SpawnKindPIDMountNS, SpawnKindContainer:

	default:
		return
	}
	_ = os.Unsetenv(envkRunner)

	ignoredSigCh := make(chan os.Signal, 1)
	signal.Notify(ignoredSigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)

	//nolint:revive // This is the main function when running as a reexeced runner.
	os.Exit(run(kind))
}

func run(kind SpawnKind) int {
	var err error
	switch kind {
	case SpawnKindUserNS:
		err = runNS()

	case SpawnKindMountNS, SpawnKindPIDMountNS:
		err = runMountNS()

	case SpawnKindContainer:
		err = runContainer()

	default:
		err = fmt.Errorf("unknown kind %q", kind)
	}
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %s\n", err.Error())

		return 1
	}

	return 0
}

func runContainer() error {
	_ = unix.Umask(0o022)

	err := setupContainerMounts()
	if err != nil {
		return fmt.Errorf("cannot set up container mounts: %w", err)
	}

	err = pivotRoot()
	if err != nil {
		return fmt.Errorf("cannot pivot: %w", err)
	}

	return runMountNS()
}

func setupContainerMounts() error {
	err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, "")
	if err != nil {
		return fmt.Errorf("cannot set / propagation to slave: %w", err)
	}

	err = unix.Mount(".", ".", "", unix.MS_BIND|unix.MS_REC, "")
	if err != nil {
		return fmt.Errorf("cannot rbind working directory: %w", err)
	}

	var dir string
	dir, err = os.Getwd()
	if err != nil {
		return fmt.Errorf("cannot get working directory: %w", err)
	}
	err = unix.Chdir(dir)
	if err != nil {
		return fmt.Errorf("cannot refresh working directory: %w", err)
	}

	err = unix.Mount("none", "proc", "proc", 0, "")
	if err != nil {
		return fmt.Errorf("cannot mount /proc: %w", err)
	}

	err = unix.Mount("none", "sys", "sysfs", unix.MS_RDONLY, "")
	if err != nil {
		fallbackErr := unix.Mount("none", "sys", "tmpfs", unix.MS_RDONLY, "size=0")
		if fallbackErr != nil {
			return fmt.Errorf("cannot mount /sys: %w", errors.Join(err, fallbackErr))
		}
	}

	err = unix.Mount("none", "dev", "tmpfs", 0, "mode=0755")
	if err != nil {
		return fmt.Errorf("cannot mount /dev: %w", err)
	}

	err = unix.Mount("none", "run", "tmpfs", 0, "mode=0755")
	if err != nil {
		return fmt.Errorf("cannot mount /run: %w", err)
	}

	err = unix.Mount("none", "tmp", "tmpfs", 0, "mode=1777")
	if err != nil {
		return fmt.Errorf("cannot mount /tmp: %w", err)
	}

	for _, devFile := range []string{"full", "null", "zero", "random", "urandom", "tty"} {
		target := "dev/" + devFile

		var f *os.File
		f, err = os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return fmt.Errorf("cannot create /%s: %w", target, err)
		}
		err = f.Close()
		if err != nil {
			return fmt.Errorf("cannot close /%s: %w", target, err)
		}

		err = unix.Mount("/dev/"+devFile, target, "", unix.MS_BIND, "")
		if err != nil {
			return fmt.Errorf("cannot mount /%s: %w", target, err)
		}
	}

	err = unix.Mkdir("dev/pts", 0o755)
	if err != nil {
		return fmt.Errorf("cannot create /dev/pts: %w", err)
	}

	err = unix.Mount("none", "dev/pts", "devpts", 0, "newinstance,ptmxmode=0666")
	if err != nil {
		return fmt.Errorf("cannot mount /dev/pts: %w", err)
	}

	for target, source := range map[string]string{
		"dev/fd":     "/proc/self/fd",
		"dev/stdin":  "/proc/self/fd/0",
		"dev/stdout": "/proc/self/fd/1",
		"dev/stderr": "/proc/self/fd/2",
		"dev/ptmx":   "pts/ptmx",
	} {
		err = unix.Symlink(source, target)
		if err != nil {
			return fmt.Errorf("cannot symlink /%s: %w", target, err)
		}
	}

	err = unix.Mount("", "dev", "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_RDONLY, "")
	if err != nil {
		return fmt.Errorf("cannot remount /dev ro: %w", err)
	}

	return nil
}

func pivotRoot() error {
	err := unix.Mkdir("run/root", 0o700)
	if err != nil {
		return fmt.Errorf("cannot make directory run/root: %w", err)
	}

	err = unix.PivotRoot(".", "run/root")
	if err != nil {
		return fmt.Errorf("cannot pivot root: %w", err)
	}

	err = unix.Chroot(".")
	if err != nil {
		return fmt.Errorf("cannot change root: %w", err)
	}

	err = unix.Chdir("/")
	if err != nil {
		return fmt.Errorf("cannot change directory to /: %w", err)
	}

	err = unix.Unmount("/run/root", unix.MNT_DETACH)
	if err != nil {
		return fmt.Errorf("cannot unmount /run/root: %w", err)
	}

	err = unix.Rmdir("/run/root")
	if err != nil {
		return fmt.Errorf("cannot remove /run/root: %w", err)
	}

	return nil
}

func runMountNS() error {
	err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, "")
	if err != nil {
		return fmt.Errorf("cannot reset / propagation to private: %w", err)
	}

	err = unix.Mount("", "/", "", unix.MS_REC|unix.MS_SHARED, "")
	if err != nil {
		return fmt.Errorf("cannot set / propagation to shared: %w", err)
	}

	return runNS()
}

type runner struct {
	reapTimeout time.Duration
	maxMsgSize  int
	enc         cbor.EncMode
	dec         cbor.DecMode

	sendMtx sync.Mutex
	conn    *net.UnixConn

	procMtx   sync.Mutex
	runners   map[int]*runnerProcess
	ownedPIDs map[int]struct{}

	activeEditsMtx sync.Mutex
	activeEdits    map[string]struct{}

	initialized bool
}

type runnerProcess struct {
	waitErr error

	waitWG sync.WaitGroup
	cancel context.CancelFunc
}

func newRunnerProcess(runnerCmd *exec.Cmd, cancel context.CancelFunc, notifyWaited func()) *runnerProcess {
	rp := &runnerProcess{
		cancel: cancel,
	}
	rp.waitWG.Go(func() {
		rp.waitErr = runnerCmd.Wait()

		if notifyWaited != nil {
			notifyWaited()
		}
	})

	return rp
}

func (rp *runnerProcess) wait() error {
	rp.waitWG.Wait()

	return rp.waitErr
}

func runNS() error {
	var runnerSocket *os.File
	var rawConn net.Conn

	defer func() {
		if rawConn != nil {
			_ = rawConn.Close()
		}

		if runnerSocket != nil {
			_ = runnerSocket.Close()
		}
	}()

	enc, dec, err := newCBORCodecs()
	if err != nil {
		return err
	}

	var maxMsgSize int
	maxMsgSize, err = unix.GetsockoptInt(3, unix.SOL_SOCKET, unix.SO_SNDBUF)
	if err != nil {
		return fmt.Errorf("cannot determine max message size: %w", err)
	}

	runnerSocket = os.NewFile(3, "userns_runner")
	if runnerSocket == nil {
		return errors.New("cannot open FD 3")
	}

	_, err = unix.FcntlInt(3, unix.F_SETFD, unix.FD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("cannot set CLOEXEC on runner socket: %w", err)
	}

	rawConn, err = net.FileConn(runnerSocket)
	if err != nil {
		return fmt.Errorf("cannot create connection: %w", err)
	}

	err = runnerSocket.Close()
	runnerSocket = nil
	if err != nil {
		return fmt.Errorf("cannot close runner socket: %w", err)
	}

	conn, ok := rawConn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("invalid connection type %T", rawConn)
	}

	r := runner{
		reapTimeout: time.Second * 1,
		maxMsgSize:  maxMsgSize,
		enc:         enc,
		dec:         dec,
		conn:        conn,
		runners:     make(map[int]*runnerProcess),
		ownedPIDs:   make(map[int]struct{}),
		activeEdits: make(map[string]struct{}),
	}

	ctx, stop := context.WithCancel(context.Background())
	context.AfterFunc(ctx, func() {
		_ = r.conn.Close()
	})

	var activeWG sync.WaitGroup
	defer func() {
		stop()
		activeWG.Wait()

		r.discardAllEdits()

		for _, child := range r.runners {
			child.cancel()
		}

		for _, child := range r.runners {
			_ = child.wait()
		}
	}()

	if os.Getpid() == 1 {
		go r.reapOrphans(ctx)
	}

	buf := make([]byte, r.maxMsgSize)
	oobBuf := make([]byte, unix.CmsgLen(4*8))
	var n, oobn, flags int
	var activeRequestsMtx sync.Mutex
	activeRequests := make(map[string]context.CancelFunc)

	for {
		n, oobn, flags, _, err = r.conn.ReadMsgUnix(buf, oobBuf)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || ctx.Err() != nil {
				return nil
			}

			return fmt.Errorf("cannot receive request: %w", err)
		}
		if n == 0 {
			return errors.New("connection is closed")
		}
		if flags&unix.MSG_CTRUNC != 0 {
			return errors.New("invalid request: truncated control data")
		}
		if flags&unix.MSG_TRUNC != 0 {
			return fmt.Errorf("invalid request: exceeds limit of %d bytes", r.maxMsgSize)
		}

		var fds []int
		if oobn > 0 {
			var scms []unix.SocketControlMessage
			scms, err = unix.ParseSocketControlMessage(oobBuf[:oobn])
			if err != nil {
				return fmt.Errorf("cannot parse control message: %w", err)
			}

			for _, scm := range scms {
				var fd []int
				fd, err = unix.ParseUnixRights(&scm)
				if err != nil {
					return fmt.Errorf("cannot parse UNIX rights: %w", err)
				}

				for _, f := range fd {
					_, err = unix.FcntlInt(uintptr(f), unix.F_SETFD, unix.FD_CLOEXEC)
					if err != nil {
						return fmt.Errorf("cannot set CLOEXEC on received FD: %w", err)
					}
				}
				fds = append(fds, fd...)
			}
		}

		var req *request

		var success bool
		func() {
			defer func() {
				if !success {
					r.closeFDs(fds)
				}
			}()

			req, err = unmarshalRequest(r.dec, buf[:n])
			if err != nil {
				return
			}
			req.fds = fds

			success = true
		}()
		if err != nil {
			return fmt.Errorf("invalid request: %w", err)
		}

		if req.Type == "cancel" {
			func() {
				activeRequestsMtx.Lock()
				defer activeRequestsMtx.Unlock()

				var cancel context.CancelFunc
				cancel, ok = activeRequests[req.ID]
				if ok {
					cancel()
				}
			}()

			continue
		}

		reqCtx, reqCancel := context.WithCancel(ctx)
		if req.Canceled {
			reqCancel()
		}
		func() {
			activeRequestsMtx.Lock()
			defer activeRequestsMtx.Unlock()

			activeRequests[req.ID] = reqCancel
		}()

		activeWG.Go(func() {
			defer func() {
				activeRequestsMtx.Lock()
				defer activeRequestsMtx.Unlock()

				delete(activeRequests, req.ID)
				reqCancel()
			}()

			var resp *response
			func() {
				defer r.closeFDs(req.fds)

				resp = r.handle(reqCtx, req)
				resp.ID = req.ID
			}()

			inErr := r.sendResponse(resp)
			if inErr != nil {
				stop()
			}
		})
	}
}

func (r *runner) discardAllEdits() {
	r.activeEditsMtx.Lock()
	defer r.activeEditsMtx.Unlock()

	for path := range r.activeEdits {
		_ = os.Remove(path + ".tmp_edit")
		delete(r.activeEdits, path)
	}
}

func (r *runner) reapOrphans(ctx context.Context) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGCHLD)
	defer signal.Stop(sigCh)
	var retry <-chan time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-sigCh:
		case <-retry:
			retry = nil
		}

		for {
			pid := r.peekZombie()
			if pid <= 0 {
				break
			}

			var ok bool
			func() {
				r.procMtx.Lock()
				defer r.procMtx.Unlock()

				_, ok = r.ownedPIDs[pid]
			}()

			if ok {
				retry = time.After(time.Second * 1)

				break
			}

			_, _ = unix.Wait4(pid, nil, unix.WNOHANG, nil)
		}
	}
}

func (*runner) peekZombie() int {
	var info unix.Siginfo
	err := unix.Waitid(unix.P_ALL, 0, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
	if err != nil {
		return 0
	}

	//nolint:gosec // Extracting si_pid from kernel siginfo struct.
	rawInfo := (*[128]byte)(unsafe.Pointer(&info))

	return int(binary.LittleEndian.Uint32(rawInfo[16:20]))
}

func (*runner) closeFDs(fds []int) {
	for _, fd := range fds {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

func (r *runner) handle(ctx context.Context, req *request) *response {
	if !r.initialized {
		if req.Type != "init" {
			return &response{
				Error: fmt.Errorf("expected init, got %q", req.Type).Error(),
			}
		}
		if os.Getuid() != 0 || os.Getgid() != 0 {
			return &response{
				Error: fmt.Errorf("UID/GID mapping ineffective, UID=%d GID=%d", os.Getuid(), os.Getgid()).Error(),
			}
		}

		params, err := fromPayload[initParams](req.Payload)
		if err != nil {
			return &response{
				Error: fmt.Errorf("invalid init params: %w", err).Error(),
			}
		}
		if params.ReapTimeoutMS > 0 {
			r.reapTimeout = time.Duration(params.ReapTimeoutMS) * time.Millisecond
		}
		if params.Umask != nil {
			_ = unix.Umask(*params.Umask)
		}

		r.initialized = true

		return &response{}
	}

	var handler func(context.Context, map[string]any, []int) (map[string]any, error)
	switch req.Type {
	case "exec":
		handler = r.handleExec

	case "make_dir":
		handler = r.handleMakeDir

	case "make_temp_dir":
		handler = r.handleMakeTempDir

	case "make_temp_file":
		handler = r.handleMakeTempFile

	case "symlink":
		handler = r.handleSymlink

	case "copy_tree":
		handler = r.handleCopyTree

	case "edit_file_begin":
		handler = r.handleEditFileBegin

	case "edit_file_finalize":
		handler = r.handleEditFileFinalize

	case "change_owner":
		handler = r.handleChangeOwner

	case "change_mode":
		handler = r.handleChangeMode

	case "change_times":
		handler = r.handleChangeTimes

	case "remove":
		handler = r.handleRemove

	case "mount":
		handler = r.handleMount

	case "unmount":
		handler = r.handleUnmount

	case "spawn_runner":
		handler = r.handleSpawnRunner

	case "reap_runner":
		handler = r.handleReapRunner

	default:
		return &response{
			Error: fmt.Errorf("invalid request type %q", req.Type).Error(),
		}
	}

	respPayload, err := handler(ctx, req.Payload, req.fds)
	if err != nil {
		return &response{
			Error: err.Error(),
		}
	}

	return &response{
		Payload: respPayload,
	}
}

func (r *runner) handleExec(ctx context.Context, rawParams map[string]any, fds []int) (map[string]any, error) {
	params, err := fromPayload[execParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid exec params: %w", err)
	}

	numInputs := 0
	if params.Walk != "" {
		numInputs++
	}
	if params.FileIn != "" {
		numInputs++
	}
	if params.Stdin {
		numInputs++
	}
	if numInputs > 1 {
		return nil, errors.New("invalid exec params: walk, file_in, and stdin are mutually exclusive")
	}

	numOutputs := 0
	if params.FileOut != "" {
		numOutputs++
	}
	if params.Stdout {
		numOutputs++
	}
	if numOutputs > 1 {
		return nil, errors.New("invalid exec params: file_out and stdout are mutually exclusive")
	}

	if params.AllowBrokenPipe && (len(params.Commands) > 0 || params.Walk != "" || !params.Stdout) {
		return nil, errors.New("invalid exec params: allow_broken_pipe requires no commands, no walk, and stdout")
	}

	numExpectedFDs := 0
	if params.Stdin {
		numExpectedFDs++
	}
	if params.Stdout {
		numExpectedFDs++
	}
	if len(fds) != numExpectedFDs {
		return nil, fmt.Errorf("invalid exec params: expected %d FDs, got %d", numExpectedFDs, len(fds))
	}

	var stdinFile, stdoutFile *os.File

	var success bool
	defer func() {
		if success {
			return
		}

		if stdinFile != nil {
			_ = stdinFile.Close()
		}
		if stdoutFile != nil {
			_ = stdoutFile.Close()
		}
	}()

	opts := &cmd.Opts{
		Dir:            params.Dir,
		UID:            params.UID,
		GID:            params.GID,
		Umask:          params.Umask,
		ClearEnv:       params.ClearEnv,
		Env:            params.Env,
		Walk:           params.Walk,
		WalkDepthLimit: params.WalkDepthLimit,
		Quiet:          params.Quiet,
	}

	i := 0
	if params.FileIn != "" {
		stdinFile, err = os.Open(params.FileIn)
		if err != nil {
			return nil, fmt.Errorf("cannot open %q: %w", params.FileIn, err)
		}
		opts.Stdin = stdinFile
	}
	if params.Stdin {
		stdinFile = os.NewFile(uintptr(fds[i]), "exec_stdin")
		fds[i] = -1
		opts.Stdin = stdinFile
		i++
	}
	if params.FileOut != "" {
		stdoutFile, err = os.OpenFile(params.FileOut, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, fmt.Errorf("cannot create %q: %w", params.FileOut, err)
		}
		opts.Stdout = stdoutFile
	}
	if params.Stdout {
		stdoutFile = os.NewFile(uintptr(fds[i]), "exec_stdout")
		fds[i] = -1
		opts.Stdout = stdoutFile
	}

	if len(params.Commands) > 0 {
		var afterStarted bool
		var pids []int
		r.procMtx.Lock()
		defer func() {
			if !afterStarted {
				r.procMtx.Unlock()

				return
			}

			r.procMtx.Lock()
			defer r.procMtx.Unlock()

			for _, p := range pids {
				delete(r.ownedPIDs, p)
			}
		}()

		opts.AfterStart = func(ps []int) {
			defer r.procMtx.Unlock()

			afterStarted = true
			pids = ps
			for _, p := range ps {
				r.ownedPIDs[p] = struct{}{}
			}
		}
	}

	var errs []error
	switch {
	case !params.AllowBrokenPipe:
		err = cmd.Pipeline(ctx, nil, opts, params.Commands...)
		if err != nil {
			execErr, ok := errors.AsType[*cmd.ExecError](err)
			if ok {
				errs = execErr.Errs
			} else {
				errs = []error{err}
			}
		}

	case stdinFile != nil:
		err = cmd.CopyAllowingBrokenPipe(stdoutFile, stdinFile)
		if err != nil {
			errs = []error{fmt.Errorf("cannot copy stdin to stdout: %w", err)}
		}
	}

	if stdinFile != nil {
		err = stdinFile.Close()
		stdinFile = nil
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot close stdin: %w", err))
		}
	}
	if stdoutFile != nil {
		err = stdoutFile.Close()
		stdoutFile = nil
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot close stdout: %w", err))
		}
	}

	var execRes execResult
	for _, resErr := range errs {
		resultErr := execResultErr{
			Err: resErr.Error(),
		}
		exitErr, ok := resErr.(*cmd.ExitError) //nolint:errorlint // Intentional exact error assertion.
		if ok {
			resultErr.Command = exitErr.Command
			resultErr.ExitStatus = exitErr.ExitStatus
		}
		execRes.Errs = append(execRes.Errs, resultErr)
	}

	success = true

	var rawExecResult map[string]any
	rawExecResult, err = toPayload(&execRes)
	if err != nil {
		return nil, fmt.Errorf("cannot encode exec result: %w", err)
	}

	return rawExecResult, nil
}

func (*runner) handleMakeDir(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[mkdirParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid make_dir params: %w", err)
	}

	err = makeDir(params.Path, os.FileMode(params.Mode), params.Parents)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleMakeTempDir(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[mkdirTempParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid make_temp_dir params: %w", err)
	}

	var path string
	path, err = makeTempDir(params.Dir, params.Pattern)
	if err != nil {
		return nil, err
	}

	return toPayload(&mkdirTempResult{
		Path: path,
	})
}

func (*runner) handleMakeTempFile(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[mkfileTempParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid make_temp_file params: %w", err)
	}

	var path string
	path, err = makeTempFile(params.Dir, params.Pattern)
	if err != nil {
		return nil, err
	}

	return toPayload(&mkfileTempResult{
		Path: path,
	})
}

func (*runner) handleSymlink(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[symlinkParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid symlink params: %w", err)
	}

	err = symlink(params.Target, params.Link)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleCopyTree(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[copyTreeParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid copy_tree params: %w", err)
	}

	err = copyTree(params.Source, params.Target)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (r *runner) handleEditFileBegin(_ context.Context, rawParams map[string]any, fds []int) (map[string]any, error) {
	params, err := fromPayload[editFileBeginParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid edit_file_begin params: %w", err)
	}
	if len(fds) != 2 {
		return nil, fmt.Errorf("invalid edit_file_begin params: expected 2 FDs, got %d", len(fds))
	}

	sourceW := os.NewFile(uintptr(fds[0]), "edit_source")
	fds[0] = -1
	resultR := os.NewFile(uintptr(fds[1]), "edit_result")
	fds[1] = -1

	var sourceR, resultW *os.File
	var active bool

	var success bool
	defer func() {
		if success {
			return
		}

		if sourceW != nil {
			_ = sourceW.Close()
		}
		if resultR != nil {
			_ = resultR.Close()
		}
		if sourceR != nil {
			_ = sourceR.Close()
		}
		if resultW != nil {
			_ = resultW.Close()
		}
		if active {
			_ = discardEdit(params.Path)
		}
	}()

	sourceR, err = os.Open(params.Path)
	if err != nil {
		return nil, fmt.Errorf("cannot open source: %w", err)
	}

	resultW, err = openEdit(params.Path)
	if err != nil {
		return nil, err
	}
	active = true

	var ioWG sync.WaitGroup
	var sourceErr, resultErr error

	ioWG.Add(1)
	go func(w *os.File) {
		defer func() {
			_ = w.Close()
			ioWG.Done()
		}()

		sourceErr = cmd.CopyAllowingBrokenPipe(w, sourceR)
	}(sourceW)
	sourceW = nil

	ioWG.Add(1)
	go func(r *os.File) {
		defer func() {
			_ = r.Close()
			ioWG.Done()
		}()

		_, resultErr = io.Copy(resultW, r)
	}(resultR)
	resultR = nil

	ioWG.Wait()
	if sourceErr != nil {
		sourceErr = fmt.Errorf("cannot stream source: %w", sourceErr)
	}
	if resultErr != nil {
		resultErr = fmt.Errorf("cannot receive result: %w", resultErr)
	}
	err = errors.Join(sourceErr, resultErr)
	if err != nil {
		return nil, err
	}

	err = sourceR.Close()
	sourceR = nil
	if err != nil {
		return nil, fmt.Errorf("cannot close source: %w", err)
	}

	err = resultW.Close()
	resultW = nil
	if err != nil {
		return nil, fmt.Errorf("cannot close result: %w", err)
	}

	err = r.registerEdit(params.Path)
	if err != nil {
		return nil, err
	}

	success = true

	return nil, nil
}

func (r *runner) registerEdit(path string) error {
	r.activeEditsMtx.Lock()
	defer r.activeEditsMtx.Unlock()

	_, ok := r.activeEdits[path]
	if ok {
		return errors.New("edit already in progress")
	}

	r.activeEdits[path] = struct{}{}

	return nil
}

func (r *runner) handleEditFileFinalize(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[editFileFinalizeParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid edit_file_finalize params: %w", err)
	}

	if !r.activeEdit(params.Path) {
		return nil, errors.New("no edit in progress")
	}
	defer r.unregisterEdit(params.Path)

	if params.Commit {
		err = commitEdit(params.Path)
	} else {
		err = discardEdit(params.Path)
	}
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (r *runner) activeEdit(path string) bool {
	r.activeEditsMtx.Lock()
	defer r.activeEditsMtx.Unlock()

	_, ok := r.activeEdits[path]

	return ok
}

func (r *runner) unregisterEdit(path string) {
	r.activeEditsMtx.Lock()
	defer r.activeEditsMtx.Unlock()

	delete(r.activeEdits, path)
}

func (*runner) handleChangeOwner(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[chownParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid change_owner params: %w", err)
	}

	err = changeOwner(params.Path, params.UID, params.GID, params.Recursive)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleChangeMode(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[chmodParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid change_mode params: %w", err)
	}

	err = changeMode(params.Path, os.FileMode(params.Mode))
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleChangeTimes(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[chtimesParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid change_times params: %w", err)
	}

	err = changeTimes(params.Path, time.Unix(0, params.T), params.Recursive)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleRemove(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[removeParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid remove params: %w", err)
	}

	err = remove(params.Path, params.AllowMissing, params.Recursive)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleMount(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[mountParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid mount params: %w", err)
	}

	err = mount(params.Source, params.Target, params.FSType, uintptr(params.Flags), params.Data)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (*runner) handleUnmount(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[unmountParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid unmount params: %w", err)
	}

	err = unmount(params.Target, params.Recursive)
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func (r *runner) handleSpawnRunner(_ context.Context, rawParams map[string]any, fds []int) (map[string]any, error) {
	var runnerCmd *exec.Cmd
	var runnerCancel context.CancelFunc
	var runnerSocket *os.File
	var runnerProc *runnerProcess

	var success bool
	defer func() {
		if success {
			return
		}

		if runnerCancel != nil {
			runnerCancel()
		}
		if runnerProc != nil {
			_ = runnerCmd.Process.Kill()
			_ = runnerProc.wait()
		}

		if runnerSocket != nil {
			_ = runnerSocket.Close()
		}
	}()

	params, err := fromPayload[spawnRunnerParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid spawn_runner params: %w", err)
	}
	if len(fds) != 1 {
		return nil, errors.New("spawn_runner requires exactly one FD")
	}
	cloneFlags := params.Kind.cloneFlags()
	if cloneFlags == 0 || params.Kind == SpawnKindUserNS {
		return nil, fmt.Errorf("disallowed spawn kind %q", params.Kind)
	}

	runnerSocket = os.NewFile(uintptr(fds[0]), "child_runner")
	fds[0] = -1

	var runnerCtx context.Context
	runnerCtx, runnerCancel = context.WithCancel(context.Background())
	//nolint:contextcheck // Independent lifecycle, canceled via reap_runner.
	runnerCmd = exec.CommandContext(runnerCtx, "/proc/self/exe")
	runnerCmd.Env = slices.Concat(params.Kind.baseEnv(), params.Env, []string{envkRunner + "=" + string(params.Kind)})
	runnerCmd.Dir = params.Dir
	runnerCmd.Stdin = os.Stdin
	runnerCmd.Stdout = os.Stdout
	runnerCmd.Stderr = os.Stderr
	runnerCmd.ExtraFiles = []*os.File{runnerSocket}
	runnerCmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: cloneFlags,
	}
	runnerCmd.Cancel = nil
	runnerCmd.WaitDelay = r.reapTimeout / 10 * 9

	err = func() error {
		r.procMtx.Lock()
		defer r.procMtx.Unlock()

		inErr := runnerCmd.Start()
		if inErr != nil {
			return fmt.Errorf("cannot start runner process: %w", inErr)
		}

		runnerProc = newRunnerProcess(runnerCmd, runnerCancel, func() {
			r.procMtx.Lock()
			defer r.procMtx.Unlock()

			delete(r.ownedPIDs, runnerCmd.Process.Pid)
		})
		r.runners[runnerCmd.Process.Pid] = runnerProc
		r.ownedPIDs[runnerCmd.Process.Pid] = struct{}{}

		return nil
	}()
	if err != nil {
		return nil, err
	}

	err = runnerSocket.Close()
	if err != nil {
		return nil, fmt.Errorf("cannot close runner socket: %w", err)
	}

	var rawSpawnNSResult map[string]any
	rawSpawnNSResult, err = toPayload(&spawnRunnerResult{
		PID: runnerCmd.Process.Pid,
	})
	if err != nil {
		return nil, fmt.Errorf("cannot encode spawn_runner result: %w", err)
	}

	success = true

	return rawSpawnNSResult, nil
}

func (r *runner) handleReapRunner(_ context.Context, rawParams map[string]any, _ []int) (map[string]any, error) {
	params, err := fromPayload[reapRunnerParams](rawParams)
	if err != nil {
		return nil, fmt.Errorf("invalid reap_runner params: %w", err)
	}

	var child *runnerProcess
	var ok bool
	func() {
		r.procMtx.Lock()
		defer r.procMtx.Unlock()

		child, ok = r.runners[params.PID]
		delete(r.runners, params.PID)
	}()
	if !ok {
		return nil, fmt.Errorf("unknown child PID %d", params.PID)
	}

	child.cancel()
	err = child.wait()
	if err != nil {
		return nil, fmt.Errorf("runner process failed: %w", err)
	}

	return nil, nil
}

func (r *runner) sendResponse(resp *response) error {
	r.sendMtx.Lock()
	defer r.sendMtx.Unlock()

	rawResp, err := marshalResponse(r.enc, resp)
	if err == nil && len(rawResp) > r.maxMsgSize {
		err = fmt.Errorf("length %d exceeds limit of %d bytes", len(rawResp), r.maxMsgSize)
	}
	if err != nil {
		err = fmt.Errorf("invalid response: %w", err)
		var marshalErr error
		rawResp, marshalErr = marshalResponse(r.enc, &response{
			ID:    resp.ID,
			Error: err.Error(),
		})
		if marshalErr != nil {
			return errors.Join(fmt.Errorf("cannot marshal response: %w", marshalErr), err)
		}
	}

	_, _, err = r.conn.WriteMsgUnix(rawResp, nil, nil)
	if err != nil {
		return fmt.Errorf("cannot send response: %w", err)
	}

	return nil
}
