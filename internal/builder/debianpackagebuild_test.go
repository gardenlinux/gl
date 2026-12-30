package builder //nolint:testpackage // tests reach into unexported builder state

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/contenthash"
	"github.com/gardenlinux/gl/internal/debian"
	"github.com/gardenlinux/gl/internal/execenv"
)

const (
	sha1ish      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	resolverArch = "amd64"
)

// testPackage builds a debianPackageBuild node bound to b for the given arch,
// for exercising its build helpers directly.
func testPackage(b *Builder, name, arch string) *debianPackageBuild {
	return &debianPackageBuild{
		builder: b,
		name:    name,
		arch:    arch,
	}
}

// stanza emits a minimal but Debian-policy-complete deb822 stanza for tests.
func stanza(name, version string) string {
	return fmt.Sprintf(
		"Package: %s\nVersion: %s\nArchitecture: amd64\nMaintainer: test\nDescription: test\nFilename: %s.deb\nSize: 1\nSHA256: "+sha1ish+"\n",
		name,
		version,
		name,
	)
}

var indexFooBar = stanza("foo", "1.0") + "\n" + stanza("bar", "2.0") //nolint:gochecknoglobals // test fixture, computed once

// seedBuildDeps writes build_deps.yml under pkgDir pointing at a store blob
// holding the given deb822 build-dependency index. Returns the blob hash.
func seedBuildDeps(t *testing.T, store cas.CAS, pkgDir, indexContent string) string {
	t.Helper()
	hash, err := cas.PutFrom(context.Background(), store, strings.NewReader(indexContent), false)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build_deps.yml"),
		[]byte("amd64: "+hash+"\n"), 0o644))

	return hash
}

// writePkgWithControl writes a minimal package on disk with build.yml + a
// debian/control source stanza carrying the supplied Build-Depends.
func writePkgWithControl(t *testing.T, root, name, buildYML, buildDeps string) string {
	t.Helper()
	pkgDir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build.yml"), []byte(buildYML), 0o644))
	control := "Source: " + name + "\n"
	if buildDeps != "" {
		control += "Build-Depends: " + buildDeps + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "src", "debian", "control"), []byte(control), 0o644))

	return pkgDir
}

func packageNamesInOrder(idx *debian.Index) []string {
	pkgs := idx.AllPackages()
	out := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		out = append(out, p.Package())
	}

	return out
}

func TestDebianPackage_Key(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	pkg := b.packageBuilds["glibc:arm64"]
	require.Equal(t, "pkg:glibc:arm64", pkg.Key())
}

func TestDebianPackage_LookupReturnsPrecomputedNode(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	first := b.packageBuilds["glibc:amd64"]
	second := b.packageBuilds["glibc:amd64"]
	require.Same(t, first, second, "lookup returns the one precomputed node")

	require.Nil(t, b.packageBuilds["glibc:riscv64"], "unsupported arch is absent from the set")
	require.Nil(t, b.packageBuilds["nonexistent:amd64"], "unknown package is absent from the set")
}

func TestDebianPackage_Hash(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")

	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	amd64Hash, err := b.packageBuilds["glibc:amd64"].Hash()
	require.NoError(t, err)

	arm64Hash, err := b.packageBuilds["glibc:arm64"].Hash()
	require.NoError(t, err)

	require.NotEqual(t, amd64Hash, arm64Hash, "arch must affect Hash")
}

func TestDebianPackage_HashMissingTree(t *testing.T) {
	t.Parallel()
	// A node whose package directory does not exist — Tree() fails.
	b := newTestBuilder(t, t.TempDir())
	_, err := testPackage(b, "nonexistent", "amd64").Hash()
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot hash package")
}

func TestDebianPackageBuild_DependsOnEachDependedBinary(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "attr", "depends: [glibc:libc6, glibc:libc6-dev]\n")
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc6", "libc6-dev")
	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	deps := b.packageBuilds["attr:amd64"].Depends()
	require.ElementsMatch(t, []string{"deb:libc6:amd64", "deb:libc6-dev:amd64"}, deps,
		"each depended binary is its own package dependency")
}

// cancelingEnv cancels the build once its rootfs directory exists, and records the context that the cleanup gets.
type cancelingEnv struct {
	execenv.ExecEnv

	cancel     context.CancelFunc
	numRemoves int
	removeErr  error
}

func (e *cancelingEnv) ChangeMode(ctx context.Context, _ string, _ os.FileMode) error {
	e.cancel()

	return ctx.Err()
}

func (e *cancelingEnv) Remove(ctx context.Context, path string, allowMissing, recursive bool) error {
	e.numRemoves++
	e.removeErr = ctx.Err()

	return e.ExecEnv.Remove(ctx, path, allowMissing, recursive)
}

