package debian

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"pault.ag/go/debian/control"
	"pault.ag/go/debian/dependency"
)

// Index is an binary package index keyed by package name and virtual package name.
type Index struct {
	packages  map[string]*Package
	providers map[string][]*Package
	all       []*Package
}

// Package is a binary package stanza enriched with pre-parsed dependency relations and the essential flag.
type Package struct {
	stanza *control.BinaryIndex

	depends    dependency.Dependency
	preDepends dependency.Dependency
	conflicts  dependency.Dependency
	breaks     dependency.Dependency
	provides   dependency.Dependency
	Essential  bool
}

// NewIndex returns an empty Index.
func NewIndex() *Index {
	return &Index{
		packages:  make(map[string]*Package),
		providers: make(map[string][]*Package),
	}
}

// LoadIndex parses a deb822 Packages file and returns a populated index.
func LoadIndex(r io.Reader) (*Index, error) {
	binaryPackageStanzas, err := control.ParseBinaryIndex(bufio.NewReader(r))
	if err != nil {
		return nil, fmt.Errorf("cannot parse Packages index: %w", err)
	}

	index := NewIndex()
	for i := range binaryPackageStanzas {
		var pkg *Package
		pkg, err = newPackage(&binaryPackageStanzas[i])
		if err != nil {
			return nil, fmt.Errorf("cannot parse stanza %d: %w", i, err)
		}

		_, ok := index.packages[pkg.stanza.Package]
		if ok {
			return nil, fmt.Errorf("duplicate package %q", pkg.stanza.Package)
		}

		index.add(pkg)
	}

	return index, nil
}

func newPackage(binaryPackageStanzas *control.BinaryIndex) (*Package, error) {
	pkg := &Package{
		stanza: binaryPackageStanzas,
	}

	if pkg.stanza.SHA256 == "" {
		pkg.stanza.SHA256 = binaryPackageStanzas.Values["Sha256"]
	}

	switch {
	case pkg.stanza.Package == "":
		return nil, errors.New("missing Package field")

	case pkg.stanza.Version.Empty():
		return nil, errors.New("missing Version field")

	case pkg.stanza.Maintainer == "":
		return nil, errors.New("missing Maintainer field")

	case pkg.stanza.Architecture.CPU == "":
		return nil, errors.New("missing Architecture field")

	case pkg.stanza.Description == "":
		return nil, errors.New("missing Description field")

	// case pkg.stanza.Size == 0:
	//	 return nil, errors.New("missing Size field")
	case pkg.stanza.SHA256 == "":
		return nil, errors.New("missing SHA256 field")
	}

	var err error
	pkg.depends, err = parseDepField(binaryPackageStanzas.Values, "Depends")
	if err != nil {
		return nil, fmt.Errorf("cannot parse Depends of package %q: %w", binaryPackageStanzas.Package, err)
	}

	pkg.preDepends, err = parseDepField(binaryPackageStanzas.Values, "Pre-Depends")
	if err != nil {
		return nil, fmt.Errorf("cannot parse Pre-Depends of package %q: %w", binaryPackageStanzas.Package, err)
	}

	pkg.conflicts, err = parseDepField(binaryPackageStanzas.Values, "Conflicts")
	if err != nil {
		return nil, fmt.Errorf("cannot parse Conflicts of package %q: %w", binaryPackageStanzas.Package, err)
	}

	pkg.breaks, err = parseDepField(binaryPackageStanzas.Values, "Breaks")
	if err != nil {
		return nil, fmt.Errorf("cannot parse Breaks of package %q: %w", binaryPackageStanzas.Package, err)
	}

	pkg.provides, err = parseDepField(binaryPackageStanzas.Values, "Provides")
	if err != nil {
		return nil, fmt.Errorf("cannot parse Provides of package %q: %w", binaryPackageStanzas.Package, err)
	}

	pkg.Essential = strings.TrimSpace(binaryPackageStanzas.Values["Essential"]) == "yes"

	return pkg, nil
}

func parseDepField(values map[string]string, field string) (dependency.Dependency, error) {
	rawDep := strings.TrimSpace(values[field])
	if rawDep == "" {
		return dependency.Dependency{}, nil
	}

	dep, err := dependency.Parse(rawDep)
	if err != nil {
		return dependency.Dependency{}, err
	}

	return *dep, nil
}

// Package returns the binary package name.
func (pkg *Package) Package() string {
	return pkg.stanza.Package
}

// Version returns the version of the package.
func (pkg *Package) Version() string {
	return pkg.stanza.Version.String()
}

// Architecture returns the architecture of the package.
func (pkg *Package) Architecture() string {
	return pkg.stanza.Values["Architecture"]
}

