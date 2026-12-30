package debian

import (
	"fmt"
	"slices"
	"strings"

	"pault.ag/go/debian/control"
	"pault.ag/go/debian/dependency"
)

// BinaryPackage is a binary package that a source's debian/control declares, with the package names that its relations spell out.
type BinaryPackage struct {
	Name     string
	Depends  []string
	Provides []string
}

// BinaryPackages returns the binary packages that a source's debian/control declares as buildable for each arch.
func BinaryPackages(controlPath string, arches []string) (map[string][]BinaryPackage, error) {
	ctrl, err := control.ParseControlFile(controlPath)
	if err != nil {
		return nil, fmt.Errorf("cannot parse debian/control: %w", err)
	}

	binaryPackages := make(map[string][]BinaryPackage, len(arches))
	for _, arch := range arches {
		var targetArch *dependency.Arch
		targetArch, err = dependency.ParseArch(arch)
		if err != nil {
			return nil, fmt.Errorf("invalid arch %q: %w", arch, err)
		}

		var pkgs []BinaryPackage
		for _, stanza := range ctrl.Binaries {
			if !builtForArch(stanza.Architectures, targetArch) {
				continue
			}

			pkgs = append(pkgs, BinaryPackage{
				Name:     stanza.Package,
				Depends:  spelledOutNames(targetArch, stanza.PreDepends, stanza.Depends),
				Provides: spelledOutNames(targetArch, stanza.Provides),
			})
		}
		binaryPackages[arch] = pkgs
	}

	return binaryPackages, nil
}

func builtForArch(declaredArches []dependency.Arch, targetArch *dependency.Arch) bool {
	if slices.Contains(declaredArches, dependency.All) {
		return true
	}

	return new(dependency.ArchSet{
		Architectures: declaredArches,
	}).Matches(targetArch)
}

func spelledOutNames(targetArch *dependency.Arch, deps ...dependency.Dependency) []string {
	var names []string
	for _, dep := range deps {
		for _, relation := range dep.Relations {
			for _, possibility := range relation.Possibilities {
				if possibility.Substvar || possibility.Name == "" || strings.Contains(possibility.Name, "$") {
					continue
				}
				if possibility.Architectures != nil && !possibility.Architectures.Matches(targetArch) {
					continue
				}

				names = append(names, possibility.Name)
			}
		}
	}

	return names
}
