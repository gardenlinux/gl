package execenv

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func makeDir(path string, mode os.FileMode, parents bool) error {
	mkdir := os.Mkdir
	if parents {
		mkdir = os.MkdirAll
	}

	err := mkdir(path, mode)
	if err != nil {
		return fmt.Errorf("cannot make directory: %w", err)
	}

	return nil
}

func makeTempDir(dir, pattern string) (string, error) {
	path, err := os.MkdirTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("cannot make temporary directory: %w", err)
	}

	return path, nil
}

func makeTempFile(dir, pattern string) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", fmt.Errorf("cannot make temporary file: %w", err)
	}

	err = f.Close()
	if err != nil {
		return "", fmt.Errorf("cannot close temporary file: %w", err)
	}

	return f.Name(), nil
}

func symlink(target, link string) error {
	err := os.Symlink(target, link)
	if err != nil {
		return fmt.Errorf("cannot create symlink: %w", err)
	}

	return nil
}

func copyTree(source, target string) error {
	return walkRoot(source, false, func(srcRoot *os.Root, relPath string, entry fs.DirEntry) error {
		tgtPath := filepath.Join(target, relPath)

		switch {
		case entry.IsDir():
			info, inErr := entry.Info()
			if inErr != nil {
				return fmt.Errorf("cannot stat %q: %w", relPath, inErr)
			}

			inErr = os.Mkdir(tgtPath, info.Mode().Perm())
			if inErr != nil {
				return fmt.Errorf("cannot create directory %q: %w", tgtPath, inErr)
			}

		case entry.Type().IsRegular():
			info, inErr := entry.Info()
			if inErr != nil {
				return fmt.Errorf("cannot stat %q: %w", relPath, inErr)
			}

			inErr = copyFile(srcRoot, relPath, tgtPath, info.Mode().Perm())
			if inErr != nil {
				return fmt.Errorf("cannot copy %q to %q: %w", relPath, tgtPath, inErr)
			}

		case entry.Type()&fs.ModeSymlink != 0:
			linkTarget, inErr := srcRoot.Readlink(relPath)
			if inErr != nil {
				return fmt.Errorf("cannot read symlink %q: %w", relPath, inErr)
			}

			inErr = os.Symlink(linkTarget, tgtPath)
			if inErr != nil {
				return fmt.Errorf("cannot create symlink %q: %w", tgtPath, inErr)
			}

		case entry.Type()&fs.ModeNamedPipe != 0:
			info, inErr := entry.Info()
			if inErr != nil {
				return fmt.Errorf("cannot stat %q: %w", relPath, inErr)
			}

			inErr = unix.Mkfifo(tgtPath, uint32(info.Mode().Perm()))
			if inErr != nil {
				return fmt.Errorf("cannot create FIFO %q: %w", tgtPath, inErr)
			}

		case entry.Type()&fs.ModeDevice != 0:
			info, inErr := entry.Info()
			if inErr != nil {
				return fmt.Errorf("cannot stat %q: %w", relPath, inErr)
			}

			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return fmt.Errorf("cannot stat %q", relPath)
			}

			mode := uint32(info.Mode().Perm()) | syscall.S_IFBLK
			if entry.Type()&fs.ModeCharDevice != 0 {
				mode = uint32(info.Mode().Perm()) | syscall.S_IFCHR
			}

			//nolint:gosec // Rdev fits in int because its high bits are unused on Linux.
			inErr = unix.Mknod(tgtPath, mode, int(stat.Rdev))
			if inErr != nil {
				return fmt.Errorf("cannot create device %q: %w", tgtPath, inErr)
			}

		case entry.Type()&fs.ModeSocket != 0:

		default:
			return fmt.Errorf("unsupported file type for %q", relPath)
		}

		return nil
	})
}

