package execenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/gardenlinux/gl/internal/cmd"
)

func TestExecParams_EnvRoundTrip(t *testing.T) {
	t.Parallel()
	original := &execParams{
		Commands: [][]string{{"echo", "hi"}},
		Env:      []string{"FOO=bar", "BAZ=qux"},
		ClearEnv: true,
	}
	payload, err := toPayload(original)
	require.NoError(t, err)
	require.Equal(t, true, payload["clear_env"])

	decoded, err := fromPayload[execParams](payload)
	require.NoError(t, err)
	require.Equal(t, original.Env, decoded.Env)
	require.Equal(t, original.ClearEnv, decoded.ClearEnv)
}

func TestExecParams_EnvOmittedWhenNil(t *testing.T) {
	t.Parallel()
	p := &execParams{
		Commands: [][]string{{"echo", "hi"}},
	}
	payload, err := toPayload(p)
	require.NoError(t, err)
	_, hasEnv := payload["env"]
	require.False(t, hasEnv)
	_, hasClearEnv := payload["clear_env"]
	require.False(t, hasClearEnv)
}

func TestEditFileBeginParams_RoundTrip(t *testing.T) {
	t.Parallel()
	original := &editFileBeginParams{
		Path: "/etc/passwd",
	}
	payload, err := toPayload(original)
	require.NoError(t, err)
	require.Equal(t, "/etc/passwd", payload["path"])

	decoded, err := fromPayload[editFileBeginParams](payload)
	require.NoError(t, err)
	require.Equal(t, original.Path, decoded.Path)
}

func TestEditFileFinalizeParams_RoundTrip_Commit(t *testing.T) {
	t.Parallel()
	original := &editFileFinalizeParams{
		Path:   "/etc/passwd",
		Commit: true,
	}
	payload, err := toPayload(original)
	require.NoError(t, err)
	require.Equal(t, "/etc/passwd", payload["path"])
	require.Equal(t, true, payload["commit"])

	decoded, err := fromPayload[editFileFinalizeParams](payload)
	require.NoError(t, err)
	require.Equal(t, original.Path, decoded.Path)
	require.True(t, decoded.Commit)
}

func TestEditFileFinalizeParams_CommitOmittedWhenFalse(t *testing.T) {
	t.Parallel()
	p := &editFileFinalizeParams{
		Path: "/etc/passwd",
	}
	payload, err := toPayload(p)
	require.NoError(t, err)
	_, hasCommit := payload["commit"]
	require.False(t, hasCommit)

	decoded, err := fromPayload[editFileFinalizeParams](payload)
	require.NoError(t, err)
	require.False(t, decoded.Commit)
}

// peerSeesEOF reports whether the given socket peer FD sees EOF, indicating
// that the other end of the socketpair has been closed. Uses a short recv
// timeout so it doesn't hang if the peer is still open.
func peerSeesEOF(t *testing.T, peer int) bool {
	t.Helper()

	err := unix.SetsockoptTimeval(peer, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1})
	require.NoError(t, err)

	var buf [1]byte
	n, _, err := unix.Recvfrom(peer, buf[:], 0)
	if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
		return false
	}
	require.NoError(t, err)

	return n == 0
}

func TestInvoke_ClosesPassedFDs_OnSuccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	local, err := StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })

	envIface, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = envIface.Stop(ctx) })

	ie, ok := envIface.(*isolatedExecEnv)
	require.True(t, ok)

	// Create a probe FD via a socketpair. We keep the peer (pair[1]) so we can
	// observe when pair[0] has been closed, regardless of any FD-number reuse.
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(pair[1]) }()

	// Send a make_dir request as a carrier, attaching pair[0] as an unrelated FD.
	// make_dir doesn't consume FDs; the runner will silently drop them via its own
	// close loop. Autoclose on the host is what we're actually testing here.
	dir := filepath.Join(t.TempDir(), "invoke-close-probe")
	payload, err := toPayload(&mkdirParams{Path: dir, Mode: 0o755})
	require.NoError(t, err)

	_, err = ie.invoke(ctx, &request{
		Type:    "make_dir",
		Payload: payload,
		fds:     []int{pair[0]},
	})
	require.NoError(t, err)

	// The peer must see EOF because both host copies of pair[0] (ours and any
	// runner-side dup received via SCM_RIGHTS then dropped) are closed.
	require.True(t, peerSeesEOF(t, pair[1]), "invoke must close FDs it was passed")

	// The directory should still have been created on the runner side.
	_, err = os.Stat(dir)
	require.NoError(t, err)
}

