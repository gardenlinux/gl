package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"github.com/stretchr/testify/require"
)

// fakeArchive is a Debian archive on a fakeServer, both under the path of the current archive and under the one of a snapshot.
type fakeArchive struct {
	server     *fakeServer
	maintainer *Maintainer
	key        *openpgp.Entity

	suite      string
	validUntil time.Time
	sources    []string
	packages   map[string][]string
}

func newKey(t *testing.T) *openpgp.Entity {
	t.Helper()
	key, err := openpgp.NewEntity("Archive Key", "", "archive@example.org", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	require.NoError(t, err)

	return key
}

func newFakeArchive(t *testing.T) *fakeArchive {
	t.Helper()
	server := newFakeServer(t)
	a := &fakeArchive{
		server:     server,
		maintainer: newTestMaintainer(t, server),
		key:        newKey(t),
		suite:      "testing",
		validUntil: time.Now().Add(time.Hour),
		packages:   make(map[string][]string),
	}
	var keyring bytes.Buffer
	require.NoError(t, a.key.Serialize(&keyring))
	a.maintainer.cfg.Keyring = filepath.Join(t.TempDir(), "keyring.gpg")
	writeFile(t, a.maintainer.cfg.Keyring, keyring.String())

	return a
}

func (a *fakeArchive) addPool(path, content string) {
	a.server.add("/debian/"+path, content)
	a.server.add("/archive/debian/"+testSnapshot+"/"+path, content)
}

func (a *fakeArchive) addSource(name, version, format string, files map[string]string) {
	stanza := fmt.Sprintf("Package: %s\nFormat: %s\nVersion: %s\nDirectory: pool/%s\nChecksums-Sha256:\n", name, format, version, name)
	for _, file := range slices.Sorted(maps.Keys(files)) {
		stanza += fmt.Sprintf(" %s %d %s\n", sha256Of(files[file]), len(files[file]), file)
		a.addPool("pool/"+name+"/"+file, files[file])
	}
	a.sources = append(a.sources, stanza)
}

func (a *fakeArchive) addTool(tool testTool, arches ...string) {
	a.addPool(tool.poolPath(), tool.content)
	for _, arch := range arches {
		a.packages[arch] = append(a.packages[arch], tool.stanza())
	}
}

func (a *fakeArchive) release(t *testing.T) string {
	t.Helper()
	files := map[string]string{
		"main/source/Sources.xz": xzCompressed(t, strings.Join(a.sources, "\n")),
	}
	for arch, stanzas := range a.packages {
		files["main/binary-"+arch+"/Packages.xz"] = xzCompressed(t, strings.Join(stanzas, "\n"))
	}
	text := "Suite: " + a.suite + "\nCodename: forky\nValid-Until: " + a.validUntil.UTC().Format(time.RFC1123) + "\nSHA256:\n"
	for path, content := range files {
		text += fmt.Sprintf(" %s %d %s\n", sha256Of(content), len(content), path)
		a.addPool("dists/testing/"+path, content)
	}

	return text
}

func (a *fakeArchive) publish(t *testing.T) {
	t.Helper()
	a.addPool("dists/testing/InRelease", signed(t, a.key, a.release(t)))
}

func signed(t *testing.T, key *openpgp.Entity, text string) string {
	t.Helper()
	var out bytes.Buffer
	w, err := clearsign.Encode(&out, key.PrivateKey, nil)
	require.NoError(t, err)
	_, err = w.Write([]byte(text))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	return out.String()
}

func gzipped(t *testing.T, content string) string {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	_, err := w.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	return out.String()
}

func xzCompressed(t *testing.T, content string) string {
	t.Helper()
	c := exec.CommandContext(testCtx(t), "xz", "--compress", "--stdout")
	c.Stdin = strings.NewReader(content)
	out, err := c.Output()
	require.NoError(t, err)

	return string(out)
}

// tarred creates an archive. A name with a slash at the end is a directory, and "-> target" after a name makes it a link.
func tarred(t *testing.T, files map[string]string, headers ...*tar.Header) string {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, header := range headers {
		require.NoError(t, w.WriteHeader(header))
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path, target, isLink := strings.Cut(name, " -> ")
		header := &tar.Header{Name: path, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg}
		switch {
		case isLink:
			header = &tar.Header{Name: path, Mode: 0o777, Linkname: target, Typeflag: tar.TypeSymlink}
		case strings.HasSuffix(path, "/"):
			header = &tar.Header{Name: path, Mode: 0o755, Typeflag: tar.TypeDir}
		case strings.HasSuffix(path, "/rules"):
			header.Mode = 0o755
		}
		require.NoError(t, w.WriteHeader(header))
		if header.Size > 0 {
			_, err := w.Write([]byte(files[name]))
			require.NoError(t, err)
		}
	}
	require.NoError(t, w.Close())

	return out.String()
}

func TestOpenArchive_Rejects(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		change func(t *testing.T, a *fakeArchive)
		err    string
	}{
		"signature of another key": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				a.addPool("dists/testing/InRelease", signed(t, newKey(t), a.release(t)))
			},
			err: "cannot verify signature: openpgp: signature made by unknown entity",
		},
		"changed after it was signed": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				text := signed(t, a.key, a.release(t))
				a.addPool("dists/testing/InRelease", strings.Replace(text, "Codename: forky", "Codename: other", 1))
			},
			err: "cannot verify signature: openpgp: invalid signature",
		},
		"no signature": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				a.addPool("dists/testing/InRelease", a.release(t))
			},
			err: "missing signature",
		},
		"text before the signed part": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				a.addPool("dists/testing/InRelease", "Suite: testing\n\n"+signed(t, a.key, a.release(t)))
			},
			err: "missing signature",
		},
		"another suite": {
			change: func(_ *testing.T, a *fakeArchive) {
				a.suite = "unstable"
			},
			err: `expected suite "testing", got "unstable"`,
		},
		"outdated": {
			change: func(_ *testing.T, a *fakeArchive) {
				a.validUntil = time.Now().Add(-time.Hour)
			},
			err: "only valid until",
		},
		"no keyring": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				require.NoError(t, os.Remove(a.maintainer.cfg.Keyring))
			},
			err: "cannot read keyring",
		},
		"invalid keyring": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				writeFile(t, a.maintainer.cfg.Keyring, "not a key")
			},
			err: "cannot parse keyring",
		},
		"index with another content": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				a.publish(t)
				a.addPool("dists/testing/main/source/Sources.xz", xzCompressed(t, "Package: evil\n"))
			},
			err: "invalid hash: expected",
		},
		"source file with another content": {
			change: func(t *testing.T, a *fakeArchive) {
				t.Helper()
				a.publish(t)
				a.addPool("pool/pkg/pkg_1.0-1.debian.tar.gz", "evil")
			},
			err: "invalid hash: expected " + sha256Of("x") + ", got " + sha256Of("evil"),
		},
		"no InRelease": {
			change: func(_ *testing.T, a *fakeArchive) {
				a.maintainer.cfg.Suite = "unknown"
			},
			err: "404 Not Found",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newFakeArchive(t)
			a.addSource("pkg", "1.0-1", "3.0 (quilt)", map[string]string{"pkg_1.0-1.debian.tar.gz": "x"})
			test.change(t, a)
			_, published := a.server.files["/debian/dists/testing/InRelease"]
			if !published {
				a.publish(t)
			}
			err := a.maintainer.Import(testCtx(t), []string{"pkg"}, "", "", "")
			require.ErrorContains(t, err, test.err)
			require.NoDirExists(t, filepath.Join(a.maintainer.packages, "pkg"))
		})
	}
}

func TestOpenArchive_Snapshot(t *testing.T) {
	t.Parallel()
	a := newFakeArchive(t)
	a.validUntil = time.Now().Add(-time.Hour)
	a.publish(t)
	archive, err := a.maintainer.openArchive(testCtx(t), "forky", testSnapshot)
	require.ErrorContains(t, err, "404 Not Found", "the codename is another directory")
	require.Nil(t, archive)

	archive, err = a.maintainer.openArchive(testCtx(t), "testing", testSnapshot)
	require.NoError(t, err, "a snapshot is always outdated")
	require.Equal(t, a.server.url+"/archive/debian/"+testSnapshot, archive.url)
	require.ErrorContains(t, archive.readIndex(testCtx(t), "main/binary-arm64/Packages.xz", nil), `no "main/binary-arm64/Packages.xz" in suite "testing"`)

	_, err = a.maintainer.openArchive(testCtx(t), "testing", "2026-06-11")
	require.ErrorContains(t, err, `invalid snapshot "2026-06-11": expected a time like 20260611T120000Z`)
}
