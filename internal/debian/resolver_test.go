package debian_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/debian"
)

// --- Resolver tests ---

func TestResolveSimpleLinearChain(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", depends: "b"},
		{name: "b", version: "2.0", depends: "c"},
		{name: "c", version: "3.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "a"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c"}, pkgNames(result))
}

func TestResolveVirtualPackages(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "mail-transport-agent"},
		{name: "postfix", version: "3.5", provides: "mail-transport-agent"},
		{name: "exim4", version: "4.94", provides: "mail-transport-agent"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)

	names := pkgNames(result)
	require.Contains(t, names, "app")
	hasPostfix := slices.Contains(names, "postfix")
	hasExim := slices.Contains(names, "exim4")
	require.True(t, hasPostfix || hasExim, "expected one provider, got %v", names)
	require.False(t, hasPostfix && hasExim, "expected exactly one provider, got both: %v", names)
}

func TestResolveConflicts(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "provider"},
		{name: "provider", version: "2.0", conflicts: "blocker"},
		{name: "blocker", version: "1.0"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "app"}}},
		{Alternatives: []debian.Alternative{{Name: "blocker"}}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "dependency resolution failed")
}

func TestResolveConflictsWithBacktracking(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "service"},
		{name: "needed-pkg", version: "1.0"},
		{name: "svc-a", version: "1.0", provides: "service", conflicts: "needed-pkg"},
		{name: "svc-b", version: "1.0", provides: "service"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "app"}}},
		{Alternatives: []debian.Alternative{{Name: "needed-pkg"}}},
	})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "app")
	require.Contains(t, names, "needed-pkg")
	require.Contains(t, names, "svc-b")
	require.NotContains(t, names, "svc-a")
}

func TestResolveAlternatives(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "opt-a | opt-b"},
		{name: "opt-a", version: "1.0"},
		{name: "opt-b", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "app")
	require.True(t, slices.Contains(names, "opt-a") || slices.Contains(names, "opt-b"))
}

func TestResolveAlternativeFirstExcluded(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "blocker, opt-a | opt-b"},
		{name: "blocker", version: "1.0", conflicts: "opt-a"},
		{name: "opt-a", version: "1.0"},
		{name: "opt-b", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "app")
	require.Contains(t, names, "blocker")
	require.Contains(t, names, "opt-b")
	require.NotContains(t, names, "opt-a")
}

func TestResolveVersionConstraints(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib (>= 2.0)"},
		{name: "lib", version: "2.5"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app", "lib"}, pkgNames(result))
}

func TestResolveVersionConstraintUnsatisfied(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib (>= 3.0)"},
		{name: "lib", version: "2.5"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "lib")
}

func TestResolveCircularDeps(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", depends: "b"},
		{name: "b", version: "1.0", depends: "a"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "a"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b"}, pkgNames(result))
}

func TestResolveUnsatisfiableWithClearError(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "nonexistent"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.Error(t, err)

	msg := err.Error()
	require.Contains(t, msg, "nonexistent")
	require.Contains(t, msg, "not in index")
}

func TestResolveRootVersionConstraint(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "lib", version: "1.5"},
	})
	r := amd64(t, idx)

	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "lib", VersionOp: ">=", Version: "1.0"}}}})
	require.NoError(t, err)
	require.Contains(t, pkgNames(result), "lib")

	_, err = r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "lib", VersionOp: ">=", Version: "2.0"}}}})
	require.Error(t, err)
}

func TestResolveRequirementVersionFieldsInconsistent(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "lib", version: "1.0"},
	})
	r := amd64(t, idx)

	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "lib", VersionOp: ">="}}}})
	require.Error(t, err)

	_, err = r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "lib", Version: "1.0"}}}})
	require.Error(t, err)
}

func TestResolveRequirementEmptyAlternatives(t *testing.T) {
	t.Parallel()
	// A Requirement with no Alternatives is a malformed clause (empty
	// disjunction); the validator pass in Resolve must reject it before
	// any solver work.
	idx := buildIndex(t, []pkgSpec{
		{name: "lib", version: "1.0"},
	})
	r := amd64(t, idx)

	_, err := r.Resolve([]debian.Requirement{{}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Alternatives must not be empty")
}

func TestResolveRequirementAlternativeEmptyName(t *testing.T) {
	t.Parallel()
	// An Alternative with no Name is malformed; the validator pass in Resolve
	// must reject it. Locks the per-Alternative Name check.
	idx := buildIndex(t, []pkgSpec{
		{name: "lib", version: "1.0"},
	})
	r := amd64(t, idx)

	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{}}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "Name must not be empty")
}