func TestDebianPackageBuild_CleanupAfterCancel(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	b.cfg.TempDir = t.TempDir()
	store := newStore(t)

	arch := runtime.GOARCH
	pkgDir := writePkgWithControl(t, b.cfg.Packages, "p", "", "")
	stanzas := stanza("build-essential", "1.0") + "\n" + stanza("fakeroot", "1.0") + "\n" + stanza("debconf", "1.0")
	index := strings.ReplaceAll(stanzas, "amd64", arch)
	hash, err := cas.PutFrom(testCtx(t), store, strings.NewReader(index), false)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build_deps.yml"), []byte(arch+": "+hash+"\n"), 0o644))

	ctx, cancel := context.WithCancel(testCtx(t))
	defer cancel()
	env := &cancelingEnv{
		ExecEnv: b.env,
		cancel:  cancel,
	}
	b.env = env

	_, err = testPackage(b, "p", arch).Build(ctx, store, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, env.numRemoves)
	require.NoError(t, env.removeErr, "the cleanup must not run with the cancelled context")

	entries, err := os.ReadDir(b.cfg.TempDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

// recordingEnv does nothing itself, it records the containers and commands that the builder starts and the files that it edits.
type recordingEnv struct {
	execenv.ExecEnv

	files     map[string]string
	spawnOpts []execenv.SpawnOpts
	execOpts  []*cmd.Opts
	commands  [][]string
}

func (e *recordingEnv) Exec(_ context.Context, opts *cmd.Opts, commands ...[]string) error {
	for _, command := range commands {
		e.execOpts = append(e.execOpts, opts)
		e.commands = append(e.commands, command)
	}

	return nil
}

func (e *recordingEnv) EditFile(_ context.Context, path string, edit func(io.Reader, io.Writer) error) error {
	var edited strings.Builder
	err := edit(strings.NewReader(e.files[path]), &edited)
	e.files[path] = edited.String()

	return err
}

func (e *recordingEnv) Spawn(_ context.Context, opts execenv.SpawnOpts) (execenv.ExecEnv, error) {
	e.spawnOpts = append(e.spawnOpts, opts)

	return e, nil
}

func (*recordingEnv) MakeDir(context.Context, string, os.FileMode, bool) error { return nil }

func (*recordingEnv) ChangeOwner(context.Context, string, int, int, bool) error { return nil }

func (*recordingEnv) Mount(context.Context, string, string, string, uintptr, string) error {
	return nil
}

func (*recordingEnv) Unmount(context.Context, string, bool) error { return nil }

func (*recordingEnv) Remove(context.Context, string, bool, bool) error { return nil }

// The container has what's the same for every command. HOME, USER and LOGNAME come with each one, because they depend on its UID.
func TestDebianPackageBuild_Environment(t *testing.T) {
	t.Parallel()
	ctx := testCtx(t)
	b := startedBuilder(t)
	writePkg(t, b.cfg.Packages, "p", "build_profiles: [nocheck]\nextra_build_env: [\"EXTRA=1\", \"USER=package\"]\n")
	pkg := testPackage(b, "p", resolverArch)
	dir := t.TempDir()
	env := &recordingEnv{
		ExecEnv: b.env,
		//nolint:gosec // the passwd entry holds no password
		files: map[string]string{
			"/etc/passwd": "root:x:0:0:root:/root:/bin/bash\n",
			"/etc/group":  "root:x:0:\n",
		},
	}

	container, err := pkg.buildRootfs(ctx, newStore(t), env, dir, makeIndex(t, nil), nil)
	require.NoError(t, err)
	require.Equal(t, []execenv.SpawnOpts{{
		Kind: execenv.SpawnKindContainer,
		Dir:  dir,
		Env:  []string{"LANG=C.UTF-8", "SHELL=/bin/sh"},
	}}, env.spawnOpts)

	require.NoError(t, os.Mkdir(filepath.Join(dir, "build"), 0o755))
	_, err = pkg.buildBinaryPackages(ctx, dir, container, "p", filepath.Join(b.cfg.Packages, "p"))
	require.NoError(t, err)

	bins := make([]string, 0, len(env.commands))
	for i, command := range env.commands {
		bins = append(bins, command[0])
		opts := env.execOpts[i]
		require.False(t, opts.ClearEnv)
		require.Nil(t, opts.Umask)
		var user, home string
		for line := range strings.Lines(env.files["/etc/passwd"]) {
			fields := strings.Split(line, ":")
			if fields[2] == strconv.Itoa(*opts.UID) {
				user, home = fields[0], fields[5]
			}
		}
		require.NotEmpty(t, user)
		require.Subset(t, opts.Env, []string{"DEBIAN_FRONTEND=noninteractive", "HOME=" + home, "LOGNAME=" + user, "USER=" + user})
	}
	require.Equal(t, []string{"/usr/bin/dpkg", "/usr/bin/dpkg", "/usr/bin/dpkg-buildpackage"}, bins)
	require.Len(t, env.execOpts[0].Env, 4)
	buildEnv := env.execOpts[2].Env
	require.Len(t, buildEnv, 8)
	require.Subset(t, buildEnv, []string{"DEB_BUILD_OPTIONS=parallel=" + strconv.Itoa(b.cfg.Parallel), "DEB_BUILD_PROFILES=nocheck"})
	require.Equal(t, []string{"EXTRA=1", "USER=package"}, buildEnv[6:], "what a package sets itself comes last, so it counts")
}

func TestDebianPackage_LocalIndexFromInputs(t *testing.T) {
	t.Parallel()
	store := newStore(t)

	// A self-contained control blob (SHA256 already spliced in at produce time).
	stampedControl := stanza("libc6-dev", "2.42+gl~abcd1234")
	hash, err := cas.PutFrom(context.Background(), store, strings.NewReader(stampedControl), false)
	require.NoError(t, err)

	index, err := buildLocalIndex(context.Background(), store, artifact.BlobHashes{
		"control:libc6-dev": hash,
	})
	require.NoError(t, err)

	pkg := index.Package("libc6-dev")
	require.NotNil(t, pkg)
	require.Equal(t, "libc6-dev", pkg.Package())
}

func TestDebianPackage_LocalIndexIgnoresNonControlInputs(t *testing.T) {
	t.Parallel()
	store := newStore(t)

	// A ".deb" blob must be ignored — only "control:" blobs feed the index.
	debHash, err := cas.PutFrom(context.Background(), store, strings.NewReader("not an index"), false)
	require.NoError(t, err)

	index, err := buildLocalIndex(context.Background(), store, artifact.BlobHashes{
		"libc6-dev.deb": debHash,
	})
	require.NoError(t, err)
	require.Empty(t, index.AllPackages())
}

func TestLoadUpstreamIndex_HappyPath(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	pkgDir := filepath.Join(pkgsDir, "glibc")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)
	seedBuildDeps(t, store, pkgDir, indexFooBar)

	index, err := testPackage(b, "glibc", "amd64").loadUpstreamIndex(context.Background(), store, pkgDir, "amd64")
	require.NoError(t, err)
	require.Len(t, index.AllPackages(), 2)
	require.NotNil(t, index.Package("foo"))
	require.NotNil(t, index.Package("bar"))
}

func TestLoadUpstreamIndex_MissingFile(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")

	b := newTestBuilder(t, pkgsDir)
	_, err := testPackage(b, "glibc", "amd64").
		loadUpstreamIndex(context.Background(), newStore(t), filepath.Join(pkgsDir, "glibc"), "amd64")
	require.Error(t, err)
	require.Contains(t, err.Error(), "build_deps.yml")
}

func TestLoadUpstreamIndex_ArchNotPresent(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	pkgDir := filepath.Join(pkgsDir, "glibc")
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build_deps.yml"),
		[]byte("arm64: "+sha1ish+"\n"), 0o644))

	b := newTestBuilder(t, pkgsDir)
	_, err := testPackage(b, "glibc", "amd64").loadUpstreamIndex(context.Background(), newStore(t), pkgDir, "amd64")
	require.Error(t, err)
	require.Contains(t, err.Error(), `no entry for arch "amd64"`)
}