func TestInvoke_ClosesPassedFDs_OnConnectionClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	local, err := StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })

	envIface, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
	require.NoError(t, err)

	ie, ok := envIface.(*isolatedExecEnv)
	require.True(t, ok)

	// Stop the env — the socket becomes closed and any invoke will fail up front.
	err = ie.Stop(ctx)
	require.NoError(t, err)

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer func() { _ = unix.Close(pair[1]) }()

	payload, err := toPayload(&mkdirParams{Path: t.TempDir(), Mode: 0o755})
	require.NoError(t, err)

	_, err = ie.invoke(ctx, &request{
		Type:    "make_dir",
		Payload: payload,
		fds:     []int{pair[0]},
	})
	require.Error(t, err)

	require.True(t, peerSeesEOF(t, pair[1]), "invoke must close FDs even when it errors before send")
}

func TestInvoke_CloseErrorReported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	local, err := StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })

	envIface, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = envIface.Stop(ctx) })

	ie, ok := envIface.(*isolatedExecEnv)
	require.True(t, ok)

	// Attach an FD number that was never allocated. invoke's own close of it
	// fails with EBADF, which must surface through the returned error rather
	// than be swallowed. Using a high, never-opened number (rather than a
	// closed real FD) keeps the failing close from racing a concurrent test's
	// os/exec, which could recycle a real closed FD number.
	const unallocatedFD = 0x7ffffffe

	payload, err := toPayload(&mkdirParams{Path: filepath.Join(t.TempDir(), "sub"), Mode: 0o755})
	require.NoError(t, err)

	_, err = ie.invoke(ctx, &request{
		Type:    "make_dir",
		Payload: payload,
		fds:     []int{unallocatedFD},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot close fd")
}

// newConnPair returns the two ends of a connection, the one of gl first.
func newConnPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	conns := make([]*net.UnixConn, 0, len(pair))
	for _, fd := range pair {
		f := os.NewFile(uintptr(fd), "socket")
		rawConn, connErr := net.FileConn(f)
		require.NoError(t, connErr)
		require.NoError(t, f.Close())
		conn, ok := rawConn.(*net.UnixConn)
		require.True(t, ok)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second*20)))
		conns = append(conns, conn)
	}

	return conns[0], conns[1]
}

// newEnvWithPeer returns an environment without a runner process, the test plays that one through the connection.
func newEnvWithPeer(t *testing.T) (*isolatedExecEnv, *net.UnixConn) {
	t.Helper()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)

	conn, peer := newConnPair(t)
	runnerCtx, runnerCancel := context.WithCancel(context.Background())
	t.Cleanup(runnerCancel)

	const maxMsgSize = 10000
	type result struct {
		env *isolatedExecEnv
		err error
	}
	done := make(chan result, 1)
	go func() {
		env, inErr := initNamespace(context.Background(), runnerCtx, runnerCancel, conn, nil, nil, 0, time.Second, enc, dec, maxMsgSize)
		done <- result{
			env: env,
			err: inErr,
		}
	}()

	codecs := &isolatedExecEnv{
		enc:        enc,
		dec:        dec,
		maxMsgSize: maxMsgSize,
	}
	sendResponse(t, codecs, peer, &response{
		ID: receiveRequest(t, codecs, peer).ID,
	})
	res := <-done
	require.NoError(t, res.err)

	return res.env, peer
}

// The runner process never answers to init, so only the context can end the start of the environment.
func TestInitNamespace_ContextCanceled(t *testing.T) {
	t.Parallel()
	enc, dec, err := newCBORCodecs()
	require.NoError(t, err)
	conn, peer := newConnPair(t)
	runnerCtx, runnerCancel := context.WithCancel(context.Background())
	defer runnerCancel()

	const maxMsgSize = 10000
	done := make(chan error, 1)
	go func() {
		_, inErr := initNamespace(context.Background(), runnerCtx, runnerCancel, conn, nil, nil, 0, time.Second, enc, dec, maxMsgSize)
		done <- inErr
	}()
	req := receiveRequest(t, &isolatedExecEnv{
		dec:        dec,
		maxMsgSize: maxMsgSize,
	}, peer)
	require.Equal(t, "init", req.Type)

	runnerCancel()
	select {
	case err = <-done:
		require.ErrorContains(t, err, "cannot initialize runner: connection is closed")
	case <-time.After(time.Second * 10):
		t.Fatal("initNamespace still waits for the answer to init")
	}
}