func TestResolvePreDepends(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", preDepends: "prereq"},
		{name: "prereq", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app", "prereq"}, pkgNames(result))
}

func TestResolveLargerRealisticScenario(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "bash", version: "5.2-2", depends: "libc6 (>= 2.36), libtinfo6 (>= 6.3)"},
		{name: "coreutils", version: "9.1-1", depends: "libc6 (>= 2.36), libselinux1 (>= 3.1)"},
		{name: "libc6", version: "2.37-1", preDepends: "libgcc-s1"},
		{name: "libgcc-s1", version: "13.2-1", depends: "libc6 (>= 2.35)"},
		{name: "libtinfo6", version: "6.4-1", depends: "libc6 (>= 2.36)"},
		{name: "libselinux1", version: "3.4-1", depends: "libc6 (>= 2.36), libpcre2-8-0 (>= 10.22)"},
		{name: "libpcre2-8-0", version: "10.42-1", depends: "libc6 (>= 2.36)"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "bash"}}},
		{Alternatives: []debian.Alternative{{Name: "coreutils"}}},
	})
	require.NoError(t, err)
	require.ElementsMatch(t,
		[]string{"bash", "coreutils", "libc6", "libgcc-s1", "libtinfo6", "libselinux1", "libpcre2-8-0"},
		pkgNames(result))
}

func TestResolveMissingRootPackage(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "existing", version: "1.0"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "nonexistent"}}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "nonexistent")
}

func TestResolveEmptyRoots(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve(nil)
	require.NoError(t, err)
	require.Empty(t, result.AllPackages())
}

func TestResolveProvideWithVersion(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "libfoo (>= 2.0)"},
		{name: "libfoo3", version: "3.0", provides: "libfoo (= 3.0)"},
		{name: "libfoo1", version: "1.0", provides: "libfoo (= 1.0)"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "app")
	require.Contains(t, names, "libfoo3")
	require.NotContains(t, names, "libfoo1")
}

func TestResolveMultipleRoots(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", depends: "shared"},
		{name: "b", version: "1.0", depends: "shared"},
		{name: "shared", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "a"}}},
		{Alternatives: []debian.Alternative{{Name: "b"}}},
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "shared"}, pkgNames(result))
}

func TestResolveConflictBothNeeded(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", conflicts: "b"},
		{name: "b", version: "1.0", conflicts: "a"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "a"}}},
		{Alternatives: []debian.Alternative{{Name: "b"}}},
	})
	require.Error(t, err)
}

func TestResolveVirtualWithVersionConstraint(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "libfoo-old", version: "1.0", provides: "libfoo-dev (= 1.0)"},
		{name: "libfoo-new", version: "2.0", provides: "libfoo-dev (= 2.0)"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{
		Name:      "libfoo-dev",
		VersionOp: ">=",
		Version:   "2.0",
	}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "libfoo-new")
	require.NotContains(t, names, "libfoo-old")
}

func TestResolveSinglePackageNoDeps(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "standalone", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "standalone"}}}})
	require.NoError(t, err)
	require.Equal(t, []string{"standalone"}, pkgNames(result))
}

func TestResolveStrictVersionOperators(t *testing.T) {
	t.Parallel()
	cases := []struct {
		op      string
		version string
		wantErr bool
	}{
		{">=", "1.0", false},
		{">=", "2.0", false},
		{">=", "3.0", true},
		{">>", "1.0", false},
		{">>", "2.0", true},
		{"=", "2.0", false},
		{"=", "1.0", true},
		{"<=", "3.0", false},
		{"<=", "2.0", false},
		{"<=", "1.0", true},
		{"<<", "3.0", false},
		{"<<", "2.0", true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s_%s", tc.op, tc.version), func(t *testing.T) {
			t.Parallel()
			idx := buildIndex(t, []pkgSpec{
				{name: "app", version: "1.0", depends: fmt.Sprintf("lib (%s %s)", tc.op, tc.version)},
				{name: "lib", version: "2.0"},
			})
			r := amd64(t, idx)
			_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
			if tc.wantErr {
				require.Error(t, err)

				return
			}
			require.NoError(t, err)
		})
	}
}

