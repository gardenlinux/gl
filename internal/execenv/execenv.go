package execenv

import (
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/gardenlinux/gl/internal/cmd"
)

// ExecEnv is an execution environment with the ability to run commands, manipulate the filesystem, and spawn children.
type ExecEnv interface {
	cmd.Execer

	MakeDir(ctx context.Context, path string, mode os.FileMode, parents bool) error
	MakeTempDir(ctx context.Context, dir, pattern string) (string, error)
	MakeTempFile(ctx context.Context, dir, pattern string) (string, error)
	Symlink(ctx context.Context, target, link string) error
	CopyTree(ctx context.Context, source, target string) error
	EditFile(ctx context.Context, path string, edit func(io.Reader, io.Writer) error) error
	ChangeOwner(ctx context.Context, path string, uid, gid int, recursive bool) error
	ChangeMode(ctx context.Context, path string, mode os.FileMode) error
	ChangeTimes(ctx context.Context, path string, t time.Time, recursive bool) error
	Remove(ctx context.Context, path string, allowMissing, recursive bool) error
	Mount(ctx context.Context, source, target, fsType string, flags uintptr, data string) error
	Unmount(ctx context.Context, target string, recursive bool) error

	Spawn(ctx context.Context, opts SpawnOpts) (ExecEnv, error)
	Stop(ctx context.Context) error
}

// SpawnKind selects the kind of child execution environment to spawn.
type SpawnKind string

const (
	// SpawnKindUserNS spawns a user namespace.
	SpawnKindUserNS SpawnKind = "userns"
	// SpawnKindMountNS spawns a mount namespace.
	SpawnKindMountNS SpawnKind = "mountns"
	// SpawnKindPIDMountNS spawns a PID+mount namespace.
	SpawnKindPIDMountNS SpawnKind = "pidmountns"
	// SpawnKindContainer spawns a PID+mount namespace pivoted into Dir at startup, with a clean environment.
	SpawnKindContainer SpawnKind = "container"
)

func (k SpawnKind) cloneFlags() uintptr {
	switch k {
	case SpawnKindUserNS:
		return syscall.CLONE_NEWUSER

	case SpawnKindMountNS:
		return syscall.CLONE_NEWNS

	case SpawnKindPIDMountNS, SpawnKindContainer:
		return syscall.CLONE_NEWPID | syscall.CLONE_NEWNS

	default:
		return 0
	}
}

func (k SpawnKind) baseEnv() []string {
	if k == SpawnKindContainer {
		return []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	}

	return os.Environ()
}

// SpawnOpts is the configuration for spawning a child execution environment.
type SpawnOpts struct {
	Kind  SpawnKind
	Dir   string
	Umask *int
	Env   []string
}

type runnerParent interface {
	ExecEnv

	spawnRunner(ctx context.Context, kind SpawnKind, dir string, umask *int, env []string) (*isolatedExecEnv, error)
	reapRunner(ctx context.Context, pid int) error
}

func spawn(ctx context.Context, parent runnerParent, opts SpawnOpts) (ExecEnv, error) {
	if opts.Kind.cloneFlags() == 0 {
		return nil, fmt.Errorf("unsupported spawn kind %q", opts.Kind)
	}
	if opts.Umask != nil && (*opts.Umask < 0 || *opts.Umask > 0o777) {
		return nil, fmt.Errorf("invalid options: Umask %#o must be between 0 and 0777", *opts.Umask)
	}

	child, err := parent.spawnRunner(ctx, opts.Kind, opts.Dir, opts.Umask, opts.Env)
	if err != nil {
		return nil, fmt.Errorf("cannot spawn child process: %w", err)
	}

	return child, nil
}
