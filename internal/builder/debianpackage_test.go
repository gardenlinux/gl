package builder //nolint:testpackage // tests reach into unexported builder state

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/artifact"
)

func TestDebianPackage_KeyAndHash(t *testing.T) {
	t.Parallel()
	pkg := &debianPackage{
		name: "libc6",
		arch: "arm64",
	}
	require.Equal(t, "deb:libc6:arm64", pkg.Key())

	hash, err := pkg.Hash()
	require.NoError(t, err)

	// A debianPackage has no identifying characteristics of its own: its identity comes entirely from its Depends
	// (the build) and Includes (its siblings), which the engine folds in. So its own hash is a constant, the same
	// for every debianPackage regardless of name or arch.
	other := &debianPackage{
		name: "coreutils",
		arch: "amd64",
	}
	otherHash, err := other.Hash()
	require.NoError(t, err)
	require.Equal(t, hash, otherHash, "own hash carries no name or arch")
}

func TestDebianPackage_DependsOnItsBuild(t *testing.T) {
	t.Parallel()
	build := &debianPackageBuild{
		name: "glibc",
		arch: "arm64",
	}
	pkg := &debianPackage{
		name:  "libc6",
		arch:  "arm64",
		build: build,
	}
	require.Equal(t, []string{build.Key()}, pkg.Depends())
}

func TestDebianPackage_IncludesSiblings(t *testing.T) {
	t.Parallel()
	sibling := &debianPackage{
		name: "libc6-dev",
		arch: "arm64",
	}
	pkg := &debianPackage{
		name:     "libc6",
		arch:     "arm64",
		siblings: []string{sibling.Key()},
	}
	require.Equal(t, []string{sibling.Key()}, pkg.Includes())
}

func TestDebianPackage_BuildSelectsOwnBlobs(t *testing.T) {
	t.Parallel()
	pkg := &debianPackage{
		name:  "libc6",
		build: &debianPackageBuild{name: "glibc"},
	}
	inputs := artifact.BlobHashes{
		"deb:libc6":         "debhash",
		"control:libc6":     "controlhash",
		"deb:libc6-dev":     "sibling-deb",
		"control:libc6-dev": "sibling-control",
	}

	result, err := pkg.Build(context.Background(), nil, inputs)
	require.NoError(t, err)
	require.ElementsMatch(t, []artifact.Blob{
		{Name: "deb:libc6", Hash: "debhash"},
		{Name: "control:libc6", Hash: "controlhash"},
	}, result.Blobs, "selects only its own deb + control from the delivered inputs")
}

func TestDebianPackage_BuildUnbuiltIsEmpty(t *testing.T) {
	t.Parallel()
	pkg := &debianPackage{
		name:  "gfortran-16",
		build: &debianPackageBuild{name: "gcc-16"},
	}
	inputs := artifact.BlobHashes{
		"unbuiltdeb:gfortran-16": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		"deb:gcc-16":             "gcchash",
	}

	result, err := pkg.Build(context.Background(), nil, inputs)
	require.NoError(t, err)
	require.Empty(t, result.Blobs, "an unbuilt package produces no blobs")
}

func TestDebianPackage_BuildUnaccountedIsError(t *testing.T) {
	t.Parallel()
	pkg := &debianPackage{
		name:  "gfortran-16",
		build: &debianPackageBuild{name: "gcc-16"},
	}
	// Neither deb+control nor unbuiltdeb present for gfortran-16.
	inputs := artifact.BlobHashes{
		"deb:gcc-16": "gcchash",
	}

	_, err := pkg.Build(context.Background(), nil, inputs)
	require.Error(t, err)
	require.Contains(t, err.Error(), "neither built nor marked unbuilt")
}

func TestDebianPackage_BuildDebWithoutControlIsError(t *testing.T) {
	t.Parallel()
	pkg := &debianPackage{
		name:  "libc6",
		build: &debianPackageBuild{name: "glibc"},
	}
	// deb present but control missing — treated as unaccounted (no unbuiltdeb either).
	inputs := artifact.BlobHashes{
		"deb:libc6": "debhash",
	}

	_, err := pkg.Build(context.Background(), nil, inputs)
	require.Error(t, err)
}