func TestResolveDeepDependencyChain(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", depends: "b"},
		{name: "b", version: "1.0", depends: "c"},
		{name: "c", version: "1.0", depends: "d"},
		{name: "d", version: "1.0", depends: "e"},
		{name: "e", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "a"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c", "d", "e"}, pkgNames(result))
}

func TestResolveDiamondDependency(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", depends: "b, c"},
		{name: "b", version: "1.0", depends: "d"},
		{name: "c", version: "1.0", depends: "d"},
		{name: "d", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "a"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c", "d"}, pkgNames(result))
}

func TestResolveBreaksFieldNotEnforced(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "new-lib", version: "2.0"},
		{name: "old-app", version: "1.0", depends: "new-lib", breaks: "new-lib (>= 1.0)"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "old-app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"new-lib", "old-app"}, pkgNames(result))
}

func TestResolveVirtualNoCandidates(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "unrelated", version: "1.0"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "missing-virtual"}}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing-virtual")
	require.Contains(t, err.Error(), "not in index")
}

func TestResolveSelfConflictIgnored(t *testing.T) {
	t.Parallel()
	// A package listing itself in Conflicts (e.g. via a virtual it provides) must
	// not exclude itself when selected.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", provides: "x", conflicts: "x"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app"}, pkgNames(result))
}

func TestResolveProviderUnsatisfiedVersionExplains(t *testing.T) {
	t.Parallel()
	// Depends on libfoo (>= 5.0) but only versioned providers below that exist.
	// Triggers the "is virtual, providers [...] don't satisfy constraint" branch.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "libfoo (>= 5.0)"},
		{name: "libfoo3", version: "3.0", provides: "libfoo (= 3.0)"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "libfoo")
}

func TestResolveBacktrackExhaustsDecision(t *testing.T) {
	t.Parallel()
	// Virtual with two providers, both of which conflict with a required package.
	// Decision exhausts and backtrack pops it.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "service"},
		{name: "needed", version: "1.0"},
		{name: "svc-a", version: "1.0", provides: "service", conflicts: "needed"},
		{name: "svc-b", version: "1.0", provides: "service", conflicts: "needed"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "app"}}},
		{Alternatives: []debian.Alternative{{Name: "needed"}}},
	})
	require.Error(t, err)
}

func TestResolveBacktrackNestedDecisionsRender(t *testing.T) {
	t.Parallel()
	// Two-level decision nesting: app's clause opens decision A, A's chosen
	// candidate has its own clause that opens decision B. B exhausts, A
	// backtracks to its next candidate, which also opens a (separate) decision
	// that exhausts. Exercises buildError's tree assembly via parent/parentChoice
	// links, plus Error() rendering with depth-aware indentation.
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "lib-a", version: "1.0", depends: "dep-a-1 | dep-a-2"},
		pkgSpec{name: "lib-b", version: "1.0", depends: "dep-b-1 | dep-b-2"},
		pkgSpec{name: "needed", version: "1.0"},
		pkgSpec{name: "dep-a-1", version: "1.0", conflicts: "needed"},
		pkgSpec{name: "dep-a-2", version: "1.0", conflicts: "needed"},
		pkgSpec{name: "dep-b-1", version: "1.0", conflicts: "needed"},
		pkgSpec{name: "dep-b-2", version: "1.0", conflicts: "needed"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: lib-a | lib-b, needed
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
	msg := err.Error()
	// Outer decision (lib-a | lib-b) is rendered as the top selection.
	require.Contains(t, msg, "lib-a | lib-b")
	require.Contains(t, msg, "tried lib-a")
	require.Contains(t, msg, "tried lib-b")
	// Inner decisions (dep-?-1 | dep-?-2) appear as nested chain steps under
	// their respective parent candidates.
	require.Contains(t, msg, "lib-a depends on dep-a-1 | dep-a-2")
	require.Contains(t, msg, "lib-b depends on dep-b-1 | dep-b-2")
	// Innermost rejected candidates are listed with their failure reason.
	require.Contains(t, msg, "tried dep-a-1")
	require.Contains(t, msg, "tried dep-b-1")
}

func TestResolveProviderUnnamedAlternativeSkipped(t *testing.T) {
	t.Parallel()
	// Depends on libfoo with version constraint; the only satisfier has provides
	// listing a different virtual name, so pkgSatisfiesPossibility's name-mismatch
	// branch triggers.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "libfoo (>= 1.0)"},
		{name: "libbar", version: "2.0", provides: "libbar-virt (= 2.0), libfoo (= 2.0)"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "libbar")
}