func TestLoadUpstreamIndex_BlobMissing(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	pkgDir := filepath.Join(pkgsDir, "glibc")
	// Reference a hash that isn't in the store.
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build_deps.yml"),
		[]byte("amd64: "+sha1ish+"\n"), 0o644))

	b := newTestBuilder(t, pkgsDir)
	_, err := testPackage(b, "glibc", "amd64").loadUpstreamIndex(context.Background(), newStore(t), pkgDir, "amd64")
	var notPresentErr *cas.NotPresentError
	require.ErrorAs(t, err, &notPresentErr)
}

func TestLoadUpstreamIndex_MalformedYAML(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	pkgDir := filepath.Join(pkgsDir, "glibc")
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build_deps.yml"),
		[]byte(":::not yaml"), 0o644))

	b := newTestBuilder(t, pkgsDir)
	_, err := testPackage(b, "glibc", "amd64").loadUpstreamIndex(context.Background(), newStore(t), pkgDir, "amd64")
	require.Error(t, err)
	require.Contains(t, err.Error(), "parse build_deps.yml")
}

func TestLoadUpstreamIndex_MalformedBlob(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	pkgDir := filepath.Join(pkgsDir, "glibc")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)
	// Seed a malformed blob then point build_deps.yml at it.
	seedBuildDeps(t, store, pkgDir, "Package: foo\n")

	_, err := testPackage(b, "glibc", "amd64").loadUpstreamIndex(context.Background(), store, pkgDir, "amd64")
	require.Error(t, err)
}

func TestReadBuildProfiles(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", "build_profiles: [nocheck, noudeb]\n")

	profiles, err := (&debianPackageBuild{}).readBuildProfiles(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)
	require.Equal(t, []string{"nocheck", "noudeb"}, profiles)
}

func TestReadBuildProfiles_MissingFile(t *testing.T) {
	t.Parallel()
	pkgDir := filepath.Join(t.TempDir(), "p")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))

	_, err := (&debianPackageBuild{}).readBuildProfiles(pkgDir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "build.yml")
}

func TestReadBuildProfiles_Malformed(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", ":::not yaml")

	_, err := (&debianPackageBuild{}).readBuildProfiles(filepath.Join(pkgsDir, "p"))
	require.Error(t, err)
}

func TestResolveBuildDeps_HonorsVersionConstraint(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	pkgDir := writePkgWithControl(t, pkgsDir, "p", "", "libfoo (>= 2.0)")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)

	// libfoo v1.0 in the upstream index doesn't satisfy the >= 2.0 constraint.
	seedBuildDeps(t, store, pkgDir,
		stanza("libfoo", "1.0")+"\n"+
			stanza("build-essential", "1.0")+"\n"+
			stanza("fakeroot", "1.0")+"\n"+
			stanza("debconf", "1.0"))

	_, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "resolve build dependencies")
}

func TestResolveBuildDeps_LeafResolves(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	pkgDir := writePkgWithControl(t, pkgsDir, "leaf", "", "libfoo")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)

	seedBuildDeps(t, store, pkgDir,
		stanza("libfoo", "1.0")+"\n"+
			stanza("build-essential", "1.0")+"\n"+
			stanza("fakeroot", "1.0")+"\n"+
			stanza("debconf", "1.0"))

	closure, err := testPackage(b, "leaf", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"build-essential", "debconf", "fakeroot", "libfoo"}, packageNamesInOrder(closure))
}

func TestResolveBuildDeps_PullsEssentials(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	pkgDir := writePkgWithControl(t, pkgsDir, "p", "", "")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)

	// p has empty Build-Depends. Essentials and implicit roots should still pull in.
	essential := "Package: base\nVersion: 1.0\nArchitecture: amd64\nMaintainer: test\nDescription: test\nFilename: base.deb\nSize: 1\nSHA256: " + sha1ish + "\nEssential: yes\n"
	seedBuildDeps(t, store, pkgDir,
		stanza("build-essential", "1.0")+"\n"+
			stanza("fakeroot", "1.0")+"\n"+
			stanza("debconf", "1.0")+"\n"+
			essential)

	closure, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.NoError(t, err)
	require.NotNil(t, closure.Package("base"))
}

func TestResolveBuildDeps_HonorsActiveProfiles(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	pkgDir := writePkgWithControl(t, pkgsDir, "p", "build_profiles: [nocheck]\n", "libfoo <!nocheck>")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)

	seedBuildDeps(t, store, pkgDir,
		stanza("libfoo", "1.0")+"\n"+
			stanza("build-essential", "1.0")+"\n"+
			stanza("fakeroot", "1.0")+"\n"+
			stanza("debconf", "1.0"))

	closure, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.NoError(t, err)
	// libfoo is gated by !nocheck; with nocheck active it must not be pulled in.
	require.Nil(t, closure.Package("libfoo"))
}

func TestResolveBuildDeps_UnresolvableErrors(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	pkgDir := writePkgWithControl(t, pkgsDir, "p", "", "missing-pkg")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)

	seedBuildDeps(t, store, pkgDir,
		stanza("build-essential", "1.0")+"\n"+
			stanza("fakeroot", "1.0")+"\n"+
			stanza("debconf", "1.0"))

	_, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "resolve build dependencies")
}

func TestResolveBuildDeps_MissingBuildYML(t *testing.T) {
	t.Parallel()
	// Package dir on disk but no build.yml — readBuildProfiles fails.
	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "src", "debian", "control"),
		[]byte("Source: p\n"), 0o644))

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)
	// build_deps.yml present so resolution reaches readBuildProfiles, which fails on the missing build.yml.
	seedBuildDeps(t, store, pkgDir, "")

	_, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "build.yml")
}

func TestResolveBuildDeps_MissingControl(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", "")
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.Remove(filepath.Join(pkgDir, "src", "debian", "control")))

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)

	seedBuildDeps(t, store, pkgDir, "")

	_, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "debian/control")
}

func TestResolveBuildDeps_UpstreamIndexMissing(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	// build.yml + control exist, but build_deps.yml does not.
	pkgDir := writePkgWithControl(t, pkgsDir, "p", "", "")

	b := newTestBuilder(t, pkgsDir)

	_, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), newStore(t), pkgDir, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "upstream index")
}

func TestResolveBuildDeps_BuildYMLMalformed(t *testing.T) {
	t.Parallel()
	// control + build_deps.yml exist; build.yml is malformed YAML.
	pkgsDir := t.TempDir()
	pkgDir := writePkgWithControl(t, pkgsDir, "p", ":::not yaml", "")

	b := newTestBuilder(t, pkgsDir)
	store := newStore(t)
	seedBuildDeps(t, store, pkgDir, "")

	_, err := testPackage(b, "p", resolverArch).resolveBuildDeps(context.Background(), store, pkgDir, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "build.yml")
}

