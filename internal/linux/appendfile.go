package linux

import (
	"bufio"
	"io"
	"syscall"

	"golang.org/x/sys/unix"
)

// HideAppendFile returns w with its type hidden from io.Copy if w may write to a file with O_APPEND.
func HideAppendFile(w io.Writer) io.Writer {
	// Temporary until https://go.dev/issue/79660 is fixed. Where it can, io.Copy lets the kernel copy with copy_file_range(2) or splice(2),
	// and the kernel refuses a target with O_APPEND. Go only checks for O_APPEND when it creates an *os.File, so it misses a flag that is
	// set later, for example by make on its inherited stdout. So check here, and hide the type if O_APPEND is set. A *bufio.Writer does not
	// reveal its target, so always hide that one.
	if !possiblyAppends(w) {
		return w
	}

	return struct {
		io.Writer
	}{
		w,
	}
}

func possiblyAppends(w io.Writer) bool {
	switch target := w.(type) {
	case syscall.Conn:
		conn, err := target.SyscallConn()
		if err != nil {
			return true
		}

		var flags int
		var flagsErr error
		err = conn.Control(func(fd uintptr) {
			flags, flagsErr = unix.FcntlInt(fd, unix.F_GETFL, 0)
		})

		return err != nil || flagsErr != nil || flags&unix.O_APPEND != 0

	case *bufio.Writer:
		return true

	default:
		return false
	}
}
