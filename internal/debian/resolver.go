package debian

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"pault.ag/go/debian/control"
	"pault.ag/go/debian/dependency"
	"pault.ag/go/debian/version"

	"github.com/gardenlinux/gl/internal/graph"
)

// Resolver is a backtracking constraint solver over an index for a fixed build architecture.
type Resolver struct {
	index *Index
	arch  dependency.Arch

	expandedDepends    map[string][]expandedClause
	expandedPreDepends map[string][]expandedClause
	expandedConflicts  map[string][]conflict
	providedBy         map[string][]string
}

type expandedClause struct {
	clause     []dependency.Possibility
	satisfiers []string
}

type conflict struct {
	targets []string
}

// NewResolver builds a Resolver and preexpands every package's dependency, predependency, and conflict relations for arch.
func NewResolver(index *Index, architecture string) (*Resolver, error) {
	arch, err := dependency.ParseArch(architecture)
	if err != nil {
		return nil, fmt.Errorf("cannot parse arch %q: %w", architecture, err)
	}

	packages := index.AllPackages()
	packagesLen := len(packages)

	r := &Resolver{
		index:              index,
		arch:               *arch,
		expandedDepends:    make(map[string][]expandedClause, packagesLen),
		expandedPreDepends: make(map[string][]expandedClause, packagesLen),
		expandedConflicts:  make(map[string][]conflict, packagesLen),
		providedBy:         make(map[string][]string),
	}

	r.buildProvidedBy(packages)
	r.buildExpansions(packages)

	return r, nil
}

func (r *Resolver) buildProvidedBy(packages []*Package) {
	for _, pkg := range packages {
		for _, relation := range pkg.provides.Relations {
			for _, possibility := range relation.Possibilities {
				if possibility.Name != "" {
					r.providedBy[possibility.Name] = append(r.providedBy[possibility.Name], pkg.stanza.Package)
				}
			}
		}
	}

	for i := range r.providedBy {
		slices.Sort(r.providedBy[i])
	}
}

func (r *Resolver) buildExpansions(packages []*Package) {
	for _, pkg := range packages {
		r.expandedDepends[pkg.stanza.Package] = r.expandDependencies(pkg.depends)
		r.expandedPreDepends[pkg.stanza.Package] = r.expandDependencies(pkg.preDepends)
		r.expandedConflicts[pkg.stanza.Package] = r.expandConflicts(pkg.conflicts, pkg.stanza.Package)
	}
}

func (r *Resolver) expandDependencies(dep dependency.Dependency) []expandedClause {
	clauses := make([]expandedClause, 0, len(dep.Relations))
	for _, relation := range dep.Relations {
		clause := expandedClause{
			clause:     relation.Possibilities,
			satisfiers: r.satisfiersOfClause(relation.Possibilities),
		}
		clauses = append(clauses, clause)
	}

	return clauses
}

func (r *Resolver) satisfiersOfClause(clause []dependency.Possibility) []string {
	seen := make(map[string]struct{})
	var satisfiers []string
	for _, possibility := range clause {
		for _, satisfier := range r.satisfiersOf(possibility) {
			_, ok := seen[satisfier]
			if ok {
				continue
			}
			seen[satisfier] = struct{}{}

			satisfiers = append(satisfiers, satisfier)
		}
	}
	slices.Sort(satisfiers)

	return satisfiers
}

func (r *Resolver) expandConflicts(dep dependency.Dependency, pkg string) []conflict {
	var conflicts []conflict
	for _, relation := range dep.Relations {
		for _, possibility := range relation.Possibilities {
			targets := r.satisfiersOf(possibility)
			for i, target := range targets {
				if target == pkg {
					targets = append(targets[:i], targets[i+1:]...)

					break
				}
			}

			if len(targets) > 0 {
				conflicts = append(conflicts, conflict{
					targets: targets,
				})
			}
		}
	}

	return conflicts
}

