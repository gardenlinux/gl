package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// newLockFixture publishes the tools that every build needs, some more, and defines a package that build-depends on them.
func newLockFixture(t *testing.T) (*fakeArchive, map[string]testTool) {
	t.Helper()
	a := newFakeArchive(t)
	tools := make(map[string]testTool)
	for _, tool := range []testTool{
		newTestTool(t, "build-essential", "arm64", "Depends: zlib-dev | other\n"),
		newTestTool(t, "debconf", "all", ""),
		newTestTool(t, "essential", "arm64", "Essential: yes\n"),
		newTestTool(t, "fakeroot", "arm64", ""),
		newTestTool(t, "other", "all", ""),
		newTestTool(t, "unused", "all", ""),
		newTestTool(t, "with-docs", "all", ""),
		newTestTool(t, "with-tests", "all", ""),
		newTestTool(t, "zlib-dev", "arm64", ""),
	} {
		tools[tool.name] = tool
		a.addTool(tool, "arm64")
	}
	for _, name := range []string{"build-essential", "debconf", "essential", "fakeroot", "other", "with-docs"} {
		tool := tools[name]
		if tool.arch != "all" {
			tool = newTestTool(t, name, "amd64", map[string]string{"essential": "Essential: yes\n"}[name])
		}
		a.addTool(tool, "amd64")
		tools[name+":amd64"] = tool
	}
	a.publish(t)
	writeFile(t, filepath.Join(a.maintainer.packages, "pkg/build.yml"), "build_profiles: [nocheck]\ndepends: []\n")
	writeFile(t, a.src("debian/control"), "Source: pkg\nBuild-Depends: with-docs <!nodoc>, with-tests <!nocheck>\n\nPackage: pkg\nArchitecture: any\n")

	return a, tools
}

func TestLock(t *testing.T) {
	t.Parallel()
	a, tools := newLockFixture(t)
	require.NoError(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, []string{"arm64"}, "", ""))

	expectedList := "tools:\n"
	var stanzas []string
	for _, name := range []string{"build-essential", "debconf", "essential", "fakeroot", "with-docs", "zlib-dev"} {
		tool := tools[name]
		expectedList += tool.listEntry(a.server.url+"/archive/debian/"+testSnapshot+"/"+tool.poolPath()) +
			"            - " + a.server.url + "/file/" + sha1Of(tool.content) + "/" + filepath.Base(tool.poolPath()) + "\n"
		stanzas = append(stanzas, tool.stanza())
		requirePinned(t, a.maintainer.store, sha256Of(tool.content))
	}
	index := strings.Join(stanzas, "\n")
	toolsPath := filepath.Join(a.maintainer.packages, "pkg/build_tools.yml")
	require.Equal(t, expectedList, readFile(t, toolsPath))
	require.Equal(t, "arm64: "+sha256Of(index)+"\n", readFile(t, filepath.Join(a.maintainer.packages, "pkg/build_deps.yml")))
	requirePinned(t, a.maintainer.store, sha256Of(index))
	requireAbsent(t, a.maintainer.store, sha256Of(tools["unused"].content))

	a.server.popRequests()
	require.NoError(t, a.maintainer.Fetch(testCtx(t), []string{"pkg"}, []string{"arm64"}), "fetch calculates the same index")
	require.Empty(t, a.server.popRequests())
}

func TestLock_Rootfs(t *testing.T) {
	t.Parallel()
	a, tools := newLockFixture(t)
	require.NoError(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, true, []string{"arm64"}, "", ""))
	tool := tools["essential"]
	require.Equal(t, "tools:\n"+tool.listEntry(a.server.url+"/archive/debian/"+testSnapshot+"/"+tool.poolPath())+
		"            - "+a.server.url+"/file/"+sha1Of(tool.content)+"/essential_1.0-1_arm64.deb\n",
		readFile(t, filepath.Join(filepath.Dir(a.maintainer.rootfsDeps), "rootfs_tools.yml")))
	require.Equal(t, "arm64: "+sha256Of(tool.stanza())+"\n", readFile(t, a.maintainer.rootfsDeps))
	require.FileExists(t, filepath.Join(a.maintainer.packages, "pkg/build_tools.yml"))
	require.NoError(t, a.maintainer.Fetch(testCtx(t), nil, []string{"arm64"}))

	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), nil, false, []string{"arm64"}, "", ""), "nothing to lock")
	a.maintainer.rootfsDeps = ""
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), nil, true, []string{"arm64"}, "", ""), "missing rootfs_deps in the configuration")
}

func TestLock_SeveralArches(t *testing.T) {
	t.Parallel()
	a, tools := newLockFixture(t)
	require.NoError(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, []string{"arm64", "amd64"}, "testing", testSnapshot))

	list := readFile(t, filepath.Join(a.maintainer.packages, "pkg/build_tools.yml"))
	require.Equal(t, 1, strings.Count(list, "name: debconf\n"))
	require.Equal(t, 1, strings.Count(list, sha256Of(tools["debconf"].content)), "a tool for all architectures is listed once")
	require.Equal(t, 1, strings.Count(list, "name: fakeroot\n"))
	require.Contains(t, list, sha256Of(tools["fakeroot"].content))
	require.Contains(t, list, sha256Of(tools["fakeroot:amd64"].content))
	require.NoError(t, a.maintainer.Fetch(testCtx(t), []string{"pkg"}, []string{"amd64", "arm64"}))
}

func TestLock_Errors(t *testing.T) {
	t.Parallel()
	a, _ := newLockFixture(t)
	arm64 := []string{"arm64"}
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"P"}, false, arm64, "", ""), "invalid name of a source package")
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, arm64, "unknown", ""), "404 Not Found")
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, []string{"riscv64"}, "", ""), `no "main/binary-riscv64/Packages.xz" in suite "testing"`)
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"unknown"}, false, arm64, "", ""), `cannot resolve tools of "unknown" for arm64: cannot read file`)

	writeFile(t, a.src("debian/control"), "Source: pkg\nBuild-Depends: not-there\n\nPackage: pkg\nArchitecture: any\n")
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, arm64, "", ""), "not-there not in index")

	writeFile(t, a.src("debian/control"), "Source: pkg\nBuild-Depends: other\n\nPackage: pkg\nArchitecture: any\n")
	toolsPath := filepath.Join(a.maintainer.packages, "pkg/build_tools.yml")
	require.NoError(t, os.Mkdir(toolsPath, 0o755))
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, arm64, "", ""), `cannot lock tools of "pkg": cannot write file`)

	a.server.files = nil
	a.maintainer.store = newStore(t)
	require.ErrorContains(t, a.maintainer.Lock(testCtx(t), []string{"pkg"}, false, arm64, "", ""), "404 Not Found")
}
