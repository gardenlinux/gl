package debian_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/debian"
)

// --- Index tests ---

const basicPackages = `Package: coreutils
Version: 9.1-1
Architecture: amd64
Maintainer: test
Description: test
Essential: yes
Priority: required
Depends: libc6 (>= 2.34), libselinux1 (>= 3.1~)
Pre-Depends: libacl1 (>= 2.2.23)
Conflicts: timeout
Provides: textutils, shellutils, fileutils
Filename: pool/main/c/coreutils/coreutils_9.1-1_amd64.deb
Size: 8123456
SHA256: abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890

Package: libc6
Version: 2.36-9
Architecture: amd64
Maintainer: test
Description: test
Priority: required
Provides: libc6-amd64 (= 2.36-9)
Filename: pool/main/g/glibc/libc6_2.36-9_amd64.deb
Size: 2800000
SHA256: bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb

Package: bash
Version: 5.2-2
Architecture: amd64
Maintainer: test
Description: test
Priority: important
Depends: libc6 (>= 2.36), libtinfo6 (>= 6.3)
Breaks: bash-completion (<< 1:2.1-4.1~)
Filename: pool/main/b/bash/bash_5.2-2_amd64.deb
Size: 1500000
SHA256: cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc

Package: virtual-provider
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Priority: optional
Provides: mail-transport-agent, smtp-server (= 2.0)
Filename: pool/main/v/vp/virtual-provider_1.0_amd64.deb
Size: 100
SHA256: dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd
`

func TestLoadBasic(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)
	require.Len(t, idx.AllPackages(), 4)
}

func TestLoad_MissingVersion(t *testing.T) {
	t.Parallel()
	stanza := "Package: foo\nArchitecture: amd64\nMaintainer: t\nDescription: t\nSHA256: " +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"
	_, err := debian.LoadIndex(strings.NewReader(stanza))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing Version")
}

func TestLoad_MissingMaintainer(t *testing.T) {
	t.Parallel()
	stanza := "Package: foo\nVersion: 1.0\nArchitecture: amd64\nDescription: t\nSHA256: " +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"
	_, err := debian.LoadIndex(strings.NewReader(stanza))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing Maintainer")
}

func TestLoad_MissingArchitecture(t *testing.T) {
	t.Parallel()
	stanza := "Package: foo\nVersion: 1.0\nMaintainer: t\nDescription: t\nSHA256: " +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"
	_, err := debian.LoadIndex(strings.NewReader(stanza))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing Architecture")
}

func TestLoad_MissingDescription(t *testing.T) {
	t.Parallel()
	stanza := "Package: foo\nVersion: 1.0\nArchitecture: amd64\nMaintainer: t\nSHA256: " +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"
	_, err := debian.LoadIndex(strings.NewReader(stanza))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing Description")
}

func TestLoad_MissingSHA256(t *testing.T) {
	t.Parallel()
	stanza := "Package: foo\nVersion: 1.0\nArchitecture: amd64\nMaintainer: t\nDescription: t\n"
	_, err := debian.LoadIndex(strings.NewReader(stanza))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing SHA256")
}

func TestLoad_Sha256LowercaseFallback(t *testing.T) {
	t.Parallel()
	// Some indexes use "Sha256" instead of "SHA256"; newPackage should pick it up.
	stanza := "Package: foo\nVersion: 1.0\nArchitecture: amd64\nMaintainer: t\nDescription: t\nSha256: " +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"
	idx, err := debian.LoadIndex(strings.NewReader(stanza))
	require.NoError(t, err)
	pkg := idx.Package("foo")
	require.NotNil(t, pkg)
	require.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", pkg.SHA256())
}

func TestLoad_DuplicatePackage(t *testing.T) {
	t.Parallel()
	stanza := "Package: foo\nVersion: 1.0\nArchitecture: amd64\nMaintainer: t\nDescription: t\nSHA256: " +
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n\n" +
		"Package: foo\nVersion: 2.0\nArchitecture: amd64\nMaintainer: t\nDescription: t\nSHA256: " +
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"
	_, err := debian.LoadIndex(strings.NewReader(stanza))
	require.Error(t, err)
	require.Contains(t, err.Error(), `duplicate package "foo"`)
}

