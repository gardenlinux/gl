package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// The signals are meant for gl, which needs its runner processes for the cleanup.
func TestRunner_IgnoresSignals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	local, err := StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Stop(ctx) })

	kinds := []SpawnKind{SpawnKindUserNS, SpawnKindMountNS, SpawnKindPIDMountNS}
	envs := make([]*isolatedExecEnv, 0, len(kinds))
	outer := local
	for _, kind := range kinds {
		inner, spawnErr := outer.Spawn(ctx, SpawnOpts{Kind: kind})
		require.NoError(t, spawnErr)
		env, ok := inner.(*isolatedExecEnv)
		require.True(t, ok)
		envs = append(envs, env)
		outer = inner
	}

	for _, env := range envs {
		for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
			require.NoError(t, syscall.Kill(env.outerPID, sig))
		}
	}
	// The processes would not end at once.
	for range 20 {
		for _, env := range envs {
			err = env.Exec(ctx, nil, []string{"true"})
			require.NoError(t, err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHandleSpawnRunner_UnknownKind(t *testing.T) {
	t.Parallel()
	for _, kind := range []SpawnKind{"", "other", SpawnKindUserNS} {
		fd, err := unix.Open(os.DevNull, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		rawParams, err := toPayload(&spawnRunnerParams{Kind: kind})
		require.NoError(t, err)
		r := &runner{}
		_, err = r.handleSpawnRunner(t.Context(), rawParams, []int{fd})
		require.EqualError(t, err, fmt.Sprintf("disallowed spawn kind %q", kind))
		require.Empty(t, r.runners)
		require.NoError(t, unix.Close(fd), "the caller closes it")
	}
}

// If gl closes the connection before it has read an answer, the runner process gets ECONNRESET and not EOF.
func TestRunner_ConnectionReset(t *testing.T) {
	t.Parallel()
	enc, _, err := newCBORCodecs()
	require.NoError(t, err)
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, unix.SetsockoptTimeval(pair[0], unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 20}))
	runnerSocket := os.NewFile(uintptr(pair[1]), "runner")

	var stderr bytes.Buffer
	command := exec.CommandContext(context.Background(), "/proc/self/exe")
	command.Env = append(os.Environ(), envkRunner+"="+string(SpawnKindUserNS))
	command.ExtraFiles = []*os.File{runnerSocket}
	command.Stderr = &stderr
	require.NoError(t, command.Start())
	require.NoError(t, runnerSocket.Close())

	rawReq, err := marshalRequest(enc, &request{
		ID:   "id",
		Type: "init",
	})
	require.NoError(t, err)
	_, err = unix.Write(pair[0], rawReq)
	require.NoError(t, err)
	// This waits for the answer, but leaves it unread.
	for {
		_, _, err = unix.Recvfrom(pair[0], make([]byte, 1), unix.MSG_PEEK)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	require.NoError(t, err)
	require.NoError(t, unix.Close(pair[0]))

	require.NoError(t, command.Wait(), "%s", &stderr)
}

func TestHandleMakeDir_InvalidPath(t *testing.T) {
	t.Parallel()
	_, err := (&runner{}).handleMakeDir(context.Background(), map[string]any{"path": "/nonexistent/parent/dir", "mode": uint32(0o755)}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot make directory")
}

func TestHandleRemove_NonExistent(t *testing.T) {
	t.Parallel()
	_, err := (&runner{}).handleRemove(context.Background(), map[string]any{"path": "/nonexistent/file", "recursive": false}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot remove")
}

func TestCloseFDs_SkipsNegative(t *testing.T) {
	t.Parallel()
	(&runner{}).closeFDs([]int{-1, -1, -1})
}

func TestCloseFDs_Empty(t *testing.T) {
	t.Parallel()
	(&runner{}).closeFDs(nil)
}

func TestHandle_UnknownType(t *testing.T) {
	t.Parallel()
	r := &runner{
		initialized: true,
	}
	resp := r.handle(context.Background(), &request{
		Type: "bogus",
	})
	require.Equal(t, `invalid request type "bogus"`, resp.Error)
}

func TestHandle_NotInitialized(t *testing.T) {
	t.Parallel()
	r := &runner{
		initialized: false,
	}
	resp := r.handle(context.Background(), &request{
		Type: "exec",
	})
	require.Equal(t, `expected init, got "exec"`, resp.Error)
}

func TestHandleExec_FileOutAndStdout_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&execParams{
		Commands: [][]string{{"true"}},
		FileOut:  "/dev/null",
		Stdout:   true,
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleExec(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestHandleExec_FileInAndStdin_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&execParams{
		Commands: [][]string{{"true"}},
		FileIn:   "/dev/null",
		Stdin:    true,
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleExec(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

func TestHandleExec_FileInAndWalk_MutuallyExclusive(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&execParams{
		Commands: [][]string{{"true"}},
		Walk:     "/tmp",
		FileIn:   "/dev/null",
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleExec(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "mutually exclusive")
}

// The flag is only for the runner process's own copy into a pipe of gl. Otherwise somebody else writes, or there is no pipe.
func TestHandleExec_AllowBrokenPipe_Refused(t *testing.T) {
	t.Parallel()
	refused := map[string]*execParams{
		"command":   {Commands: [][]string{{"true"}}, Stdout: true, AllowBrokenPipe: true},
		"walk":      {Walk: "/tmp", Stdout: true, AllowBrokenPipe: true},
		"file_out":  {FileOut: "/dev/null", AllowBrokenPipe: true},
		"no output": {AllowBrokenPipe: true},
	}
	for name, params := range refused {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			payload, err := toPayload(params)
			require.NoError(t, err)
			_, err = (&runner{}).handleExec(context.Background(), payload, nil)
			require.EqualError(t, err, "invalid exec params: allow_broken_pipe requires no commands, no walk, and stdout")
		})
	}
}

func TestHandleChangeOwner_NonExistent_Recursive(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path":      filepath.Join(t.TempDir(), "nonexistent"),
		"uid":       0,
		"gid":       0,
		"recursive": true,
	}
	_, err := (&runner{}).handleChangeOwner(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open root")
}

func TestHandleChangeOwner_NonExistent_NonRecursive(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path":      filepath.Join(t.TempDir(), "nonexistent"),
		"uid":       0,
		"gid":       0,
		"recursive": false,
	}
	_, err := (&runner{}).handleChangeOwner(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot change owner")
}

func TestHandleChangeMode_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path": make(chan int),
	}
	_, err := (&runner{}).handleChangeMode(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid change_mode params")
}

func TestHandleChangeMode_NonExistent(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path": filepath.Join(t.TempDir(), "nonexistent"),
		"mode": uint64(0o755),
	}
	_, err := (&runner{}).handleChangeMode(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot change mode")
}

func TestHandleRemove_AllowMissing(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path":          filepath.Join(t.TempDir(), "nonexistent"),
		"allow_missing": true,
		"recursive":     false,
	}
	_, err := (&runner{}).handleRemove(context.Background(), payload, nil)
	require.NoError(t, err)
}

func TestHandleChangeOwner_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path": make(chan int),
	}
	_, err := (&runner{}).handleChangeOwner(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid change_owner params")
}

func TestHandleRemove_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path": make(chan int),
	}
	_, err := (&runner{}).handleRemove(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid remove params")
}

func TestHandleMakeDir_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path": make(chan int),
	}
	_, err := (&runner{}).handleMakeDir(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid make_dir params")
}

func TestHandleMakeTempDir_InvalidPayload(t *testing.T) {
	t.Parallel()
	_, err := (&runner{}).handleMakeTempDir(context.Background(), map[string]any{"dir": make(chan int)}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid make_temp_dir params")
}

func TestHandleMakeTempDir_InvalidParent(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"dir":     filepath.Join(t.TempDir(), "nonexistent"),
		"pattern": "gl-*",
	}
	_, err := (&runner{}).handleMakeTempDir(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot make temporary directory")
}

func TestHandleMakeTempFile_InvalidPayload(t *testing.T) {
	t.Parallel()
	_, err := (&runner{}).handleMakeTempFile(context.Background(), map[string]any{"dir": make(chan int)}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid make_temp_file params")
}

func TestHandleMakeTempFile_InvalidParent(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"dir":     filepath.Join(t.TempDir(), "nonexistent"),
		"pattern": "gl-*",
	}
	_, err := (&runner{}).handleMakeTempFile(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot make temporary file")
}

func TestHandleSymlink_InvalidPayload(t *testing.T) {
	t.Parallel()
	_, err := (&runner{}).handleSymlink(context.Background(), map[string]any{"target": make(chan int)}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid symlink params")
}

func TestHandleSymlink_InvalidParent(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"target": "/some/target",
		"link":   filepath.Join(t.TempDir(), "nonexistent", "link"),
	}
	_, err := (&runner{}).handleSymlink(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot create symlink")
}

func TestHandleMount_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"source": make(chan int),
	}
	_, err := (&runner{}).handleMount(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid mount params")
}

func TestHandleUnmount_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"target": make(chan int),
	}
	_, err := (&runner{}).handleUnmount(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid unmount params")
}

func TestHandleMount_InvalidTarget(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&mountParams{
		Source: "none",
		Target: "/nonexistent/path",
		FSType: "tmpfs",
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleMount(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot mount")
}

func TestHandleUnmount_NotMounted(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&unmountParams{
		Target: "/nonexistent/path",
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleUnmount(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot unmount")
}

func TestHandleChangeTimes_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"path": make(chan int),
	}
	_, err := (&runner{}).handleChangeTimes(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid change_times params")
}

func TestHandleChangeTimes_NonExistent(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&chtimesParams{
		Path: filepath.Join(t.TempDir(), "nonexistent"),
		T:    0,
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleChangeTimes(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot change times")
}

func TestHandleCopyTree_InvalidPayload(t *testing.T) {
	t.Parallel()
	payload := map[string]any{
		"source": make(chan int),
	}
	_, err := (&runner{}).handleCopyTree(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid copy_tree params")
}

func TestHandleCopyTree_NonExistentSrc(t *testing.T) {
	t.Parallel()
	payload, err := toPayload(&copyTreeParams{
		Source: filepath.Join(t.TempDir(), "nonexistent"),
		Target: t.TempDir(),
	})
	require.NoError(t, err)
	_, err = (&runner{}).handleCopyTree(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot open root")
}

func TestRunner_RegisterEdit_Duplicate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "target")

	r := &runner{activeEdits: make(map[string]struct{})}
	require.NoError(t, r.registerEdit(path))
	err := r.registerEdit(path)
	require.Error(t, err)
	require.Contains(t, err.Error(), "edit already in progress")
}

func TestRunner_UnregisterEdit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "target")

	r := &runner{activeEdits: make(map[string]struct{})}
	require.NoError(t, r.registerEdit(path))
	require.True(t, r.activeEdit(path))

	r.unregisterEdit(path)
	require.False(t, r.activeEdit(path))
	// Re-register works after unregister.
	require.NoError(t, r.registerEdit(path))
}

func TestRunner_DiscardAllEdits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path1 := filepath.Join(dir, "one")
	path2 := filepath.Join(dir, "two")
	require.NoError(t, os.WriteFile(path1+".tmp_edit", []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(path2+".tmp_edit", []byte("y"), 0o644))

	r := &runner{activeEdits: make(map[string]struct{})}
	r.activeEdits[path1] = struct{}{}
	r.activeEdits[path2] = struct{}{}

	r.discardAllEdits()

	require.Empty(t, r.activeEdits)
	_, err := os.Stat(path1 + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
	_, err = os.Stat(path2 + ".tmp_edit")
	require.True(t, os.IsNotExist(err))
}

func TestHandleEditFileBegin_WrongFDCount(t *testing.T) {
	t.Parallel()
	r := &runner{activeEdits: make(map[string]struct{})}
	payload, err := toPayload(&editFileBeginParams{Path: filepath.Join(t.TempDir(), "target")})
	require.NoError(t, err)

	_, err = r.handleEditFileBegin(context.Background(), payload, []int{-1})
	require.Error(t, err)
	require.Contains(t, err.Error(), "expected 2 FDs")
}

// A failed commit ends the edit too, so nobody can commit it again, and nobody has to ask for the deletion.
func TestHandleEditFileFinalize_RenameFails(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "dir")
	require.NoError(t, os.Mkdir(path, 0o755))
	require.NoError(t, os.WriteFile(path+".tmp_edit", []byte("x"), 0o644))

	r := &runner{activeEdits: make(map[string]struct{})}
	require.NoError(t, r.registerEdit(path))
	payload, err := toPayload(&editFileFinalizeParams{Path: path, Commit: true})
	require.NoError(t, err)
	_, err = r.handleEditFileFinalize(context.Background(), payload, nil)
	require.ErrorContains(t, err, "cannot rename temporary file")
	require.NoFileExists(t, path+".tmp_edit")

	_, err = r.handleEditFileFinalize(context.Background(), payload, nil)
	require.EqualError(t, err, "no edit in progress")
}

func TestHandleEditFileFinalize_NotInProgress(t *testing.T) {
	t.Parallel()
	r := &runner{activeEdits: make(map[string]struct{})}
	payload, err := toPayload(&editFileFinalizeParams{Path: "/nowhere", Commit: true})
	require.NoError(t, err)

	_, err = r.handleEditFileFinalize(context.Background(), payload, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no edit in progress")
}