func (r *Resolver) satisfiersOf(possibility dependency.Possibility) []string {
	if !r.archMatches(possibility) {
		return nil
	}

	satisfiers := make([]string, 0, len(r.providedBy[possibility.Name])+1)
	seen := make(map[string]struct{})
	pkg := r.index.Package(possibility.Name)
	if pkg != nil && r.pkgSatisfiesPossibility(pkg, possibility) {
		satisfiers = append(satisfiers, pkg.stanza.Package)
		seen[pkg.stanza.Package] = struct{}{}
	}
	for _, provider := range r.providedBy[possibility.Name] {
		_, ok := seen[provider]
		if ok {
			continue
		}

		pkg = r.index.Package(provider)
		if r.pkgSatisfiesPossibility(pkg, possibility) {
			satisfiers = append(satisfiers, provider)
			seen[provider] = struct{}{}
		}
	}
	slices.Sort(satisfiers)

	return satisfiers
}

func (r *Resolver) archMatches(possibility dependency.Possibility) bool {
	if possibility.Arch == nil || possibility.Arch.CPU == "native" {
		return true
	}

	return possibility.Arch.Is(&r.arch)
}

func (*Resolver) pkgSatisfiesPossibility(pkg *Package, possibility dependency.Possibility) bool {
	if possibility.Name == pkg.stanza.Package {
		if possibility.Version == nil {
			return true
		}

		return possibility.Version.SatisfiedBy(pkg.stanza.Version)
	}

	for _, relation := range pkg.provides.Relations {
		for _, p := range relation.Possibilities {
			if p.Name != possibility.Name {
				continue
			}

			if possibility.Version == nil {
				return true
			}

			if p.Version != nil {
				providedVer, err := version.Parse(p.Version.Number)
				if err != nil {
					continue
				}

				if possibility.Version.SatisfiedBy(providedVer) {
					return true
				}
			}
		}
	}

	return false
}

// ResolveBuildDeps resolves a build dependency closure using Build-Depends* + Essential + {build-essential, fakeroot, debconf}.
func (r *Resolver) ResolveBuildDeps(controlPath string, profiles []string) (*Index, error) {
	ctrl, err := control.ParseControlFile(controlPath)
	if err != nil {
		return nil, fmt.Errorf("cannot parse debian/control: %w", err)
	}

	var relations []dependency.Relation
	for _, deps := range []dependency.Dependency{ctrl.Source.BuildDepends, ctrl.Source.BuildDependsIndep, ctrl.Source.BuildDependsArch} {
		for _, relation := range deps.Relations {
			for _, possibility := range relation.Possibilities {
				if possibility.Substvar {
					return nil, fmt.Errorf("unexpanded substvar ${%s} in build dependencies", possibility.Name)
				}
			}
		}
		relations = append(relations, deps.Relations...)
	}

	var requirements []Requirement
	for _, pkg := range r.index.EssentialPackages() {
		requirements = append(requirements, Requirement{
			Alternatives: []Alternative{{
				Name: pkg.stanza.Package,
			}},
		})
	}
	for _, name := range []string{"build-essential", "fakeroot", "debconf"} {
		requirements = append(requirements, Requirement{
			Alternatives: []Alternative{{
				Name: name,
			}},
		})
	}
	for _, relation := range relations {
		alternatives := r.eligibleAlternatives(relation.Possibilities, profiles)
		if len(alternatives) == 0 {
			continue
		}

		requirements = append(requirements, Requirement{
			Alternatives: alternatives,
		})
	}

	return r.Resolve(requirements)
}

func (r *Resolver) eligibleAlternatives(clause []dependency.Possibility, profiles []string) []Alternative {
	alternatives := make([]Alternative, 0, len(clause))
	for _, possibility := range clause {
		if possibility.Architectures != nil && !possibility.Architectures.Matches(&r.arch) {
			continue
		}

		if !r.allowedByProfiles(possibility.StageSets, profiles) {
			continue
		}

		alternative := Alternative{
			Name: possibility.Name,
		}
		if possibility.Version != nil {
			alternative.VersionOp = possibility.Version.Operator
			alternative.Version = possibility.Version.Number
		}
		alternatives = append(alternatives, alternative)
	}

	return alternatives
}

