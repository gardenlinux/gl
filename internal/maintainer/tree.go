package maintainer

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/cmd"
)

const (
	modeFile       fs.FileMode = 0o644
	modeExecutable fs.FileMode = 0o755
)

type tree map[string]treeFile

type treeFile struct {
	mode    fs.FileMode
	content string
}

func readTree(dir string) (tree, error) {
	files := make(tree)
	err := filepath.WalkDir(dir, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		name, inErr := filepath.Rel(dir, p)
		if inErr != nil {
			return inErr
		}

		switch {
		case entry.Type().IsRegular():
			var info fs.FileInfo
			info, inErr = entry.Info()
			if inErr != nil {
				return inErr
			}

			var content []byte
			content, inErr = os.ReadFile(p)
			if inErr != nil {
				return inErr
			}

			files[name] = treeFile{
				mode:    normalizeMode(info.Mode()),
				content: string(content),
			}

		case entry.Type()&fs.ModeSymlink != 0:
			var target string
			target, inErr = os.Readlink(p)
			if inErr != nil {
				return inErr
			}

			files[name] = treeFile{
				mode:    fs.ModeSymlink,
				content: target,
			}
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot read directory: %w", err)
	}

	return files, nil
}

func (t tree) replace(dir string, old tree) error {
	for name := range t {
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			_, ok := t[parent]
			if ok {
				return fmt.Errorf("cannot write %q: %q is a file", name, parent)
			}
		}
	}

	for name := range old {
		if t[name] == old[name] {
			continue
		}

		err := os.Remove(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("cannot remove file: %w", err)
		}

		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			err = os.Remove(filepath.Join(dir, parent))
			if errors.Is(err, fs.ErrExist) {
				break
			}
			if err != nil {
				return fmt.Errorf("cannot remove empty directory: %w", err)
			}
		}
	}

	for name, file := range t {
		oldFile, ok := old[name]
		if ok && oldFile == file {
			continue
		}

		p := filepath.Join(dir, name)
		err := os.MkdirAll(filepath.Dir(p), 0o755)
		if err != nil {
			return fmt.Errorf("cannot create directory: %w", err)
		}

		if file.mode == fs.ModeSymlink {
			err = os.Symlink(file.content, p)
		} else {
			err = os.WriteFile(p, []byte(file.content), file.mode)
		}
		if err != nil {
			return fmt.Errorf("cannot write file: %w", err)
		}
	}

	return nil
}

func unpackPackaging(ctx context.Context, store cas.CAS, packaging sourceFile) (tree, []string, error) {
	var files tree
	var leftOut []string
	err := cas.Get(ctx, store, packaging.Hash, func(r io.Reader) error {
		return decompress(ctx, r, packaging.Name, func(r io.Reader) error {
			var inErr error
			if isDiff(packaging.Name) {
				files, inErr = readDiff(r)
			} else {
				files, leftOut, inErr = readTar(r, !strings.Contains(packaging.Name, ".debian.tar."))
			}

			return inErr
		})
	})
	if err != nil {
		return nil, nil, fmt.Errorf("cannot unpack %q: %w", packaging.Name, err)
	}

	return files, leftOut, nil
}

func readTar(r io.Reader, stripRoot bool) (tree, []string, error) {
	files := make(tree)
	var dirs, leftOut []string
	tr := tar.NewReader(r)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("cannot read archive: %w", err)
		}
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		name := path.Clean(header.Name)
		if !filepath.IsLocal(name) {
			return nil, nil, fmt.Errorf("invalid path %q in archive", header.Name)
		}
		linkName := path.Clean(header.Linkname)
		if stripRoot {
			_, name, _ = strings.Cut(name, "/")
			_, linkName, _ = strings.Cut(linkName, "/")
		}
		if name == "" || name == "." {
			continue
		}
		if slices.ContainsFunc(strings.Split(name, "/"), func(part string) bool {
			return strings.EqualFold(part, ".git")
		}) {
			leftOut = append(leftOut, name+" (git cannot store it)")

			continue
		}

		switch header.Typeflag {
		case tar.TypeReg:
			var content []byte
			content, err = io.ReadAll(tr)
			if err != nil {
				return nil, nil, fmt.Errorf("cannot read %q: %w", header.Name, err)
			}
			files[name] = treeFile{
				mode:    normalizeMode(header.FileInfo().Mode()),
				content: string(content),
			}

		case tar.TypeLink:
			target, ok := files[linkName]
			if !ok {
				leftOut = append(leftOut, name+" (link to a file that is left out)")

				continue
			}
			files[name] = target

		case tar.TypeSymlink:
			files[name] = treeFile{
				mode:    fs.ModeSymlink,
				content: header.Linkname,
			}

		case tar.TypeDir:
			dirs = append(dirs, name)

		default:
			leftOut = append(leftOut, name+" (special file)")
		}
	}

	_, err := io.Copy(io.Discard, r)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read end of archive: %w", err)
	}

	leftOut = append(leftOut, files.removeCaseVariants()...)
	leftOut = append(leftOut, files.findEmptyDirs(dirs)...)

	return files, leftOut, nil
}

func (t tree) removeCaseVariants() []string {
	keptPaths := make(map[string]string)
	for name := range t {
		for p := name; p != "."; p = path.Dir(p) {
			keptPaths[strings.ToLower(p)] = max(keptPaths[strings.ToLower(p)], p)
		}
	}

	var removed []string
	for _, name := range slices.Sorted(maps.Keys(t)) {
		for p := name; p != "."; p = path.Dir(p) {
			keptPath := keptPaths[strings.ToLower(p)]
			if keptPath != p {
				delete(t, name)
				removed = append(removed, name+" (differs only in case from "+keptPath+")")

				break
			}
		}
	}

	return removed
}

func (t tree) findEmptyDirs(dirs []string) []string {
	nonEmptyDirs := make(map[string]struct{})
	for name := range t {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			nonEmptyDirs[dir] = struct{}{}
		}
	}

	var topmost []string
	emptyDirs := make(map[string]struct{})
	slices.Sort(dirs)
	for _, dir := range dirs {
		_, isNonEmpty := nonEmptyDirs[dir]
		if isNonEmpty {
			continue
		}
		emptyDirs[dir] = struct{}{}

		_, isParentEmpty := emptyDirs[path.Dir(dir)]
		if !isParentEmpty {
			topmost = append(topmost, dir+" (empty directory)")
		}
	}

	return topmost
}

func decompress(ctx context.Context, r io.Reader, name string, read func(io.Reader) error) error {
	switch path.Ext(name) {
	case ".bz2":
		return read(bzip2.NewReader(r))

	case ".gz":
		gz, err := gzip.NewReader(r)
		if err != nil {
			return fmt.Errorf("cannot decompress: %w", err)
		}

		return read(gz)

	case ".xz":
		return cmd.Exec(ctx, nil, &cmd.Opts{
			Stdin:      r,
			StdoutFunc: read,
		}, "xz", "--decompress", "--stdout")

	default:
		return fmt.Errorf("unrecognized compression for %q", name)
	}
}

func normalizeMode(mode fs.FileMode) fs.FileMode {
	if mode&0o100 != 0 {
		return modeExecutable
	}

	return modeFile
}
