package maintainer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"pault.ag/go/debian/control"
	"pault.ag/go/debian/version"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/debian"
)

type archive struct {
	url       string
	suite     string
	hashes    map[string]string
	downloads *downloader
}

func (m *Maintainer) openArchive(ctx context.Context, suite, snapshot string) (*archive, error) {
	a := &archive{
		url:       m.cfg.ArchiveURL,
		suite:     suite,
		hashes:    make(map[string]string),
		downloads: newDownloader(m.store),
	}
	if snapshot != "" {
		_, err := time.Parse("20060102T150405Z", snapshot)
		if err != nil {
			return nil, fmt.Errorf("invalid snapshot %q: expected a time like 20260611T120000Z", snapshot)
		}
		a.url = m.cfg.SnapshotURL + "/archive/debian/" + snapshot
	}

	raw, err := a.downloads.get(ctx, a.url+"/dists/"+suite+"/InRelease")
	if err != nil {
		return nil, err
	}

	var release *control.Paragraph
	release, err = verifyRelease(raw, m.cfg.Keyring)
	if err != nil {
		return nil, fmt.Errorf("invalid InRelease of %q: %w", a.url, err)
	}

	if release.Values["Suite"] != suite && release.Values["Codename"] != suite {
		return nil, fmt.Errorf("invalid InRelease of %q: expected suite %q, got %q", a.url, suite, release.Values["Suite"])
	}
	if snapshot == "" && release.Values["Valid-Until"] != "" {
		var validUntil time.Time
		validUntil, err = time.Parse(time.RFC1123, release.Values["Valid-Until"])
		if err != nil {
			return nil, fmt.Errorf("invalid InRelease of %q: %w", a.url, err)
		}
		if time.Now().After(validUntil) {
			return nil, fmt.Errorf("invalid InRelease of %q: only valid until %s", a.url, validUntil)
		}
	}

	for line := range strings.Lines(release.Values["SHA256"]) {
		fields := strings.Fields(line)
		if len(fields) == 3 {
			a.hashes[fields[2]] = fields[0]
		}
	}

	return a, nil
}

func verifyRelease(raw []byte, keyringPath string) (*control.Paragraph, error) {
	rawKeyring, err := os.ReadFile(keyringPath)
	if err != nil {
		return nil, fmt.Errorf("cannot read keyring: %w", err)
	}

	var keyring openpgp.EntityList
	keyring, err = openpgp.ReadKeyRing(bytes.NewReader(rawKeyring))
	if err != nil {
		return nil, fmt.Errorf("cannot parse keyring %q: %w", keyringPath, err)
	}

	var reader *control.ParagraphReader
	reader, err = control.NewParagraphReader(bytes.NewReader(raw), &keyring)
	if err != nil {
		return nil, fmt.Errorf("cannot verify signature: %w", err)
	}
	if reader.Signer() == nil {
		return nil, errors.New("missing signature")
	}

	return reader.Next()
}

func (a *archive) sourcePackages(ctx context.Context, names []string, wantedVersion string) (map[string]*control.SourceIndex, error) {
	pkgs := make(map[string]*control.SourceIndex, len(names))
	err := a.readIndex(ctx, "main/source/Sources.xz", func(r io.Reader) error {
		reader, inErr := control.NewParagraphReader(r, nil)
		if inErr != nil {
			return inErr
		}

		for {
			var paragraph *control.Paragraph
			paragraph, inErr = reader.Next()
			if errors.Is(inErr, io.EOF) {
				return nil
			}
			if inErr != nil {
				return fmt.Errorf("cannot read index of source packages: %w", inErr)
			}

			name := paragraph.Values["Package"]
			if !slices.Contains(names, name) || (wantedVersion != "" && paragraph.Values["Version"] != wantedVersion) {
				continue
			}

			pkg := &control.SourceIndex{}
			inErr = control.UnpackFromParagraph(*paragraph, pkg)
			if inErr != nil {
				return fmt.Errorf("invalid source package %q: %w", name, inErr)
			}
			if pkgs[name] == nil || version.Compare(pkg.Version, pkgs[name].Version) > 0 {
				pkgs[name] = pkg
			}
		}
	})
	if err != nil {
		return nil, err
	}

	for _, name := range names {
		if pkgs[name] == nil {
			return nil, fmt.Errorf("no source package %q in suite %q of %q", strings.TrimSpace(name+" "+wantedVersion), a.suite, a.url)
		}
	}

	return pkgs, nil
}

func (a *archive) binaryPackages(ctx context.Context, arch string) (*debian.Index, error) {
	var index *debian.Index
	err := a.readIndex(ctx, "main/binary-"+arch+"/Packages.xz", func(r io.Reader) error {
		var inErr error
		index, inErr = debian.LoadIndex(r)

		return inErr
	})
	if err != nil {
		return nil, err
	}

	return index, nil
}

func (a *archive) readIndex(ctx context.Context, indexPath string, read func(io.Reader) error) error {
	hash, ok := a.hashes[indexPath]
	if !ok {
		return fmt.Errorf("no %q in suite %q of %q", indexPath, a.suite, a.url)
	}

	suiteURL := a.url + "/dists/" + a.suite + "/"
	_, err := a.downloads.download(ctx, hash, []string{suiteURL + path.Dir(indexPath) + "/by-hash/SHA256/" + hash, suiteURL + indexPath}, false)
	if err != nil {
		return err
	}

	return cas.Get(ctx, a.downloads.store, hash, func(r io.Reader) error {
		return decompress(ctx, r, indexPath, read)
	})
}