func TestGet(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	pkg := idx.Package("coreutils")
	require.NotNil(t, pkg)
	require.Equal(t, "coreutils", pkg.Package())
	require.True(t, pkg.Essential)
	require.Equal(t, "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890", pkg.SHA256())
}

func TestDependencies(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	pkg := idx.Package("coreutils")
	require.NotNil(t, pkg)
	// libacl1 comes from Pre-Depends; libc6/libselinux1 from Depends.
	require.Equal(t, map[string]struct{}{
		"libacl1":     {},
		"libc6":       {},
		"libselinux1": {},
	}, pkg.Dependencies())
}

func TestDependenciesEmpty(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	pkg := idx.Package("libc6")
	require.NotNil(t, pkg)
	require.Empty(t, pkg.Dependencies())
}

func TestGetNotFound(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)
	require.Nil(t, idx.Package("nonexistent"))
}

func TestProviders(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	providers := idx.Providers("textutils")
	require.Len(t, providers, 1)
	require.Equal(t, "coreutils", providers[0].Package())

	providers = idx.Providers("shellutils")
	require.Len(t, providers, 1)
	require.Equal(t, "coreutils", providers[0].Package())

	providers = idx.Providers("mail-transport-agent")
	require.Len(t, providers, 1)
	require.Equal(t, "virtual-provider", providers[0].Package())

	providers = idx.Providers("smtp-server")
	require.Len(t, providers, 1)
	require.Equal(t, "virtual-provider", providers[0].Package())

	require.Empty(t, idx.Providers("nonexistent-virtual"))
}

func TestProvidesWithVersion(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	providers := idx.Providers("libc6-amd64")
	require.Len(t, providers, 1)
	require.Equal(t, "libc6", providers[0].Package())
}

func TestEssentialPackages(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	ess := idx.EssentialPackages()
	require.Len(t, ess, 1)
	require.Equal(t, "coreutils", ess[0].Package())
}

func TestAll(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	all := idx.AllPackages()
	require.Len(t, all, 4)

	all[0] = nil
	require.NotNil(t, idx.Package("coreutils"))
}

func TestMerge(t *testing.T) {
	t.Parallel()
	base := `Package: foo
Version: 1.0-1
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/foo.deb
Size: 100
SHA256: aaaa

Package: bar
Version: 2.0-1
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/bar.deb
Size: 200
SHA256: bbbb
`
	overlay := `Package: foo
Version: 1.1-1
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/foo_1.1.deb
Size: 110
SHA256: aaaa11

Package: baz
Version: 3.0-1
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/baz.deb
Size: 300
SHA256: cccc
`
	idxBase, err := debian.LoadIndex(strings.NewReader(base))
	require.NoError(t, err)
	idxOverlay, err := debian.LoadIndex(strings.NewReader(overlay))
	require.NoError(t, err)

	merged := idxBase.Overlay(idxOverlay)
	require.Len(t, merged.AllPackages(), 3)

	require.NotNil(t, merged.Package("foo"))
	require.Equal(t, "aaaa11", merged.Package("foo").SHA256())
	require.NotNil(t, merged.Package("bar"))
	require.Equal(t, "bbbb", merged.Package("bar").SHA256())
	require.NotNil(t, merged.Package("baz"))
	require.Equal(t, "cccc", merged.Package("baz").SHA256())

	require.Equal(t, "aaaa", idxBase.Package("foo").SHA256())
	require.Nil(t, idxBase.Package("baz"))
}

