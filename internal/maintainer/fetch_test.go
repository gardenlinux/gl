package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type fetchFixture struct {
	maintainer *Maintainer
	server     *fakeServer
	source     string
	common     testTool
	native     testTool
	foreign    testTool
}

// newFetchFixture defines two packages and the tools of the rootfs. Both packages share a tool, and one tool is for another architecture.
func newFetchFixture(t *testing.T) *fetchFixture {
	t.Helper()
	server := newFakeServer(t)
	f := &fetchFixture{
		maintainer: newTestMaintainer(t, server),
		server:     server,
		source:     "the source archive",
		common:     newTestTool(t, "zz-common", "all", ""),
		native:     newTestTool(t, "native", "arm64", ""),
		foreign:    newTestTool(t, "native", "amd64", ""),
	}
	urls := make(map[string]string)
	for _, tool := range []testTool{f.common, f.native, f.foreign} {
		urls[tool.arch] = server.add("/archive/debian/"+testSnapshot+"/"+tool.poolPath(), tool.content)
	}
	sourceURL := server.add("/archive/debian/"+testSnapshot+"/pool/main/a/a_1.orig.tar.xz", f.source)

	pkgs := f.maintainer.packages
	writeFile(t, filepath.Join(pkgs, "aa/sources.yml"), "sources:\n  - name: \"a_1.orig.tar.xz\"\n    hash: \""+sha256Of(f.source)+"\"\n    urls:\n      - \""+sourceURL+"\"\npackaging:\n  name: \"a_1-1.debian.tar.xz\"\n  hash: \""+sha256Of("never fetched")+"\"\n  urls:\n    - \""+server.url+"/never_fetched\"\n")
	writeFile(t, filepath.Join(pkgs, "aa/build_tools.yml"), "tools:\n"+f.common.listEntry(urls["all"])+f.native.listEntry(urls["arm64"])+f.foreign.listEntry(urls["amd64"]))
	writeFile(t, filepath.Join(pkgs, "aa/build_deps.yml"), "arm64: "+sha256Of(f.native.stanza()+"\n"+f.common.stanza())+"\n")
	writeFile(t, filepath.Join(pkgs, "bb/build_tools.yml"), "tools:\n"+f.common.listEntry(urls["all"]))
	writeFile(t, filepath.Join(pkgs, "bb/build_deps.yml"), "arm64: "+sha256Of(f.common.stanza())+"\n")
	writeFile(t, filepath.Join(filepath.Dir(f.maintainer.rootfsDeps), "rootfs_tools.yml"), "tools:\n"+f.native.listEntry(urls["arm64"]))
	writeFile(t, f.maintainer.rootfsDeps, "arm64: "+sha256Of(f.native.stanza())+"\n")

	return f
}

func TestFetch_Everything(t *testing.T) {
	t.Parallel()
	f := newFetchFixture(t)
	require.NoError(t, f.maintainer.Fetch(testCtx(t), nil, []string{"arm64"}))

	for _, content := range []string{
		f.source, f.common.content, f.native.content,
		f.native.stanza() + "\n" + f.common.stanza(), f.common.stanza(), f.native.stanza(),
	} {
		requirePinned(t, f.maintainer.store, sha256Of(content))
	}
	requireAbsent(t, f.maintainer.store, sha256Of(f.foreign.content))
	require.Len(t, f.server.popRequests(), 3, "every file is downloaded once")

	require.NoError(t, f.maintainer.Fetch(testCtx(t), nil, []string{"arm64"}))
	require.Empty(t, f.server.popRequests(), "the second time, there is nothing to download")
}

func TestFetch_OnePackage(t *testing.T) {
	t.Parallel()
	f := newFetchFixture(t)
	require.NoError(t, f.maintainer.Fetch(testCtx(t), []string{"bb"}, []string{"arm64"}))
	require.Len(t, f.server.popRequests(), 1)
	requirePinned(t, f.maintainer.store, sha256Of(f.common.stanza()))
	requireAbsent(t, f.maintainer.store, sha256Of(f.native.content))
}