const sampleChangelog = "glibc (2.42-16) unstable; urgency=medium\n" +
	"\n" +
	"  * change\n" +
	"\n" +
	" -- Author <author@example.org>  Thu, 07 May 2026 00:25:31 +0200\n"

func writeSourceTree(t *testing.T, pkgsDir, name, changelog, control string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(pkgsDir, name, "src/debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgsDir, name, "src/debian/changelog"), []byte(changelog), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(pkgsDir, name, "src/debian/control"), []byte(control), 0o644))
}

func writeSourcesYML(t *testing.T, pkgsDir, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(pkgsDir, "p", "sources.yml"), []byte(content), 0o644))
}

func TestSourceHash_OneOrigPlusOverlay(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir, "sources:\n  - name: p_1.orig.tar.xz\n    hash: "+sha1ish+"\n")
	b := newTestBuilder(t, pkgsDir)

	h, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)
	require.Len(t, h, 64)
}

func TestSourceHash_NativePackageNoSourcesYML(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	b := newTestBuilder(t, pkgsDir)

	h, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	// Hash equals Combine(Tree(src/)) when no sources.yml is present.
	overlay, err := contenthash.Tree(filepath.Join(pkgsDir, "p", "src"))
	require.NoError(t, err)
	require.Equal(t, contenthash.Combine(overlay), h)
}

func TestSourceHash_EmptySourcesListEqualsNative(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir, "sources: []\n")
	b := newTestBuilder(t, pkgsDir)

	withEmpty, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(pkgsDir, "p", "sources.yml")))
	withoutFile, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	require.Equal(t, withoutFile, withEmpty)
}

func TestSourceHash_OrigOrderMatters(t *testing.T) {
	t.Parallel()
	hashA := "1111111111111111111111111111111111111111111111111111111111111111"
	hashB := "2222222222222222222222222222222222222222222222222222222222222222"

	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir,
		"sources:\n"+
			"  - name: a.tar.xz\n    hash: "+hashA+"\n"+
			"  - name: b.tar.xz\n    hash: "+hashB+"\n")
	b := newTestBuilder(t, pkgsDir)

	first, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	writeSourcesYML(t, pkgsDir,
		"sources:\n"+
			"  - name: b.tar.xz\n    hash: "+hashB+"\n"+
			"  - name: a.tar.xz\n    hash: "+hashA+"\n")
	second, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	require.NotEqual(t, first, second)
}

func TestSourceHash_OverlayMutationChangesHash(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	b := newTestBuilder(t, pkgsDir)

	first, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(pkgsDir, "p", "src/debian/control"), []byte("Source: p\nMaintainer: x\n"), 0o644))
	second, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	require.NotEqual(t, first, second)
}

func TestSourceHash_OrigHashMutationChangesHash(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir, "sources:\n  - name: p.tar.xz\n    hash: "+sha1ish+"\n")
	b := newTestBuilder(t, pkgsDir)

	first, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	other := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	writeSourcesYML(t, pkgsDir, "sources:\n  - name: p.tar.xz\n    hash: "+other+"\n")
	second, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)

	require.NotEqual(t, first, second)
}

func TestSourceHash_Deterministic(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir, "sources:\n  - name: p.tar.xz\n    hash: "+sha1ish+"\n")
	b := newTestBuilder(t, pkgsDir)

	first, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)
	second, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.NoError(t, err)
	require.Equal(t, first, second)
}

func TestSourceHash_MalformedSourcesYML(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir, "this is not: yaml: at all: [")
	b := newTestBuilder(t, pkgsDir)

	_, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.ErrorContains(t, err, "cannot parse sources.yml")
}

func TestSourceHash_MissingSrcDir(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(pkgsDir, "p"), 0o755))
	b := newTestBuilder(t, pkgsDir)

	_, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.ErrorContains(t, err, "cannot hash source tree")
}

func TestSourceHash_UnreadableSourcesYML(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root bypasses DAC; cannot provoke read failure")
	}
	pkgsDir := t.TempDir()
	writeSourceTree(t, pkgsDir, "p", sampleChangelog, "Source: p\n")
	writeSourcesYML(t, pkgsDir, "sources: []\n")
	require.NoError(t, os.Chmod(filepath.Join(pkgsDir, "p", "sources.yml"), 0))
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(pkgsDir, "p", "sources.yml"), 0o644)
	})
	b := newTestBuilder(t, pkgsDir)

	_, err := testPackage(b, "p", resolverArch).sourceHash(filepath.Join(pkgsDir, "p"))
	require.ErrorContains(t, err, "cannot read sources.yml")
}

func TestStampChangelog_PrependsStampedEntry(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkg := "glibc"
	pkgDir := filepath.Join(b.cfg.Packages, pkg)
	writeSourceTree(t, b.cfg.Packages, pkg, sampleChangelog, "Source: glibc\n")

	rootfsDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(rootfsDir, "build", pkg, "debian"), 0o755))

	require.NoError(t, testPackage(b, pkg, resolverArch).stampChangelog(testCtx(t), pkg, pkgDir, rootfsDir))

	// Read back via the env so we exercise the same path that was used for the write.
	var out strings.Builder
	err := cmd.Pipeline(testCtx(t), b.env, &cmd.Opts{
		FileIn: filepath.Join(rootfsDir, "build", pkg, "debian/changelog"),
		StdoutFunc: func(r io.Reader) error {
			_, inErr := io.Copy(&out, r)

			return inErr
		},
	})
	require.NoError(t, err)

	stamped := out.String()
	require.True(t, strings.HasPrefix(stamped, "glibc (2.42-16+gl~"), "got: %q", stamped[:60])
	require.Contains(t, stamped, "UNRELEASED; urgency=medium\n")
	require.Contains(t, stamped, " -- nobody <nobody@localhost>  Thu, 07 May 2026 00:25:31 +0200\n")
	// Original entry preserved below the stamp.
	require.Contains(t, stamped, "glibc (2.42-16) unstable; urgency=medium\n")

	// Stamp version is `<base>+gl~<8hex>`; cross-check against sourceHash.
	srcHash, err := testPackage(b, pkg, resolverArch).sourceHash(pkgDir)
	require.NoError(t, err)
	expected := "glibc (2.42-16+gl~" + srcHash[:8] + ") UNRELEASED"
	require.Contains(t, stamped, expected)
}

