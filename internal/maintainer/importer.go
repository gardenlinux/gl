package maintainer

import (
	"context"
	"crypto/sha1" //nolint:gosec // The snapshot server identifies files by their SHA1.
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v4"
	"pault.ag/go/debian/control"
	"pault.ag/go/debian/version"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/debian"
	"github.com/gardenlinux/gl/internal/log"
)

const newBuildConfig = "build_profiles: [nocheck, noudeb]\nbuild_options: [nocheck]\ndepends: []\n"

type importer struct {
	maintainer *Maintainer
	archive    *archive
	changelogs *debian.ChangelogGrammar
}

func (i *importer) importPackage(ctx context.Context, pkg *control.SourceIndex, mayDowngrade bool) error {
	name := pkg.Package
	srcDir := filepath.Join(i.maintainer.packages, name, "src")
	currentVersion, err := i.readVersion(srcDir)
	if err != nil {
		return err
	}
	exists := currentVersion != ""

	if exists {
		err = i.validateType(name)
		if err != nil {
			return err
		}
	}

	newVersion := pkg.Version.String()
	if exists {
		var current version.Version
		current, err = version.Parse(currentVersion)
		if err != nil {
			return fmt.Errorf("invalid version %q: %w", currentVersion, err)
		}

		order := version.Compare(pkg.Version, current)
		if order == 0 || (order < 0 && !mayDowngrade) {
			log.Info(ctx, "Already up to date", "package", name, "version", currentVersion, "newest", newVersion)

			return nil
		}
	}

	var newSources sourceList
	newSources, err = i.downloadSources(ctx, pkg)
	if err != nil {
		return err
	}

	var newDebian tree
	var leftOut []string
	newDebian, leftOut, err = unpackPackaging(ctx, i.maintainer.store, newSources.Packaging)
	if err != nil {
		return err
	}

	var oldDebian, ours tree
	if exists {
		oldDebian, err = i.readOldPackaging(ctx, name)
		if err != nil {
			return err
		}

		ours, err = readTree(srcDir)
		if err != nil {
			return err
		}
	}

	m := &merger{
		oldLabel: "Debian " + currentVersion,
		newLabel: "Debian " + newVersion,
	}
	var merged tree
	merged, err = m.mergeTrees(ctx, oldDebian, ours, newDebian)
	if err != nil {
		return err
	}
	if isDiff(newSources.Packaging.Name) {
		merged[sourceFormatPath] = treeFile{
			mode:    modeFile,
			content: "3.0 (quilt)\n",
		}
	}

	err = merged.replace(srcDir, ours)
	if err != nil {
		return err
	}

	err = newSources.write(i.maintainer.sourcesPath(name))
	if err != nil {
		return err
	}

	buildPath := filepath.Join(i.maintainer.packages, name, "build.yml")
	_, err = os.Stat(buildPath)
	if errors.Is(err, fs.ErrNotExist) {
		err = os.WriteFile(buildPath, []byte(newBuildConfig), 0o644)
	}
	if err != nil {
		return fmt.Errorf("cannot create build.yml: %w", err)
	}

	log.Info(ctx, "Imported", "package", name, "version", newVersion, "previous", currentVersion)
	if len(leftOut) > 0 {
		log.Info(ctx, "Left out what a definition cannot contain", "package", name, "paths", leftOut)
	}
	if readBuildDepends(merged) != readBuildDepends(ours) {
		log.Info(ctx, "Build dependencies have changed, gl pkg lock pins the tools for them", "package", name)
	}
	if len(m.conflicts) > 0 {
		return fmt.Errorf("conflicts to resolve: %s", strings.Join(m.conflicts, ", "))
	}

	return nil
}

