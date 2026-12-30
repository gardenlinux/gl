package contenthash_test

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/contenthash"
)

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func TestCombine_NoParts(t *testing.T) {
	t.Parallel()
	require.Equal(t, emptySHA256, contenthash.Combine())
}

func TestCombine_Determinism(t *testing.T) {
	t.Parallel()
	a := contenthash.Combine("foo", "bar", "baz")
	b := contenthash.Combine("foo", "bar", "baz")
	require.Equal(t, a, b)
}

func TestCombine_OrderSensitive(t *testing.T) {
	t.Parallel()
	a := contenthash.Combine("foo", "bar")
	b := contenthash.Combine("bar", "foo")
	require.NotEqual(t, a, b)
}

func TestCombine_BoundarySensitive(t *testing.T) {
	t.Parallel()
	one := contenthash.Combine("ab")
	two := contenthash.Combine("a", "b")
	require.NotEqual(t, one, two)
}

func TestCombine_EmptyPart(t *testing.T) {
	t.Parallel()
	require.NotEqual(t, contenthash.Combine(), contenthash.Combine(""))
	require.NotEqual(t, contenthash.Combine(""), contenthash.Combine("", ""))
}

func TestTree_EmptyDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.Len(t, h, 64)
}

func TestTree_Determinism(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"), []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b"), []byte("beta"), 0o644))

	first, err := contenthash.Tree(dir)
	require.NoError(t, err)
	second, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestTree_FileContentChangesHash(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "f"), []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "f"), []byte("beta"), 0o644))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_FileNameChangesHash(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "x"), []byte("c"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "y"), []byte("c"), 0o644))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_ExecBitChangesHash(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "f"), []byte("c"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "f"), []byte("c"), 0o755)) //nolint:gosec // exercising exec-bit detection

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_NonExecModeBitsIgnored(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "f"), []byte("c"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "f"), []byte("c"), 0o600))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.Equal(t, a, b)
}

func TestTree_NestedDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "f"), []byte("inside"), 0o644))

	h, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.Len(t, h, 64)
}

func TestTree_NestedDirContentChangesHash(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	for _, root := range []string{dirA, dirB} {
		require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "sub", "f"), []byte("alpha"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dirB, "sub", "f"), []byte("beta"), 0o644))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_Symlink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Symlink("target", filepath.Join(dir, "link")))

	h, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.Len(t, h, 64)
}

func TestTree_SymlinkTargetCaptured(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.Symlink("foo", filepath.Join(dirA, "link")))
	require.NoError(t, os.Symlink("bar", filepath.Join(dirB, "link")))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_SymlinkNotFollowed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "real"), []byte("xxx"), 0o644))
	require.NoError(t, os.Symlink("real", filepath.Join(dir, "link")))

	h, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.Len(t, h, 64)

	// Replace the regular file's content; symlink target unchanged → real file's
	// content change should still affect the hash (the regular file is hashed
	// separately), but mutating the link target string would change it too.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "real"), []byte("yyy"), 0o644))
	h2, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.NotEqual(t, h, h2)
}

func TestTree_FileVsSymlinkSameNameAndContent(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "x"), []byte("payload"), 0o644))
	require.NoError(t, os.Symlink("payload", filepath.Join(dirB, "x")))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_FileVsDirSameName(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirA, "x"), nil, 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dirB, "x"), 0o755))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_FifoIncluded(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dirB, "pipe"), 0o644))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_FifoNameChangesHash(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dirA, "pipe"), 0o644))
	require.NoError(t, syscall.Mkfifo(filepath.Join(dirB, "tube"), 0o644))

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_FifoVsSocketSameNameDiffersHash(t *testing.T) {
	t.Parallel()
	dirA := t.TempDir()
	dirB := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dirA, "thing"), 0o644))

	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "unix", filepath.Join(dirB, "thing"))
	require.NoError(t, err)
	require.NoError(t, l.Close())

	a, err := contenthash.Tree(dirA)
	require.NoError(t, err)
	b, err := contenthash.Tree(dirB)
	require.NoError(t, err)
	require.NotEqual(t, a, b)
}

func TestTree_MissingRootErrors(t *testing.T) {
	t.Parallel()
	_, err := contenthash.Tree(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
}

func TestTree_UnreadableSubdirErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	require.NoError(t, os.Chmod(sub, 0))
	t.Cleanup(func() {
		_ = os.Chmod(sub, 0o755) //nolint:gosec // restore dir perms so t.TempDir cleanup can rmdir
	})

	_, err := contenthash.Tree(dir)
	require.Error(t, err)
}

func TestTree_UnreadableFileErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(target, []byte("c"), 0o644))
	require.NoError(t, os.Chmod(target, 0))
	t.Cleanup(func() {
		_ = os.Chmod(target, 0o600)
	})

	_, err := contenthash.Tree(dir)
	require.Error(t, err)
}

func TestTree_BrokenSymlinkOK(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.Symlink("/nonexistent/target", filepath.Join(dir, "link")))

	h, err := contenthash.Tree(dir)
	require.NoError(t, err)
	require.Len(t, h, 64)
}

type depsFixture struct {
	deps   map[string][]string
	hashes map[string]string
	calls  map[string]int
}

func newDepsFixture(deps map[string][]string) *depsFixture {
	hashes := make(map[string]string)
	for node := range deps {
		hashes[node] = "hash-" + node
	}

	return &depsFixture{
		deps:   deps,
		hashes: hashes,
		calls:  make(map[string]int),
	}
}