func (*Resolver) allowedByProfiles(groups []dependency.StageSet, profiles []string) bool {
	if len(groups) == 0 {
		return true
	}

	active := make(map[string]struct{}, len(profiles))
	for _, p := range profiles {
		active[p] = struct{}{}
	}

	for _, group := range groups {
		groupHolds := true
		for _, term := range group.Stages {
			_, ok := active[term.Name]
			if ok == term.Not {
				groupHolds = false

				break
			}
		}
		if groupHolds {
			return true
		}
	}

	return false
}

// Requirement is a disjunctive clause that requires at least one alternative to be satisfied.
type Requirement struct {
	Alternatives []Alternative
}

// Alternative is one option inside a Requirement clause.
type Alternative struct {
	Name      string
	VersionOp string
	Version   string
}

// ResolutionError reports a failed dependency resolution as a tree of failed selections.
type ResolutionError struct {
	failedSelections []failedSelection
}

type failedSelection struct {
	candidate     string
	reason        string
	chain         []string
	subSelections []failedSelection
}

func (e *ResolutionError) Error() string {
	lines := []string{"dependency resolution failed"}
	renderDepth := map[*failedSelection]int{}

	for rootIdx := range e.failedSelections {
		root := &e.failedSelections[rootIdx]
		renderDepth[root] = 1

		_ = graph.WalkTree(root, func(s *failedSelection) ([]*failedSelection, error) {
			children := make([]*failedSelection, len(s.subSelections))
			for i := range s.subSelections {
				children[i] = &s.subSelections[i]
			}

			return children, nil
		}, graph.PreOrder, func(s *failedSelection, _ int) error {
			depth := renderDepth[s]
			if s.candidate != "" && len(s.chain) == 0 && len(s.subSelections) == 0 {
				lines = append(lines, fmt.Sprintf("%stried %s: %s", strings.Repeat("  ", depth), s.candidate, s.reason))

				return nil
			}

			if s.candidate != "" {
				lines = append(lines, strings.Repeat("  ", depth)+"tried "+s.candidate)
				depth++
			}

			for i, step := range s.chain {
				lines = append(lines, strings.Repeat("  ", depth+i)+step)
			}
			contentDepth := depth + len(s.chain)

			if len(s.subSelections) == 0 {
				lines = append(lines, strings.Repeat("  ", contentDepth)+s.reason)

				return nil
			}

			for i := range s.subSelections {
				renderDepth[&s.subSelections[i]] = contentDepth
			}

			return nil
		})
	}

	return strings.Join(lines, "\n")
}

// Resolve computes the closed install set that satisfies every requirement, returning a *ResolutionError on failure.
func (r *Resolver) Resolve(requirements []Requirement) (*Index, error) {
	for _, requirement := range requirements {
		if len(requirement.Alternatives) == 0 {
			return nil, errors.New("invalid requirement: Alternatives must not be empty")
		}
		for _, alternative := range requirement.Alternatives {
			if alternative.Name == "" {
				return nil, errors.New("invalid alternative: Name must not be empty")
			}
			if (alternative.VersionOp == "") != (alternative.Version == "") {
				return nil, errors.New("invalid alternative: VersionOp and Version must both be set or empty")
			}
		}
	}

	s := newState(r)
	for _, requirement := range requirements {
		err := s.enqueueRoot(requirement)
		if err != nil {
			return nil, err
		}
	}

	err := s.solve()
	if err != nil {
		return nil, err
	}

	packages := make([]*Package, 0, len(s.selectedPkgs))
	for name := range s.selectedPkgs {
		packages = append(packages, r.index.Package(name))
	}
	slices.SortFunc(packages, func(a, b *Package) int {
		return cmp.Compare(a.stanza.Package, b.stanza.Package)
	})

	index := NewIndex()
	for _, pkg := range packages {
		index.Add(pkg)
	}

	return index, nil
}

type state struct {
	resolver *Resolver

	trail        []string
	selectedPkgs map[string]struct{}
	excludedPkgs map[string]string
	decisions    []*decision
	queue        []pendingSelection

	exhaustedDecisions []*decision
}

type pendingSelection struct {
	directPkg      string
	indirectClause expandedClause

	chain []string
}

