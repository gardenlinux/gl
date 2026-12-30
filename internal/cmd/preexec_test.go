package cmd_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/execenv"
	"github.com/gardenlinux/gl/internal/log"
)

var staticHelperPath string //nolint:gochecknoglobals // path written by TestMain, read by integration test

func TestMain(m *testing.M) {
	testMain(m)
}

func testMain(m *testing.M) {
	cmd.RunnerMain()
	execenv.RunnerMain()

	leaveGroupFor := os.Getenv(envkLeaveGroup)
	if leaveGroupFor != "" {
		leaveGroup(leaveGroupFor)

		return
	}

	if os.Getenv(envkShowIDs) != "" {
		showIDs()

		return
	}

	if os.Getenv("GOCOVERDIR") == "" {
		dir, err := os.MkdirTemp("", "preexec-cover-*")
		if err == nil {
			_ = os.Setenv("GOCOVERDIR", dir)
			defer func() {
				_ = os.RemoveAll(dir)
			}()
		}
	}

	helperDir, err := os.MkdirTemp("", "preexec-helper-*")
	if err == nil {
		defer func() {
			_ = os.RemoveAll(helperDir)
		}()

		srcPath := filepath.Join(helperDir, "main.go")
		const helperSrc = "package main\n" +
			"\n" +
			"import (\n" +
			"\t\"fmt\"\n" +
			"\t\"os\"\n" +
			"\t\"syscall\"\n" +
			")\n" +
			"\n" +
			"func main() {\n" +
			"\tcwd, _ := os.Getwd()\n" +
			"\tmask := syscall.Umask(0)\n" +
			"\tfmt.Printf(\"%s %03o\", cwd, mask)\n" +
			"}\n"
		err = os.WriteFile(srcPath, []byte(helperSrc), 0o600)
		if err == nil {
			binPath := filepath.Join(helperDir, "helper")

			buildCmd := exec.CommandContext(context.Background(), "go", "build", "-ldflags=-s -w", "-o", binPath, srcPath)
			buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
			err = buildCmd.Run()
			if err == nil {
				staticHelperPath = binPath
			}
		}
	}

	m.Run()
}

func testCtx(t *testing.T) context.Context {
	t.Helper()

	return log.Setup(context.Background(), false, true, os.Stderr)
}

func TestPreexec_UmaskBoundaries(t *testing.T) {
	t.Parallel()

	if staticHelperPath == "" {
		t.Skip("static helper not built")
	}

	cases := []struct {
		name  string
		umask int
		want  string
	}{
		{"Zero", 0, "000"},
		{"MaxValid", 0o777, "777"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := testCtx(t)

			local, err := execenv.StartLocal(ctx)
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = local.Stop(ctx)
			})

			wantDir := t.TempDir()
			resolvedWant, err := filepath.EvalSymlinks(wantDir)
			require.NoError(t, err)

			out, err := execOutput(ctx, local, &cmd.Opts{
				Dir:   wantDir,
				Umask: &tc.umask,
			}, staticHelperPath)
			require.NoError(t, err, "output: %s", out)
			require.Equal(t, resolvedWant+" "+tc.want, string(out))
		})
	}
}

func startUserNS(ctx context.Context, t *testing.T) execenv.ExecEnv {
	t.Helper()
	local, err := execenv.StartLocal(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = local.Stop(ctx)
	})
	userNS, err := local.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindUserNS,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = userNS.Stop(ctx)
	})

	return userNS
}

const envkShowIDs = "_GL_TEST_SHOW_IDS"

type idCase struct {
	uid, gid, umask *int
}

func idCases() []idCase {
	uids := []*int{nil, new(0), new(1), new(1000)}
	gids := []*int{nil, new(0), new(1), new(1001)}
	umasks := []*int{nil, new(0o022)}
	cases := make([]idCase, 0, len(uids)*len(gids)*len(umasks))
	for _, uid := range uids {
		for _, gid := range gids {
			for _, umask := range umasks {
				cases = append(cases, idCase{
					uid:   uid,
					gid:   gid,
					umask: umask,
				})
			}
		}
	}

	return cases
}

// showIDs plays a gl and prints which IDs its commands get.
func showIDs() {
	for _, tc := range idCases() {
		out, err := execOutput(context.Background(), nil, &cmd.Opts{
			UID:   tc.uid,
			GID:   tc.gid,
			Umask: tc.umask,
		}, "/bin/sh", "-c", `echo "$(id -u) $(id -g), all groups $(id -G)"`)
		_, _ = fmt.Fprintln(os.Stdout, strings.TrimSpace(string(out)), err)
	}
}

