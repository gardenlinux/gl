package debian_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/debian"
)

const multiArchControl = `Source: example
Maintainer: nobody <nobody@localhost>

Package: everywhere-all
Architecture: all
Description: an arch-independent binary

Package: everywhere-any
Architecture: any
Description: a binary built for any arch

Package: amd64-only
Architecture: amd64
Description: a binary built only for amd64

Package: multi
Architecture: amd64 arm64
Description: a binary built for two arches
`

func TestBinaryPackages_ArchFiltering(t *testing.T) {
	t.Parallel()
	path := writeControl(t, multiArchControl)

	binaries, err := debian.BinaryPackages(path, []string{"arm64", "amd64"})
	require.NoError(t, err)
	require.Equal(t, []string{"everywhere-all", "everywhere-any", "multi"}, binaryPackageNames(binaries["arm64"]))
	require.Equal(t, []string{"everywhere-all", "everywhere-any", "amd64-only", "multi"}, binaryPackageNames(binaries["amd64"]))
}

func binaryPackageNames(pkgs []debian.BinaryPackage) []string {
	names := make([]string, 0, len(pkgs))
	for _, pkg := range pkgs {
		names = append(names, pkg.Name)
	}

	return names
}

const relationsControl = `Source: example
Maintainer: nobody <nobody@localhost>

Package: tool
Architecture: any
Pre-Depends: ${shlibs:Depends}, base (>= 1)
Depends: ${misc:Depends}, first | second (<< 2), libonlyamd64 [amd64], libnotamd64 [!amd64], multi-${arch:Suffix}
# A comment between the relations is not a relation.
 , last:any
Recommends: recommended
Suggests: suggested
Provides: virtual, versioned (= 1.0), ${tool:Provides}
Description: a binary package with every kind of relation

Package: standalone
Architecture: any
Depends: ${misc:Depends}
Description: a binary package whose relations are all substituted
`

func TestBinaryPackages_Relations(t *testing.T) {
	t.Parallel()
	path := writeControl(t, relationsControl)

	binaries, err := debian.BinaryPackages(path, []string{"arm64", "amd64"})
	require.NoError(t, err)
	require.Equal(t, []debian.BinaryPackage{
		{
			Name:     "tool",
			Depends:  []string{"base", "first", "second", "libnotamd64", "last"},
			Provides: []string{"virtual", "versioned"},
		},
		{
			Name: "standalone",
		},
	}, binaries["arm64"])
	require.Equal(t, []string{"base", "first", "second", "libonlyamd64", "last"}, binaries["amd64"][0].Depends)
}

func TestBinaryPackages_MissingFile(t *testing.T) {
	t.Parallel()
	_, err := debian.BinaryPackages(filepath.Join(t.TempDir(), "nonexistent"), []string{"arm64"})
	require.Error(t, err)
}
