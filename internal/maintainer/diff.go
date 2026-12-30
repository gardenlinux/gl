package maintainer

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	seriesPath       = "debian/patches/series"
	sourceFormatPath = "debian/source/format"
	convertedPatch   = "debian.patch"
)

func isDiff(name string) bool {
	return strings.HasSuffix(name, ".diff.gz")
}

func readDiff(r io.Reader) (tree, error) {
	hunkRegex, err := regexp.Compile(`^@@ -\d+(?:,(\d+))? \+\d+(?:,(\d+))? @@`)
	if err != nil {
		return nil, fmt.Errorf("cannot compile hunk regex: %w", err)
	}

	files := make(tree)
	var patch, content strings.Builder
	var name string
	var numOldLines, numNewLines int
	addFile := func() {
		if strings.HasPrefix(name, "debian/") {
			files[name] = treeFile{
				mode:    modeFile,
				content: content.String(),
			}
		}
		content.Reset()
	}

	br := bufio.NewReader(r)
	for {
		var line string
		line, err = br.ReadString('\n')
		if errors.Is(err, io.EOF) && line == "" {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("cannot read diff: %w", err)
		}

		inPackaging := strings.HasPrefix(name, "debian/")
		switch {
		case strings.HasPrefix(line, `\`):
			if inPackaging {
				text := strings.TrimSuffix(content.String(), "\n")
				content.Reset()
				_, _ = content.WriteString(text)
			} else {
				_, _ = patch.WriteString(line)
			}

		case numOldLines > 0 || numNewLines > 0:
			if line[0] != '+' {
				numOldLines--
			}
			if line[0] != '-' {
				numNewLines--
			}
			if inPackaging {
				_, _ = content.WriteString(line[1:])
			} else {
				_, _ = patch.WriteString(line)
			}

		case strings.HasPrefix(line, "--- "):

		case strings.HasPrefix(line, "+++ "):
			addFile()
			fullPath, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "+++ ")), "\t")
			if !filepath.IsLocal(fullPath) {
				return nil, fmt.Errorf("invalid path %q in diff", fullPath)
			}
			_, name, _ = strings.Cut(path.Clean(fullPath), "/")
			if !strings.HasPrefix(name, "debian/") {
				_, _ = fmt.Fprintf(&patch, "diff -Naur a/%s b/%s\n--- a/%s\n+++ b/%s\n", name, name, name, name)
			}

		default:
			match := hunkRegex.FindStringSubmatch(line)
			if match == nil {
				return nil, fmt.Errorf("invalid line %q in diff", line)
			}

			numOldLines, numNewLines = parseLineCount(match[1]), parseLineCount(match[2])
			if inPackaging && numOldLines > 0 {
				return nil, fmt.Errorf("%q is also in the source archive", name)
			}
			if !inPackaging {
				_, _ = patch.WriteString(line)
			}
		}
	}
	addFile()

	if patch.Len() > 0 {
		files["debian/patches/"+convertedPatch] = treeFile{
			mode:    modeFile,
			content: patch.String(),
		}
		files[seriesPath] = treeFile{
			mode:    modeFile,
			content: convertedPatch + "\n" + files[seriesPath].content,
		}
	}

	return files, nil
}

func parseLineCount(text string) int {
	n, err := strconv.Atoi(text)
	if err != nil {
		return 1
	}

	return n
}
