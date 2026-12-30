package debian

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"pault.ag/go/debian/control"
	"pault.ag/go/debian/dependency"
)

func TestPkgSatisfiesPossibility_ProviderVersionParseError(t *testing.T) {
	t.Parallel()
	// Direct construction lets us bypass Load's validation and feed
	// pkgSatisfiesPossibility a Provides whose VersionRelation has a malformed Number.
	// version.Parse fails on the malformed string and the inner loop continues
	// past it, so pkgSatisfiesPossibility ultimately returns false.
	pkg := &Package{
		stanza: &control.BinaryIndex{
			Package: "real-name",
		},
		provides: dependency.Dependency{
			Relations: []dependency.Relation{{
				Possibilities: []dependency.Possibility{{
					Name: "v",
					Version: &dependency.VersionRelation{
						Operator: "=",
						Number:   "  ",
					},
				}},
			}},
		},
	}
	possibility := dependency.Possibility{
		Name: "v",
		Version: &dependency.VersionRelation{
			Operator: ">=",
			Number:   "1.0",
		},
	}
	r := &Resolver{}
	require.False(t, r.pkgSatisfiesPossibility(pkg, possibility))
}

func TestRankCandidates_AlreadySelectedFirst(t *testing.T) {
	t.Parallel()
	// rankCandidates' selectedI != selectedJ branch is bypassed by callers' early-return
	// when any viable choice is already selected. Calling rankCandidates
	// directly with such a mix exercises the branch and confirms the ordering
	// rule (selected wins regardless of name).
	const fixture = `Package: alpha
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/alpha.deb
Size: 1
SHA256: aa

Package: zeta
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/zeta.deb
Size: 1
SHA256: bb
`
	idx, err := LoadIndex(strings.NewReader(fixture))
	require.NoError(t, err)
	r, err := NewResolver(idx, "amd64")
	require.NoError(t, err)
	s := newState(r)
	s.selectedPkgs["zeta"] = struct{}{}

	clause := []dependency.Possibility{{Name: "alpha"}}
	got := s.rankCandidates([]string{"alpha", "zeta"}, clause)
	require.Equal(t, []string{"zeta", "alpha"}, got)

	// Symmetric: selected B, unselected A — the !selectedA branch.
	got2 := s.rankCandidates([]string{"zeta", "alpha"}, clause)
	require.Equal(t, []string{"zeta", "alpha"}, got2)
}

func TestRankCandidates_TotalOrderViaNameTiebreaker(t *testing.T) {
	t.Parallel()
	// Two distinct package names that tie on every higher-priority criterion
	// (selected, leftmostSatisfiedAlternative, direct, numClauses) must still
	// produce a deterministic order via the name fallback. Locks the invariant
	// that name is the last tiebreaker — if a future criterion is inserted
	// above name without a further tiebreaker for its ties, this test still
	// catches the case where name itself is removed.
	const fixture = `Package: alpha
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/alpha.deb
Size: 1
SHA256: aa

Package: beta
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/beta.deb
Size: 1
SHA256: bb
`
	idx, err := LoadIndex(strings.NewReader(fixture))
	require.NoError(t, err)
	r, err := NewResolver(idx, "amd64")
	require.NoError(t, err)
	s := newState(r)

	got1 := s.rankCandidates([]string{"alpha", "beta"}, nil)
	got2 := s.rankCandidates([]string{"beta", "alpha"}, nil)
	require.Equal(t, []string{"alpha", "beta"}, got1)
	require.Equal(t, []string{"alpha", "beta"}, got2)
}

func TestRankCandidates_LeftmostAlternativePreferred(t *testing.T) {
	t.Parallel()
	// Locks the leftmostSatisfiedAlternative tier: for an OR-clause
	// "alpha | beta" where both satisfiers exist in the index, the
	// leftmost-alternative satisfier (alpha) must win over the rightmost
	// (beta) regardless of how many dep clauses each carries. Without the
	// tier, numClauses would prefer beta here (alpha has 3 clauses, beta
	// has 1).
	const fixture = `Package: alpha
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/alpha.deb
Size: 1
SHA256: aa
Depends: c1, c2, c3

Package: beta
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/beta.deb
Size: 1
SHA256: bb
Depends: c1
`
	idx, err := LoadIndex(strings.NewReader(fixture))
	require.NoError(t, err)
	r, err := NewResolver(idx, "amd64")
	require.NoError(t, err)
	s := newState(r)

	clause := []dependency.Possibility{{Name: "alpha"}, {Name: "beta"}}
	got := s.rankCandidates([]string{"alpha", "beta"}, clause)
	require.Equal(t, []string{"alpha", "beta"}, got)

	// Order-insensitive: same clause order, swapped candidates.
	got2 := s.rankCandidates([]string{"beta", "alpha"}, clause)
	require.Equal(t, []string{"alpha", "beta"}, got2)
}

