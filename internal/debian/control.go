package debian

import (
	"fmt"
	"slices"

	"pault.ag/go/debian/control"
	"pault.ag/go/debian/dependency"
)

// BinaryPackages returns the names of the binary packages that a source's debian/control declares as buildable for each arch.
func BinaryPackages(controlPath string, arches []string) (map[string][]string, error) {
	ctrl, err := control.ParseControlFile(controlPath)
	if err != nil {
		return nil, fmt.Errorf("cannot parse debian/control: %w", err)
	}

	binaryPackages := make(map[string][]string, len(arches))
	for _, arch := range arches {
		var targetArch *dependency.Arch
		targetArch, err = dependency.ParseArch(arch)
		if err != nil {
			return nil, fmt.Errorf("invalid arch %q: %w", arch, err)
		}

		var names []string
		for _, stanza := range ctrl.Binaries {
			if builtForArch(stanza.Architectures, targetArch) {
				names = append(names, stanza.Package)
			}
		}
		binaryPackages[arch] = names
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