func (i *importer) readVersion(srcDir string) (string, error) {
	f, err := os.Open(filepath.Join(srcDir, "debian/changelog"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("cannot open changelog: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	var entry debian.ChangelogEntry
	entry, err = i.changelogs.NewParser(f).Next()
	if err != nil {
		return "", fmt.Errorf("cannot parse changelog: %w", err)
	}

	err = f.Close()
	if err != nil {
		return "", fmt.Errorf("cannot close changelog: %w", err)
	}

	return entry.Version, nil
}

func (i *importer) validateType(name string) error {
	raw, err := os.ReadFile(filepath.Join(i.maintainer.packages, name, "build.yml"))
	if err != nil {
		return fmt.Errorf("cannot read build.yml: %w", err)
	}

	var build struct {
		PkgType string `yaml:"pkg_type"`
	}
	err = yaml.Unmarshal(raw, &build)
	if err != nil {
		return fmt.Errorf("cannot parse build.yml: %w", err)
	}
	if build.PkgType == "debian-kernel" {
		return errors.New("packages with pkg_type debian-kernel have to be updated by hand, because their definition leaves out the files that Debian's packaging generates")
	}

	return nil
}

func (i *importer) downloadSources(ctx context.Context, pkg *control.SourceIndex) (sourceList, error) {
	switch pkg.Format {
	case "1.0", "3.0 (native)", "3.0 (quilt)":

	default:
		return sourceList{}, fmt.Errorf("unsupported source format %q", pkg.Format)
	}

	var sources sourceList
	for _, f := range pkg.ChecksumsSha256 {
		if strings.HasSuffix(f.Filename, ".dsc") || strings.HasSuffix(f.Filename, ".asc") {
			continue
		}

		file, err := i.downloadSource(ctx, pkg.Directory, f.Filename, f.Hash)
		if err != nil {
			return sourceList{}, err
		}

		if strings.Contains(f.Filename, ".orig.tar.") || strings.Contains(f.Filename, ".orig-") {
			sources.Sources = append(sources.Sources, file)

			continue
		}
		if sources.Packaging.Name != "" {
			return sourceList{}, fmt.Errorf("invalid source package: both %q and %q are the packaging", sources.Packaging.Name, f.Filename)
		}
		sources.Packaging = file
	}
	if sources.Packaging.Name == "" {
		return sourceList{}, errors.New("invalid source package: missing packaging")
	}

	return sources, nil
}

func (i *importer) downloadSource(ctx context.Context, dir, name, hash string) (sourceFile, error) {
	url := i.archive.url + "/" + dir + "/" + name
	_, err := i.archive.downloads.download(ctx, hash, []string{url}, true)
	if err != nil {
		return sourceFile{}, err
	}

	var snapshotURL string
	snapshotURL, err = i.maintainer.snapshotURL(ctx, hash, name)
	if err != nil {
		return sourceFile{}, err
	}

	return sourceFile{
		Name: name,
		Hash: hash,
		URLs: []string{url, snapshotURL},
	}, nil
}

func (i *importer) readOldPackaging(ctx context.Context, name string) (tree, error) {
	sources, err := readSourceList(i.maintainer.sourcesPath(name))
	if err != nil {
		return nil, err
	}
	if sources.Packaging.Name == "" {
		return nil, fmt.Errorf("missing packaging in %q", i.maintainer.sourcesPath(name))
	}

	_, err = i.archive.downloads.download(ctx, sources.Packaging.Hash, sources.Packaging.URLs, true)
	if err != nil {
		return nil, err
	}

	var files tree
	files, _, err = unpackPackaging(ctx, i.maintainer.store, sources.Packaging)
	if err != nil {
		return nil, err
	}

	return files, nil
}

func readBuildDepends(files tree) string {
	reader, err := control.NewParagraphReader(strings.NewReader(files["debian/control"].content), nil)
	if err != nil {
		return ""
	}

	var source *control.Paragraph
	source, err = reader.Next()
	if err != nil {
		return ""
	}

	return strings.Join([]string{source.Values["Build-Depends"], source.Values["Build-Depends-Arch"], source.Values["Build-Depends-Indep"]}, "\n")
}

func (m *Maintainer) snapshotURL(ctx context.Context, hash, name string) (string, error) {
	h := sha1.New() //nolint:gosec // The snapshot server identifies files by their SHA1.
	err := cas.Get(ctx, m.store, hash, func(r io.Reader) error {
		_, inErr := io.Copy(h, r)

		return inErr
	})
	if err != nil {
		return "", fmt.Errorf("cannot hash %q: %w", name, err)
	}

	return m.cfg.SnapshotURL + "/file/" + hex.EncodeToString(h.Sum(nil)) + "/" + name, nil
}