func TestRankCandidates_DirectBeatsProviderAtSameLeftmostAlternative(t *testing.T) {
	t.Parallel()
	// Both alpha (named) and beta (provides alpha) satisfy possibilities[0],
	// so leftmostSatisfiedAlternative ties. The direct tier breaks the tie:
	// alpha wins because it's the named atom, beta loses because it's a
	// Provides-based satisfier.
	const fixture = `Package: alpha
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/alpha.deb
Size: 1
SHA256: aa

Package: beta
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Provides: alpha
Filename: pool/beta.deb
Size: 1
SHA256: bb
`
	idx, err := LoadIndex(strings.NewReader(fixture))
	require.NoError(t, err)
	r, err := NewResolver(idx, "amd64")
	require.NoError(t, err)
	s := newState(r)

	clause := []dependency.Possibility{{Name: "alpha"}}
	got := s.rankCandidates([]string{"alpha", "beta"}, clause)
	require.Equal(t, []string{"alpha", "beta"}, got)

	// Symmetric input order.
	got2 := s.rankCandidates([]string{"beta", "alpha"}, clause)
	require.Equal(t, []string{"alpha", "beta"}, got2)
}

func TestExploreDecision_AlreadySelected(t *testing.T) {
	t.Parallel()
	// exploreDecision short-circuits when one of the viable providers
	// is already selected. Drive directly because the natural public-API
	// path goes through processClauses.
	s := &state{
		resolver: &Resolver{},
		selectedPkgs: map[string]struct{}{
			"svc-a": {},
		},
		excludedPkgs: make(map[string]string),
	}
	failure := s.exploreDecision(
		expandedClause{
			clause:     []dependency.Possibility{{Name: "service"}},
			satisfiers: []string{"svc-a", "svc-b"},
		},
		[]string{"requested: service"},
		"",
	)
	require.Nil(t, failure)
}

func TestProcessQueue_VirtualChoiceFailureBubbles(t *testing.T) {
	t.Parallel()
	// processQueue returns the deadEnd produced by exploreDecision
	// when a queued root selection has all satisfiers excluded. The
	// FIFO-ordered public API doesn't naturally land in this state, so
	// drive it directly.
	s := &state{
		resolver:     &Resolver{},
		selectedPkgs: make(map[string]struct{}),
		excludedPkgs: map[string]string{
			"svc-a": "conflicts with blocker",
		},
		queue: []pendingSelection{{
			indirectClause: expandedClause{
				clause:     []dependency.Possibility{{Name: "service"}},
				satisfiers: []string{"svc-a"},
			},
			chain: []string{"requested: service"},
		}},
	}
	failure := s.processQueue()
	require.NotNil(t, failure)
	require.Contains(t, failure.reason, "service")
}

func TestExploreDecision_AllExcluded(t *testing.T) {
	t.Parallel()
	// exploreDecision's "all satisfiers excluded" branch fires when every
	// satisfier of the clause has already been added to s.excluded.
	s := &state{
		resolver:     &Resolver{},
		selectedPkgs: make(map[string]struct{}),
		excludedPkgs: map[string]string{
			"svc-a": "conflicts with blocker",
			"svc-b": "conflicts with blocker",
		},
	}
	failure := s.exploreDecision(
		expandedClause{
			clause:     []dependency.Possibility{{Name: "service"}},
			satisfiers: []string{"svc-a", "svc-b"},
		},
		[]string{"requested: service"},
		"",
	)
	require.NotNil(t, failure)
	require.Contains(t, failure.reason, "all satisfiers of service excluded")
}

func TestBuildError_DropsExhaustedDecisionWithoutWrongChoices(t *testing.T) {
	t.Parallel()
	// An exhausted decision without any recorded rejectedCandidates
	// (an unreachable shape through the public API but a defensible defense)
	// must be skipped by buildError, falling through to the endpoint path.
	s := &state{
		exhaustedDecisions: []*decision{{
			chain: []string{"requested: p"},
		}},
	}
	endpoint := &deadEnd{
		chain:  []string{"requested: p"},
		reason: "boom",
	}
	re, ok := errors.AsType[*ResolutionError](s.buildError(endpoint))
	require.True(t, ok)
	require.Len(t, re.failedSelections, 1)
	require.Equal(t, "boom", re.failedSelections[0].reason)
	require.Equal(t, []string{"requested: p"}, re.failedSelections[0].chain)
}

