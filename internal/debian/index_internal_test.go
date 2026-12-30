package debian

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"pault.ag/go/debian/control"
	"pault.ag/go/debian/dependency"
)

const depParsingPackages = `Package: coreutils
Version: 9.1-1
Architecture: amd64
Maintainer: test
Description: test
Depends: libc6 (>= 2.34), libselinux1 (>= 3.1~)
Pre-Depends: libacl1 (>= 2.2.23)
Conflicts: timeout
Provides: textutils, shellutils, fileutils
Filename: pool/main/c/coreutils/coreutils_9.1-1_amd64.deb
Size: 8123456
SHA256: abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890

Package: bash
Version: 5.2-2
Architecture: amd64
Maintainer: test
Description: test
Depends: libc6 (>= 2.36), libtinfo6 (>= 6.3)
Breaks: bash-completion (<< 1:2.1-4.1~)
Filename: pool/main/b/bash/bash_5.2-2_amd64.deb
Size: 1500000
SHA256: cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc

Package: minimal
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/minimal.deb
Size: 100
SHA256: dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
`

func TestNewPackage_DependencyParsing(t *testing.T) {
	t.Parallel()
	idx, err := LoadIndex(strings.NewReader(depParsingPackages))
	require.NoError(t, err)
	pkg := idx.Package("coreutils")
	require.NotNil(t, pkg)

	require.Len(t, pkg.depends.Relations, 2)
	require.Equal(t, "libc6", pkg.depends.Relations[0].Possibilities[0].Name)
	require.NotNil(t, pkg.depends.Relations[0].Possibilities[0].Version)
	require.Equal(t, ">=", pkg.depends.Relations[0].Possibilities[0].Version.Operator)
	require.Equal(t, "2.34", pkg.depends.Relations[0].Possibilities[0].Version.Number)
	require.Equal(t, "libselinux1", pkg.depends.Relations[1].Possibilities[0].Name)

	require.Len(t, pkg.preDepends.Relations, 1)
	require.Equal(t, "libacl1", pkg.preDepends.Relations[0].Possibilities[0].Name)

	require.Len(t, pkg.conflicts.Relations, 1)
	require.Equal(t, "timeout", pkg.conflicts.Relations[0].Possibilities[0].Name)

	require.Len(t, pkg.provides.Relations, 3)
}

func TestNewPackage_Breaks(t *testing.T) {
	t.Parallel()
	idx, err := LoadIndex(strings.NewReader(depParsingPackages))
	require.NoError(t, err)
	pkg := idx.Package("bash")
	require.NotNil(t, pkg)

	require.Len(t, pkg.breaks.Relations, 1)
	require.Equal(t, "bash-completion", pkg.breaks.Relations[0].Possibilities[0].Name)
	require.NotNil(t, pkg.breaks.Relations[0].Possibilities[0].Version)
	require.Equal(t, "<<", pkg.breaks.Relations[0].Possibilities[0].Version.Operator)
}

func TestNewPackage_EmptyDependencyFields(t *testing.T) {
	t.Parallel()
	idx, err := LoadIndex(strings.NewReader(depParsingPackages))
	require.NoError(t, err)
	pkg := idx.Package("minimal")
	require.NotNil(t, pkg)

	require.Empty(t, pkg.depends.Relations)
	require.Empty(t, pkg.preDepends.Relations)
	require.Empty(t, pkg.conflicts.Relations)
	require.Empty(t, pkg.provides.Relations)
	require.Empty(t, pkg.breaks.Relations)
}

func TestNewPackage_StanzaFields(t *testing.T) {
	t.Parallel()
	idx, err := LoadIndex(strings.NewReader(depParsingPackages))
	require.NoError(t, err)
	pkg := idx.Package("coreutils")
	require.NotNil(t, pkg)

	require.Equal(t, "coreutils", pkg.stanza.Package)
	require.Equal(t, "9.1-1", pkg.stanza.Version.String())
	require.Equal(t, "amd64", pkg.stanza.Architecture.CPU)
	require.Equal(t, "pool/main/c/coreutils/coreutils_9.1-1_amd64.deb", pkg.stanza.Filename)
	require.Equal(t, 8123456, pkg.stanza.Size)
	require.Equal(t, "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890", pkg.stanza.SHA256)
}

func TestAdd_ReplaceSkipsSubstvarInOldProvides(t *testing.T) {
	t.Parallel()
	// add's replacement path walks oldPkg.Provides to remove stale provider
	// entries. A substvar Possibility (empty Name, set by pault.ag for
	// ${foo:Provides}) must be skipped. Constructed directly because deb822
	// inputs in our tests don't produce substvars in Provides.
	idx := NewIndex()
	oldPkg := &Package{
		stanza: &control.BinaryIndex{
			Package: "foo",
		},
		provides: dependency.Dependency{
			Relations: []dependency.Relation{{
				Possibilities: []dependency.Possibility{{
					Name:     "",
					Substvar: true,
				}},
			}},
		},
	}
	idx.add(oldPkg)
	newPkg := &Package{
		stanza: &control.BinaryIndex{
			Package: "foo",
		},
	}
	idx.add(newPkg)
	require.Len(t, idx.all, 1)
	require.Same(t, newPkg, idx.packages["foo"])
}
