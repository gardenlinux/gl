package cmd

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/spf13/pflag"
	"golang.org/x/sys/unix"
)

const (
	// envkRunner is the environment variable that triggers a runner at startup.
	envkRunner = "_GL_RUNNER"

	// runnerKindPreexec is the value of envkRunner that triggers the preexec runner.
	runnerKindPreexec = "preexec"

	exitStatusCannotPreexec = 125
	exitStatusCannotExec    = 126
	exitStatusNotFound      = 127
)

//nolint:gochecknoinits // Runner re-exec detection must run before main.
func init() {
	if testing.Testing() {
		return
	}

	RunnerMain()
}

// RunnerMain runs the runner loop when this process is a reexeced execenv runner.
func RunnerMain() {
	if os.Getenv(envkRunner) != runnerKindPreexec {
		return
	}
	_ = os.Unsetenv(envkRunner)

	//nolint:revive,nolintlint // This is the main function when running as a reexeced runner.
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	flags := pflag.NewFlagSet("preexec", pflag.ContinueOnError)
	flags.Usage = func() {}
	flags.SetInterspersed(false)
	gid := flags.Int("gid", -1, "")
	uid := flags.Int("uid", -1, "")
	umask := flags.Int("umask", -1, "")
	err := flags.Parse(args)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "error: %s\n", err)

		return exitStatusCannotPreexec
	}
	args = flags.Args()
	if len(args) < 2 {
		_, _ = fmt.Fprintln(os.Stderr, "error: not enough arguments")

		return exitStatusCannotPreexec
	}
	bin := args[0]
	args = args[1:]

	env := os.Environ()

	if *gid >= 0 || *uid >= 0 {
		err = syscall.Setgroups(nil)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: cannot remove supplementary groups: %s\n", err)

			return exitStatusCannotPreexec
		}
	}

	if *gid >= 0 {
		err = syscall.Setgid(*gid)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: cannot set GID to %d: %s\n", *gid, err)

			return exitStatusCannotPreexec
		}
	}

	if *uid >= 0 {
		err = syscall.Setuid(*uid)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "error: cannot set UID to %d: %s\n", *uid, err)

			return exitStatusCannotPreexec
		}
	}

	if *umask >= 0 {
		if *umask > 0o777 {
			_, _ = fmt.Fprintf(os.Stderr, "error: invalid umask %#o\n", *umask)

			return exitStatusCannotPreexec
		}

		_ = unix.Umask(*umask)
	}

	err = syscall.Exec(bin, args, env)
	_, _ = fmt.Fprintf(os.Stderr, "error: cannot exec %q: %s\n", bin, err)
	if errors.Is(err, syscall.ENOENT) {
		return exitStatusNotFound
	}

	return exitStatusCannotExec
}