func TestFetch_WrongContent(t *testing.T) {
	t.Parallel()
	f := newFetchFixture(t)
	f.server.add("/archive/debian/"+testSnapshot+"/pool/main/a/a_1.orig.tar.xz", "something else")
	err := f.maintainer.Fetch(testCtx(t), nil, []string{"arm64"})
	require.ErrorContains(t, err, "1 of 3 tasks failed")
	requireAbsent(t, f.maintainer.store, sha256Of(f.source))
	requireAbsent(t, f.maintainer.store, sha256Of("something else"))
	requirePinned(t, f.maintainer.store, sha256Of(f.common.content))
	requireAbsent(t, f.maintainer.store, sha256Of(f.common.stanza()))
}

func TestFetch_WrongIndex(t *testing.T) {
	t.Parallel()
	f := newFetchFixture(t)
	writeFile(t, filepath.Join(f.maintainer.packages, "bb/build_deps.yml"), "arm64: "+sha256Of("another index")+"\n")
	err := f.maintainer.Fetch(testCtx(t), []string{"bb"}, []string{"arm64"})
	require.ErrorContains(t, err, `cannot create index of the tools of "bb": invalid hash: expected `+sha256Of("another index")+", got "+sha256Of(f.common.stanza()))
	requireAbsent(t, f.maintainer.store, sha256Of(f.common.stanza()))
}

//nolint:paralleltest,tparallel // silenceStderr mutates os.Stderr
func TestFetch_InvalidDefinitions(t *testing.T) {
	silenceStderr(t)
	for name, test := range map[string]struct {
		names  []string
		arches []string
		change func(t *testing.T, f *fetchFixture)
		err    string
	}{
		"path instead of a name": {
			names: []string{"pkgs/aa"},
			err:   `invalid name of a source package: "pkgs/aa"`,
		},
		"unknown package": {
			names: []string{"unknown"},
			err:   `cannot get tools of "unknown"`,
		},
		"unknown arch": {
			arches: []string{"amd64"},
			err:    `has no entry for arch "amd64"`,
		},
		"invalid sources": {
			change: func(t *testing.T, f *fetchFixture) {
				t.Helper()
				writeFile(t, f.maintainer.sourcesPath("aa"), "sources: 1\n")
			},
			err: `cannot get sources of "aa": cannot parse`,
		},
		"no hash of the index": {
			change: func(t *testing.T, f *fetchFixture) {
				t.Helper()
				require.NoError(t, os.Remove(f.maintainer.rootfsDeps))
			},
			err: `cannot get tools of "rootfs": cannot read file`,
		},
		"no packages": {
			change: func(t *testing.T, f *fetchFixture) {
				t.Helper()
				require.NoError(t, os.RemoveAll(f.maintainer.packages))
			},
			err: "cannot read packages directory",
		},
		"tool without urls": {
			names: []string{"bb"},
			change: func(t *testing.T, f *fetchFixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.maintainer.packages, "bb/build_tools.yml"), "tools:\n  - name: t\n    files:\n      - arch: all\n        sha256: "+sha256Of("x")+"\n")
			},
			err: "1 of 1 tasks failed",
		},
		"tool that is not from a pool": {
			names: []string{"bb"},
			change: func(t *testing.T, f *fetchFixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.maintainer.packages, "bb/build_tools.yml"), "tools:\n"+f.common.listEntry(f.server.add("/x.deb", f.common.content)))
			},
			err: `invalid tool "zz-common": no pool directory in`,
		},
		"tool that is no package": {
			names: []string{"bb"},
			change: func(t *testing.T, f *fetchFixture) {
				t.Helper()
				tool := testTool{name: "t", arch: "all", content: "not a package"}
				writeFile(t, filepath.Join(f.maintainer.packages, "bb/build_tools.yml"), "tools:\n"+tool.listEntry(f.server.add("/pool/x.deb", tool.content)))
			},
			err: "cannot read packages: 1 of 1 tasks failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFetchFixture(t)
			if test.change != nil {
				test.change(t, f)
			}
			arches := test.arches
			if arches == nil {
				arches = []string{"arm64"}
			}
			require.ErrorContains(t, f.maintainer.Fetch(testCtx(t), test.names, arches), test.err)
		})
	}
}