func copyFile(srcRoot *os.Root, src, tgt string, mode os.FileMode) error {
	in, err := srcRoot.Open(src)
	if err != nil {
		return fmt.Errorf("cannot open %q: %w", src, err)
	}
	defer func() {
		_ = in.Close()
	}()

	var out *os.File
	out, err = os.OpenFile(tgt, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("cannot create %q: %w", tgt, err)
	}
	defer func() {
		_ = out.Close()
	}()

	_, err = io.Copy(out, in)
	if err != nil {
		return fmt.Errorf("cannot copy: %w", err)
	}

	err = out.Close()
	if err != nil {
		return fmt.Errorf("cannot close %q: %w", tgt, err)
	}

	err = in.Close()
	if err != nil {
		return fmt.Errorf("cannot close %q: %w", src, err)
	}

	return nil
}

func editFile(path string, edit func(io.Reader, io.Writer) error) error {
	var source, result *os.File
	var active bool

	var success bool
	defer func() {
		if success {
			return
		}

		if source != nil {
			_ = source.Close()
		}
		if result != nil {
			_ = result.Close()
		}

		if active {
			_ = discardEdit(path)
		}
	}()

	var err error
	source, err = os.Open(path)
	if err != nil {
		return fmt.Errorf("cannot open source: %w", err)
	}

	result, err = openEdit(path)
	if err != nil {
		return err
	}
	active = true

	err = edit(source, result)
	if err != nil {
		return fmt.Errorf("cannot edit: %w", err)
	}

	err = source.Close()
	source = nil
	if err != nil {
		return fmt.Errorf("cannot close source: %w", err)
	}

	err = result.Close()
	result = nil
	if err != nil {
		return fmt.Errorf("cannot close result: %w", err)
	}

	success = true

	return commitEdit(path)
}

func openEdit(path string) (*os.File, error) {
	tmpEdit, err := os.OpenFile(path+".tmp_edit", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("cannot create temporary file: %w", err)
	}

	return tmpEdit, nil
}

func commitEdit(path string) error {
	err := os.Rename(path+".tmp_edit", path)
	if err != nil {
		return errors.Join(fmt.Errorf("cannot rename temporary file: %w", err), discardEdit(path))
	}

	return nil
}

func discardEdit(path string) error {
	err := os.Remove(path + ".tmp_edit")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot remove temporary file: %w", err)
	}

	return nil
}

func changeOwner(path string, uid, gid int, recursive bool) error {
	if !recursive {
		err := os.Lchown(path, uid, gid)
		if err != nil {
			return fmt.Errorf("cannot change owner: %w", err)
		}

		return nil
	}

	return walkRoot(path, false, func(root *os.Root, p string, _ fs.DirEntry) error {
		inErr := root.Lchown(p, uid, gid)
		if inErr != nil {
			return fmt.Errorf("cannot change owner of %q: %w", p, inErr)
		}

		return nil
	})
}

func changeMode(path string, mode os.FileMode) error {
	err := os.Chmod(path, mode)
	if err != nil {
		return fmt.Errorf("cannot change mode: %w", err)
	}

	return nil
}

func changeTimes(path string, t time.Time, recursive bool) error {
	ts := unix.NsecToTimespec(t.UnixNano())
	times := []unix.Timespec{ts, ts}

	if !recursive {
		err := unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW)
		if err != nil {
			return fmt.Errorf("cannot change times: %w", err)
		}

		return nil
	}

	return walkRoot(path, true, func(_ *os.Root, p string, _ fs.DirEntry) error {
		inErr := unix.UtimesNanoAt(unix.AT_FDCWD, filepath.Join(path, p), times, unix.AT_SYMLINK_NOFOLLOW)
		if inErr != nil {
			return fmt.Errorf("cannot change times of %q: %w", p, inErr)
		}

		return nil
	})
}

func remove(path string, allowMissing, recursive bool) error {
	rm := os.Remove
	if recursive {
		rm = os.RemoveAll
	}

	err := rm(path)
	if err != nil && (!allowMissing || !os.IsNotExist(err)) {
		return fmt.Errorf("cannot remove: %w", err)
	}

	return nil
}

