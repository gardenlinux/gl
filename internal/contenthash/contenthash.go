package contenthash

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"

	"github.com/gardenlinux/gl/internal/graph"
)

const (
	entryFile byte = 1 + iota
	entryFileExec
	entryDir
	entrySymlink
	entrySpecial
)

// Combine returns the SHA-256 of a length-prefixed encoding of parts. Boundaries are unambiguous.
func Combine(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		writeLenPrefixed(h, []byte(p))
	}

	return hex.EncodeToString(h.Sum(nil))
}

// Tree returns the content hash of the subtree at root, capturing structure, file content, exec bit, symlink targets, and special files.
func Tree(path string) (string, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return "", fmt.Errorf("cannot open root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	h := sha256.New()
	err = fs.WalkDir(root.FS(), ".", func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("cannot read %q: %w", p, walkErr)
		}

		var typ byte
		var content []byte

		switch {
		case entry.Type().IsRegular():
			info, inErr := entry.Info()
			if inErr != nil {
				return fmt.Errorf("cannot stat %q: %w", p, inErr)
			}

			typ = entryFile
			if info.Mode().Perm()&0o100 != 0 {
				typ = entryFileExec
			}

			var sum []byte
			sum, inErr = hashFile(root, p)
			if inErr != nil {
				return inErr
			}
			content = sum

		case entry.IsDir():
			typ = entryDir

		case entry.Type()&fs.ModeSymlink != 0:
			target, inErr := root.Readlink(p)
			if inErr != nil {
				return fmt.Errorf("cannot read symlink %q: %w", p, inErr)
			}

			typ = entrySymlink
			content = []byte(target)

		default:
			typ = entrySpecial
			content = []byte(entry.Type().String())
		}

		writeLenPrefixed(h, []byte{typ})
		writeLenPrefixed(h, []byte(p))
		writeLenPrefixed(h, content)

		return nil
	})
	if err != nil {
		return "", fmt.Errorf("cannot walk directory: %w", err)
	}

	err = root.Close()
	if err != nil {
		return "", fmt.Errorf("cannot close root: %w", err)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFile(r *os.Root, name string) ([]byte, error) {
	f, err := r.Open(name)
	if err != nil {
		return nil, fmt.Errorf("cannot open %q: %w", name, err)
	}
	defer func() {
		_ = f.Close()
	}()

	h := sha256.New()
	_, err = io.Copy(h, f)
	if err != nil {
		return nil, fmt.Errorf("cannot read %q: %w", name, err)
	}

	err = f.Close()
	if err != nil {
		return nil, fmt.Errorf("cannot close %q: %w", name, err)
	}

	return h.Sum(nil), nil
}

func writeLenPrefixed(h hash.Hash, b []byte) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(b)))
	_, _ = h.Write(buf[:])
	_, _ = h.Write(b)
}

// NodeHashFunc returns the hash of node.
type NodeHashFunc func(node string) (string, error)

// DepsFunc returns the direct dependencies of node.
type DepsFunc func(node string) ([]string, error)

// GraphAll hashes every node reachable from nodes with its transitive dependencies. Detects cycles. Dependency order affects each hash.
func GraphAll(nodes []string, nodeHash NodeHashFunc, deps DepsFunc) (map[string]string, error) {
	nodeDeps := make(map[string][]string)
	neighbors := func(n string) ([]string, error) {
		children, inErr := deps(n)
		if inErr != nil {
			return nil, fmt.Errorf("cannot get dependencies of %q: %w", n, inErr)
		}
		nodeDeps[n] = children

		return children, nil
	}

	order, err := graph.ReverseTopologicalSort(nodes, neighbors)
	if err != nil {
		cycleErr, ok := errors.AsType[*graph.CycleError[string]](err)
		if ok {
			return nil, fmt.Errorf("dependency cycle: %v", cycleErr.Cycle)
		}

		return nil, err
	}

	hashes := make(map[string]string, len(order))
	for _, n := range order {
		var nh string
		nh, err = nodeHash(n)
		if err != nil {
			return nil, fmt.Errorf("cannot hash %q: %w", n, err)
		}

		parts := make([]string, 0, len(nodeDeps[n])+1)
		parts = append(parts, nh)
		for _, d := range nodeDeps[n] {
			parts = append(parts, hashes[d])
		}
		hashes[n] = Combine(parts...)
	}

	return hashes, nil
}

// Graph is GraphAll for a single node.
func Graph(node string, nodeHash NodeHashFunc, deps DepsFunc) (string, error) {
	hashes, err := GraphAll([]string{node}, nodeHash, deps)
	if err != nil {
		return "", err
	}

	return hashes[node], nil
}
