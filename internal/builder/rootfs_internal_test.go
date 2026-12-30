package builder

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/debian"
	"github.com/gardenlinux/gl/internal/module"
)

// writeSource writes a source package with a complete debian/control and a changelog.
func writeSource(t *testing.T, b *Builder, name, buildYML, date string, stanzas ...string) {
	t.Helper()
	debianDir := filepath.Join(b.cfg.Packages, name, "src/debian")
	require.NoError(t, os.MkdirAll(debianDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(b.cfg.Packages, name, "build.yml"), []byte(buildYML), 0o644))
	control := "Source: " + name + "\n\n" + strings.Join(stanzas, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(debianDir, "control"), []byte(control), 0o644))
	changelog := name + " (1.0) unstable; urgency=medium\n\n  * Test.\n\n -- nobody <nobody@localhost>  " + date + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(debianDir, "changelog"), []byte(changelog), 0o644))
}

// binaryStanza is a stanza of debian/control. Extra lines hold the relations.
func binaryStanza(name string, extra ...string) string {
	return "Package: " + name + "\nArchitecture: any\nDescription: test\n" + strings.Join(append(extra, ""), "\n")
}

// setRootfsConfig points b to an empty directory for definitions and a rootfs_deps file.
func setRootfsConfig(t *testing.T, b *Builder, rootfsDeps string) {
	t.Helper()
	b.cfg.Rootfs = t.TempDir()
	b.cfg.RootfsDeps = filepath.Join(t.TempDir(), "rootfs_deps.yml")
	require.NoError(t, os.WriteFile(b.cfg.RootfsDeps, []byte(rootfsDeps), 0o644))
}

func writeRootfs(t *testing.T, b *Builder, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(b.cfg.Rootfs, name+".yml"), []byte(content), 0o644))
}

const (
	oldDate = "Mon, 01 Jan 2024 00:00:00 +0000"
	newDate = "Sat, 01 Feb 2025 01:00:00 +0100"
)

// newGraphBuilder has sources whose relations cover every way in which a package can become a candidate.
func newGraphBuilder(t *testing.T) *Builder {
	t.Helper()
	b := newTestBuilder(t, t.TempDir())
	setRootfsConfig(t, b, "arm64: "+sha1ish+"\n")
	writeSource(t, b, "base", "", oldDate, binaryStanza("base", "Pre-Depends: awk"))
	writeSource(t, b, "mawk", "", oldDate, binaryStanza("mawk", "Provides: awk"))
	writeSource(t, b, "shell", "depends: [libc:libc-dev]\n", oldDate, binaryStanza("shell", "Depends: ${shlibs:Depends}, base | nothing"), binaryStanza("shell-doc"))
	writeSource(t, b, "libc", "", oldDate, binaryStanza("libc", "Depends: ${gcc:Depends}, libc-data"), binaryStanza("libc-dev", "Depends: libc (= ${binary:Version}), kernel-headers"))
	writeSource(t, b, "libc-data", "", oldDate, binaryStanza("libc-data"))
	writeSource(t, b, "gcc", "", oldDate, binaryStanza("libgcc"))
	writeSource(t, b, "kernel", "", oldDate, binaryStanza("kernel-image"), binaryStanza("kernel-headers"))
	require.NoError(t, b.loadPackages(testCtx(t)))

	return b
}

func TestBuilder_Configure_Rootfs(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	require.NoError(t, b.Configure(map[string]any{"packages": "pkgs", "rootfs": "rootfs", "rootfs_deps": "rootfs_deps.yml"}))
	require.True(t, filepath.IsAbs(b.cfg.Rootfs))
	require.True(t, filepath.IsAbs(b.cfg.RootfsDeps))

	for _, key := range []string{"rootfs", "rootfs_deps"} {
		b = NewBuilder(module.NewRoot(nil).Base)
		err := b.Configure(map[string]any{"packages": "pkgs", key: "x"})
		require.EqualError(t, err, "rootfs and rootfs_deps must both be set or empty")
	}
}

