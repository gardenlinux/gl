package maintainer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"

	"pault.ag/go/debian/control"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/debian"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

//nolint:gochecknoinits // Required for automatic registration.
func init() {
	module.RegisterConfigType((*Maintainer)(nil), &maintainerConfig{})
}

// Maintainer gets the inputs of the package definitions and new versions of them from Debian.
type Maintainer struct {
	*module.Base

	packages   string
	rootfsDeps string
	cfg        maintainerConfig
	store      cas.CAS
}

type maintainerConfig struct {
	ArchiveURL  string `mapstructure:"archive_url"`
	SnapshotURL string `mapstructure:"snapshot_url"`
	Keyring     string `mapstructure:"keyring"`
	Suite       string `mapstructure:"suite"`
	Snapshot    string `mapstructure:"snapshot"`
}

// NewMaintainer creates a maintainer of the definitions in the directory packages and of the tools behind the file rootfsDeps.
func NewMaintainer(b *module.Base, packages, rootfsDeps string) *Maintainer {
	return &Maintainer{
		Base:       b,
		packages:   packages,
		rootfsDeps: rootfsDeps,
	}
}

// Configure configures a maintainer.
func (m *Maintainer) Configure(rawCfg map[string]any) error {
	err := module.ParseConfig(rawCfg, &m.cfg)
	if err != nil {
		return err
	}

	for name, value := range map[string]string{
		"archive_url":  m.cfg.ArchiveURL,
		"snapshot_url": m.cfg.SnapshotURL,
		"keyring":      m.cfg.Keyring,
		"suite":        m.cfg.Suite,
		"snapshot":     m.cfg.Snapshot,
	} {
		if value == "" {
			return fmt.Errorf("missing %s", name)
		}
	}

	m.cfg.Keyring, err = filepath.Abs(m.cfg.Keyring)
	if err != nil {
		return fmt.Errorf("cannot determine absolute path for keyring: %w", err)
	}

	return module.RegisterTypeRef(m.Base, m, &m.store)
}

// Configurables returns configurable entities in support of the module system.
func (*Maintainer) Configurables() []module.Configurable {
	return nil
}