func TestMergeProviders(t *testing.T) {
	t.Parallel()
	base := `Package: foo
Version: 1.0-1
Architecture: amd64
Maintainer: test
Description: test
Provides: virtual-x
Filename: pool/foo.deb
Size: 100
SHA256: aaaa
`
	overlay := `Package: bar
Version: 2.0-1
Architecture: amd64
Maintainer: test
Description: test
Provides: virtual-x
Filename: pool/bar.deb
Size: 200
SHA256: bbbb
`
	idxBase, err := debian.LoadIndex(strings.NewReader(base))
	require.NoError(t, err)
	idxOverlay, err := debian.LoadIndex(strings.NewReader(overlay))
	require.NoError(t, err)

	merged := idxBase.Overlay(idxOverlay)
	providers := merged.Providers("virtual-x")
	require.Len(t, providers, 2)

	names := make(map[string]struct{})
	for _, p := range providers {
		names[p.Package()] = struct{}{}
	}
	_, hasFoo := names["foo"]
	_, hasBar := names["bar"]
	require.True(t, hasFoo)
	require.True(t, hasBar)
}

func TestEmptyIndex(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(""))
	require.NoError(t, err)

	require.Empty(t, idx.AllPackages())
	require.Nil(t, idx.Package("foo"))
	require.Empty(t, idx.Providers("foo"))
	require.Empty(t, idx.EssentialPackages())
	require.Empty(t, idx.AllPackages())
}

func TestNewIndexEmpty(t *testing.T) {
	t.Parallel()
	idx := debian.NewIndex()
	require.Empty(t, idx.AllPackages())
	require.Nil(t, idx.Package("foo"))
	require.Empty(t, idx.Providers("foo"))
	require.Empty(t, idx.EssentialPackages())
	require.Empty(t, idx.AllPackages())
}

func TestMissingOptionalFields(t *testing.T) {
	t.Parallel()
	input := `Package: minimal-pkg
Version: 0.1
Architecture: all
Maintainer: test
Description: test
Filename: pool/minimal.deb
Size: 100
SHA256: eeee
`
	idx, err := debian.LoadIndex(strings.NewReader(input))
	require.NoError(t, err)
	pkg := idx.Package("minimal-pkg")
	require.NotNil(t, pkg)
	require.False(t, pkg.Essential)
}

func TestMissingPackageField(t *testing.T) {
	t.Parallel()
	input := `Version: 1.0
Architecture: amd64
Filename: pool/foo.deb
Size: 1
SHA256: aaa
`
	_, err := debian.LoadIndex(strings.NewReader(input))
	require.Error(t, err)
}

func TestRealWorldStanza(t *testing.T) {
	t.Parallel()
	input := `Package: apt
Version: 2.6.1
Installed-Size: 4307
Maintainer: APT Development Team <deity@lists.debian.org>
Architecture: amd64
Replaces: apt-transport-https (<< 1.5~alpha4~), apt-utils (<< 1.3~exp2~)
Provides: apt-transport-https (= 2.6.1)
Depends: adduser, gpgv | gpgv2 | gpgv1, libapt-pkg6.0 (>= 2.6.1), debian-archive-keyring, libc6 (>= 2.34), libgcc-s1 (>= 3.0), libstdc++6 (>= 11), libsystemd0, libudev1
Recommends: ca-certificates
Breaks: apt-transport-https (<< 1.5~alpha4~), apt-utils (<< 1.3~exp2~), aptitude (<< 0.8.10)
Essential: yes
Description: commandline package manager
Section: admin
Priority: required
Filename: pool/main/a/apt/apt_2.6.1_amd64.deb
Size: 1521664
SHA256: deadbeef
`
	idx, err := debian.LoadIndex(strings.NewReader(input))
	require.NoError(t, err)

	pkg := idx.Package("apt")
	require.NotNil(t, pkg)
	require.True(t, pkg.Essential)

	providers := idx.Providers("apt-transport-https")
	require.Len(t, providers, 1)
	require.Equal(t, "apt", providers[0].Package())

	ess := idx.EssentialPackages()
	require.Len(t, ess, 1)
	require.Equal(t, "apt", ess[0].Package())
}

