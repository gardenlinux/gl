package debian_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/debian"
)

type pkgSpec struct {
	name       string
	version    string
	depends    string
	preDepends string
	conflicts  string
	provides   string
	breaks     string
	essential  bool
	priority   string
	arch       string
}

func buildIndex(t *testing.T, specs []pkgSpec) *debian.Index {
	t.Helper()
	stanzas := make([]string, 0, len(specs))
	for _, s := range specs {
		arch := s.arch
		if arch == "" {
			arch = "amd64"
		}
		stanza := fmt.Sprintf(
			"Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: test\nDescription: test\nFilename: pool/%s.deb\nSize: 1\nSHA256: deadbeef\n",
			s.name,
			s.version,
			arch,
			s.name,
		)
		if s.depends != "" {
			stanza += fmt.Sprintf("Depends: %s\n", s.depends)
		}
		if s.preDepends != "" {
			stanza += fmt.Sprintf("Pre-Depends: %s\n", s.preDepends)
		}
		if s.conflicts != "" {
			stanza += fmt.Sprintf("Conflicts: %s\n", s.conflicts)
		}
		if s.provides != "" {
			stanza += fmt.Sprintf("Provides: %s\n", s.provides)
		}
		if s.breaks != "" {
			stanza += fmt.Sprintf("Breaks: %s\n", s.breaks)
		}
		if s.essential {
			stanza += "Essential: yes\n"
		}
		if s.priority != "" {
			stanza += fmt.Sprintf("Priority: %s\n", s.priority)
		}
		stanzas = append(stanzas, stanza)
	}
	idx, err := debian.LoadIndex(strings.NewReader(strings.Join(stanzas, "\n")))
	require.NoError(t, err)

	return idx
}

func amd64(t *testing.T, idx *debian.Index) *debian.Resolver {
	t.Helper()
	r, err := debian.NewResolver(idx, "amd64")
	require.NoError(t, err)

	return r
}

func pkgNames(result *debian.Index) []string {
	pkgs := result.AllPackages()
	names := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		names = append(names, p.Package())
	}
	slices.Sort(names)

	return names
}