func TestBuilder_Resolver_LoadsRootfses(t *testing.T) {
	t.Parallel()
	b := newTestBuilder(t, t.TempDir())
	require.NoError(t, b.resolver.Start(testCtx(t)), "definitions are optional")
	require.Empty(t, b.rootfsPkgs)

	setRootfsConfig(t, b, "")
	writeRootfs(t, b, "one", "packages: [a:b, c:d]\n")
	writeRootfs(t, b, "two", "# A comment.\npackages:\n- e:f\n")
	require.NoError(t, os.WriteFile(filepath.Join(b.cfg.Rootfs, "README"), nil, 0o644))
	require.NoError(t, b.resolver.Start(testCtx(t)))
	require.Equal(t, map[string][]pkgDep{
		"one": {{source: "a", binary: "b"}, {source: "c", binary: "d"}},
		"two": {{source: "e", binary: "f"}},
	}, b.rootfsPkgs)

	b.cfg.Rootfs = filepath.Join(t.TempDir(), "missing")
	require.ErrorContains(t, b.resolver.Start(testCtx(t)), "cannot load rootfs definitions: cannot read rootfs directory: ")
}

func TestLoadRootfses_InvalidDefinition(t *testing.T) {
	t.Parallel()
	for content, want := range map[string]string{
		"":                             "cannot parse definition: EOF",
		"packages: {":                  "cannot parse definition: ",
		"packages: []":                 "invalid definition: missing packages",
		"package: [a:b]":               "field package not found",
		"packages: [bash]":             `packages entry "bash" must be in <source>:<binary> format`,
		"packages: [a:b, 'bash:']":     `packages entry "bash:" must be in <source>:<binary> format`,
		"packages: [':bash']":          `packages entry ":bash" must be in <source>:<binary> format`,
		"packages: [a:b]\nextra: true": "field extra not found",
	} {
		b := newTestBuilder(t, t.TempDir())
		setRootfsConfig(t, b, "")
		writeRootfs(t, b, "broken", content)
		err := b.loadRootfses()
		require.ErrorContains(t, err, `cannot get packages of rootfs "broken": `, content)
		require.ErrorContains(t, err, want, content)
	}

	b := newTestBuilder(t, t.TempDir())
	setRootfsConfig(t, b, "")
	require.NoError(t, os.Mkdir(filepath.Join(b.cfg.Rootfs, "dir.yml"), 0o755))
	require.ErrorContains(t, b.loadRootfses(), "cannot read definition: ")
}