func TestDuplicatePackageName(t *testing.T) {
	t.Parallel()
	input := `Package: dup
Version: 1.0-1
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/dup_1.0.deb
Size: 100
SHA256: aaaa

Package: dup
Version: 2.0-1
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/dup_2.0.deb
Size: 200
SHA256: bbbb
`
	_, err := debian.LoadIndex(strings.NewReader(input))
	require.Error(t, err)
	require.Contains(t, err.Error(), "duplicate package")
}

func TestSub(t *testing.T) {
	t.Parallel()
	idx, err := debian.LoadIndex(strings.NewReader(basicPackages))
	require.NoError(t, err)

	sub := idx.Subset([]string{"bash", "libc6", "missing"})
	require.Len(t, sub.AllPackages(), 2)
	require.NotNil(t, sub.Package("bash"))
	require.NotNil(t, sub.Package("libc6"))
	require.Nil(t, sub.Package("coreutils"))
}

func TestAddReplacesExisting(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "foo", version: "1.0", provides: "virtual-x"},
		{name: "bar", version: "2.0"},
	})
	require.Len(t, idx.AllPackages(), 2)
	require.Len(t, idx.Providers("virtual-x"), 1)

	replacement := buildIndex(t, []pkgSpec{
		{name: "foo", version: "1.5", provides: "virtual-y"},
	}).Package("foo")
	require.NotNil(t, replacement)
	idx.Add(replacement)

	require.Len(t, idx.AllPackages(), 2)
	// Old Provides is gone, new Provides is searchable.
	require.Empty(t, idx.Providers("virtual-x"))
	require.Len(t, idx.Providers("virtual-y"), 1)
}

func TestAddNew(t *testing.T) {
	t.Parallel()
	idx := buildIndex(t, []pkgSpec{
		{name: "foo", version: "1.0"},
	})
	newPkg := buildIndex(t, []pkgSpec{
		{name: "bar", version: "2.0", provides: "virtual-y"},
	}).Package("bar")
	require.NotNil(t, newPkg)
	idx.Add(newPkg)

	require.Len(t, idx.AllPackages(), 2)
	require.NotNil(t, idx.Package("bar"))
	require.Len(t, idx.Providers("virtual-y"), 1)
}

func TestSizeRejectsNonNumeric(t *testing.T) {
	t.Parallel()
	input := `Package: badsize
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
Filename: pool/badsize.deb
Size: notanumber
SHA256: abcd
`
	_, err := debian.LoadIndex(strings.NewReader(input))
	require.Error(t, err)
}

func TestLoadInvalidDepends(t *testing.T) {
	t.Parallel()
	cases := []struct {
		field string
		key   string
	}{
		{field: "Depends", key: "Depends"},
		{field: "Pre-Depends", key: "Pre-Depends"},
		{field: "Conflicts", key: "Conflicts"},
		{field: "Breaks", key: "Breaks"},
		{field: "Provides", key: "Provides"},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			input := fmt.Sprintf(`Package: bad
Version: 1.0
Architecture: amd64
Maintainer: test
Description: test
%s: foo (
Filename: pool/bad.deb
Size: 1
SHA256: deadbeef
`, tc.field)
			_, err := debian.LoadIndex(strings.NewReader(input))
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.key)
		})
	}
}

func TestPackage_ArchiveFields(t *testing.T) {
	t.Parallel()
	index, err := debian.LoadIndex(strings.NewReader(`Package: foo
Version: 1:1.0-1+b1
Architecture: all
Maintainer: test
Description: test
Filename: pool/main/f/foo/foo_1.0-1+b1_all.deb
SHA256: deadbeef
`))
	require.NoError(t, err)
	pkg := index.Package("foo")
	require.Equal(t, "1:1.0-1+b1", pkg.Version())
	require.Equal(t, "all", pkg.Architecture())
	require.Equal(t, "pool/main/f/foo/foo_1.0-1+b1_all.deb", pkg.Filename())
}