func receiveRequest(t *testing.T, env *isolatedExecEnv, peer *net.UnixConn) *request {
	t.Helper()
	buf := make([]byte, env.maxMsgSize)
	n, _, _, _, err := peer.ReadMsgUnix(buf, nil)
	require.NoError(t, err)
	req, err := unmarshalRequest(env.dec, buf[:n])
	require.NoError(t, err)

	return req
}

func sendResponse(t *testing.T, env *isolatedExecEnv, peer *net.UnixConn, resp *response) {
	t.Helper()
	rawResp, err := marshalResponse(env.enc, resp)
	require.NoError(t, err)
	_, _, err = peer.WriteMsgUnix(rawResp, nil, nil)
	require.NoError(t, err)
}

func invokeInBackground(ctx context.Context, env *isolatedExecEnv) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := env.invoke(ctx, &request{
			Type: "exec",
		})
		done <- err
	}()

	return done
}

// If gl can't read any more what the runner process sends, the runner process has to see the end of its connection.
func TestReceive_ClosesConnection(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		message []byte
		err     string
	}{
		"no CBOR": {
			message: []byte{0xff},
			err:     "connection is closed: invalid response: cbor: ",
		},
		"too long": {
			message: make([]byte, 10001),
			err:     "connection is closed: invalid response: exceeds limit of 10000 bytes",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, peer := newEnvWithPeer(t)
			done := invokeInBackground(context.Background(), env)
			_ = receiveRequest(t, env, peer)

			_, _, err := peer.WriteMsgUnix(test.message, nil, nil)
			require.NoError(t, err)
			require.ErrorContains(t, <-done, test.err)

			n, _, _, _, err := peer.ReadMsgUnix(make([]byte, 1), nil)
			require.Zero(t, n)
			require.ErrorIs(t, err, io.EOF)
			require.Error(t, env.runnerCtx.Err(), "the environments inside of this one have to end too")
		})
	}
}

// failingDecMode decodes like the real one until it's told to fail.
type failingDecMode struct {
	cbor.DecMode

	fails atomic.Bool
}

func (dm *failingDecMode) Unmarshal(data []byte, v any) error {
	if dm.fails.Load() {
		return errors.New("boom")
	}

	return dm.DecMode.Unmarshal(data, v)
}

// startSleep starts a command and returns once it runs.
// Its Exec only returns when the command has ended, because the function reads until then.
func startSleep(ctx context.Context, env ExecEnv) <-chan error {
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		err := env.Exec(ctx, &cmd.Opts{
			StdoutFunc: func(r io.Reader) error {
				_, _ = r.Read(make([]byte, 1))
				close(started)
				_, _ = io.Copy(io.Discard, r)

				return nil
			},
		}, []string{"sh", "-c", "echo; exec sleep 60"})
		done <- err
	}()
	<-started

	return done
}

// However an environment breaks, all commands in it and in the environments inside of it have to end, and nobody may wait for them forever.
func TestReceive_BrokenEnvironmentEndsCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, broken := range []string{"gl can't decode a response", "the runner process was killed"} {
		t.Run(broken, func(t *testing.T) {
			t.Parallel()
			local, err := StartLocal(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = local.Stop(ctx) })
			le, ok := local.(*localExecEnv)
			require.True(t, ok)
			dec := &failingDecMode{
				DecMode: le.dec,
			}
			le.dec = dec

			outer, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
			require.NoError(t, err)
			inner, err := outer.Spawn(ctx, SpawnOpts{Kind: SpawnKindMountNS})
			require.NoError(t, err)
			commands := map[string]<-chan error{
				"inner": startSleep(ctx, inner),
			}

			if broken == "the runner process was killed" {
				env, isIsolated := outer.(*isolatedExecEnv)
				require.True(t, isIsolated)
				require.NoError(t, unix.Kill(env.outerPID, unix.SIGKILL))
			} else {
				commands["outer"] = startSleep(ctx, outer)
				dec.fails.Store(true)
				err = outer.Exec(ctx, nil, []string{"true"})
				require.ErrorContains(t, err, "connection is closed: invalid response: boom")
			}

			for name, done := range commands {
				select {
				case err = <-done:
					require.ErrorContains(t, err, "connection is closed", name)
				case <-time.After(time.Second * 20):
					t.Fatalf("the command in the %s environment still runs", name)
				}
			}

			// Nobody has stopped the environments yet, so the first Stop has to tell that something was wrong.
			for _, env := range []ExecEnv{inner, outer} {
				require.ErrorIs(t, env.Stop(ctx), net.ErrClosed)
				require.NoError(t, env.Stop(ctx))
			}
		})
	}
}

