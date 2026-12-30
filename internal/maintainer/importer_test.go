package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"archive/tar"
	"crypto/sha1" //nolint:gosec // The snapshot server identifies files by their SHA1.
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const bzip2Archive = "QlpoOTFBWSZTWajPNS4AAHN7gMqQAQBAAPcQGAB+JZ4QCAggAFRBTEBoNPUGhmjUElTTJo0GgAAH20BiED2oQizlzyMJZkCJAiwu4i5Jt7BBsEDZCrNQa74lKdWvOMZolKFc5Gq8ljeuMBEQD8XckU4UJCozzUuA"

func sha1Of(content string) string {
	sum := sha1.Sum([]byte(content)) //nolint:gosec // The snapshot server identifies files by their SHA1.

	return hex.EncodeToString(sum[:])
}

func changelog(version string) string {
	return "pkg (" + version + ") unstable; urgency=medium\n\n  * x\n\n -- x <x@example.org>  Mon, 01 Jan 2024 00:00:00 +0000\n"
}

func packaging(version string, files map[string]string) map[string]string {
	all := map[string]string{
		"debian/changelog": changelog(version),
		"debian/control":   "Source: pkg\nBuild-Depends: debhelper\n\nPackage: pkg\nArchitecture: any\n",
		"debian/rules":     "#!/usr/bin/make -f\none\ntwo\nthree\nfour\nfive\nsix\nseven\n",
	}
	for name, content := range files {
		all[name] = content
	}

	return all
}

func (a *fakeArchive) addQuilt(t *testing.T, version string, files map[string]string) {
	t.Helper()
	upstream, _, _ := strings.Cut(version, "-")
	a.addSource("pkg", version, "3.0 (quilt)", map[string]string{
		"pkg_" + version + ".dsc":              "a description",
		"pkg_" + upstream + ".orig.tar.gz":     "the source " + upstream,
		"pkg_" + upstream + ".orig.tar.gz.asc": "a signature",
		"pkg_" + upstream + ".orig-doc.tar.gz": "the documentation " + upstream,
		"pkg_" + version + ".debian.tar.xz":    xzCompressed(t, tarred(t, packaging(version, files))),
	})
	a.publish(t)
}

func (a *fakeArchive) importPkg(t *testing.T) error {
	t.Helper()

	return a.maintainer.Import(testCtx(t), []string{"pkg"}, "", "", "")
}

func (a *fakeArchive) src(path string) string {
	return filepath.Join(a.maintainer.packages, "pkg/src", path)
}