func TestStampChangelog_DateByteIdentical(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkg := "pkg"
	pkgDir := filepath.Join(b.cfg.Packages, pkg)
	original := "pkg (1.0-1) unstable; urgency=low\n" +
		"\n" +
		"  * note\n" +
		"\n" +
		" -- A <a@b>  Mon, 26 Feb 2026 16:59:53 -0500\n"
	writeSourceTree(t, b.cfg.Packages, pkg, original, "Source: pkg\n")

	rootfsDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(rootfsDir, "build", pkg, "debian"), 0o755))

	require.NoError(t, testPackage(b, pkg, resolverArch).stampChangelog(testCtx(t), pkg, pkgDir, rootfsDir))

	var buf strings.Builder
	err := cmd.Pipeline(testCtx(t), b.env, &cmd.Opts{
		FileIn: filepath.Join(rootfsDir, "build", pkg, "debian/changelog"),
		StdoutFunc: func(r io.Reader) error {
			_, inErr := io.Copy(&buf, r)

			return inErr
		},
	})
	require.NoError(t, err)

	require.Contains(t, buf.String(), " -- nobody <nobody@localhost>  Mon, 26 Feb 2026 16:59:53 -0500\n")
}

func TestStampChangelog_MissingChangelog(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkg := "p"
	pkgDir := filepath.Join(b.cfg.Packages, pkg)
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	rootfsDir := t.TempDir()

	err := testPackage(b, pkg, resolverArch).stampChangelog(testCtx(t), pkg, pkgDir, rootfsDir)
	require.ErrorContains(t, err, "cannot read changelog")
}

func TestStampChangelog_MalformedTopEntry(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkg := "p"
	pkgDir := filepath.Join(b.cfg.Packages, pkg)
	writeSourceTree(t, b.cfg.Packages, pkg, "garbage\n", "Source: p\n")

	rootfsDir := t.TempDir()
	err := testPackage(b, pkg, resolverArch).stampChangelog(context.Background(), pkg, pkgDir, rootfsDir)
	require.ErrorContains(t, err, "cannot parse changelog top entry")
}

func TestStampChangelog_PropagatesSourceHashError(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkg := "p"
	pkgDir := filepath.Join(b.cfg.Packages, pkg)
	writeSourceTree(t, b.cfg.Packages, pkg, sampleChangelog, "Source: p\n")
	writeSourcesYML(t, b.cfg.Packages, "this is not: yaml: at all: [")

	rootfsDir := t.TempDir()
	err := testPackage(b, pkg, resolverArch).stampChangelog(testCtx(t), pkg, pkgDir, rootfsDir)
	require.ErrorContains(t, err, "cannot parse sources.yml")
}

func TestStampChangelog_WriteFails(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkg := "p"
	pkgDir := filepath.Join(b.cfg.Packages, pkg)
	writeSourceTree(t, b.cfg.Packages, pkg, sampleChangelog, "Source: p\n")

	rootfsDir := t.TempDir()
	// Create the target as a directory; the FileOut open-with-create-and-truncate fails
	// with EISDIR — exercises the cmd.Pipeline write-error branch.
	target := filepath.Join(rootfsDir, "build", pkg, "debian/changelog")
	require.NoError(t, os.MkdirAll(target, 0o755))

	err := testPackage(b, pkg, resolverArch).stampChangelog(testCtx(t), pkg, pkgDir, rootfsDir)
	require.ErrorContains(t, err, "cannot write changelog")
}

// failingEnv records like recordingEnv, but one of the programs fails.
type failingEnv struct {
	recordingEnv

	failingBin string
}

func (e *failingEnv) Exec(ctx context.Context, opts *cmd.Opts, commands ...[]string) error {
	err := e.recordingEnv.Exec(ctx, opts, commands...)
	if commands[0][0] == e.failingBin {
		err = &cmd.ExitError{
			Command:    commands[0],
			ExitStatus: 1,
		}
	}

	return err
}

func TestRegenerateControl_Kernel(t *testing.T) {
	t.Parallel()
	pkgDir := writePkgWithControl(t, t.TempDir(), "linux", "pkg_type: debian-kernel\n", "bc")
	env := &recordingEnv{}

	require.NoError(t, testPackage(nil, "linux", resolverArch).regenerateControl(testCtx(t), env, "linux", pkgDir))
	require.Equal(t, [][]string{
		{"/usr/bin/make", "-f", "debian/rules", "debian/control-real"},
		{"/usr/bin/diff", "--unified", "-", "debian/control"},
	}, env.commands)
	for _, opts := range env.execOpts {
		require.Equal(t, "/build/linux", opts.Dir)
		require.Equal(t, 1000, *opts.UID)
		require.Equal(t, 1000, *opts.GID)
		require.Equal(t, []string{"HOME=/home/dev", "LOGNAME=dev", "USER=dev"}, opts.Env)
	}

	require.Nil(t, env.execOpts[0].Stdin)
	compared, err := io.ReadAll(env.execOpts[1].Stdin)
	require.NoError(t, err)
	require.Equal(t, "Source: linux\nBuild-Depends: bc\n", string(compared), "the control file that gl has read the package names from")
}

func TestRegenerateControl_OtherPackages(t *testing.T) {
	t.Parallel()
	for _, buildYML := range []string{"", "build_profiles: [nocheck]\n", "pkg_type: debian\n"} {
		pkgDir := writePkgWithControl(t, t.TempDir(), "p", buildYML, "")
		env := &recordingEnv{}

		require.NoError(t, testPackage(nil, "p", resolverArch).regenerateControl(testCtx(t), env, "p", pkgDir))
		require.Empty(t, env.commands, "build.yml: %q", buildYML)
	}
}

