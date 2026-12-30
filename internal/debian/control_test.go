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
	require.ElementsMatch(t, []string{"everywhere-all", "everywhere-any", "multi"}, binaries["arm64"])
	require.ElementsMatch(t, []string{"everywhere-all", "everywhere-any", "amd64-only", "multi"}, binaries["amd64"])
}

func TestBinaryPackages_MissingFile(t *testing.T) {
	t.Parallel()
	_, err := debian.BinaryPackages(filepath.Join(t.TempDir(), "nonexistent"), []string{"arm64"})
	require.Error(t, err)
}