func TestSatisfiersOf_ReturnsFreshSlice(t *testing.T) {
	t.Parallel()
	// expandConflicts mutates the slice returned by satisfiersOf in place
	// (via append(s[:i], s[i+1:]...)). That's safe only if satisfiersOf
	// returns a freshly-allocated slice on every call, never a shared view
	// into resolver-owned state. This test locks that contract: mutate the
	// first call's result, then verify a second call returns an intact
	// slice with no leftover mutation.
	const fixture = `Package: foo
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/foo.deb
Size: 1
SHA256: aa

Package: bar
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Provides: foo
Filename: pool/bar.deb
Size: 1
SHA256: bb

Package: baz
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Provides: foo
Filename: pool/baz.deb
Size: 1
SHA256: cc
`
	idx, err := LoadIndex(strings.NewReader(fixture))
	require.NoError(t, err)
	r, err := NewResolver(idx, "amd64")
	require.NoError(t, err)

	poss := dependency.Possibility{Name: "foo"}

	first := r.satisfiersOf(poss)
	require.Equal(t, []string{"bar", "baz", "foo"}, first)

	// Simulate expandConflicts' in-place removal: drop "foo" from the slice
	// using the cut-the-slice pattern.
	for i, sat := range first {
		if sat == "foo" {
			first = append(first[:i], first[i+1:]...)

			break
		}
	}
	require.Equal(t, []string{"bar", "baz"}, first)

	// A fresh call must produce the full set again, untouched by the prior
	// mutation. If satisfiersOf ever starts caching/sharing its output,
	// this assertion fails.
	second := r.satisfiersOf(poss)
	require.Equal(t, []string{"bar", "baz", "foo"}, second)
}

func TestResolutionErrorFormat(t *testing.T) {
	t.Parallel()
	// Top-level failedSelection is identified by its chain, rendered one line
	// per step with each step indented one level deeper than the previous.
	// Sub-errors follow as "tried <pkg>: <reason>" entries indented under the
	// chain's deepest line.
	re := &ResolutionError{
		failedSelections: []failedSelection{
			{
				chain: []string{"requested: app", "app depends on missing-lib"},
				subSelections: []failedSelection{
					{
						candidate: "missing-lib",
						reason:    "not in index",
					},
				},
			},
		},
	}
	want := "dependency resolution failed\n" +
		"  requested: app\n" +
		"    app depends on missing-lib\n" +
		"      tried missing-lib: not in index"
	require.Equal(t, want, re.Error())
}

func TestResolutionErrorSubErrorWithChainSuffix(t *testing.T) {
	t.Parallel()
	// A sub-error's chain entries describe descents that happened after the
	// parent's clause was committed. Each suffix entry is rendered indented
	// one level deeper than the "tried ..." header, with the failure reason
	// at the bottom indented one further.
	re := &ResolutionError{
		failedSelections: []failedSelection{{
			chain: []string{"requested: app"},
			subSelections: []failedSelection{{
				candidate: "lib-a",
				reason:    "not in index",
				chain:     []string{"lib-a depends on dep-x"},
			}},
		}},
	}
	want := "dependency resolution failed\n" +
		"  requested: app\n" +
		"    tried lib-a\n" +
		"      lib-a depends on dep-x\n" +
		"        not in index"
	require.Equal(t, want, re.Error())
}

func TestResolutionErrorEmpty(t *testing.T) {
	t.Parallel()
	re := &ResolutionError{}
	msg := re.Error()
	require.Equal(t, "dependency resolution failed", msg)
}

func TestResolutionErrorRecursiveNesting(t *testing.T) {
	t.Parallel()
	// A child decision opens under a parent's chosen candidate and itself
	// exhausts. The renderer walks the recursive subSelections with
	// depth-aware indentation: each level is two spaces deeper than the one
	// above.
	re := &ResolutionError{
		failedSelections: []failedSelection{{
			chain: []string{"requested: app", "app depends on lib-a | lib-b"},
			subSelections: []failedSelection{{
				candidate: "lib-a",
				chain:     []string{"lib-a depends on dep-x | dep-y"},
				subSelections: []failedSelection{
					{candidate: "dep-x", reason: "not in index"},
					{candidate: "dep-y", reason: "not in index"},
				},
			}, {
				candidate: "lib-b",
				reason:    "not in index",
			}},
		}},
	}
	want := "dependency resolution failed\n" +
		"  requested: app\n" +
		"    app depends on lib-a | lib-b\n" +
		"      tried lib-a\n" +
		"        lib-a depends on dep-x | dep-y\n" +
		"          tried dep-x: not in index\n" +
		"          tried dep-y: not in index\n" +
		"      tried lib-b: not in index"
	require.Equal(t, want, re.Error())
}