func TestRegenerateControl_Fails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		buildYML    string
		removedFile string
		failingBin  string
		err         string
	}{
		"missing build.yml": {
			removedFile: "build.yml",
			err:         "cannot read build.yml",
		},
		"malformed build.yml": {
			buildYML: "[",
			err:      "cannot parse build.yml",
		},
		"unknown type": {
			buildYML: "pkg_type: rpm\n",
			err:      `invalid pkg_type: expected debian or debian-kernel, got "rpm"`,
		},
		"generator fails": {
			buildYML:   "pkg_type: debian-kernel\n",
			failingBin: "/usr/bin/make",
			err:        `"/usr/bin/make" failed: exit status 1`,
		},
		"missing control": {
			buildYML:    "pkg_type: debian-kernel\n",
			removedFile: "src/debian/control",
			err:         "cannot read control",
		},
		"outdated control": {
			buildYML:   "pkg_type: debian-kernel\n",
			failingBin: "/usr/bin/diff",
			err:        `control in the package definition differs from the regenerated one: "/usr/bin/diff" failed: exit status 1`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pkgDir := writePkgWithControl(t, t.TempDir(), "p", tc.buildYML, "")
			if tc.removedFile != "" {
				require.NoError(t, os.Remove(filepath.Join(pkgDir, tc.removedFile)))
			}

			err := testPackage(nil, "p", resolverArch).regenerateControl(testCtx(t), &failingEnv{
				failingBin: tc.failingBin,
			}, "p", pkgDir)
			require.ErrorContains(t, err, tc.err)
		})
	}
}

// seedDeb stores raw bytes as a "deb" blob in the store and returns its hash.
func seedDeb(t *testing.T, store cas.CAS, content []byte) string {
	t.Helper()
	hash, err := cas.PutFrom(testCtx(t), store, bytes.NewReader(content), false)
	require.NoError(t, err)

	return hash
}

// makeIndex builds an in-memory debian.Index from {name -> SHA256} entries
// with minimal stanzas for materializeDebs to consume.
func makeIndex(t *testing.T, entries map[string]string) *debian.Index {
	t.Helper()
	var sb strings.Builder
	for name, sha := range entries {
		_, _ = fmt.Fprintf(&sb,
			"Package: %s\nVersion: 1.0\nArchitecture: amd64\nMaintainer: t\nDescription: t\nFilename: %s.deb\nSize: 1\nSHA256: %s\n\n",
			name, name, sha)
	}
	idx, err := debian.LoadIndex(strings.NewReader(sb.String()))
	require.NoError(t, err)

	return idx
}

func TestListDebs_FindsDebsAndIgnoresOthers(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a_1.0_amd64.deb"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b_2.0_amd64.deb"), []byte("y"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ignored.txt"), []byte("z"), 0o644))

	debs, err := testPackage(b, "p", resolverArch).listDebs(testCtx(t), b.env, dir)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a_1.0_amd64.deb", "b_2.0_amd64.deb"}, debs)
}

func TestListDebs_DepthLimited(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	dir := t.TempDir()
	// .deb at the top level — found
	require.NoError(t, os.WriteFile(filepath.Join(dir, "top.deb"), []byte("x"), 0o644))
	// .deb in a subdir — beyond WalkDepthLimit:1, not found
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "deep.deb"), []byte("y"), 0o644))

	debs, err := testPackage(b, "p", resolverArch).listDebs(testCtx(t), b.env, dir)
	require.NoError(t, err)
	require.Equal(t, []string{"top.deb"}, debs)
}

func TestListDebs_EmptyDirectory(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	debs, err := testPackage(b, "p", resolverArch).listDebs(testCtx(t), b.env, t.TempDir())
	require.NoError(t, err)
	require.Empty(t, debs)
}

func TestListDebs_PathDoesNotExist(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	_, err := testPackage(b, "p", resolverArch).listDebs(testCtx(t), b.env, filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
}

func TestMaterializeDebs_LocalFSBindMounts(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := newStore(t)

	hashFoo := seedDeb(t, store, []byte("foo-deb-bytes"))
	hashBar := seedDeb(t, store, []byte("bar-deb-bytes-different"))
	idx := makeIndex(t, map[string]string{"foo": hashFoo, "bar": hashBar})

	mountNS, err := b.env.Spawn(testCtx(t), execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = mountNS.Stop(testCtx(t))
	})

	pkgsDir := t.TempDir()
	pkgs, err := materializeDebs(testCtx(t), store, mountNS, pkgsDir, idx, nil)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"foo", "bar"}, pkgs)

	// FileOut creates the empty target on the host before bind-mounting
	// inside the namespace; the bind mount itself is invisible from outside.
	for _, deb := range []string{"foo.deb", "bar.deb"} {
		_, err = os.Stat(filepath.Join(pkgsDir, deb))
		require.NoError(t, err)
	}
}

func TestMaterializeDebs_EmptyIndex(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	mountNS, err := b.env.Spawn(testCtx(t), execenv.SpawnOpts{Kind: execenv.SpawnKindMountNS})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = mountNS.Stop(testCtx(t))
	})

	idx, err := debian.LoadIndex(strings.NewReader(""))
	require.NoError(t, err)
	pkgs, err := materializeDebs(testCtx(t), newStore(t), mountNS, t.TempDir(), idx, nil)
	require.NoError(t, err)
	require.Empty(t, pkgs)
}

// nonLocalFSCAS wraps a CAS to hide the LocalFS implementation, forcing
// materializeDebs into its streaming fallback path.
type nonLocalFSCAS struct{ cas.CAS }

// remoteCAS wraps a CAS so that its blobs are no files, like those of a store on another machine.
type remoteCAS struct{ cas.CAS }

func (c remoteCAS) Get(ctx context.Context, hash string) (io.ReadCloser, error) {
	r, err := c.CAS.Get(ctx, hash)
	if err != nil {
		return nil, err
	}

	return struct{ io.ReadCloser }{r}, nil
}

func TestMaterializeDebs_RemoteStore(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := remoteCAS{CAS: newStore(t)}
	content := bytes.Repeat([]byte("deb"), 100000)
	idx := makeIndex(t, map[string]string{"foo": seedDeb(t, store, content)})

	pkgsDir := t.TempDir()
	_, err := materializeDebs(testCtx(t), store, b.env, pkgsDir, idx, nil)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(pkgsDir, "foo.deb"))
	require.NoError(t, err)
	require.True(t, bytes.Equal(content, got), "got %d bytes", len(got))
}

func TestMaterializeDebs_MissingBlob(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	idx := makeIndex(t, map[string]string{"foo": strings.Repeat("0", 64)})

	_, err := materializeDebs(testCtx(t), remoteCAS{CAS: newStore(t)}, b.env, t.TempDir(), idx, nil)
	require.ErrorContains(t, err, `cannot materialize "foo.deb"`)
	_, ok := errors.AsType[*cas.NotPresentError](err)
	require.True(t, ok)
}