func TestResolveOrClauseCommonProvider(t *testing.T) {
	t.Parallel()
	// Two possibilities in one OR-clause that both resolve to the same provider via
	// Provides — the seen-dedupe in satisfiersOfClause must not double-count.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "alpha | beta"},
		{name: "common", version: "1.0", provides: "alpha, beta"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app", "common"}, pkgNames(result))
}

func TestResolveSelfProvidesDedupe(t *testing.T) {
	t.Parallel()
	// A package that names itself in Provides triggers satisfiersOf's seen-dedupe
	// when it is added once via direct lookup and again via the providers map.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib"},
		{name: "lib", version: "1.0", provides: "lib"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app", "lib"}, pkgNames(result))
}

func TestResolvePreDependsConflictPropagated(t *testing.T) {
	t.Parallel()
	// app pre-depends on a package that conflicts with another required root.
	// Forces processQueue to bubble a conflict up from the pre-depends pass.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", preDepends: "blocker"},
		{name: "blocker", version: "1.0", conflicts: "needed"},
		{name: "needed", version: "1.0"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "app"}}},
		{Alternatives: []debian.Alternative{{Name: "needed"}}},
	})
	require.Error(t, err)
}

func TestResolveDecisionWithExclusionsSnapshot(t *testing.T) {
	t.Parallel()
	// First root x conflicts with z, populating the excluded map. Second root
	// app depends on virtual "service" with multiple providers, so the
	// resulting decision snapshots a non-empty excluded map.
	idx := buildIndex(t, []pkgSpec{
		{name: "x", version: "1.0", conflicts: "z"},
		{name: "z", version: "1.0"},
		{name: "app", version: "1.0", depends: "service"},
		{name: "svc-a", version: "1.0", provides: "service"},
		{name: "svc-b", version: "1.0", provides: "service"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "x"}}},
		{Alternatives: []debian.Alternative{{Name: "app"}}},
	})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "app")
	require.Contains(t, names, "x")
	require.NotContains(t, names, "z")
}

func TestResolvePreDependsUnsatisfiable(t *testing.T) {
	t.Parallel()
	// app pre-depends on a package that doesn't exist; the pre-depends pass of
	// processDepClauses returns a deadEnd that must propagate up.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", preDepends: "missing"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing")
}

func TestResolveAllProvidersExcluded(t *testing.T) {
	t.Parallel()
	// Each provider of a virtual is conflicted by an unrelated required root.
	// processVirtualChoice returns "all providers of X are excluded".
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "service"},
		{name: "needed", version: "1.0", conflicts: "svc-a, svc-b"},
		{name: "svc-a", version: "1.0", provides: "service"},
		{name: "svc-b", version: "1.0", provides: "service"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "needed"}}},
		{Alternatives: []debian.Alternative{{Name: "app"}}},
	})
	require.Error(t, err)
}

func TestResolveVirtualAlreadySatisfied(t *testing.T) {
	t.Parallel()
	// app depends on virtual provided by two packages; one is also required as
	// a root, so it's already selected by the time the virtual choice runs.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "service"},
		{name: "svc-a", version: "1.0", provides: "service"},
		{name: "svc-b", version: "1.0", provides: "service"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "svc-a"}}},
		{Alternatives: []debian.Alternative{{Name: "app"}}},
	})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "app")
	require.Contains(t, names, "svc-a")
	require.NotContains(t, names, "svc-b")
}

func TestResolveVirtualRootAlreadySelected(t *testing.T) {
	t.Parallel()
	// First root selects svc-a directly. Second root is a virtual
	// requirement for "service": processVirtualChoice sees a viable choice
	// already selected and short-circuits.
	idx := buildIndex(t, []pkgSpec{
		{name: "svc-a", version: "1.0", provides: "service"},
		{name: "svc-b", version: "1.0", provides: "service"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "svc-a"}}},
		{Alternatives: []debian.Alternative{{Name: "service"}}},
	})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "svc-a")
	require.NotContains(t, names, "svc-b")
}