func TestImport_NewPackage(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	packagingArchive := xzCompressed(t, tarred(t, packaging("1:1.0-1", map[string]string{"debian/links/link -> ../control": ""})))
	files := map[string]string{
		"pkg_1.0-1.dsc":             "a description",
		"pkg_1.0-1.debian.tar.xz":   packagingArchive,
		"pkg_1.0.orig.tar.gz":       "the source",
		"pkg_1.0.orig.tar.gz.asc":   "a signature",
		"pkg_1.0.orig-docs.tar.bz2": "the documentation",
	}
	a.addSource("pkg", "1:1.0-1", "3.0 (quilt)", files)
	a.addSource("pkg", "1:0.9-1", "3.0 (quilt)", map[string]string{"old": "x"})
	a.addSource("other", "7", "3.0 (native)", map[string]string{"other": "x"})
	a.publish(t)
	require.NoError(t, a.importPkg(t))

	require.Equal(t, changelog("1:1.0-1"), readFile(t, a.src("debian/changelog")))
	target, err := os.Readlink(a.src("debian/links/link"))
	require.NoError(t, err)
	require.Equal(t, "../control", target)
	for path, mode := range map[string]os.FileMode{"debian/rules": 0o755, "debian/control": 0o644} {
		info, err := os.Stat(a.src(path))
		require.NoError(t, err)
		require.Equal(t, mode&0o700, info.Mode().Perm()&0o700)
	}
	require.Equal(t, "build_profiles: [nocheck, noudeb]\nbuild_options: [nocheck]\ndepends: []\n", readFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml")))

	sources := readFile(t, a.maintainer.sourcesPath("pkg"))
	require.Equal(t, strings.ReplaceAll(`sources:
  - name: "pkg_1.0.orig-docs.tar.bz2"
    hash: "`+sha256Of("the documentation")+`"
    urls:
      - "URL/debian/pool/pkg/pkg_1.0.orig-docs.tar.bz2"
      - "URL/file/`+sha1Of("the documentation")+`/pkg_1.0.orig-docs.tar.bz2"
  - name: "pkg_1.0.orig.tar.gz"
    hash: "`+sha256Of("the source")+`"
    urls:
      - "URL/debian/pool/pkg/pkg_1.0.orig.tar.gz"
      - "URL/file/`+sha1Of("the source")+`/pkg_1.0.orig.tar.gz"
packaging:
  name: "pkg_1.0-1.debian.tar.xz"
  hash: "`+sha256Of(packagingArchive)+`"
  urls:
    - "URL/debian/pool/pkg/pkg_1.0-1.debian.tar.xz"
    - "URL/file/`+sha1Of(packagingArchive)+`/pkg_1.0-1.debian.tar.xz"
`, "URL", a.server.url), sources)
	for _, content := range []string{"the source", "the documentation", packagingArchive} {
		requirePinned(t, a.maintainer.store, sha256Of(content))
	}
}

func TestImport_KeepsPreparedBuildConfig(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.addQuilt(t, "1.0-1", nil)
	buildPath := filepath.Join(a.maintainer.packages, "pkg/build.yml")
	writeFile(t, buildPath, "depends: [a:b]\n")
	require.NoError(t, a.importPkg(t))
	require.Equal(t, "depends: [a:b]\n", readFile(t, buildPath))
}

func TestImport_SameVersion(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.addQuilt(t, "1.0-1", nil)
	require.NoError(t, a.importPkg(t))
	writeFile(t, a.src("debian/control"), "changed by us\n")
	writeFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml"), "depends: [a:b]\n")
	before, err := readTree(filepath.Join(a.maintainer.packages, "pkg"))
	require.NoError(t, err)

	require.NoError(t, a.importPkg(t))
	require.NoError(t, a.maintainer.Import(testCtx(t), []string{"pkg"}, "testing", testSnapshot, "1.0-1"))
	after, err := readTree(filepath.Join(a.maintainer.packages, "pkg"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestImport_KeepsOurChanges(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.addQuilt(t, "1.0-1", map[string]string{
		"debian/patches/series":         "debian-1.patch\ndebian-2.patch\n",
		"debian/patches/debian-1.patch": "1\n",
		"debian/patches/debian-2.patch": "2\n",
		"debian/old/only":               "goes away\n",
		"debian/unused":                 "x\n",
	})
	require.NoError(t, a.importPkg(t))

	writeFile(t, a.src("debian/patches/series"), "debian-2.patch\nours.patch\ncve.patch\n")
	require.NoError(t, os.Remove(a.src("debian/patches/debian-1.patch")))
	writeFile(t, a.src("debian/patches/ours.patch"), "ours\n")
	writeFile(t, a.src("debian/patches/cve.patch"), "the fix\n")
	writeFile(t, a.src("debian/rules"), "#!/usr/bin/make -f\none\ntwo\nthree\nfour\nfive\nsix\nSEVEN, ours\n")
	require.NoError(t, os.Remove(a.src("debian/unused")))
	writeFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml"), "depends: [a:b]\n")

	a.addQuilt(t, "1.0-2", map[string]string{
		"debian/patches/series":         "debian-1.patch\ndebian-2.patch\ncve.patch\ndebian-3.patch\n",
		"debian/patches/debian-1.patch": "1\n",
		"debian/patches/debian-2.patch": "2, changed\n",
		"debian/patches/debian-3.patch": "3\n",
		"debian/patches/cve.patch":      "the fix\n",
		"debian/rules":                  "#!/usr/bin/make -f\nONE, Debian\ntwo\nthree\nfour\nfive\nsix\nseven\n",
		"debian/unused":                 "x\n",
	})
	require.NoError(t, a.importPkg(t))

	files, err := readTree(a.src(""))
	require.NoError(t, err)
	require.Equal(t, tree{
		"debian/changelog":              {mode: modeFile, content: changelog("1.0-2")},
		"debian/control":                {mode: modeFile, content: packaging("", nil)["debian/control"]},
		"debian/rules":                  {mode: modeExecutable, content: "#!/usr/bin/make -f\nONE, Debian\ntwo\nthree\nfour\nfive\nsix\nSEVEN, ours\n"},
		"debian/patches/series":         {mode: modeFile, content: "debian-2.patch\ncve.patch\ndebian-3.patch\nours.patch\n"},
		"debian/patches/debian-2.patch": {mode: modeFile, content: "2, changed\n"},
		"debian/patches/debian-3.patch": {mode: modeFile, content: "3\n"},
		"debian/patches/ours.patch":     {mode: modeFile, content: "ours\n"},
		"debian/patches/cve.patch":      {mode: modeFile, content: "the fix\n"},
	}, files)
	require.NoDirExists(t, a.src("debian/old"))
	require.Equal(t, "depends: [a:b]\n", readFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml")))
	require.Contains(t, readFile(t, a.maintainer.sourcesPath("pkg")), "pkg_1.0-2.debian.tar.xz")
}

func TestImport_Conflict(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.addQuilt(t, "1.0-1", map[string]string{"debian/removed": "x\n"})
	require.NoError(t, a.importPkg(t))
	writeFile(t, a.src("debian/rules"), "#!/usr/bin/make -f\none, ours\ntwo\nthree\nfour\nfive\nsix\nseven\n")
	writeFile(t, a.src("debian/removed"), "y\n")

	a.addQuilt(t, "1.0-2", map[string]string{
		"debian/rules": "#!/usr/bin/make -f\none, Debian\ntwo\nthree\nfour\nfive\nsix\nseven\n",
		"debian/new":   "new\n",
	})
	err := a.importPkg(t)
	require.EqualError(t, err, `package "pkg": conflicts to resolve: debian/removed (changed by us, removed by Debian, kept ours), debian/rules (has conflict markers)`)
	require.Equal(t, "#!/usr/bin/make -f\n<<<<<<< ours\none, ours\n=======\none, Debian\n>>>>>>> Debian 1.0-2\ntwo\nthree\nfour\nfive\nsix\nseven\n", readFile(t, a.src("debian/rules")))
	require.Equal(t, "y\n", readFile(t, a.src("debian/removed")))
	require.Equal(t, "new\n", readFile(t, a.src("debian/new")))
	require.Equal(t, changelog("1.0-2"), readFile(t, a.src("debian/changelog")))
	require.Contains(t, readFile(t, a.maintainer.sourcesPath("pkg")), "pkg_1.0-2.debian.tar.xz")
	require.NoError(t, a.importPkg(t), "the version is there now, only the markers are left")
}

func TestImport_Downgrade(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.addQuilt(t, "1.0-2", nil)
	require.NoError(t, a.importPkg(t))

	a.sources = nil
	a.addQuilt(t, "1.0-1", nil)
	require.NoError(t, a.importPkg(t))
	require.Equal(t, changelog("1.0-2"), readFile(t, a.src("debian/changelog")), "an older version needs to be asked for")
	require.NoError(t, a.maintainer.Import(testCtx(t), []string{"pkg"}, "", "", "1.0-1"))
	require.Equal(t, changelog("1.0-1"), readFile(t, a.src("debian/changelog")))
}

func TestImport_Native(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	files := map[string]string{
		"src/main.c":      "main\n",
		"Docs/readme":     "variant\n",
		"docs/readme":     "kept\n",
		"docs/README":     "variant of the file\n",
		"empty/":          "",
		"full/":           "",
		"full/file":       "",
		"nested/empty/":   "",
		"sub/.git/config": "x",
	}
	for name, content := range packaging("5", nil) {
		files[name] = content
	}
	inRoot := make(map[string]string)
	for name, content := range files {
		inRoot["pkg-5/"+name] = content
	}
	archive := tarred(t, inRoot,
		&tar.Header{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "a commit"}},
		&tar.Header{Name: "pkg-5/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "pkg-5/tests/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "pkg-5/tests/fifo", Typeflag: tar.TypeFifo, Mode: 0o644},
		&tar.Header{Name: "pkg-5/tests/fifo-link", Typeflag: tar.TypeLink, Linkname: "pkg-5/tests/fifo"},
	)
	a.addSource("pkg", "5", "3.0 (native)", map[string]string{"pkg_5.tar.xz": xzCompressed(t, archive), "pkg_5.dsc": "x"})
	a.publish(t)
	require.NoError(t, a.importPkg(t))

	got, err := readTree(a.src(""))
	require.NoError(t, err)
	require.Equal(t, tree{
		"debian/changelog": {mode: modeFile, content: changelog("5")},
		"debian/control":   {mode: modeFile, content: files["debian/control"]},
		"debian/rules":     {mode: modeExecutable, content: files["debian/rules"]},
		"docs/readme":      {mode: modeFile, content: "kept\n"},
		"full/file":        {mode: modeFile},
		"src/main.c":       {mode: modeFile, content: "main\n"},
	}, got)
	require.NoDirExists(t, a.src("tests"))
	require.NotContains(t, readFile(t, a.maintainer.sourcesPath("pkg")), "sources:")

	_, leftOut, err := readTar(strings.NewReader(archive), true)
	require.NoError(t, err)
	require.Equal(t, []string{
		"tests/fifo (special file)",
		"tests/fifo-link (link to a file that is left out)",
		"sub/.git/config (git cannot store it)",
		"Docs/readme (differs only in case from docs/readme)",
		"docs/README (differs only in case from docs/readme)",
		"empty (empty directory)",
		"nested/empty (empty directory)",
		"tests (empty directory)",
	}, leftOut)
}

func TestImport_Bzip2(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	archive, err := base64.StdEncoding.DecodeString(bzip2Archive)
	require.NoError(t, err)
	a.addSource("pkg", "1-1", "3.0 (quilt)", map[string]string{"pkg_1-1.debian.tar.bz2": string(archive)})
	a.publish(t)
	require.NoError(t, a.importPkg(t))
	require.Equal(t, "Source: bz2\n", readFile(t, a.src("debian/control")))
}

//nolint:paralleltest,tparallel // silenceStderr mutates os.Stderr
func TestImport_InvalidPackages(t *testing.T) {
	silenceStderr(t)
	for name, test := range map[string]struct {
		format string
		files  map[string]string
		err    string
	}{
		"unknown format":      {format: "3.0 (git)", files: map[string]string{"pkg_1.git": "x"}, err: `unsupported source format "3.0 (git)"`},
		"no packaging":        {format: "3.0 (quilt)", files: map[string]string{"pkg_1.orig.tar.gz": "x"}, err: "missing packaging"},
		"two packagings":      {format: "3.0 (quilt)", files: map[string]string{"a.debian.tar.xz": "x", "b.debian.tar.xz": "y"}, err: `both "a.debian.tar.xz" and "b.debian.tar.xz" are the packaging`},
		"unknown compression": {format: "3.0 (native)", files: map[string]string{"pkg_1.tar.lz": "x"}, err: `unrecognized compression for "pkg_1.tar.lz"`},
		"no xz file":          {format: "3.0 (native)", files: map[string]string{"pkg_1.tar.xz": "x"}, err: `cannot unpack "pkg_1.tar.xz"`},
		"no gz file":          {format: "3.0 (native)", files: map[string]string{"pkg_1.tar.gz": "x"}, err: "cannot decompress"},
		"no tar file":         {format: "3.0 (native)", files: map[string]string{"pkg_1.tar.gz": gzipped(t, strings.Repeat("x", 1024))}, err: "cannot read archive"},
		"path outside":        {format: "3.0 (native)", files: map[string]string{"pkg_1.tar.gz": gzipped(t, tarred(t, map[string]string{"a/../../b": "x"}))}, err: `invalid path "a/../../b"`},
		"no diff":             {format: "1.0", files: map[string]string{"pkg_1.diff.gz": gzipped(t, "x\n")}, err: `invalid line "x\n" in diff`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newFakeArchive(t)
			a.addSource("pkg", "1", test.format, test.files)
			a.publish(t)
			require.ErrorContains(t, a.importPkg(t), test.err)
			require.NoDirExists(t, filepath.Join(a.maintainer.packages, "pkg"))
		})
	}
}

func TestImport_InvalidDefinitions(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(t *testing.T, a *fakeArchive)
		err    string
	}{
		"kernel": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				writeFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml"), "pkg_type: debian-kernel\n")
			},
			err: "packages with pkg_type debian-kernel have to be updated by hand",
		},
		"no build.yml": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(a.maintainer.packages, "pkg/build.yml")))
			},
			err: "cannot read build.yml",
		},
		"invalid build.yml": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				writeFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml"), "1")
			},
			err: "cannot parse build.yml",
		},
		"invalid changelog": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				writeFile(t, a.src("debian/changelog"), "x")
			},
			err: "cannot parse changelog",
		},
		"invalid version": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				writeFile(t, a.src("debian/changelog"), changelog("x:1"))
			},
			err: `invalid version "x:1"`,
		},
		"no sources.yml": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				require.NoError(t, os.Remove(a.maintainer.sourcesPath("pkg")))
			},
			err: "cannot read file",
		},
		"old packaging is not pinned": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				writeFile(t, a.maintainer.sourcesPath("pkg"), "sources: []\n")
			},
			err: "missing packaging in",
		},
		"old packaging has another hash": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				url := a.server.add("/changed", "changed")
				writeFile(t, a.maintainer.sourcesPath("pkg"), "packaging:\n  name: x.debian.tar.xz\n  hash: "+sha256Of("x")+"\n  urls: [\""+url+"\"]\n")
			},
			err: "invalid hash: expected " + sha256Of("x"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newFakeArchive(t)
			a.addQuilt(t, "1.0-1", nil)
			require.NoError(t, a.importPkg(t))
			a.addQuilt(t, "1.0-2", nil)
			test.change(t, a)
			before, err := readTree(a.src(""))
			require.NoError(t, err)
			require.ErrorContains(t, a.importPkg(t), test.err)
			after, err := readTree(a.src(""))
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestImport_InvalidArguments(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.addQuilt(t, "1.0-1", nil)
	require.ErrorContains(t, a.maintainer.Import(testCtx(t), []string{"../pkg"}, "", "", ""), "invalid name of a source package")
	require.ErrorContains(t, a.maintainer.Import(testCtx(t), []string{"pkg", "other"}, "", "", "1.0-1"), "a version needs exactly one package")
	require.ErrorContains(t, a.maintainer.Import(testCtx(t), []string{"pkg", "other"}, "", "", ""), `no source package "other" in suite "testing"`)
	require.ErrorContains(t, a.maintainer.Import(testCtx(t), []string{"pkg"}, "", "", "1.0-7"), `no source package "pkg 1.0-7" in suite "testing"`)
	require.NoDirExists(t, filepath.Join(a.maintainer.packages, "pkg"))
}