type decision struct {
	choices          []string
	choiceIdx        int
	trailLen         int
	excludedSnapshot map[string]string
	queueSnapshot    []pendingSelection

	clause             []dependency.Possibility
	chain              []string
	parent             *decision
	parentChoice       string
	rejectedCandidates []rejectedCandidate
}

type rejectedCandidate struct {
	pkg    string
	reason string
	chain  []string
}

type deadEnd struct {
	chain  []string
	reason string
}

func newState(r *Resolver) *state {
	return &state{
		resolver:     r,
		selectedPkgs: make(map[string]struct{}),
		excludedPkgs: make(map[string]string),
	}
}

func (s *state) enqueueRoot(requirement Requirement) error {
	clause := make([]dependency.Possibility, len(requirement.Alternatives))
	for i, alternative := range requirement.Alternatives {
		var versionRelation *dependency.VersionRelation
		if alternative.VersionOp != "" {
			versionRelation = &dependency.VersionRelation{
				Operator: alternative.VersionOp,
				Number:   alternative.Version,
			}
		}

		clause[i] = dependency.Possibility{
			Name:    alternative.Name,
			Version: versionRelation,
		}
	}

	chain := []string{"requested: " + s.formatClause(clause)}

	satisfiers := s.resolver.satisfiersOfClause(clause)
	if len(satisfiers) == 0 {
		return &ResolutionError{
			failedSelections: []failedSelection{{
				reason: s.explainNoSatisfiers(clause),
				chain:  chain,
			}},
		}
	}

	s.queue = append(s.queue, pendingSelection{
		indirectClause: expandedClause{
			clause:     clause,
			satisfiers: satisfiers,
		},
		chain: chain,
	})

	return nil
}

func (s *state) solve() error {
	for {
		failure := s.processQueue()
		if failure == nil {
			return nil
		}

		err := s.backtrack(failure)
		if err != nil {
			return err
		}
	}
}

func (s *state) processQueue() *deadEnd {
	for len(s.queue) > 0 {
		selection := s.queue[0]
		s.queue = s.queue[1:]

		if selection.directPkg == "" {
			failure := s.exploreDecision(selection.indirectClause, selection.chain, "")
			if failure != nil {
				return failure
			}

			continue
		}

		_, ok := s.selectedPkgs[selection.directPkg]
		if ok {
			continue
		}

		var explanation string
		explanation, ok = s.excludedPkgs[selection.directPkg]
		if ok {
			return &deadEnd{
				chain:  selection.chain,
				reason: fmt.Sprintf("%s is excluded: %s", selection.directPkg, explanation),
			}
		}

		s.selectedPkgs[selection.directPkg] = struct{}{}
		s.trail = append(s.trail, selection.directPkg)

		for _, c := range s.resolver.expandedConflicts[selection.directPkg] {
			for _, target := range c.targets {
				_, ok = s.selectedPkgs[target]
				if ok {
					return &deadEnd{
						chain:  selection.chain,
						reason: fmt.Sprintf("%s conflicts with %s which is already selected", selection.directPkg, target),
					}
				}

				_, ok = s.excludedPkgs[target]
				if !ok {
					s.excludedPkgs[target] = "conflicts with " + selection.directPkg
				}
			}
		}

		failure := s.processClauses(s.resolver.expandedPreDepends[selection.directPkg], selection.directPkg, selection.chain)
		if failure != nil {
			return failure
		}

		failure = s.processClauses(s.resolver.expandedDepends[selection.directPkg], selection.directPkg, selection.chain)
		if failure != nil {
			return failure
		}
	}

	return nil
}

func (s *state) processClauses(clauses []expandedClause, pkg string, parentChain []string) *deadEnd {
	for _, clause := range clauses {
		chain := append(append([]string{}, parentChain...), fmt.Sprintf("%s depends on %s", pkg, s.formatClause(clause.clause)))

		failure := s.exploreDecision(clause, chain, pkg)
		if failure != nil {
			return failure
		}
	}

	return nil
}