func (f *depsFixture) nodeHashFn(node string) (string, error) {
	h, ok := f.hashes[node]
	if !ok {
		return "", errors.New("unknown node " + node)
	}

	return h, nil
}

func (f *depsFixture) depsFn(node string) ([]string, error) {
	f.calls[node]++

	return f.deps[node], nil
}

func TestGraph_NoDeps(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{"a": nil})

	h, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Len(t, h, 64)
}

func TestGraph_Determinism(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b"},
		"b": nil,
	})

	first, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	second, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestGraph_DepContentChangesHash(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b"},
		"b": nil,
	})

	before, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)

	f.hashes["b"] = "changed"

	after, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
}

func TestGraph_DepListOrderAffectsHash(t *testing.T) {
	t.Parallel()
	depsAB := newDepsFixture(map[string][]string{
		"a": {"b", "c"},
		"b": nil,
		"c": nil,
	})
	depsBA := newDepsFixture(map[string][]string{
		"a": {"c", "b"},
		"b": nil,
		"c": nil,
	})

	hAB, err := contenthash.Graph("a", depsAB.nodeHashFn, depsAB.depsFn)
	require.NoError(t, err)
	hBA, err := contenthash.Graph("a", depsBA.nodeHashFn, depsBA.depsFn)
	require.NoError(t, err)
	require.NotEqual(t, hAB, hBA)
}

func TestGraph_DiamondMemoized(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b", "c"},
		"b": {"d"},
		"c": {"d"},
		"d": nil,
	})

	_, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Equal(t, 1, f.calls["d"], "DepsFunc must be called once per node; diamond dep d should be memoized")
	require.Equal(t, 1, f.calls["b"])
	require.Equal(t, 1, f.calls["c"])
	require.Equal(t, 1, f.calls["a"])
}

func TestGraph_CycleDetected(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b"},
		"b": {"a"},
	})

	_, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cycle")
}

func TestGraph_SelfCycleDetected(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"a"},
	})

	_, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cycle")
}

func TestGraph_MissingContentErrors(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"missing"},
	})

	_, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.Error(t, err)
}

func TestGraph_NodeHashFuncError(t *testing.T) {
	t.Parallel()
	boomHash := func(string) (string, error) {
		return "", os.ErrInvalid
	}
	noDeps := func(string) ([]string, error) {
		return nil, nil
	}
	_, err := contenthash.Graph("a", boomHash, noDeps)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrInvalid)
}

func TestGraph_DepsFuncError(t *testing.T) {
	t.Parallel()
	okContent := func(string) (string, error) {
		return "content", nil
	}
	boomDeps := func(string) ([]string, error) {
		return nil, os.ErrInvalid
	}
	_, err := contenthash.Graph("a", okContent, boomDeps)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrInvalid)
}

func TestGraphAll_MultipleNodes(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b"},
		"b": nil,
		"c": {"d"},
		"d": nil,
	})

	hashes, err := contenthash.GraphAll([]string{"a", "c"}, f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Len(t, hashes, 4)

	for _, node := range []string{"a", "b", "c", "d"} {
		single, singleErr := contenthash.Graph(node, f.nodeHashFn, f.depsFn)
		require.NoError(t, singleErr)
		require.Equal(t, single, hashes[node], "GraphAll[%s] must equal Graph(%s)", node, node)
	}
}

func TestGraphAll_SingleNodeMatchesGraph(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b"},
		"b": nil,
	})

	hashes, err := contenthash.GraphAll([]string{"a"}, f.nodeHashFn, f.depsFn)
	require.NoError(t, err)

	single, err := contenthash.Graph("a", f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Equal(t, single, hashes["a"])
}

func TestGraphAll_SharedSubtreeFoldedOnce(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a":      {"shared"},
		"c":      {"shared"},
		"shared": nil,
	})

	_, err := contenthash.GraphAll([]string{"a", "c"}, f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Equal(t, 1, f.calls["shared"], "shared subtree across nodes must be folded once")
}

func TestGraphAll_CycleDetected(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": {"b"},
		"b": {"a"},
	})

	_, err := contenthash.GraphAll([]string{"a"}, f.nodeHashFn, f.depsFn)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cycle")
}

func TestGraphAll_NodeHashFuncError(t *testing.T) {
	t.Parallel()
	boomHash := func(string) (string, error) {
		return "", os.ErrInvalid
	}
	noDeps := func(string) ([]string, error) {
		return nil, nil
	}
	_, err := contenthash.GraphAll([]string{"a"}, boomHash, noDeps)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrInvalid)
}

func TestGraphAll_DepsFuncError(t *testing.T) {
	t.Parallel()
	okContent := func(string) (string, error) {
		return "content", nil
	}
	boomDeps := func(string) ([]string, error) {
		return nil, os.ErrInvalid
	}
	_, err := contenthash.GraphAll([]string{"a"}, okContent, boomDeps)
	require.Error(t, err)
	require.ErrorIs(t, err, os.ErrInvalid)
}

func TestGraphAll_EmptyNodes(t *testing.T) {
	t.Parallel()
	f := newDepsFixture(map[string][]string{
		"a": nil,
	})

	hashes, err := contenthash.GraphAll(nil, f.nodeHashFn, f.depsFn)
	require.NoError(t, err)
	require.Empty(t, hashes)
}