func TestResolveVirtualRootAllProvidersExcluded(t *testing.T) {
	t.Parallel()
	// First root is a package that conflicts with all providers of a virtual.
	// Second root is the virtual itself. The resolver fails — exact failure
	// path depends on FIFO/decision ordering; only the user-visible error
	// matters here.
	idx := buildIndex(t, []pkgSpec{
		{name: "blocker", version: "1.0", conflicts: "svc-a, svc-b"},
		{name: "svc-a", version: "1.0", provides: "service"},
		{name: "svc-b", version: "1.0", provides: "service"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "blocker"}}},
		{Alternatives: []debian.Alternative{{Name: "service"}}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "service")
}

func TestResolveAllDirectCandidatesExcluded(t *testing.T) {
	t.Parallel()
	// app depends directly on lib (no alternatives). lib is conflicted by needed.
	// Both as roots: processDepClauses sees one satisfier but it's excluded.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib"},
		{name: "lib", version: "1.0"},
		{name: "needed", version: "1.0", conflicts: "lib"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "needed"}}},
		{Alternatives: []debian.Alternative{{Name: "app"}}},
	})
	require.Error(t, err)
}

func TestResolveRankPreferDirectName(t *testing.T) {
	t.Parallel()
	// alpha is a real package and also the named possibility in the dep; beta is a
	// provider of alpha. Ranking should prefer alpha (direct name).
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "alpha"},
		{name: "alpha", version: "1.0"},
		{name: "beta", version: "1.0", provides: "alpha"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "alpha")
	require.NotContains(t, names, "beta")
}

func TestResolveRankPreferFewerDeps(t *testing.T) {
	t.Parallel()
	// Two providers of the virtual, neither already-selected, neither named
	// directly: ranking falls through to fewer-deps. light has no deps; heavy
	// pulls extra. Expect light selected.
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "service"},
		{name: "heavy", version: "1.0", depends: "extra", provides: "service"},
		{name: "light", version: "1.0", provides: "service"},
		{name: "extra", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "light")
	require.NotContains(t, names, "heavy")
}

func TestResolveBuildErrorEmptyAttempts(t *testing.T) {
	t.Parallel()
	// A direct conflict between two roots produces a final-conflict-only error
	// where no decisions were made (so failedSelections is empty before the fallback).
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", conflicts: "b"},
		{name: "b", version: "1.0"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "a"}}},
		{Alternatives: []debian.Alternative{{Name: "b"}}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "b")
}

func TestResolveForeignArchAtomDropped(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib:i386"},
		{name: "lib", version: "1.0"},
	})
	r := amd64(t, idx)
	_, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.Error(t, err)
}

func TestResolveAnyArchAtomMatches(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib:any"},
		{name: "lib", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app", "lib"}, pkgNames(result))
}

func TestResolveNativeArchAtomMatches(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "app", version: "1.0", depends: "lib:native"},
		{name: "lib", version: "1.0"},
	})
	r := amd64(t, idx)
	result, err := r.Resolve([]debian.Requirement{{Alternatives: []debian.Alternative{{Name: "app"}}}})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"app", "lib"}, pkgNames(result))
}

func TestIndex_WriteTo_Empty(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(""))
	require.NoError(t, err)

	var buf bytes.Buffer
	_, err = idx.WriteTo(&buf)
	require.NoError(t, err)
	require.Empty(t, buf.String())
}

func TestIndex_WriteTo_Single(t *testing.T) {
	t.Parallel()
	input := "Package: foo\nVersion: 1.0\nArchitecture: amd64\nMaintainer: test\nDescription: test\nFilename: foo.deb\nSize: 1\nSHA256: aa\n"
	idx, err := debian.LoadIndex(strings.NewReader(input))
	require.NoError(t, err)

	var buf bytes.Buffer
	_, err = idx.WriteTo(&buf)
	require.NoError(t, err)
	require.Equal(t, input, buf.String())
}

func TestIndex_WriteTo_Multiple_PreservesInsertionOrder(t *testing.T) {
	t.Parallel()
	input := "Package: zzz\nVersion: 1.0\nArchitecture: amd64\nMaintainer: test\nDescription: test\nFilename: zzz.deb\nSize: 1\nSHA256: aa\n" +
		"\n" +
		"Package: aaa\nVersion: 1.0\nArchitecture: amd64\nMaintainer: test\nDescription: test\nFilename: aaa.deb\nSize: 1\nSHA256: bb\n"
	idx, err := debian.LoadIndex(strings.NewReader(input))
	require.NoError(t, err)

	var buf bytes.Buffer
	_, err = idx.WriteTo(&buf)
	require.NoError(t, err)
	// zzz first, aaa second — same as input. WriteTo doesn't sort.
	require.Equal(t, input, buf.String())
}