func TestMaterializeDebs_StreamFallback(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	// Wrap the store so the LocalFS type assertion in materializeDebs fails
	// and the streaming path runs.
	store := nonLocalFSCAS{CAS: newStore(t)}

	hashFoo := seedDeb(t, store, []byte("foo-stream-bytes"))
	idx := makeIndex(t, map[string]string{"foo": hashFoo})

	pkgsDir := t.TempDir()
	pkgs, err := materializeDebs(testCtx(t), store, b.env, pkgsDir, idx, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"foo"}, pkgs)

	got, err := os.ReadFile(filepath.Join(pkgsDir, "foo.deb"))
	require.NoError(t, err)
	require.Equal(t, []byte("foo-stream-bytes"), got)
}

func TestMaterializeDebs_PrefersDeliveredInput(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := nonLocalFSCAS{CAS: newStore(t)}

	// The index stanza's SHA256 points at stale bytes; the delivered input points at the real ones.
	staleHash := seedDeb(t, store, []byte("stale-upstream-bytes"))
	deliveredHash := seedDeb(t, store, []byte("locally-built-bytes"))
	idx := makeIndex(t, map[string]string{"foo": staleHash})
	inputs := artifact.BlobHashes{"deb:foo": deliveredHash}

	pkgsDir := t.TempDir()
	pkgs, err := materializeDebs(testCtx(t), store, b.env, pkgsDir, idx, inputs)
	require.NoError(t, err)
	require.Equal(t, []string{"foo"}, pkgs)

	got, err := os.ReadFile(filepath.Join(pkgsDir, "foo.deb"))
	require.NoError(t, err)
	require.Equal(t, []byte("locally-built-bytes"), got, "the delivered deb: input wins over the index SHA256")
}

// makeTarGz creates a gzipped tar of `entries` (path -> content) with a
// single top-level directory `topDir` so --strip-components=1 yields the
// inner files. Returns the raw bytes.
func makeTarGz(t *testing.T, topDir string, entries map[string]string) []byte {
	t.Helper()
	stagingDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(stagingDir, topDir), 0o755))
	for name, content := range entries {
		full := filepath.Join(stagingDir, topDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	out := filepath.Join(t.TempDir(), "out.tar.gz")
	require.NoError(
		t,
		exec.CommandContext(testCtx(t), "tar", "-czf", out, "-C", stagingDir, topDir).Run(),
	)
	data, err := os.ReadFile(out)
	require.NoError(t, err)

	return data
}

func TestExtractSource_HappyPath(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := newStore(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "src", "debian", "control"),
		[]byte("Source: p\n"), 0o644))

	tarData := makeTarGz(t, "p-1.0", map[string]string{"upstream-file": "hello"})
	hash, err := cas.PutFrom(testCtx(t), store, bytes.NewReader(tarData), false)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte(fmt.Sprintf("sources:\n  - name: p_1.0.orig.tar.gz\n    hash: %s\n", hash)), 0o644))

	rootfsDir := t.TempDir()
	t.Cleanup(func() {
		// extractSource chowns src/ to 1000:1000 inside the user namespace;
		// chown back so t.TempDir cleanup can unlink as the host user.
		_ = b.env.ChangeOwner(testCtx(t), filepath.Join(rootfsDir, "build"), 0, 0, true)
	})

	err = testPackage(b, "p", resolverArch).extractSource(testCtx(t), store, "p", pkgDir, rootfsDir)
	require.NoError(t, err)

	// debian/control was copied
	_, err = os.Stat(filepath.Join(rootfsDir, "build", "p", "debian", "control"))
	require.NoError(t, err)
	// upstream tarball was extracted with --strip-components=1
	_, err = os.Stat(filepath.Join(rootfsDir, "build", "p", "upstream-file"))
	require.NoError(t, err)
}

// tar stops reading at the end marker of an archive. Nobody has failed then, whether tar reads the blob itself or gl copies it.
func TestExtractSource_DataAfterTheEnd(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	gzipR, err := gzip.NewReader(bytes.NewReader(makeTarGz(t, "p-1.0", map[string]string{"upstream-file": "hello"})))
	require.NoError(t, err)
	var archive bytes.Buffer
	gzipW := gzip.NewWriter(&archive)
	_, err = io.Copy(gzipW, io.MultiReader(gzipR, io.LimitReader(rand.Reader, 2000000)))
	require.NoError(t, err)
	require.NoError(t, gzipW.Close())

	localStore := newStore(t)
	hash, err := cas.PutFrom(testCtx(t), localStore, &archive, false)
	require.NoError(t, err)
	pkgDir := filepath.Join(t.TempDir(), "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte("sources:\n  - name: p_1.0.orig.tar.gz\n    hash: "+hash+"\n"), 0o644))

	for name, store := range map[string]cas.CAS{
		"local store":  localStore,
		"remote store": remoteCAS{CAS: localStore},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rootfsDir := t.TempDir()
			t.Cleanup(func() {
				_ = b.env.ChangeOwner(testCtx(t), filepath.Join(rootfsDir, "build"), 0, 0, true)
			})

			require.NoError(t, testPackage(b, "p", resolverArch).extractSource(testCtx(t), store, "p", pkgDir, rootfsDir))
			content, inErr := os.ReadFile(filepath.Join(rootfsDir, "build", "p", "upstream-file"))
			require.NoError(t, inErr)
			require.Equal(t, "hello", string(content))
		})
	}
}

// An archive can name owners that do not exist in the user namespace.
func TestExtractSource_UnknownOwner(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := newStore(t)
	stagingDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(stagingDir, "p-1.0"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stagingDir, "p-1.0/script"), nil, 0o600))
	require.NoError(t, os.Chmod(filepath.Join(stagingDir, "p-1.0/script"), 0o755))
	archive, err := exec.CommandContext(testCtx(t), "tar", "-cz", "--owner=:197611", "--group=:197611", "-C", stagingDir, "p-1.0").Output()
	require.NoError(t, err)
	hash, err := cas.PutFrom(testCtx(t), store, bytes.NewReader(archive), false)
	require.NoError(t, err)
	pkgDir := filepath.Join(t.TempDir(), "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src/debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"), []byte("sources:\n  - name: p_1.0.orig.tar.gz\n    hash: "+hash+"\n"), 0o644))

	rootfsDir := t.TempDir()
	t.Cleanup(func() {
		_ = b.env.ChangeOwner(testCtx(t), filepath.Join(rootfsDir, "build"), 0, 0, true)
	})
	require.NoError(t, testPackage(b, "p", resolverArch).extractSource(testCtx(t), store, "p", pkgDir, rootfsDir))

	var owner bytes.Buffer
	require.NoError(t, cmd.Exec(testCtx(t), b.env, &cmd.Opts{Stdout: &owner}, "stat", "--format=%u:%g %a", filepath.Join(rootfsDir, "build/p/script")))
	require.Equal(t, "1000:1000 755\n", owner.String())
}