func TestResolutionErrorChainRendered(t *testing.T) {
	t.Parallel()
	// The descent chain is rendered as one line per step, each step indented
	// one level deeper than the previous. The final reason follows the chain
	// at one further level.
	re := &ResolutionError{
		failedSelections: []failedSelection{{
			reason: "boom",
			chain:  []string{"requested: p", "p depends on q"},
		}},
	}
	msg := re.Error()
	require.Equal(t, "dependency resolution failed\n  requested: p\n    p depends on q\n      boom", msg)
}

func TestResolutionErrorFailedSelectionWithoutChain(t *testing.T) {
	t.Parallel()
	// A failedSelection with no chain renders just the reason at the top indent.
	re := &ResolutionError{
		failedSelections: []failedSelection{{
			reason: "boom",
		}},
	}
	msg := re.Error()
	require.Equal(t, "dependency resolution failed\n  boom", msg)
}

func TestAllowedByProfiles_NoRestrictions(t *testing.T) {
	t.Parallel()
	r := &Resolver{}
	require.True(t, r.allowedByProfiles(nil, nil))
	require.True(t, r.allowedByProfiles(nil, []string{"nocheck"}))
}

func TestAllowedByProfiles_PositiveTerm(t *testing.T) {
	t.Parallel()
	r := &Resolver{}
	groups := []dependency.StageSet{{Stages: []dependency.Stage{{Name: "nocheck"}}}}
	require.True(t, r.allowedByProfiles(groups, []string{"nocheck"}))
	require.False(t, r.allowedByProfiles(groups, nil))
}

func TestAllowedByProfiles_NegatedTerm(t *testing.T) {
	t.Parallel()
	r := &Resolver{}
	groups := []dependency.StageSet{{Stages: []dependency.Stage{{Name: "nocheck", Not: true}}}}
	require.True(t, r.allowedByProfiles(groups, nil))
	require.False(t, r.allowedByProfiles(groups, []string{"nocheck"}))
}

func TestAllowedByProfiles_AnyGroupHolds(t *testing.T) {
	t.Parallel()
	r := &Resolver{}
	// Two groups: <stage1> <stage2>. Either fully matching is enough.
	groups := []dependency.StageSet{
		{Stages: []dependency.Stage{{Name: "stage1"}}},
		{Stages: []dependency.Stage{{Name: "stage2"}}},
	}
	require.True(t, r.allowedByProfiles(groups, []string{"stage1"}))
	require.True(t, r.allowedByProfiles(groups, []string{"stage2"}))
	require.False(t, r.allowedByProfiles(groups, []string{"stage3"}))
}

func TestAllowedByProfiles_AllTermsInGroupMustHold(t *testing.T) {
	t.Parallel()
	r := &Resolver{}
	// One group with two terms: <a !b>. Both must hold.
	groups := []dependency.StageSet{{
		Stages: []dependency.Stage{
			{Name: "a"},
			{Name: "b", Not: true},
		},
	}}
	require.True(t, r.allowedByProfiles(groups, []string{"a"}))
	require.False(t, r.allowedByProfiles(groups, []string{"a", "b"}))
	require.False(t, r.allowedByProfiles(groups, []string{"b"}))
}

func TestEligibleAlternatives_PreservesOrder(t *testing.T) {
	t.Parallel()
	arch, err := dependency.ParseArch("amd64")
	require.NoError(t, err)
	r := &Resolver{arch: *arch}

	dep, err := dependency.Parse("foo [arm64] | bar | baz")
	require.NoError(t, err)
	rel := dep.Relations[0]

	got := r.eligibleAlternatives(rel.Possibilities, nil)
	require.Equal(t, []Alternative{{Name: "bar"}, {Name: "baz"}}, got)
}

func TestEligibleAlternatives_AllFiltered(t *testing.T) {
	t.Parallel()
	arch, err := dependency.ParseArch("amd64")
	require.NoError(t, err)
	r := &Resolver{arch: *arch}

	dep, err := dependency.Parse("foo [arm64]")
	require.NoError(t, err)
	rel := dep.Relations[0]

	got := r.eligibleAlternatives(rel.Possibilities, nil)
	require.Empty(t, got)
}

func TestEligibleAlternatives_ProfileFiltersOutFirst(t *testing.T) {
	t.Parallel()
	arch, err := dependency.ParseArch("amd64")
	require.NoError(t, err)
	r := &Resolver{arch: *arch}

	// First alternative gated by !nocheck; with nocheck active, falls through to second.
	dep, err := dependency.Parse("a <!nocheck> | b")
	require.NoError(t, err)
	rel := dep.Relations[0]

	got := r.eligibleAlternatives(rel.Possibilities, []string{"nocheck"})
	require.Equal(t, []Alternative{{Name: "b"}}, got)
}
