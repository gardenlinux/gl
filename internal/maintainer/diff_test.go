package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
)

const packagingDiff = `--- pkg-1.orig/debian/changelog
+++ pkg-1/debian/changelog
@@ -0,0 +1,2 @@
+first
+--- not a header
--- pkg-1.orig/debian/source/format	2020-01-01 00:00:00.000000000 +0000
+++ pkg-1/debian/source/format	2020-01-01 00:00:00.000000000 +0000
@@ -0,0 +1 @@
+1.0
\ No newline at end of file
`

const upstreamDiff = `--- pkg-1.orig/a/b.c
+++ pkg-1/a/b.c
@@ -1,3 +1,2 @@ function
 context
--- removed
-removed
+added
@@ -9 +8 @@
-x
\ No newline at end of file
+y
\ No newline at end of file
`

func TestReadDiff(t *testing.T) {
	t.Parallel()
	files, err := readDiff(strings.NewReader(packagingDiff + upstreamDiff))
	require.NoError(t, err)
	require.Equal(t, tree{
		"debian/changelog":            {mode: modeFile, content: "first\n--- not a header\n"},
		"debian/source/format":        {mode: modeFile, content: "1.0"},
		"debian/patches/series":       {mode: modeFile, content: "debian.patch\n"},
		"debian/patches/debian.patch": {mode: modeFile, content: "diff -Naur a/a/b.c b/a/b.c\n" + strings.NewReplacer("pkg-1.orig/", "a/", "+++ pkg-1/", "+++ b/").Replace(upstreamDiff)},
	}, files)

	files, err = readDiff(strings.NewReader("--- a/debian/patches/series\n+++ b/debian/patches/series\n@@ -0,0 +1 @@\n+fix.patch\n" + upstreamDiff))
	require.NoError(t, err)
	require.Equal(t, "debian.patch\nfix.patch\n", files["debian/patches/series"].content)

	files, err = readDiff(strings.NewReader(packagingDiff))
	require.NoError(t, err)
	require.Len(t, files, 2, "without other changes there is no patch")
}

func TestReadDiff_Invalid(t *testing.T) {
	t.Parallel()
	for diff, expectedErr := range map[string]string{
		"--- a/debian/x\n+++ b/debian/x\n@@ -1 +1 @@\n-a\n+b\n": `"debian/x" is also in the source archive`,
		"--- a/../../x\n+++ b/../../x\n@@ -1 +1 @@\n-a\n+b\n":   `invalid path "b/../../x" in diff`,
		"--- a/x\n+++ b/x\nnothing\n":                           `invalid line "nothing\n" in diff`,
	} {
		_, err := readDiff(strings.NewReader(diff))
		require.ErrorContains(t, err, expectedErr)
	}
	_, err := readDiff(iotest.ErrReader(errors.New("broken")))
	require.ErrorContains(t, err, "cannot read diff: broken")
}

func TestImport_Format1(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	addVersion := func(version string) {
		diff := "--- a/debian/changelog\n+++ b/debian/changelog\n@@ -0,0 +1,5 @@\n+" + strings.ReplaceAll(strings.TrimSuffix(changelog(version), "\n"), "\n", "\n+") + "\n"
		diff += "--- a/debian/source/format\n+++ b/debian/source/format\n@@ -0,0 +1 @@\n+1.0\n" + upstreamDiff
		a.addSource("pkg", version, "1.0", map[string]string{"pkg_" + version + ".diff.gz": gzipped(t, diff), "pkg_1.orig.tar.gz": "the source"})
		a.publish(t)
	}
	addVersion("1-1")
	require.NoError(t, a.importPkg(t))
	require.Equal(t, "debian.patch\n", readFile(t, a.src(seriesPath)))
	require.Equal(t, "3.0 (quilt)\n", readFile(t, a.src(sourceFormatPath)), "in the old format, nobody would apply the patch")

	writeFile(t, a.src(sourceFormatPath), "1.0\n")
	writeFile(t, a.src(seriesPath), "debian.patch\nours.patch\n")
	addVersion("1-2")
	require.NoError(t, a.importPkg(t))
	require.Equal(t, changelog("1-2"), readFile(t, a.src("debian/changelog")))
	require.Equal(t, "debian.patch\nours.patch\n", readFile(t, a.src(seriesPath)))
	require.Equal(t, "3.0 (quilt)\n", readFile(t, a.src(sourceFormatPath)))
}