func (s *state) exploreDecision(clause expandedClause, chain []string, pkg string) *deadEnd {
	if len(clause.satisfiers) == 0 {
		reason := s.explainNoSatisfiers(clause.clause)
		if pkg != "" {
			reason = fmt.Sprintf("%s depends on %s: %s", pkg, s.formatClause(clause.clause), reason)
		}

		return &deadEnd{
			chain:  chain,
			reason: reason,
		}
	}

	var candidates []string
	for _, satisfier := range clause.satisfiers {
		_, ok := s.excludedPkgs[satisfier]
		if !ok {
			candidates = append(candidates, satisfier)
		}
	}
	if len(candidates) == 0 {
		reason := s.formatClause(clause.clause)
		if pkg == "" {
			reason = fmt.Sprintf("all satisfiers of %s excluded", reason)
		} else {
			reason = fmt.Sprintf("%s depends on %s, all satisfiers excluded", pkg, reason)
		}

		return &deadEnd{
			chain:  chain,
			reason: reason,
		}
	}

	for _, candidate := range candidates {
		_, ok := s.selectedPkgs[candidate]
		if ok {
			return nil
		}
	}

	if len(candidates) == 1 {
		s.enqueue(candidates[0], chain)

		return nil
	}

	rankedCandidates := s.rankCandidates(candidates, clause.clause)

	var parent *decision
	var parentChoice string
	if len(s.decisions) > 0 {
		parent = s.decisions[len(s.decisions)-1]
		parentChoice = parent.choices[parent.choiceIdx]
	}

	s.decisions = append(s.decisions, &decision{
		choices:          rankedCandidates,
		choiceIdx:        0,
		trailLen:         len(s.trail),
		excludedSnapshot: maps.Clone(s.excludedPkgs),
		queueSnapshot:    slices.Clone(s.queue),
		clause:           clause.clause,
		chain:            chain,
		parent:           parent,
		parentChoice:     parentChoice,
	})

	s.enqueue(rankedCandidates[0], chain)

	return nil
}

func (s *state) rankCandidates(candidates []string, clause []dependency.Possibility) []string {
	rankedCandidates := make([]string, len(candidates))
	copy(rankedCandidates, candidates)

	direct := make(map[string]struct{}, len(clause))
	for _, possibility := range clause {
		direct[possibility.Name] = struct{}{}
	}

	leftmostSatisfiedAlternative := make(map[string]int, len(rankedCandidates))
	for _, candidate := range rankedCandidates {
		leftmostSatisfiedAlternative[candidate] = len(clause)
		pkg := s.resolver.index.Package(candidate)
		for i, possibility := range clause {
			if s.resolver.pkgSatisfiesPossibility(pkg, possibility) {
				leftmostSatisfiedAlternative[candidate] = i

				break
			}
		}
	}

	slices.SortFunc(rankedCandidates, func(a, b string) int {
		_, selectedA := s.selectedPkgs[a]
		_, selectedB := s.selectedPkgs[b]
		if selectedA != selectedB {
			if selectedA {
				return -1
			}

			return 1
		}

		if leftmostSatisfiedAlternative[a] != leftmostSatisfiedAlternative[b] {
			return cmp.Compare(leftmostSatisfiedAlternative[a], leftmostSatisfiedAlternative[b])
		}

		_, directA := direct[a]
		_, directB := direct[b]
		if directA != directB {
			if directA {
				return -1
			}

			return 1
		}

		numClausesA := len(s.resolver.expandedDepends[a]) + len(s.resolver.expandedPreDepends[a])
		numClausesB := len(s.resolver.expandedDepends[b]) + len(s.resolver.expandedPreDepends[b])
		if numClausesA != numClausesB {
			return cmp.Compare(numClausesA, numClausesB)
		}

		return cmp.Compare(a, b)
	})

	return rankedCandidates
}