// What's given counts, also a 0, what isn't given stays as it is, and with one of them gl's supplementary groups are gone.
func TestExec_UIDAndGID(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)
	bin, err := os.Executable()
	require.NoError(t, err)
	const caps = "+setuid,+setgid,+dac_override"

	for glUID, args := range map[int][]string{
		0:    {"--regid=5", "--groups=6,7"},
		1000: {"--regid=5", "--groups=6,7", "--reuid=1000", "--inh-caps=" + caps, "--ambient-caps=" + caps},
	} {
		var out []byte
		out, err = execOutput(ctx, userNS, &cmd.Opts{
			Env: []string{envkShowIDs + "=1", "GORACE=atexit_sleep_ms=0"},
		}, "setpriv", append(args, bin)...)
		require.NoError(t, err)

		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		cases := idCases()
		require.Len(t, lines, len(cases))
		for i, tc := range cases {
			uid, gid, groups := glUID, 5, " 6 7"
			if tc.uid != nil {
				uid = *tc.uid
				groups = ""
			}
			if tc.gid != nil {
				gid = *tc.gid
				groups = ""
			}
			want := fmt.Sprintf("%d %d, all groups %d%s <nil>", uid, gid, gid, groups)
			require.Equal(t, want, lines[i], "gl has UID %d, case %d", glUID, i)
		}
	}
}

// A command is found like without the preexec runner, and sees the same name of itself.
func TestPreexec_LookPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{"cat", "only_here"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho wrong\n"), 0o600))
		//nolint:gosec // the script has to be executable
		require.NoError(t, os.Chmod(path, 0o700))
	}

	for _, umask := range []*int{nil, new(0o022)} {
		out, err := execOutput(testCtx(t), nil, &cmd.Opts{
			Dir:   dir,
			Umask: umask,
		}, "cat", "/proc/self/cmdline")
		require.NoError(t, err)
		require.Equal(t, "cat\x00/proc/self/cmdline\x00", string(out))

		out, err = execOutput(testCtx(t), nil, &cmd.Opts{
			Dir:   dir,
			Umask: umask,
		}, "./cat")
		require.NoError(t, err)
		require.Equal(t, "wrong\n", string(out))

		for _, name := range []string{"only_here", "nonexistent"} {
			err = cmd.Exec(testCtx(t), nil, &cmd.Opts{
				Dir:   dir,
				Umask: umask,
				AfterStart: func([]int) {
					t.Error("started")
				},
			}, name)
			require.EqualError(t, err, fmt.Sprintf("cannot start %q: exec: %q: executable file not found in $PATH", name, name))
			require.ErrorIs(t, err, exec.ErrNotFound)
		}

		out, err = pipelineOutput(testCtx(t), nil, &cmd.Opts{
			Dir:   dir,
			Umask: umask,
		}, []string{"cat", "/proc/self/cmdline"}, []string{"nonexistent"})
		require.ErrorContains(t, err, "cannot start \"nonexistent\": exec: \"nonexistent\": executable file not found in $PATH")
		require.Empty(t, out)
	}
}

// Such a name or path could be taken for a flag of the preexec runner.
func TestPreexec_LookPath_NameLikeFlag(t *testing.T) {
	if staticHelperPath == "" {
		t.Skip("static helper not built")
	}

	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "--umask=0777"), 0o700))
	require.NoError(t, os.Symlink(staticHelperPath, filepath.Join(dir, "--umask=0777/tool")))
	out, err := execOutput(testCtx(t), nil, &cmd.Opts{
		Dir:   dir,
		Umask: new(0o027),
	}, "--umask=0777/tool")
	require.NoError(t, err)
	require.Equal(t, dir+" 027", string(out))

	dir = t.TempDir()
	for _, name := range []string{"-x", "--umask=0777", "--"} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho \"$(umask) $*\"\n"), 0o600))
		//nolint:gosec // the script has to be executable
		require.NoError(t, os.Chmod(path, 0o700))
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	for _, name := range []string{"-x", "--umask=0777", "--"} {
		out, err = execOutput(testCtx(t), nil, &cmd.Opts{
			Umask: new(0o027),
		}, name, "--uid=5", "--", "a")
		require.NoError(t, err)
		require.Equal(t, "0027 --uid=5 -- a\n", string(out))
	}
}

// The same exit statuses as env, nice and chroot.
func TestPreexec_ExitStatus(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	userNS := startUserNS(ctx, t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "not_executable"), []byte("#!/bin/sh\n"), 0o600))

	cases := []struct {
		opts   cmd.Opts
		argv   []string
		status int
	}{
		{cmd.Opts{}, []string{"./nonexistent"}, 127},
		{cmd.Opts{}, []string{"./not_executable"}, 126},
		{cmd.Opts{}, []string{dir}, 126},
		{cmd.Opts{GID: new(1 << 30)}, []string{"true"}, 125},
		{cmd.Opts{UID: new(1 << 30)}, []string{"true"}, 125},

		{cmd.Opts{}, []string{"sh", "-c", "exit 1"}, 1},
		{cmd.Opts{}, []string{"sh", "-c", "exit 127"}, 127},
		{cmd.Opts{}, []string{"sh", "-c", "kill -9 $$"}, -1},
	}
	for _, tc := range cases {
		opts := tc.opts
		opts.Dir = dir
		opts.Quiet = true
		if opts.Umask == nil {
			opts.Umask = new(0o022)
		}
		err := cmd.Pipeline(ctx, userNS, &opts, tc.argv)
		requireExitErrors(t, err, &cmd.ExitError{
			Command:    tc.argv,
			ExitStatus: tc.status,
		})
	}
}