// Fetch downloads the inputs of the named packages that the CAS does not have. Without names, it does so for all packages and the rootfs.
func (m *Maintainer) Fetch(ctx context.Context, names, arches []string) error {
	err := validateNames(names)
	if err != nil {
		return err
	}

	var locks []toolLock
	if len(names) == 0 {
		names, err = m.packageNames()
		if err != nil {
			return err
		}

		if m.rootfsDeps != "" {
			locks = append(locks, m.rootfsLock())
		}
	}

	urls := make(map[string][]string)
	for _, name := range names {
		var sources sourceList
		sources, err = readSourceList(m.sourcesPath(name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot get sources of %q: %w", name, err)
		}
		for _, f := range sources.Sources {
			urls[f.Hash] = f.URLs
		}

		locks = append(locks, m.packageLock(name))
	}

	var indices []toolIndex
	tools := make(map[string]struct{})
	for _, lock := range locks {
		var lockIndices []toolIndex
		lockIndices, err = lock.readIndices(arches)
		if err != nil {
			return fmt.Errorf("cannot get tools of %q: %w", lock.name, err)
		}
		indices = append(indices, lockIndices...)

		for _, index := range lockIndices {
			for _, t := range index.tools {
				urls[t.Files[0].SHA256] = t.Files[0].URLs
				tools[t.Files[0].SHA256] = struct{}{}
			}
		}
	}

	err = newDownloader(m.store).downloadAll(ctx, urls)
	if err != nil {
		return err
	}

	var debs map[string]deb
	debs, err = readDebs(ctx, m.store, slices.Collect(maps.Keys(tools)))
	if err != nil {
		return err
	}
	for _, index := range indices {
		err = index.store(ctx, m.store, debs)
		if err != nil {
			return fmt.Errorf("cannot create index of the tools of %q: %w", index.name, err)
		}
	}
	log.Info(ctx, "All inputs are in the CAS", "packages", len(names), "files", len(urls), "indices", len(indices))

	return nil
}

func (m *Maintainer) packageNames() ([]string, error) {
	entries, err := os.ReadDir(m.packages)
	if err != nil {
		return nil, fmt.Errorf("cannot read packages directory: %w", err)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}

	return names, nil
}

// Import brings the named packages to the newest version in a suite, or to the given one, and keeps the changes that are not from Debian.
func (m *Maintainer) Import(ctx context.Context, names []string, suite, snapshot, wantedVersion string) error {
	err := validateNames(names)
	if err != nil {
		return err
	}
	if wantedVersion != "" && len(names) != 1 {
		return errors.New("a version needs exactly one package")
	}

	i := &importer{
		maintainer: m,
	}
	i.changelogs, err = debian.NewChangelogGrammar()
	if err != nil {
		return err
	}
	i.archive, err = m.openArchive(ctx, cmp.Or(suite, m.cfg.Suite), snapshot)
	if err != nil {
		return err
	}

	var pkgs map[string]*control.SourceIndex
	pkgs, err = i.archive.sourcePackages(ctx, names, wantedVersion)
	if err != nil {
		return err
	}

	var errs []error
	for _, name := range names {
		err = i.importPackage(ctx, pkgs[name], wantedVersion != "")
		if err != nil {
			errs = append(errs, fmt.Errorf("package %q: %w", name, err))
		}
	}

	return errors.Join(errs...)
}

// Lock resolves what the named packages and the rootfs need with a snapshot of Debian, and pins the tools that it selects.
func (m *Maintainer) Lock(ctx context.Context, names []string, rootfs bool, arches []string, suite, snapshot string) error {
	err := validateNames(names)
	if err != nil {
		return err
	}

	locks := make([]toolLock, 0, len(names)+1)
	for _, name := range names {
		locks = append(locks, m.packageLock(name))
	}
	if rootfs {
		if m.rootfsDeps == "" {
			return errors.New("missing rootfs_deps in the configuration")
		}
		locks = append(locks, m.rootfsLock())
	}
	if len(locks) == 0 {
		return errors.New("nothing to lock")
	}

	var a *archive
	a, err = m.openArchive(ctx, cmp.Or(suite, m.cfg.Suite), cmp.Or(snapshot, m.cfg.Snapshot))
	if err != nil {
		return err
	}

	pkgs := make([][]*debian.Package, len(locks))
	urls := make(map[string][]string)
	for _, arch := range arches {
		var index *debian.Index
		index, err = a.binaryPackages(ctx, arch)
		if err != nil {
			return err
		}

		var resolver *debian.Resolver
		resolver, err = debian.NewResolver(index, arch)
		if err != nil {
			return err
		}

		for i, lock := range locks {
			var closure *debian.Index
			closure, err = lock.resolve(index, resolver)
			if err != nil {
				return fmt.Errorf("cannot resolve tools of %q for %s: %w", lock.name, arch, err)
			}

			for _, pkg := range closure.AllPackages() {
				pkgs[i] = append(pkgs[i], pkg)
				urls[pkg.SHA256()] = []string{a.url + "/" + pkg.Filename()}
			}
		}
	}

	err = a.downloads.downloadAll(ctx, urls)
	if err != nil {
		return err
	}

	var debs map[string]deb
	debs, err = readDebs(ctx, m.store, slices.Collect(maps.Keys(urls)))
	if err != nil {
		return err
	}
	for i, lock := range locks {
		var list toolList
		list, err = m.newToolList(ctx, a.url, pkgs[i])
		if err != nil {
			return fmt.Errorf("cannot create list of the tools of %q: %w", lock.name, err)
		}

		err = lock.write(ctx, m.store, list, arches, debs)
		if err != nil {
			return fmt.Errorf("cannot lock tools of %q: %w", lock.name, err)
		}
		log.Info(ctx, "Locked tools", "for", lock.name, "tools", len(list.Tools), "snapshot", cmp.Or(snapshot, m.cfg.Snapshot))
	}

	return nil
}

func (m *Maintainer) newToolList(ctx context.Context, archiveURL string, pkgs []*debian.Package) (toolList, error) {
	tools := make(map[string]tool)
	for _, pkg := range pkgs {
		t, ok := tools[pkg.Package()]
		if !ok {
			t = tool{
				Name:    pkg.Package(),
				Version: pkg.Version(),
			}
		}
		if slices.ContainsFunc(t.Files, func(f toolFile) bool {
			return f.SHA256 == pkg.SHA256()
		}) {
			continue
		}

		snapshotURL, err := m.snapshotURL(ctx, pkg.SHA256(), path.Base(pkg.Filename()))
		if err != nil {
			return toolList{}, err
		}

		t.Files = append(t.Files, toolFile{
			Arch:   pkg.Architecture(),
			SHA256: pkg.SHA256(),
			URLs:   []string{archiveURL + "/" + pkg.Filename(), snapshotURL},
		})
		tools[pkg.Package()] = t
	}

	return toolList{
		Tools: slices.SortedFunc(maps.Values(tools), compareTools),
	}, nil
}

func validateNames(names []string) error {
	nameRegex, err := regexp.Compile(`^[a-z0-9][a-z0-9+.-]+$`)
	if err != nil {
		return fmt.Errorf("cannot compile name regex: %w", err)
	}

	for _, name := range names {
		if !nameRegex.MatchString(name) {
			return fmt.Errorf("invalid name of a source package: %q", name)
		}
	}

	return nil
}

func (m *Maintainer) sourcesPath(name string) string {
	return filepath.Join(m.packages, name, "sources.yml")
}

func (m *Maintainer) rootfsLock() toolLock {
	return toolLock{
		name:      "rootfs",
		toolsPath: filepath.Join(filepath.Dir(m.rootfsDeps), "rootfs_tools.yml"),
		depsPath:  m.rootfsDeps,
		resolve:   resolveEssentials,
	}
}

func resolveEssentials(index *debian.Index, resolver *debian.Resolver) (*debian.Index, error) {
	var requirements []debian.Requirement
	for _, pkg := range index.EssentialPackages() {
		requirements = append(requirements, debian.Requirement{
			Alternatives: []debian.Alternative{{
				Name: pkg.Package(),
			}},
		})
	}

	return resolver.Resolve(requirements)
}

func (m *Maintainer) packageLock(name string) toolLock {
	return toolLock{
		name:      name,
		toolsPath: filepath.Join(m.packages, name, "build_tools.yml"),
		depsPath:  filepath.Join(m.packages, name, "build_deps.yml"),
		resolve: func(_ *debian.Index, resolver *debian.Resolver) (*debian.Index, error) {
			var build struct {
				BuildProfiles []string `yaml:"build_profiles"`
			}
			err := readYAML(filepath.Join(m.packages, name, "build.yml"), &build)
			if err != nil {
				return nil, err
			}

			return resolver.ResolveBuildDeps(filepath.Join(m.packages, name, "src/debian/control"), build.BuildProfiles)
		},
	}
}