// Filename returns the path of the package's .deb in its archive, or an empty string if the index does not say.
func (pkg *Package) Filename() string {
	return pkg.stanza.Filename
}

// SHA256 returns the hex-encoded SHA256 of the package's .deb.
func (pkg *Package) SHA256() string {
	return pkg.stanza.SHA256
}

// Dependencies returns the set of package names named in the Depends and Pre-Depends relations.
func (pkg *Package) Dependencies() map[string]struct{} {
	deps := make(map[string]struct{})
	for _, dep := range []dependency.Dependency{pkg.preDepends, pkg.depends} {
		for _, relation := range dep.Relations {
			for _, possibility := range relation.Possibilities {
				if possibility.Name != "" {
					deps[possibility.Name] = struct{}{}
				}
			}
		}
	}

	return deps
}

// Package returns the package with the given name, or nil if absent.
func (idx *Index) Package(pkg string) *Package {
	return idx.packages[pkg]
}

// Providers returns the packages that declare Provides for the given virtual name.
func (idx *Index) Providers(pkg string) []*Package {
	return idx.providers[pkg]
}

// AllPackages returns a copy of every package in insertion order.
func (idx *Index) AllPackages() []*Package {
	packages := make([]*Package, len(idx.all))
	copy(packages, idx.all)

	return packages
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)

	return n, err
}

// WriteTo serializes the index as a deb822 Packages stream, one paragraph per package, in insertion order, separated by blank lines.
func (idx *Index) WriteTo(w io.Writer) (int64, error) {
	cw := &countingWriter{
		w: w,
	}
	for i, pkg := range idx.all {
		if i > 0 {
			_, err := cw.Write([]byte{'\n'})
			if err != nil {
				return cw.n, fmt.Errorf("cannot write separator: %w", err)
			}
		}

		err := pkg.stanza.WriteTo(cw)
		if err != nil {
			return cw.n, fmt.Errorf("cannot write stanza: %w", err)
		}
	}

	return cw.n, nil
}

// EssentialPackages returns all packages marked essential.
func (idx *Index) EssentialPackages() []*Package {
	var essential []*Package
	for _, pkg := range idx.all {
		if pkg.Essential {
			essential = append(essential, pkg)
		}
	}

	return essential
}

// Add inserts pkg, replacing any existing entry with the same name and updating the providers map.
func (idx *Index) Add(pkg *Package) {
	idx.add(pkg)
}

// Overlay returns a new index that has the entries of overlay adding or overwriting its entries.
func (idx *Index) Overlay(overlay *Index) *Index {
	result := &Index{
		packages:  make(map[string]*Package, len(idx.packages)+len(overlay.packages)),
		providers: make(map[string][]*Package),
	}

	for _, pkg := range idx.all {
		result.add(pkg)
	}

	for _, pkg := range overlay.all {
		result.add(pkg)
	}

	return result
}

// Merge overlays overlay's entries onto idx in place, overwriting any with the same name.
func (idx *Index) Merge(overlay *Index) {
	for _, pkg := range overlay.all {
		idx.add(pkg)
	}
}

// Subset returns a new index containing only the named packages. Unknown names are silently skipped.
func (idx *Index) Subset(packages []string) *Index {
	subset := &Index{
		packages:  make(map[string]*Package, len(packages)),
		providers: make(map[string][]*Package),
	}

	for _, p := range packages {
		pkg, ok := idx.packages[p]
		if ok {
			subset.add(pkg)
		}
	}

	return subset
}

func (idx *Index) add(pkg *Package) {
	existingPkg, ok := idx.packages[pkg.stanza.Package]
	if ok {
		for i, p := range idx.all {
			if p.stanza.Package == pkg.stanza.Package {
				idx.all[i] = pkg

				break
			}
		}
		idx.packages[pkg.stanza.Package] = pkg

		for _, relation := range existingPkg.provides.Relations {
			for _, possibility := range relation.Possibilities {
				if possibility.Name == "" {
					continue
				}

				providers := idx.providers[possibility.Name]
				for i, p := range providers {
					if p == existingPkg {
						idx.providers[possibility.Name] = append(providers[:i], providers[i+1:]...)

						break
					}
				}
			}
		}

		for _, relation := range pkg.provides.Relations {
			for _, possibility := range relation.Possibilities {
				if possibility.Name != "" {
					idx.providers[possibility.Name] = append(idx.providers[possibility.Name], pkg)
				}
			}
		}

		return
	}

	idx.all = append(idx.all, pkg)
	idx.packages[pkg.stanza.Package] = pkg
	for _, relation := range pkg.provides.Relations {
		for _, possibility := range relation.Possibilities {
			if possibility.Name != "" {
				idx.providers[possibility.Name] = append(idx.providers[possibility.Name], pkg)
			}
		}
	}
}