func TestInvoke_Cancel(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := invokeInBackground(ctx, env)
	req := receiveRequest(t, env, peer)
	require.Equal(t, "exec", req.Type)
	require.False(t, req.Canceled)

	cancel()
	require.Equal(t, &request{
		ID:      req.ID,
		Type:    "cancel",
		Payload: map[string]any{},
	}, receiveRequest(t, env, peer))

	select {
	case err := <-done:
		require.Fail(t, "invoke must wait for the answer", "returned %v", err)
	case <-time.After(time.Millisecond * 50):
	}

	sendResponse(t, env, peer, &response{
		ID:    req.ID,
		Error: "stopped",
	})
	require.EqualError(t, <-done, "stopped")
}

func TestInvoke_CanceledContext(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := invokeInBackground(ctx, env)
	require.True(t, receiveRequest(t, env, peer).Canceled)
	require.Equal(t, "cancel", receiveRequest(t, env, peer).Type)
	require.NoError(t, peer.Close())
	require.ErrorContains(t, <-done, "connection is closed")
}

func TestInvoke_ConnectionClosedAfterCancel(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := invokeInBackground(ctx, env)
	_ = receiveRequest(t, env, peer)
	cancel()
	require.Equal(t, "cancel", receiveRequest(t, env, peer).Type)
	require.NoError(t, peer.Close())
	require.ErrorContains(t, <-done, "connection is closed")
}

func TestExec_ConnectionClosedWaitsForFunction(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)

	var finished atomic.Bool
	done := make(chan error, 1)
	go func() {
		err := env.Exec(context.Background(), &cmd.Opts{
			StdinFunc: func(w io.Writer) error {
				defer finished.Store(true)
				var inErr error
				for inErr == nil {
					_, inErr = w.Write([]byte("data\n"))
				}
				time.Sleep(time.Millisecond * 200)

				return inErr
			},
		}, []string{"cat"})
		done <- err
	}()

	_ = receiveRequest(t, env, peer)
	require.NoError(t, peer.Close())
	require.ErrorContains(t, <-done, "connection is closed")
	require.True(t, finished.Load(), "the function must be over when Exec returns")
}

func TestEditFile_ConnectionClosed(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)

	funcErr := errors.New("boom")
	done := make(chan error, 1)
	go func() {
		done <- env.EditFile(context.Background(), "/file", func(r io.Reader, _ io.Writer) error {
			_, _ = io.ReadAll(r)
			time.Sleep(time.Millisecond * 50)

			return funcErr
		})
	}()

	require.Equal(t, "edit_file_begin", receiveRequest(t, env, peer).Type)
	require.NoError(t, peer.Close())
	err := <-done
	require.ErrorContains(t, err, "connection is closed")
	require.ErrorIs(t, err, funcErr, "the error of the function must come back as well")
}

// The finalize request ends the edit, whatever the answer is, so the cleanup has nothing to ask for any more.
func TestEditFile_FinalizeFails(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)

	done := make(chan error, 1)
	go func() {
		done <- env.EditFile(context.Background(), "/file", func(io.Reader, io.Writer) error { return nil })
	}()

	begin := receiveRequest(t, env, peer)
	require.Equal(t, "edit_file_begin", begin.Type)
	sendResponse(t, env, peer, &response{
		ID: begin.ID,
	})
	finalize := receiveRequest(t, env, peer)
	require.Equal(t, "edit_file_finalize", finalize.Type)
	require.Equal(t, true, finalize.Payload["commit"])
	sendResponse(t, env, peer, &response{
		ID:    finalize.ID,
		Error: "boom",
	})

	select {
	case err := <-done:
		require.EqualError(t, err, "boom")
	case <-time.After(time.Second * 10):
		require.Fail(t, "EditFile waits for the answer to a request that it must not send")
	}
}

func TestInvoke_CannotCancel(t *testing.T) {
	t.Parallel()
	env, peer := newEnvWithPeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := invokeInBackground(ctx, env)
	_ = receiveRequest(t, env, peer)
	require.NoError(t, env.socket.CloseWrite())
	cancel()
	require.ErrorContains(t, <-done, "cannot cancel request")
}