func TestIndex_WriteTo_RoundTrip(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0", depends: "b"},
		{name: "b", version: "2.0"},
	})

	var buf bytes.Buffer
	_, err := idx.WriteTo(&buf)
	require.NoError(t, err)

	roundtrip, err := debian.LoadIndex(&buf)
	require.NoError(t, err)
	require.Equal(t, packageNames(roundtrip.AllPackages()), packageNames(idx.AllPackages()))
}

// failAfterNWriter writes successfully n times, then errors on every subsequent call.
type failAfterNWriter struct {
	n int
}

var errFailWriter = errors.New("forced write failure")

func (w *failAfterNWriter) Write(p []byte) (int, error) {
	if w.n <= 0 {
		return 0, errFailWriter
	}
	w.n--

	return len(p), nil
}

func TestIndex_WriteTo_StanzaWriteError(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0"},
	})

	_, err := idx.WriteTo(&failAfterNWriter{n: 0})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot write stanza")
}

func TestIndex_WriteTo_SeparatorWriteError(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "a", version: "1.0"},
		{name: "b", version: "2.0"},
	})

	// Allow only one successful write — that gets consumed by the first
	// stanza's first chunk, then the next write (be it more of the stanza
	// or the inter-stanza separator) fails. Either path returns from
	// WriteTo with a wrapped error.
	_, err := idx.WriteTo(&failAfterNWriter{n: 1})
	require.Error(t, err)
}

func TestResolve_WriteToProducesSortedDeb822(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "x", version: "1.0"},
		{name: "y", version: "1.0"},
	})
	r := amd64(t, idx)
	resolved, err := r.Resolve([]debian.Requirement{
		{Alternatives: []debian.Alternative{{Name: "y"}}},
		{Alternatives: []debian.Alternative{{Name: "x"}}},
	})
	require.NoError(t, err)

	var buf bytes.Buffer
	_, err = resolved.WriteTo(&buf)
	require.NoError(t, err)

	roundtrip, err := debian.LoadIndex(&buf)
	require.NoError(t, err)
	require.Equal(t, []string{"x", "y"}, packageNames(roundtrip.AllPackages()))
}

func packageNames(pkgs []*debian.Package) []string {
	names := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		names = append(names, p.Package())
	}

	return names
}

// --- ResolveBuildDeps tests ---

func buildBootstrapSpecs() []pkgSpec {
	return []pkgSpec{
		{name: "build-essential", version: "1.0"},
		{name: "fakeroot", version: "1.0"},
		{name: "debconf", version: "1.0"},
	}
}

func writeControl(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))

	return path
}

func TestResolveBuildDeps_HappyPath(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "libfoo-dev", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: libfoo-dev
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "build-essential")
	require.Contains(t, names, "fakeroot")
	require.Contains(t, names, "debconf")
	require.Contains(t, names, "libfoo-dev")
}

