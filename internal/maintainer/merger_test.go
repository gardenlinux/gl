package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"io/fs"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMergeTrees(t *testing.T) {
	t.Parallel()
	missing := treeFile{}
	file := func(content string) treeFile {
		return treeFile{mode: modeFile, content: content}
	}
	executable := func(content string) treeFile {
		return treeFile{mode: modeExecutable, content: content}
	}
	link := func(target string) treeFile {
		return treeFile{mode: fs.ModeSymlink, content: target}
	}
	lines := "1\n2\n3\n4\n5\n6\n7\n8\n"
	for name, test := range map[string]struct {
		path      string
		oldDebian treeFile
		ours      treeFile
		newDebian treeFile
		want      treeFile
		conflict  string
	}{
		"nobody changed it":            {oldDebian: file("a"), ours: file("a"), newDebian: file("a"), want: file("a")},
		"changed by Debian":            {oldDebian: file("a"), ours: file("a"), newDebian: file("b"), want: file("b")},
		"changed by us":                {oldDebian: file("a"), ours: file("b"), newDebian: file("a"), want: file("b")},
		"same change":                  {oldDebian: file("a"), ours: file("b"), newDebian: file("b"), want: file("b")},
		"added by Debian":              {newDebian: file("a"), want: file("a")},
		"added by us":                  {ours: file("a"), want: file("a")},
		"added by both":                {ours: file("a"), newDebian: file("a"), want: file("a")},
		"removed by Debian":            {oldDebian: file("a"), ours: file("a"), want: missing},
		"removed by us":                {oldDebian: file("a"), newDebian: file("a"), want: missing},
		"removed by both":              {oldDebian: file("a"), want: missing},
		"empty file":                   {newDebian: file(""), want: file("")},
		"mode changed by us":           {oldDebian: file(lines), ours: executable(lines), newDebian: file("0\n" + lines), want: executable("0\n" + lines)},
		"mode changed by Debian":       {oldDebian: file(lines), ours: file("0\n" + lines), newDebian: executable(lines), want: executable("0\n" + lines)},
		"file became a link":           {oldDebian: file("a"), ours: file("a"), newDebian: link("b"), want: link("b")},
		"different lines":              {oldDebian: file(lines), ours: file("0\n" + lines), newDebian: file(lines + "9\n"), want: file("0\n" + lines + "9\n")},
		"same line":                    {oldDebian: file("a\n"), ours: file("b\n"), newDebian: file("c\n"), want: file("<<<<<<< ours\nb\n=======\nc\n>>>>>>> Debian 2\n"), conflict: "has conflict markers"},
		"added differently":            {ours: file("b\n"), newDebian: file("c\n"), want: file("<<<<<<< ours\nb\n=======\nc\n>>>>>>> Debian 2\n"), conflict: "has conflict markers"},
		"changed, removed by Debian":   {oldDebian: file("a"), ours: file("b"), want: file("b"), conflict: "changed by us, removed by Debian, kept ours"},
		"removed, changed by Debian":   {oldDebian: file("a"), newDebian: file("b"), want: file("b"), conflict: "removed by us, changed by Debian, took Debian's"},
		"different links":              {oldDebian: link("a"), ours: link("b"), newDebian: link("c"), want: link("b"), conflict: "link, kept ours"},
		"binary file":                  {oldDebian: file("\x00a"), ours: file("\x00b"), newDebian: file("\x00c"), want: file("\x00b"), conflict: "binary file, kept ours"},
		"series":                       {path: seriesPath, oldDebian: file("a\nb\n"), ours: file("a\nb\nours\n"), newDebian: file("b\nc\n"), want: file("b\nc\nours\n")},
		"series only ours":             {path: seriesPath, ours: file("ours\n"), newDebian: file("a\n"), want: file("a\nours\n")},
		"series without a new version": {path: seriesPath, oldDebian: file("a\n"), ours: file("a\nours\n"), want: file("ours\n")},
		"series without any patch":     {path: seriesPath, oldDebian: file("a\nb\n"), ours: file("b\n"), newDebian: file("a\n"), want: missing},
		"series with comments":         {path: seriesPath, oldDebian: file("# x\na\n"), ours: file("# x\na\n\n# why\nours"), newDebian: file("# x\na\nb"), want: file("# x\na\nb\n# why\nours\n")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := test.path
			if path == "" {
				path = "debian/x"
			}
			asTree := func(f treeFile) tree {
				if f == missing {
					return nil
				}

				return tree{path: f}
			}
			m := &merger{oldLabel: "Debian 1", newLabel: "Debian 2"}
			merged, err := m.mergeTrees(testCtx(t), asTree(test.oldDebian), asTree(test.ours), asTree(test.newDebian))
			require.NoError(t, err)
			if test.want == missing {
				require.Empty(t, merged)
			} else {
				require.Equal(t, tree{path: test.want}, merged)
			}
			if test.conflict == "" {
				require.Empty(t, m.conflicts)
			} else {
				require.Equal(t, []string{path + " (" + test.conflict + ")"}, m.conflicts)
			}
		})
	}
}