func mount(source, target, fsType string, flags uintptr, data string) error {
	err := syscall.Mount(source, target, fsType, flags, data)
	if err != nil {
		return fmt.Errorf("cannot mount: %w", err)
	}

	if flags&syscall.MS_BIND != 0 && flags&syscall.MS_RDONLY != 0 {
		var success bool
		defer func() {
			if !success {
				_ = syscall.Unmount(target, 0)
			}
		}()

		var entries []mountInfoEntry
		entries, err = readMountinfo(func(path string) bool {
			return path == target
		})
		if err != nil {
			return fmt.Errorf("cannot remount as readonly: %w", err)
		}
		if len(entries) == 0 {
			return errors.New("not mounted")
		}

		var currentFlags uintptr
		for opt := range strings.SplitSeq(entries[len(entries)-1].options, ",") {
			switch opt {
			case "ro":
				currentFlags |= syscall.MS_RDONLY

			case "nosuid":
				currentFlags |= syscall.MS_NOSUID

			case "nodev":
				currentFlags |= syscall.MS_NODEV

			case "noexec":
				currentFlags |= syscall.MS_NOEXEC

			case "noatime":
				currentFlags |= syscall.MS_NOATIME

			case "nodiratime":
				currentFlags |= syscall.MS_NODIRATIME

			case "relatime":
				currentFlags |= syscall.MS_RELATIME
			}
		}

		err = syscall.Mount("", target, "", syscall.MS_REMOUNT|syscall.MS_BIND|syscall.MS_RDONLY|currentFlags, "")
		if err != nil {
			return fmt.Errorf("cannot remount as readonly: %w", err)
		}

		success = true
	}

	return nil
}

func unmount(target string, recursive bool) error {
	if !recursive {
		err := syscall.Unmount(target, 0)
		if err != nil {
			return fmt.Errorf("cannot unmount: %w", err)
		}

		return nil
	}

	entries, err := readMountinfo(func(path string) bool {
		return path == target || strings.HasPrefix(path, target+"/")
	})
	if err != nil {
		return fmt.Errorf("cannot unmount: %w", err)
	}

	slices.SortFunc(entries, func(a, b mountInfoEntry) int {
		return strings.Count(b.path, "/") - strings.Count(a.path, "/")
	})

	for _, e := range entries {
		err = syscall.Unmount(e.path, 0)
		if err != nil {
			return fmt.Errorf("cannot unmount %q: %w", e.path, err)
		}
	}

	return nil
}

type mountInfoEntry struct {
	path    string
	options string
}

func readMountinfo(match func(path string) bool) ([]mountInfoEntry, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("cannot open /proc/self/mountinfo: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	var entries []mountInfoEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 6 {
			continue
		}

		if !match(fields[4]) {
			continue
		}

		entries = append(entries, mountInfoEntry{
			path:    fields[4],
			options: fields[5],
		})
	}
	err = sc.Err()
	if err != nil {
		return nil, fmt.Errorf("cannot read /proc/self/mountinfo: %w", err)
	}

	err = f.Close()
	if err != nil {
		return nil, fmt.Errorf("cannot close /proc/self/mountinfo: %w", err)
	}

	return entries, nil
}

func walkRoot(path string, reverse bool, visit func(*os.Root, string, fs.DirEntry) error) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("cannot open root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	type walkEntry struct {
		path  string
		entry fs.DirEntry
	}
	var entries []walkEntry
	err = fs.WalkDir(root.FS(), ".", func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("cannot read %q: %w", p, walkErr)
		}

		if reverse {
			entries = append(entries, walkEntry{
				path:  p,
				entry: entry,
			})

			return nil
		}

		return visit(root, p, entry)
	})
	if err != nil {
		return fmt.Errorf("cannot walk directory: %w", err)
	}

	if reverse {
		slices.Reverse(entries)
		for _, e := range entries {
			err = visit(root, e.path, e.entry)
			if err != nil {
				return fmt.Errorf("cannot walk directory: %w", err)
			}
		}
	}

	err = root.Close()
	if err != nil {
		return fmt.Errorf("cannot close root: %w", err)
	}

	return nil
}