func TestBuilder_Artifact_Rootfs(t *testing.T) {
	t.Parallel()
	b := newGraphBuilder(t)
	writeRootfs(t, b, "good", "packages: [shell:shell]\n")
	writeRootfs(t, b, "source", "packages: [libc:shell]\n")
	writeRootfs(t, b, "unknown", "packages: [shell:shell, foo:bar]\n")
	require.NoError(t, b.loadRootfses())

	art, err := b.Artifact("rootfs:good:arm64")
	require.NoError(t, err)
	require.Equal(t, "rootfs:good:arm64", art.Key())
	require.Empty(t, art.Includes())

	for key, want := range map[string]string{
		"rootfs:none:arm64":    `unknown rootfs "none"`,
		"rootfs:good":          "invalid artifact key: must have the form <prefix>:<name>:<arch>",
		"rootfs:source:arm64":  `invalid rootfs "source": package "libc:shell" is built by "shell"`,
		"rootfs:unknown:arm64": `invalid rootfs "unknown": package "foo:bar" is not built for arm64`,
		"rootfs:good:riscv64":  `invalid rootfs "good": package "shell:shell" is not built for riscv64`,
		"rootfs:good:amd64":    `invalid rootfs "good": rootfs_deps has no entry for arch "amd64"`,
	} {
		_, err = b.Artifact(key)
		require.EqualError(t, err, want, key)
	}

	require.NoError(t, os.WriteFile(b.cfg.RootfsDeps, []byte("{"), 0o644))
	_, err = b.Artifact("rootfs:good:arm64")
	require.ErrorContains(t, err, "cannot parse rootfs_deps: ")
	require.NoError(t, os.Remove(b.cfg.RootfsDeps))
	_, err = b.Artifact("rootfs:good:arm64")
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// Siblings come along through Includes, so one package per source is enough. The kernel only has the headers that libc-dev needs for a build,
// so a rootfs without a kernel must not depend on it.
func TestRootfs_Depends(t *testing.T) {
	t.Parallel()
	b := newGraphBuilder(t)
	for content, want := range map[string][]string{
		"base:base":                 {"deb:base:arm64", "deb:mawk:arm64"},
		"shell:shell":               {"deb:base:arm64", "deb:libc-data:arm64", "deb:libc-dev:arm64", "deb:libc:arm64", "deb:mawk:arm64", "deb:shell:arm64"},
		"gcc:libgcc":                {"deb:libgcc:arm64"},
		"gcc:libgcc, gcc:libgcc":    {"deb:libgcc:arm64"},
		"kernel:kernel-image":       {"deb:kernel-image:arm64"},
		"libc:libc-dev, gcc:libgcc": {"deb:kernel-headers:arm64", "deb:libc-data:arm64", "deb:libc-dev:arm64", "deb:libc:arm64", "deb:libgcc:arm64"},
	} {
		writeRootfs(t, b, "r", "packages: ["+content+"]\n")
		require.NoError(t, b.loadRootfses())
		art, err := b.Artifact("rootfs:r:arm64")
		require.NoError(t, err, content)
		require.Equal(t, want, art.Depends(), content)
	}
}

func TestRootfs_Hash(t *testing.T) {
	t.Parallel()
	b := newGraphBuilder(t)
	hash := func(name, arch, content, rootfsDeps string) string {
		require.NoError(t, os.WriteFile(b.cfg.RootfsDeps, []byte(rootfsDeps), 0o644))
		writeRootfs(t, b, name, content)
		require.NoError(t, b.loadRootfses())
		art, err := b.Artifact("rootfs:" + name + ":" + arch)
		require.NoError(t, err)
		h, err := art.Hash()
		require.NoError(t, err)

		return h
	}

	deps := "amd64: aa\narm64: aa\n"
	reference := hash("r", "arm64", "packages: [base:base, gcc:libgcc]", deps)
	require.Equal(t, reference, hash("r", "arm64", "# Order, comments and repetitions don't matter.\npackages: [gcc:libgcc, base:base, base:base]", deps))
	require.Equal(t, reference, hash("r", "arm64", "packages: [base:base, gcc:libgcc]", "amd64: bb\narm64: aa\n"), "tools of another arch")

	hashes := []string{
		reference,
		hash("other", "arm64", "packages: [base:base, gcc:libgcc]", deps),
		hash("r", "amd64", "packages: [base:base, gcc:libgcc]", deps),
		hash("r", "arm64", "packages: [base:base]", deps),
		hash("r", "arm64", "packages: [base:base, gcc:libgcc]", "arm64: bb\n"),
	}
	slices.Sort(hashes)
	require.Len(t, slices.Compact(hashes), 5)
}

// putControl stores the control blob of a package like a build does.
func putControl(t *testing.T, store cas.CAS, inputs artifact.BlobHashes, name, debHash string, extra ...string) {
	t.Helper()
	control := strings.Join(append([]string{
		"Package: " + name, "Version: 1.0+gl~12345678", "Architecture: " + runtime.GOARCH, "Maintainer: nobody <nobody@localhost>", "Description: test",
	}, extra...), "\n")
	hash, err := cas.PutFrom(testCtx(t), store, strings.NewReader(control+"\nSHA256: "+debHash+"\n"), false)
	require.NoError(t, err)
	inputs["deb:"+name] = debHash
	inputs["control:"+name] = hash
}

func TestRootfs_ResolvePackages(t *testing.T) {
	t.Parallel()
	b := newGraphBuilder(t)
	b.cfg.RootfsDeps = filepath.Join(t.TempDir(), "rootfs_deps.yml")
	require.NoError(t, os.WriteFile(b.cfg.RootfsDeps, []byte("amd64: aa\narm64: aa\n"), 0o644))
	writeRootfs(t, b, "r", "packages: [shell:shell]\n")
	require.NoError(t, b.loadRootfses())
	art, err := b.Artifact("rootfs:r:" + runtime.GOARCH)
	require.NoError(t, err)
	store := newStore(t)

	inputs := make(artifact.BlobHashes)
	_, err = art.Build(testCtx(t), store, inputs)
	require.EqualError(t, err, `package "shell" is declared but not built by "shell"`)

	putControl(t, store, inputs, "shell", sha1ish, "Depends: libc (>= 1.0), base")
	putControl(t, store, inputs, "shell-doc", sha1ish)
	putControl(t, store, inputs, "base", sha1ish, "Pre-Depends: awk")
	putControl(t, store, inputs, "mawk", sha1ish, "Provides: awk")
	putControl(t, store, inputs, "libc", sha1ish, "Depends: libforeign (>= 2.0)")
	_, err = art.Build(testCtx(t), store, inputs)
	require.ErrorContains(t, err, `cannot satisfy runtime dependencies of rootfs "r" with packages built by gl: `)
	require.ErrorContains(t, err, "libc depends on libforeign (>= 2.0)")
	require.NotContains(t, err.Error(), "add to the definition")

	putControl(t, store, inputs, "libc", sha1ish, "Depends: libgcc")
	_, err = art.Build(testCtx(t), store, inputs)
	require.ErrorContains(t, err, "libc depends on libgcc")
	require.ErrorContains(t, err, "add to the definition, because gl builds it but no debian/control names it as a dependency: gcc:libgcc")

	putControl(t, store, inputs, "libgcc", sha1ish)
	r, ok := art.(*rootfs)
	require.True(t, ok)
	pkgs, err := r.resolvePackages(testCtx(t), store, inputs)
	require.NoError(t, err)
	require.Equal(t, []string{"base", "libc", "libgcc", "mawk", "shell"}, packageNamesInOrder(pkgs), "no siblings that nothing depends on")

	_, err = art.Build(testCtx(t), store, inputs)
	require.ErrorContains(t, err, "cannot get index of temporary tools: ")
	r.toolsHash = strings.Repeat("0", 64)
	_, err = r.loadTools(testCtx(t), store, pkgs)
	require.ErrorContains(t, err, "cannot get index of temporary tools: not present, gl pkg fetch downloads it")

	inputs["control:libc"] = sha1ish
	_, err = art.Build(testCtx(t), store, inputs)
	require.ErrorContains(t, err, `cannot get control blob "control:libc": `)
}

func TestRootfs_Build_OtherArch(t *testing.T) {
	t.Parallel()
	_, err := (&rootfs{arch: "other"}).Build(testCtx(t), nil, nil)
	require.EqualError(t, err, fmt.Sprintf(`cannot build arch "other" on host arch %q`, runtime.GOARCH))
}

func TestRootfs_SourceDateEpoch(t *testing.T) {
	t.Parallel()
	b := newTestBuilder(t, t.TempDir())
	writeSource(t, b, "older", "", oldDate, binaryStanza("older"))
	writeSource(t, b, "newer", "", newDate, binaryStanza("newer"))
	require.NoError(t, b.loadPackages(testCtx(t)))
	var err error
	b.changelogGrammar, err = debian.NewChangelogGrammar()
	require.NoError(t, err)
	r := &rootfs{builder: b, arch: resolverArch}
	pkgs := makeIndex(t, map[string]string{"older": sha1ish, "newer": sha1ish})

	epoch, err := r.sourceDateEpoch(pkgs)
	require.NoError(t, err)
	require.Equal(t, "1738368000", epoch, "the newest date counts")

	changelog := filepath.Join(b.cfg.Packages, "newer/src/debian/changelog")
	require.NoError(t, os.WriteFile(changelog, []byte("newer (1.0) unstable; urgency=medium\n\n -- nobody <nobody@localhost>  yesterday\n"), 0o644))
	_, err = r.sourceDateEpoch(pkgs)
	require.ErrorContains(t, err, `cannot get changelog date of "newer": cannot parse date "yesterday": `)
	require.NoError(t, os.WriteFile(changelog, nil, 0o644))
	_, err = r.sourceDateEpoch(pkgs)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, os.Remove(changelog))
	_, err = r.sourceDateEpoch(pkgs)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestRootfs_OverlayOptions(t *testing.T) {
	t.Parallel()
	r := &rootfs{}
	require.Equal(t, "userxattr,index=off,lowerdir=/t/a:/t/b", r.overlayOptions("/t", []string{"a", "b"}, "", ""))
	require.Equal(t, "userxattr,index=off,lowerdir=/t/a,upperdir=/t/u,workdir=/t/w", r.overlayOptions("/t", []string{"a"}, "u", "w"))
	require.Equal(t, `userxattr,index=off,lowerdir=/x\,y\:z\\/a:/x\,y\:z\\/b,upperdir=/x\,y\:z\\/u,workdir=/x\,y\:z\\/w`,
		r.overlayOptions(`/x,y:z\`, []string{"a", "b"}, "u", "w"))
}

// layer turns "d path", "f path", "l path" and "c path" into the entries of a layer.
func layer(entries ...string) map[string]byte {
	kinds := make(map[string]byte)
	for _, entry := range entries {
		kinds[entry[2:]] = entry[0]
	}

	return kinds
}

func TestRootfs_FindLeftovers(t *testing.T) {
	t.Parallel()
	packages := layer("d etc", "f etc/shipped", "d run", "d usr", "d usr/bin", "f usr/bin/app", "d var", "d var/lib", "d var/lib/app", "d var/lib/dpkg", "d var/log", "f var/log/shipped", "d var/tmp")
	tools := layer("d etc", "f etc/tool.conf", "d etc/tool.d", "d etc/unused.d", "d usr", "d usr/bin", "f usr/bin/tool", "d usr/lib", "d usr/lib/tool", "f usr/lib/tool/file", "d var", "d var/cache", "d var/cache/tool", "d var/lib", "d var/lib/dpkg", "d var/lib/tool")
	changes := layer(
		"d etc", "f etc/generated", "l etc/link", "c etc/shipped", "f etc/tool.conf", "d etc/tool.d", "f etc/tool.d/generated", "d etc/unused.d",
		"f etc/ld.so.cache", "f etc/machine-id", "f etc/passwd", "f etc/passwd-",
		"d run", "f run/file", "d run/lock", "f run/lock/file",
		"d usr", "d usr/bin", "f usr/bin/app", "c usr/bin/tool", "d usr/lib", "d usr/lib/tool", "c usr/lib/tool/file",
		"d var", "d var/cache", "d var/cache/new", "f var/cache/new/file", "d var/cache/tool", "f var/cache/tool/state",
		"d var/lib", "d var/lib/app", "f var/lib/app/state", "d var/lib/dpkg", "f var/lib/dpkg/status", "f var/lib/dpkg/status-old", "d var/lib/tool", "d var/lib/tool/sub", "f var/lib/tool/sub/state",
		"d var/log", "f var/log/shipped", "f var/log/tool.log", "d var/log/dir", "f var/log/dir/log",
		"d var/tmp", "d var/tmp/dir", "f var/tmp/dir/file",
	)

	leftovers := (&rootfs{}).findLeftovers(packages, tools, changes)
	require.True(t, slices.IsSortedFunc(leftovers, func(a, b string) int { return strings.Compare(b, a) }), "content comes before its directory")
	slices.Reverse(leftovers)
	want := []string{
		"etc/ld.so.cache", "etc/machine-id", "etc/passwd-", "etc/tool.conf", "etc/unused.d",
		"run/file", "run/lock/file",
		"usr/bin/tool", "usr/lib", "usr/lib/tool", "usr/lib/tool/file",
		"var/cache/tool", "var/cache/tool/state",
		"var/lib/dpkg/status", "var/lib/dpkg/status-old", "var/lib/tool", "var/lib/tool/sub", "var/lib/tool/sub/state",
		"var/log/dir/log", "var/log/tool.log",
		"var/tmp/dir", "var/tmp/dir/file",
	}
	require.Equal(t, want, leftovers)

	packages["usr/bin/dpkg"] = 'f'
	withDpkg := (&rootfs{}).findLeftovers(packages, tools, changes)
	require.NotContains(t, withDpkg, "var/lib/dpkg/status", "the database stays if dpkg does")
	require.Contains(t, withDpkg, "var/lib/dpkg/status-old")
	require.Len(t, withDpkg, len(want)-1)
}

type debEntry struct {
	content string
	link    string
	mode    os.FileMode
}

// putDeb builds a .deb out of entries and stores it. A path with a trailing slash is a directory.
func putDeb(t *testing.T, store cas.CAS, name string, entries map[string]debEntry, scripts map[string]string, extra ...string) string {
	t.Helper()
	files := maps.Clone(entries)
	if files == nil {
		files = make(map[string]debEntry)
	}
	files["DEBIAN/control"] = debEntry{content: strings.Join(append([]string{
		"Package: " + name, "Version: 1.0+gl~12345678", "Architecture: " + runtime.GOARCH, "Maintainer: nobody <nobody@localhost>", "Description: test",
	}, extra...), "\n") + "\n"}
	for script, content := range scripts {
		files["DEBIAN/"+script] = debEntry{content: "#!/bin/sh\nset -eu\n" + content, mode: 0o755}
	}

	dir := t.TempDir()
	for path, file := range files {
		target := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
		switch {
		case strings.HasSuffix(path, "/"):
			require.NoError(t, os.MkdirAll(target, 0o755))
		case file.link != "":
			require.NoError(t, os.Symlink(file.link, target))
		default:
			require.NoError(t, os.WriteFile(target, []byte(file.content), 0o644))
		}
	}
	out, err := exec.Command("chmod", "-R", "u=rwX,go=rX", dir).CombinedOutput()
	require.NoError(t, err, string(out), "the umask must not matter")
	for path, file := range files {
		if file.mode != 0 {
			require.NoError(t, os.Chmod(filepath.Join(dir, path), file.mode))
		}
	}

	deb := filepath.Join(t.TempDir(), "deb")
	out, err = exec.Command("dpkg-deb", "--build", "--root-owner-group", "-Znone", dir, deb).CombinedOutput()
	require.NoError(t, err, string(out))
	content, err := os.ReadFile(deb)
	require.NoError(t, err)

	return seedDeb(t, store, content)
}

// hostTools returns the programs that an installation needs, with their libraries, taken from this machine.
func hostTools(t *testing.T) map[string]debEntry {
	t.Helper()
	entries := make(map[string]debEntry)
	add := func(path string) {
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		if !strings.HasPrefix(path, "/usr/") {
			path = "/usr" + path
		}
		entries[path[1:]] = debEntry{content: string(content), mode: 0o755}
	}

	for _, name := range []string{"cat", "date", "diff", "dpkg", "dpkg-deb", "dpkg-split", "gzip", "ln", "ls", "mkdir", "rm", "sh", "tar", "touch", "ldconfig", "start-stop-daemon"} {
		path := "/usr/bin/" + name
		_, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			path = "/usr/sbin/" + name
			_, err = os.Stat(path)
		}
		if err != nil {
			t.Skipf("no %s on this machine", name)
		}
		add(path)

		// It fails for a static program.
		libs, _ := exec.Command("ldd", path).Output()
		for line := range strings.Lines(string(libs)) {
			for field := range strings.FieldsSeq(line) {
				if strings.HasPrefix(field, "/") {
					add(field)
				}
			}
		}
	}

	return entries
}

// newRootfsBuilder has a store and all inputs for the rootfs "test", whose packages leave traces of every kind.
func newRootfsBuilder(t *testing.T) (*Builder, cas.CAS, artifact.BlobHashes) {
	t.Helper()
	b := startedBuilder(t)
	b.cfg.TempDir = t.TempDir()
	store := newStore(t)
	inputs := make(artifact.BlobHashes)

	tools := hostTools(t)
	tools["etc/tool.conf"] = debEntry{content: "tool\n"}
	tools["usr/lib/sysusers.d/tool.conf"] = debEntry{content: "tool\n"}
	tools["usr/share/tool/data"] = debEntry{content: "tool\n"}
	tools["var/lib/app/"] = debEntry{mode: 0o755}
	tools["var/lib/tool/"] = debEntry{}
	for _, dir := range []string{"alternatives/", "info/", "triggers/", "updates/"} {
		tools["var/lib/dpkg/"+dir] = debEntry{}
	}
	toolsStanza := func(name, hash string) string {
		return "Package: " + name + "\nVersion: 1.0\nArchitecture: " + runtime.GOARCH + "\nMaintainer: nobody <nobody@localhost>\nDescription: test\nSHA256: " + hash + "\n"
	}
	shadowed := putDeb(t, store, "bash", map[string]debEntry{"usr/bin/shadowed": {content: "tool\n"}}, nil)
	index := toolsStanza("bash", shadowed) + "\n" + toolsStanza("host-tools", putDeb(t, store, "host-tools", tools, nil))
	indexHash, err := cas.PutFrom(testCtx(t), store, strings.NewReader(index), false)
	require.NoError(t, err)
	setRootfsConfig(t, b, runtime.GOARCH+": "+indexHash+"\n")

	putPkg := func(name string, entries map[string]debEntry, scripts map[string]string, extra ...string) {
		putControl(t, store, inputs, name, putDeb(t, store, name, entries, scripts, extra...), extra...)
	}

	writeSource(t, b, "zbase", "", newDate, binaryStanza("zbase"))
	putPkg("zbase", map[string]debEntry{
		"bin": {link: "usr/bin"}, "lib": {link: "usr/lib"}, "lib64": {link: "usr/lib64"}, "sbin": {link: "usr/sbin"},
		"dev/": {}, "etc/": {}, "proc/": {}, "run/": {}, "sys/": {}, "tmp/": {mode: 0o777 | os.ModeSticky}, "usr/bin/": {}, "var/cache/ldconfig/": {mode: 0o700}, "var/log/": {},
		"usr/share/zbase/kept": {content: "kept\n"}, "usr/share/zbase/obsolete": {content: "obsolete\n"},
	}, map[string]string{
		"postinst": "mkdir /run/lock\ntouch /run/lock/file /run/file\nrm /usr/share/zbase/obsolete\necho $SOURCE_DATE_EPOCH >/etc/zbase\n",
	}, "Essential: yes")

	writeSource(t, b, "bash", "", oldDate, binaryStanza("bash"))
	putPkg("bash", map[string]debEntry{"usr/bin/bash": {content: "bash\n", mode: 0o755}}, nil)

	writeSource(t, b, "lib", "", oldDate, binaryStanza("libreal", "Provides: libvirtual"))
	putPkg("libreal", map[string]debEntry{
		"usr/lib/libreal.so": {content: "lib\n"}, "usr/sbin/ldconfig": tools["usr/sbin/ldconfig"],
	}, map[string]string{"postinst": "ldconfig 2>/dev/null\ntest -e /etc/ld.so.cache\n"}, "Provides: libvirtual")

	writeSource(t, b, "app", "", oldDate, binaryStanza("app", "Depends: libvirtual, bash"), binaryStanza("app-dev", "Depends: app"))
	putPkg("app", map[string]debEntry{
		"usr/bin/app": {content: "app\n", mode: 0o755}, "usr/lib/sysusers.d/app.conf": {content: "app\n"}, "var/lib/app/": {mode: 0o700},
	}, map[string]string{
		"preinst": "test -e /etc/zbase\ntest ! -e /usr/bin/shadowed\n",
		"postinst": "ls /usr/lib/sysusers.d >/etc/registered\necho changed >/etc/tool.conf\nrm /usr/share/tool/data\necho state >/var/lib/tool/state\n" +
			"date +%s%N >/var/log/app.log\nmkdir /var/log/app\ndate +%s%N >/var/lib/dpkg/status-old\necho state >/var/lib/app/state\nln -s ../usr/bin/app /etc/link\n",
	}, "Depends: libvirtual, bash")
	putPkg("app-dev", map[string]debEntry{"usr/include/app.h": {content: "dev\n"}}, nil, "Depends: app")

	writeSource(t, b, "broken", "", oldDate, binaryStanza("broken"))
	putPkg("broken", nil, map[string]string{"postinst": "exit 3\n"})

	require.NoError(t, b.loadPackages(testCtx(t)))
	writeRootfs(t, b, "test", "packages: [zbase:zbase, app:app]\n")
	writeRootfs(t, b, "broken", "packages: [zbase:zbase, broken:broken]\n")
	require.NoError(t, b.loadRootfses())

	return b, store, inputs
}

// readArchive returns what's in the archive, one line per entry. Binary content is left out.
func readArchive(t *testing.T, store cas.CAS, hash string) []string {
	t.Helper()
	var entries []string
	require.NoError(t, cas.Get(testCtx(t), store, hash, func(r io.Reader) error {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return err
		}
		tr := tar.NewReader(zr)
		for {
			header, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			require.Equal(t, int64(1738368000), header.ModTime.Unix(), header.Name)
			require.Zero(t, header.Uid+header.Gid, header.Name)
			require.Empty(t, header.Uname+header.Gname, header.Name)
			content, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			entry := fmt.Sprintf("%04o %s", header.Mode, header.Name)
			if header.Typeflag == tar.TypeSymlink {
				entry += " -> " + header.Linkname
			}
			if header.Typeflag == tar.TypeReg && !bytes.ContainsRune(content, 0) {
				entry += " = " + strings.TrimSpace(string(content))
			}
			require.NotContains(t, string(content), "libc.so.6\x00/", "a library of the temporary tools in %s", header.Name)
			entries = append(entries, entry)
		}
	}))

	return entries
}

func silenceOutput(t *testing.T) {
	t.Helper()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	origStdout := os.Stdout
	origStderr := os.Stderr
	os.Stdout = devNull
	os.Stderr = devNull
	t.Cleanup(func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
		_ = devNull.Close()
	})
}

//nolint:paralleltest // silenceOutput mutates os.Stdout/os.Stderr
func TestRootfs_Build(t *testing.T) {
	silenceOutput(t)
	b, store, inputs := newRootfsBuilder(t)
	art, err := b.Artifact("rootfs:test:" + runtime.GOARCH)
	require.NoError(t, err)

	manifest, err := art.Build(testCtx(t), store, inputs)
	require.NoError(t, err)
	require.Len(t, manifest.Blobs, 2)
	require.Equal(t, "rootfs:test", manifest.Blobs[0].Name)
	require.Equal(t, "packages:test", manifest.Blobs[1].Name)

	require.Equal(t, []string{
		"0755 ./",
		"0777 ./bin -> usr/bin",
		"0755 ./dev/",
		"0755 ./etc/",
		"0644 ./etc/ld.so.cache",
		"0777 ./etc/link -> ../usr/bin/app",
		"0644 ./etc/registered = app.conf",
		"0644 ./etc/zbase = 1738368000",
		"0777 ./lib -> usr/lib",
		"0777 ./lib64 -> usr/lib64",
		"0755 ./proc/",
		"0755 ./run/",
		"0755 ./run/lock/",
		"0777 ./sbin -> usr/sbin",
		"0755 ./sys/",
		"1777 ./tmp/",
		"0755 ./usr/",
		"0755 ./usr/bin/",
		"0755 ./usr/bin/app = app",
		"0755 ./usr/bin/bash = bash",
		"0777 ./usr/bin/sh -> bash",
		"0755 ./usr/lib/",
		"0644 ./usr/lib/libreal.so = lib",
		"0755 ./usr/lib/sysusers.d/",
		"0644 ./usr/lib/sysusers.d/app.conf = app",
		"0755 ./usr/sbin/",
		"0755 ./usr/sbin/ldconfig",
		"0755 ./usr/share/",
		"0755 ./usr/share/zbase/",
		"0644 ./usr/share/zbase/kept = kept",
		"0755 ./var/",
		"0755 ./var/cache/",
		"0700 ./var/cache/ldconfig/",
		"0755 ./var/lib/",
		"0700 ./var/lib/app/",
		"0644 ./var/lib/app/state = state",
		"0755 ./var/log/",
		"0755 ./var/log/app/",
	}, readArchive(t, store, manifest.Blobs[0].Hash))

	var list bytes.Buffer
	require.NoError(t, cas.GetInto(testCtx(t), store, manifest.Blobs[1].Hash, &list))
	stanzas := make([]string, 0, 4)
	for _, name := range []string{"app", "bash", "libreal", "zbase"} {
		var control bytes.Buffer
		require.NoError(t, cas.GetInto(testCtx(t), store, inputs["control:"+name], &control))
		stanzas = append(stanzas, control.String())
	}
	require.Equal(t, strings.Join(stanzas, "\n"), list.String(), "the stanzas stay as they are")
	require.NoError(t, cas.Get(testCtx(t), store, manifest.Blobs[1].Hash, func(r io.Reader) error {
		index, inErr := debian.LoadIndex(r)
		require.NoError(t, inErr)
		require.Equal(t, []string{"app", "bash", "libreal", "zbase"}, packageNamesInOrder(index))
		for _, pkg := range index.AllPackages() {
			require.Equal(t, inputs["deb:"+pkg.Package()], pkg.SHA256())
		}

		return nil
	}))

	entries, err := os.ReadDir(b.cfg.TempDir)
	require.NoError(t, err)
	require.Empty(t, entries)

	target := filepath.Join(t.TempDir(), "x,y:z")
	require.NoError(t, os.Mkdir(target, 0o755))
	b.cfg.TempDir = filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(target, b.cfg.TempDir))
	again, err := art.Build(testCtx(t), store, inputs)
	require.NoError(t, err)
	require.Equal(t, manifest, again, "neither the time nor the temporary directory matters")
}

//nolint:paralleltest // silenceOutput mutates os.Stdout/os.Stderr
func TestRootfs_Build_FailedScript(t *testing.T) {
	silenceOutput(t)
	b, store, inputs := newRootfsBuilder(t)
	art, err := b.Artifact("rootfs:broken:" + runtime.GOARCH)
	require.NoError(t, err)

	_, err = art.Build(testCtx(t), store, inputs)
	require.ErrorContains(t, err, `cannot configure packages: "/usr/bin/dpkg" failed: exit status 1`)
	entries, err := os.ReadDir(b.cfg.TempDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}