// The runner process may be done with a request before the cancel arrives.
func TestCancel_AlreadyOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	local, err := StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	envIface, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = envIface.Stop(ctx) })
	env, ok := envIface.(*isolatedExecEnv)
	require.True(t, ok)

	payload, err := toPayload(&mkdirParams{Path: filepath.Join(t.TempDir(), "dir"), Mode: 0o755})
	require.NoError(t, err)
	req := &request{
		Type:    "make_dir",
		Payload: payload,
	}
	_, err = env.invoke(ctx, req)
	require.NoError(t, err)

	require.NoError(t, env.cancel(req.ID))
	err = env.Exec(ctx, nil, []string{"true"})
	require.NoError(t, err)
}

// Here the cancel message never comes, so only the request itself says that its context is already canceled.
func TestRunner_RequestWithCanceledContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	local, err := StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })
	envIface, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
	require.NoError(t, err)
	t.Cleanup(func() { _ = envIface.Stop(ctx) })
	env, ok := envIface.(*isolatedExecEnv)
	require.True(t, ok)

	file := filepath.Join(t.TempDir(), "file")
	payload, err := toPayload(&execParams{Commands: [][]string{{"touch", file}}})
	require.NoError(t, err)
	rawReq, err := marshalRequest(env.enc, &request{
		ID:       "id",
		Type:     "exec",
		Canceled: true,
		Payload:  payload,
	})
	require.NoError(t, err)

	respCh := make(chan *response, 1)
	func() {
		env.pendingMtx.Lock()
		defer env.pendingMtx.Unlock()

		env.pendingMsgs["id"] = respCh
	}()
	_, _, err = env.socket.WriteMsgUnix(rawReq, nil, nil)
	require.NoError(t, err)

	resp, ok := <-respCh
	require.True(t, ok)
	require.Empty(t, resp.Error)
	execRes, err := fromPayload[execResult](resp.Payload)
	require.NoError(t, err)
	require.Equal(t, []execResultErr{{Err: `cannot start "touch": context canceled`}}, execRes.Errs)
	require.NoFileExists(t, file)
}

func TestStop_CrashedRunner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, crashed := range []string{"user namespace", "mount namespace", "user namespace, only local is stopped"} {
		t.Run(crashed, func(t *testing.T) {
			t.Parallel()
			local, err := StartLocal(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = local.Stop(ctx) })
			userNS, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
			require.NoError(t, err)
			mountNS, err := userNS.Spawn(ctx, SpawnOpts{Kind: SpawnKindMountNS})
			require.NoError(t, err)

			crashedEnv, stoppedEnv := userNS, userNS
			switch crashed {
			case "mount namespace":
				crashedEnv, stoppedEnv = mountNS, mountNS
			case "user namespace, only local is stopped":
				stoppedEnv = local
			}
			env, ok := crashedEnv.(*isolatedExecEnv)
			require.True(t, ok)
			require.NoError(t, unix.Kill(env.outerPID, unix.SIGKILL))
			// If gl has noticed it before the Stop, the error also says that the connection was closed already.
			require.ErrorContains(t, stoppedEnv.Stop(ctx), "runner process failed: signal: killed")
		})
	}
}

// A runner process that does not react to the end of its connection has to be killed.
func TestStop_HangingRunner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, kind := range []SpawnKind{SpawnKindUserNS, SpawnKindMountNS} {
		t.Run(fmt.Sprintf("kind %s", kind), func(t *testing.T) {
			t.Parallel()
			local, err := StartLocal(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = local.Stop(ctx) })
			envIface, err := local.Spawn(ctx, SpawnOpts{Kind: SpawnKindUserNS})
			require.NoError(t, err)
			if kind != SpawnKindUserNS {
				envIface, err = envIface.Spawn(ctx, SpawnOpts{Kind: kind})
				require.NoError(t, err)
			}
			env, ok := envIface.(*isolatedExecEnv)
			require.True(t, ok)

			require.NoError(t, unix.Kill(env.outerPID, unix.SIGSTOP))
			// Until all of its threads have stopped, it could still react.
			require.Eventually(t, func() bool {
				stats, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", env.outerPID))
				for _, path := range stats {
					stat, readErr := os.ReadFile(path)
					if readErr != nil || !strings.Contains(string(stat), ") T ") {
						return false
					}
				}

				return len(stats) > 0
			}, time.Second*20, time.Millisecond)

			start := time.Now()
			require.EqualError(t, env.Stop(ctx), "runner process failed: signal: killed")
			require.Greater(t, time.Since(start), time.Second, "the process must be killed only after a while")
			require.ErrorIs(t, unix.Kill(env.outerPID, 0), unix.ESRCH)
		})
	}
}
