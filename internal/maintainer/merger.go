package maintainer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gardenlinux/gl/internal/cmd"
)

type merger struct {
	oldLabel string
	newLabel string

	conflicts []string
}

func (m *merger) mergeTrees(ctx context.Context, oldDebian, ours, newDebian tree) (tree, error) {
	allNames := make(map[string]struct{})
	for _, t := range []tree{oldDebian, ours, newDebian} {
		for name := range t {
			allNames[name] = struct{}{}
		}
	}

	merged := make(tree)
	for _, name := range slices.Sorted(maps.Keys(allNames)) {
		file, err := m.mergeFile(ctx, name, oldDebian[name], ours[name], newDebian[name])
		if err != nil {
			return nil, fmt.Errorf("cannot merge %q: %w", name, err)
		}
		if file != (treeFile{}) {
			merged[name] = file
		}
	}

	return merged, nil
}

func (m *merger) mergeFile(ctx context.Context, name string, oldDebian, ours, newDebian treeFile) (treeFile, error) {
	missing := treeFile{}

	switch {
	case ours == oldDebian, ours == newDebian:
		return newDebian, nil

	case newDebian == oldDebian:
		return ours, nil

	case name == seriesPath:
		content := mergeSeries(oldDebian.content, ours.content, newDebian.content)
		if content == "" {
			return missing, nil
		}

		return treeFile{
			mode:    modeFile,
			content: content,
		}, nil

	case newDebian == missing:
		m.addConflict(name, "changed by us, removed by Debian, kept ours")

		return ours, nil

	case ours == missing:
		m.addConflict(name, "removed by us, changed by Debian, took Debian's")

		return newDebian, nil

	case ours.mode == fs.ModeSymlink || newDebian.mode == fs.ModeSymlink:
		m.addConflict(name, "link, kept ours")

		return ours, nil

	case strings.Contains(ours.content+newDebian.content, "\x00"):
		m.addConflict(name, "binary file, kept ours")

		return ours, nil
	}

	mode := ours.mode
	if ours.mode == oldDebian.mode {
		mode = newDebian.mode
	}

	content, hasConflicts, err := m.mergeLines(ctx, oldDebian.content, ours.content, newDebian.content)
	if err != nil {
		return missing, err
	}
	if hasConflicts {
		m.addConflict(name, "has conflict markers")
	}

	return treeFile{
		mode:    mode,
		content: content,
	}, nil
}

func mergeSeries(oldDebian, ours, newDebian string) string {
	oldLines := strings.Split(oldDebian, "\n")
	ourLines := strings.Split(ours, "\n")

	var merged []string
	for _, line := range strings.Split(newDebian, "\n") {
		removedByUs := slices.Contains(oldLines, line) && !slices.Contains(ourLines, line)
		if line != "" && !removedByUs {
			merged = append(merged, line+"\n")
		}
	}
	for _, line := range ourLines {
		if line != "" && !slices.Contains(oldLines, line) && !slices.Contains(merged, line+"\n") {
			merged = append(merged, line+"\n")
		}
	}

	return strings.Join(merged, "")
}

func (m *merger) addConflict(name, reason string) {
	m.conflicts = append(m.conflicts, fmt.Sprintf("%s (%s)", name, reason))
}

func (m *merger) mergeLines(ctx context.Context, oldDebian, ours, newDebian string) (string, bool, error) {
	dir, err := os.MkdirTemp("", "gl_merge_*")
	if err != nil {
		return "", false, fmt.Errorf("cannot create temporary directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(dir)
	}()

	for name, content := range map[string]string{
		"old":  oldDebian,
		"ours": ours,
		"new":  newDebian,
	} {
		err = os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
		if err != nil {
			return "", false, fmt.Errorf("cannot write temporary file: %w", err)
		}
	}

	var merged bytes.Buffer
	err = cmd.Exec(ctx, nil, &cmd.Opts{
		Dir:    dir,
		Stdout: &merged,
	}, "git", "merge-file", "--stdout", "-L", "ours", "-L", m.oldLabel, "-L", m.newLabel, "ours", "old", "new")
	exitErr, ok := errors.AsType[*cmd.ExitError](err)
	hasConflicts := ok && exitErr.ExitStatus > 0 && exitErr.ExitStatus < 128
	if err != nil && !hasConflicts {
		return "", false, fmt.Errorf("cannot merge lines: %w", err)
	}

	err = os.RemoveAll(dir)
	if err != nil {
		return "", false, fmt.Errorf("cannot remove temporary directory: %w", err)
	}

	return merged.String(), hasConflicts, nil
}