func (s *state) backtrack(failure *deadEnd) error {
	for len(s.decisions) > 0 {
		d := s.decisions[len(s.decisions)-1]
		d.rejectedCandidates = append(d.rejectedCandidates, rejectedCandidate{
			pkg:    d.choices[d.choiceIdx],
			reason: failure.reason,
			chain:  failure.chain,
		})

		nextIdx := d.choiceIdx + 1
		if nextIdx < len(d.choices) {
			d.choiceIdx = nextIdx
			for _, pkg := range s.trail[d.trailLen:] {
				delete(s.selectedPkgs, pkg)
			}
			s.trail = s.trail[:d.trailLen]
			s.excludedPkgs = maps.Clone(d.excludedSnapshot)
			s.queue = slices.Clone(d.queueSnapshot)
			s.enqueue(d.choices[d.choiceIdx], d.chain)

			return nil
		}

		s.exhaustedDecisions = append(s.exhaustedDecisions, d)
		s.decisions = s.decisions[:len(s.decisions)-1]
	}

	return s.buildError(failure)
}

func (s *state) buildError(endpoint *deadEnd) error {
	type childKey struct {
		parent       *decision
		parentChoice string
	}

	err := &ResolutionError{}

	childDecisions := make(map[childKey][]*decision)
	for _, d := range s.exhaustedDecisions {
		if d.parent == nil {
			continue
		}

		k := childKey{
			parent:       d.parent,
			parentChoice: d.parentChoice,
		}
		childDecisions[k] = append(childDecisions[k], d)
	}

	selections := map[*decision]failedSelection{}
	for _, root := range s.exhaustedDecisions {
		if root.parent != nil || len(root.rejectedCandidates) == 0 {
			continue
		}

		_ = graph.WalkTree(root, func(d *decision) ([]*decision, error) {
			var children []*decision
			for _, candidate := range d.rejectedCandidates {
				k := childKey{
					parent:       d,
					parentChoice: candidate.pkg,
				}
				children = append(children, childDecisions[k]...)
			}

			return children, nil
		}, graph.PostOrder, func(d *decision, _ int) error {
			selection := failedSelection{
				chain: d.chain,
			}

			for _, candidate := range d.rejectedCandidates {
				child := failedSelection{
					candidate: candidate.pkg,
					reason:    candidate.reason,
					chain:     candidate.chain[len(d.chain):],
				}
				k := childKey{
					parent:       d,
					parentChoice: candidate.pkg,
				}
				for _, c := range childDecisions[k] {
					child.subSelections = append(child.subSelections, selections[c])
				}
				selection.subSelections = append(selection.subSelections, child)
			}

			selections[d] = selection

			return nil
		})

		err.failedSelections = append(err.failedSelections, selections[root])
	}
	if len(err.failedSelections) == 0 {
		err.failedSelections = append(err.failedSelections, failedSelection{
			reason: endpoint.reason,
			chain:  endpoint.chain,
		})
	}

	return err
}

func (s *state) enqueue(name string, chain []string) {
	s.queue = append(s.queue, pendingSelection{
		directPkg: name,
		chain:     chain,
	})
}

func (s *state) explainNoSatisfiers(clause []dependency.Possibility) string {
	explanations := make([]string, 0, len(clause))
	for _, possibility := range clause {
		pkg := s.resolver.index.Package(possibility.Name)

		switch {
		case pkg != nil && possibility.Version != nil:
			explanations = append(explanations, fmt.Sprintf("%s has version %s but needs %s %s", possibility.Name, pkg.stanza.Version,
				possibility.Version.Operator, possibility.Version.Number))

		case pkg != nil && !s.resolver.archMatches(possibility):
			explanations = append(explanations, possibility.Name+" does not match arch qualifier")

		case pkg != nil:
			explanations = append(explanations, possibility.Name+" exists but does not satisfy the dependency")

		case len(s.resolver.providedBy[possibility.Name]) > 0:
			explanations = append(explanations, fmt.Sprintf("%s is virtual, providers [%s] don't satisfy constraint", possibility.Name,
				strings.Join(s.resolver.providedBy[possibility.Name], ", ")))

		default:
			explanations = append(explanations, possibility.Name+" not in index")
		}
	}

	return strings.Join(explanations, "; ")
}

func (*state) formatClause(clause []dependency.Possibility) string {
	parts := make([]string, 0, len(clause))
	for _, possibility := range clause {
		part := possibility.Name
		if possibility.Version != nil {
			part += fmt.Sprintf(" (%s %s)", possibility.Version.Operator, possibility.Version.Number)
		}
		parts = append(parts, part)
	}

	return strings.Join(parts, " | ")
}