func TestResolveBuildDeps_EssentialIncluded(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "base-files", version: "1.0", essential: true},
	))
	control := writeControl(t, `Source: app
Maintainer: test
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	require.Contains(t, pkgNames(result), "base-files")
}

func TestResolveBuildDeps_VersionConstraintCarriedThrough(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "libfoo-dev", version: "0.9"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: libfoo-dev (>= 1.0)
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
}

func TestResolveBuildDeps_BuildDependsIndepMerged(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "doc-tool", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends-Indep: doc-tool
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	require.Contains(t, pkgNames(result), "doc-tool")
}

func TestResolveBuildDeps_BuildDependsArchMerged(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "arch-tool", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends-Arch: arch-tool
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	require.Contains(t, pkgNames(result), "arch-tool")
}

func TestResolveBuildDeps_AlternativePickedByArch(t *testing.T) {
	t.Parallel()
	// "alpha [arm64] | beta" on amd64 falls through to beta.
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "alpha", version: "1.0"},
		pkgSpec{name: "beta", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: alpha [arm64] | beta
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "beta")
	require.NotContains(t, names, "alpha")
}

func TestResolveBuildDeps_AlternativePickedByProfile(t *testing.T) {
	t.Parallel()
	// "a <!nocheck> | b" with nocheck active falls through to b.
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "a", version: "1.0"},
		pkgSpec{name: "b", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: a <!nocheck> | b
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, []string{"nocheck"})
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "b")
	require.NotContains(t, names, "a")
}

func TestResolveBuildDeps_AlternativeAllFilteredOut(t *testing.T) {
	t.Parallel()
	// "alpha [arm64]" on amd64 leaves the relationship with no viable
	// alternative — firstAlternative returns ok=false, the relationship is
	// silently dropped, and resolution still succeeds against the bootstrap set.
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "alpha", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: alpha [arm64]
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	require.NotContains(t, pkgNames(result), "alpha")
}

func TestResolveBuildDeps_BootstrapMissingInIndex(t *testing.T) {
	t.Parallel()
	// Index without build-essential/fakeroot/debconf — ResolveBuildDeps must
	// fail because the bootstrap requirements can't be satisfied.
	idx := buildIndex(t, []pkgSpec{
		{name: "libfoo-dev", version: "1.0"},
	})
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: libfoo-dev
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
}

func TestResolveBuildDeps_ControlFileMissing(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, buildBootstrapSpecs())
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(filepath.Join(t.TempDir(), "no-such-file"), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot parse debian/control")
}

func TestResolveBuildDeps_RejectsUnexpandedSubstvar(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, buildBootstrapSpecs())
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: debhelper, ${shlibs:Depends}
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unexpanded substvar")
	require.Contains(t, err.Error(), "${shlibs:Depends}")
}

func TestResolveBuildDeps_RejectsSubstvarInBuildDependsIndep(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, buildBootstrapSpecs())
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: debhelper
Build-Depends-Indep: ${misc:Depends}
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unexpanded substvar")
	require.Contains(t, err.Error(), "${misc:Depends}")
}

func TestResolveBuildDeps_RejectsSubstvarInBuildDependsArch(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, buildBootstrapSpecs())
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: debhelper
Build-Depends-Arch: ${shlibs:Depends}
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "unexpanded substvar")
	require.Contains(t, err.Error(), "${shlibs:Depends}")
}

func TestResolveBuildDeps_BuildDependsArchMalformed(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, buildBootstrapSpecs())
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends-Arch: (
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot parse debian/control")
}

func TestResolveBuildDeps_OrClauseFallsThroughToSatisfiable(t *testing.T) {
	t.Parallel()
	// Debian Policy §7.1 fall-through: the leftmost atom is absent from the
	// index, the rightmost is present. Today's leftmost-wins drops both before
	// the resolver sees them, fails. Under the clause widening, the resolver
	// unions satisfiers across all alternatives and picks the one that exists.
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "rightmost", version: "1.0"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: leftmost-absent | rightmost
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	names := pkgNames(result)
	require.Contains(t, names, "rightmost")
	require.NotContains(t, names, "leftmost-absent")
}

func TestResolveBuildDeps_OrClauseAllUnsatisfiableLists(t *testing.T) {
	t.Parallel()
	// All atoms in the OR-clause are absent from the index; the
	// ResolutionError text must list every alternative name so the user can
	// see which set of names was tried, not just the leftmost.
	idx := buildIndex(t, buildBootstrapSpecs())
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: gone-a | gone-b | gone-c
`)
	r := amd64(t, idx)

	_, err := r.ResolveBuildDeps(control, nil)
	require.Error(t, err)
	msg := err.Error()
	require.Contains(t, msg, "gone-a")
	require.Contains(t, msg, "gone-b")
	require.Contains(t, msg, "gone-c")
}

func TestResolveBuildDeps_OrClauseSharedProviderDeduped(t *testing.T) {
	t.Parallel()
	// Both atoms in "alpha | beta" resolve to the same provider via Provides.
	// enqueueRoot's union-with-dedup must collapse the duplicate so the
	// solver sees one satisfier (the shared provider), not two.
	idx := buildIndex(t, append(
		buildBootstrapSpecs(),
		pkgSpec{name: "shared", version: "1.0", provides: "alpha, beta"},
	))
	control := writeControl(t, `Source: app
Maintainer: test
Build-Depends: alpha | beta
`)
	r := amd64(t, idx)

	result, err := r.ResolveBuildDeps(control, nil)
	require.NoError(t, err)
	require.Contains(t, pkgNames(result), "shared")
}