func TestExtractSource_MissingBlob(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	pkgDir := filepath.Join(t.TempDir(), "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte("sources:\n  - name: p_1.0.orig.tar.gz\n    hash: "+strings.Repeat("0", 64)+"\n"), 0o644))

	err := testPackage(b, "p", resolverArch).extractSource(testCtx(t), newStore(t), "p", pkgDir, t.TempDir())
	require.ErrorContains(t, err, `cannot extract "p_1.0.orig.tar.gz": not present, gl pkg fetch downloads it`)
	_, ok := errors.AsType[*cas.NotPresentError](err)
	require.True(t, ok)
}

func TestExtractSource_AddonTarball(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := newStore(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))

	addonData := makeTarGz(t, "addon-1.0", map[string]string{"addon-file": "addon-content"})
	hash, err := cas.PutFrom(testCtx(t), store, bytes.NewReader(addonData), false)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte(fmt.Sprintf("sources:\n  - name: p_1.0.orig-extras.tar.gz\n    hash: %s\n", hash)), 0o644))

	rootfsDir := t.TempDir()
	t.Cleanup(func() {
		_ = b.env.ChangeOwner(testCtx(t), filepath.Join(rootfsDir, "build"), 0, 0, true)
	})

	err = testPackage(b, "p", resolverArch).extractSource(testCtx(t), store, "p", pkgDir, rootfsDir)
	require.NoError(t, err)

	_, err = os.Stat(filepath.Join(rootfsDir, "build", "p", "extras", "addon-file"))
	require.NoError(t, err)
}

func TestExtractSource_MissingSourcesYML(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src"), 0o755))

	rootfsDir := t.TempDir()
	t.Cleanup(func() {
		_ = b.env.ChangeOwner(testCtx(t), filepath.Join(rootfsDir, "build"), 0, 0, true)
	})

	require.NoError(t, testPackage(b, "p", resolverArch).extractSource(testCtx(t), newStore(t), "p", pkgDir, rootfsDir))
}

func TestExtractSource_MalformedSourcesYML(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte(":::not yaml"), 0o644))

	err := testPackage(b, "p", resolverArch).extractSource(testCtx(t), newStore(t), "p", pkgDir, t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), "parse sources.yml")
}

func TestExtractSource_UnrecognizedSource(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte("sources:\n  - name: random-file.zip\n    hash: "+sha1ish+"\n"), 0o644))

	err := testPackage(b, "p", resolverArch).extractSource(testCtx(t), newStore(t), "p", pkgDir, t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unrecognized source file")
}

func TestExtractSource_UnrecognizedCompression(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "sources.yml"),
		[]byte("sources:\n  - name: p_1.0.orig.tar.zst\n    hash: "+sha1ish+"\n"), 0o644))

	err := testPackage(b, "p", resolverArch).extractSource(testCtx(t), newStore(t), "p", pkgDir, t.TempDir())
	require.Error(t, err)
	require.Contains(t, err.Error(), "unrecognized compression")
}

// buildMinimalDeb assembles a minimal valid .deb containing one regular file
// at /hello and returns its bytes.
func buildMinimalDeb(t *testing.T) []byte {
	t.Helper()
	stage := t.TempDir()
	// DEBIAN/control is required for dpkg-deb -b.
	require.NoError(t, os.MkdirAll(filepath.Join(stage, "DEBIAN"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stage, "DEBIAN", "control"),
		[]byte("Package: testpkg\nVersion: 1.0\nArchitecture: all\nMaintainer: t\nDescription: t\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(stage, "hello"), []byte("hello-world"), 0o644))

	out := filepath.Join(t.TempDir(), "out.deb")
	require.NoError(t, exec.CommandContext(testCtx(t), "dpkg-deb", "-b", stage, out).Run())
	data, err := os.ReadFile(out)
	require.NoError(t, err)

	return data
}

func TestExtractDebs_HappyPath(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)
	store := newStore(t)

	debBytes := buildMinimalDeb(t)
	hash, err := cas.PutFrom(testCtx(t), store, bytes.NewReader(debBytes), false)
	require.NoError(t, err)
	idx := makeIndex(t, map[string]string{"testpkg": hash})

	pmns, err := b.env.Spawn(testCtx(t), execenv.SpawnOpts{Kind: execenv.SpawnKindPIDMountNS})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = pmns.Stop(testCtx(t))
	})

	rootfsDir := t.TempDir()
	t.Cleanup(func() {
		// dpkg-deb -x writes files owned by the deb's uid (0 inside the userns,
		// which maps to a subuid on the host). Chown back so t.TempDir cleanup
		// can unlink as the host user.
		_ = b.env.ChangeOwner(testCtx(t), rootfsDir, 0, 0, true)
	})

	pkgs, err := testPackage(b, "p", resolverArch).extractDebs(testCtx(t), store, pmns, rootfsDir, idx, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"testpkg"}, pkgs)

	// dpkg-deb -x extracted the inner /hello to the rootfs.
	got, err := os.ReadFile(filepath.Join(rootfsDir, "hello"))
	require.NoError(t, err)
	require.Equal(t, []byte("hello-world"), got)
}

func TestBuildBinaryPackages_MissingBuildYML(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))

	_, err := testPackage(b, "p", resolverArch).buildBinaryPackages(testCtx(t), t.TempDir(), nil, "p", pkgDir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "build.yml")
}

func TestBuildBinaryPackages_MalformedBuildYML(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", ":::not yaml")
	pkgDir := filepath.Join(pkgsDir, "p")

	_, err := testPackage(b, "p", resolverArch).buildBinaryPackages(testCtx(t), t.TempDir(), nil, "p", pkgDir)
	require.Error(t, err)
	require.Contains(t, err.Error(), "parse build.yml")
}

func TestBuildBinaryPackages_InvalidExtraBuildEnv(t *testing.T) {
	t.Parallel()
	b := startedBuilder(t)

	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", "extra_build_env: [no_equals_sign]\n")
	pkgDir := filepath.Join(pkgsDir, "p")

	_, err := testPackage(b, "p", resolverArch).buildBinaryPackages(testCtx(t), t.TempDir(), nil, "p", pkgDir)
	require.Error(t, err)
	require.Contains(t, err.Error(), `invalid entry "no_equals_sign"`)
}