func TestTree_Replace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	old := tree{
		"dir/a":         {mode: modeFile, content: "a"},
		"dir/b/c":       {mode: modeFile, content: "c"},
		"was/a/dir":     {mode: modeFile, content: "x"},
		"file":          {mode: modeFile, content: "x"},
		"becomes/a/dir": {mode: fs.ModeSymlink, content: "../../file"},
		"script":        {mode: modeFile, content: "same"},
	}
	require.NoError(t, old.replace(dir, nil))
	writeFile(t, dir+"/dir/not ours", "stays")
	replacement := tree{
		"dir/a":           {mode: modeFile, content: "a"},
		"was/a":           {mode: fs.ModeSymlink, content: "../file"},
		"file/now/a/dir":  {mode: modeFile, content: "y"},
		"becomes/a/dir/x": {mode: modeFile, content: "z"},
		"script":          {mode: modeExecutable, content: "same"},
	}
	require.NoError(t, replacement.replace(dir, old))
	files, err := readTree(dir)
	require.NoError(t, err)
	replacement["dir/not ours"] = treeFile{mode: modeFile, content: "stays"}
	require.Equal(t, replacement, files)
	require.NoDirExists(t, dir+"/dir/b")

	require.EqualError(t, tree{"a/b/c": {mode: modeFile}, "a": {mode: modeFile}}.replace(dir, replacement), `cannot write "a/b/c": "a" is a file`)
	unchanged, err := readTree(dir)
	require.NoError(t, err)
	require.Equal(t, replacement, unchanged)
	require.ErrorContains(t, tree{}.replace(dir, tree{"gone": {mode: modeFile}}), "cannot remove file")
	require.ErrorContains(t, tree{"script/x": {mode: modeFile}}.replace(dir, nil), "cannot create directory")
	require.ErrorContains(t, tree{"dir": {mode: modeFile}}.replace(dir, nil), "cannot write file")
	_, err = readTree(dir + "/unknown")
	require.ErrorContains(t, err, "cannot read directory")
}

func TestMergeLines_GitFails(t *testing.T) {
	for script, expectedErr := range map[string]string{
		"":                              "executable file not found",
		"#!/bin/sh\nexit 255\n":         `"git" failed: exit status 255`,
		"#!/bin/sh\nkill -9 $$\n":       `"git" failed: exit status -1`,
		"#!/bin/sh\necho x; exit 129\n": `"git" failed: exit status 129`,
	} {
		dir := t.TempDir()
		if script != "" {
			writeFile(t, dir+"/git", script)
			require.NoError(t, os.Chmod(dir+"/git", 0o755))
		}
		t.Setenv("PATH", dir)
		_, err := new(merger).mergeTrees(testCtx(t), nil, tree{"a": {mode: modeFile, content: "1"}}, tree{"a": {mode: modeFile, content: "2"}})
		require.ErrorContains(t, err, `cannot merge "a": cannot merge lines: `)
		require.ErrorContains(t, err, expectedErr)
	}
}
