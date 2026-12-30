package builder

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/mail"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/contenthash"
	"github.com/gardenlinux/gl/internal/debian"
	"github.com/gardenlinux/gl/internal/execenv"
	"github.com/gardenlinux/gl/internal/graph"
	"github.com/gardenlinux/gl/internal/log"
)

const (
	rootfsVersion = "1"

	layerPackages = "packages"
	layerTools    = "tools"
	layerChanges  = "changes"

	entryDir      = 'd'
	entryWhiteout = 'c'
)

type rootfs struct {
	builder   *Builder
	name      string
	arch      string
	packages  []*debianPackage
	toolsHash string
	depends   []string
}

func newRootfs(builder *Builder, name, arch string, pkgs []pkgDep) (*rootfs, error) {
	r := &rootfs{
		builder:  builder,
		name:     name,
		arch:     arch,
		packages: make([]*debianPackage, 0, len(pkgs)),
	}

	for _, entry := range pkgs {
		pkg, ok := builder.packages[entry.binary+":"+arch]
		if !ok {
			return nil, fmt.Errorf("package %q is not built for %s", entry.source+":"+entry.binary, arch)
		}
		if pkg.build.name != entry.source {
			return nil, fmt.Errorf("package %q is built by %q", entry.source+":"+entry.binary, pkg.build.name)
		}

		r.packages = append(r.packages, pkg)
	}
	slices.SortFunc(r.packages, func(a, b *debianPackage) int {
		return cmp.Compare(a.name, b.name)
	})
	r.packages = slices.Compact(r.packages)

	var err error
	r.toolsHash, err = r.readToolsHash()
	if err != nil {
		return nil, err
	}

	r.depends, err = r.findCandidates()
	if err != nil {
		return nil, fmt.Errorf("cannot find runtime dependencies: %w", err)
	}

	return r, nil
}

func (r *rootfs) readToolsHash() (string, error) {
	rawDeps, err := os.ReadFile(r.builder.cfg.RootfsDeps)
	if err != nil {
		return "", fmt.Errorf("cannot read rootfs_deps: %w", err)
	}

	var hashes map[string]string
	err = yaml.Unmarshal(rawDeps, &hashes)
	if err != nil {
		return "", fmt.Errorf("cannot parse rootfs_deps: %w", err)
	}

	hash, ok := hashes[r.arch]
	if !ok {
		return "", fmt.Errorf("rootfs_deps has no entry for arch %q", r.arch)
	}

	return hash, nil
}

func (r *rootfs) findCandidates() ([]string, error) {
	pkgs, err := graph.ReachableSet(r.packages, func(pkg *debianPackage) ([]*debianPackage, error) {
		var neighbors []*debianPackage
		for _, name := range pkg.runtimeDepends {
			neighbors = append(neighbors, r.builder.providers[name+":"+r.arch]...)
		}

		for _, key := range pkg.build.depends {
			buildDep := r.builder.packages[strings.TrimPrefix(key, "deb:")]
			for _, name := range buildDep.runtimeDepends {
				for _, provider := range r.builder.providers[name+":"+r.arch] {
					if provider.build == buildDep.build {
						neighbors = append(neighbors, provider)
					}
				}
			}
		}

		return neighbors, nil
	})
	if err != nil {
		return nil, err
	}

	var candidates []string
	for _, pkg := range pkgs {
		candidates = append(candidates, pkg.Key())
		candidates = append(candidates, pkg.build.depends...)
	}
	slices.Sort(candidates)

	return slices.Compact(candidates), nil
}

func (r *rootfs) Key() string {
	return "rootfs:" + r.name + ":" + r.arch
}

func (r *rootfs) Hash() (string, error) {
	parts := make([]string, 0, len(r.packages)+5)
	parts = append(parts, "rootfs", rootfsVersion, r.name, r.arch, r.toolsHash)
	for _, pkg := range r.packages {
		parts = append(parts, pkg.name)
	}

	return contenthash.Combine(parts...), nil
}

func (r *rootfs) Depends() []string {
	return r.depends
}

func (*rootfs) Includes() []string {
	return nil
}

func (r *rootfs) Build(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
	if r.arch != runtime.GOARCH {
		return artifact.Manifest{}, fmt.Errorf("cannot build arch %q on host arch %q", r.arch, runtime.GOARCH)
	}

	pkgs, err := r.resolvePackages(ctx, store, inputs)
	if err != nil {
		return artifact.Manifest{}, err
	}

	var tools *debian.Index
	tools, err = r.loadTools(ctx, store, pkgs)
	if err != nil {
		return artifact.Manifest{}, err
	}
	log.Debug(ctx, "Resolved rootfs", "pkgs", len(pkgs.AllPackages()), "tools", len(tools.AllPackages()))

	var epoch string
	epoch, err = r.sourceDateEpoch(pkgs)
	if err != nil {
		return artifact.Manifest{}, err
	}

	var tmpDir string
	tmpDir, err = os.MkdirTemp(r.builder.cfg.TempDir, "gl_*")
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot create temporary directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()
	var dir string
	dir, err = filepath.EvalSymlinks(tmpDir)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot resolve temporary directory %q: %w", tmpDir, err)
	}

	var mountNS execenv.ExecEnv
	mountNS, err = r.builder.env.Spawn(ctx, execenv.SpawnOpts{
		Kind:  execenv.SpawnKindMountNS,
		Umask: new(0o022),
	})
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot start mount namespace: %w", err)
	}
	defer func() {
		_ = mountNS.Stop(context.WithoutCancel(ctx))
	}()

	err = mountNS.Mount(ctx, "none", dir, "tmpfs", 0, "mode=0755")
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot mount tmpfs on %q: %w", dir, err)
	}

	log.Debug(ctx, "Extracting rootfs layers")
	err = r.extractLayer(ctx, store, mountNS, dir, layerPackages, pkgs, inputs)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot extract packages: %w", err)
	}
	err = r.extractLayer(ctx, store, mountNS, dir, layerTools, tools, nil)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot extract temporary tools: %w", err)
	}
	err = r.unregisterTools(ctx, mountNS, dir)
	if err != nil {
		return artifact.Manifest{}, err
	}

	log.Debug(ctx, "Configuring rootfs packages")
	err = r.configurePackages(ctx, mountNS, dir, pkgs, epoch)
	if err != nil {
		return artifact.Manifest{}, err
	}

	err = r.removeLeftovers(ctx, mountNS, dir)
	if err != nil {
		return artifact.Manifest{}, err
	}

	log.Debug(ctx, "Packing rootfs")
	var archiveHash string
	archiveHash, err = r.packArchive(ctx, store, mountNS, dir, epoch)
	if err != nil {
		return artifact.Manifest{}, err
	}

	var listHash string
	listHash, err = r.storePackageList(ctx, store, pkgs, inputs)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot put package list: %w", err)
	}

	err = mountNS.Stop(context.WithoutCancel(ctx))
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot stop mount namespace: %w", err)
	}

	err = os.RemoveAll(tmpDir)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot remove temporary directory %q: %w", tmpDir, err)
	}

	log.Info(ctx, "Stored rootfs", "archive", archiveHash, "packages", listHash)

	return artifact.Manifest{
		Blobs: []artifact.Blob{
			{
				Name: "rootfs:" + r.name,
				Hash: archiveHash,
			},
			{
				Name: "packages:" + r.name,
				Hash: listHash,
			},
		},
	}, nil
}

func (r *rootfs) resolvePackages(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (*debian.Index, error) {
	available, err := buildLocalIndex(ctx, store, inputs)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(r.packages))
	for _, pkg := range r.packages {
		if available.Package(pkg.name) == nil {
			return nil, fmt.Errorf("package %q is declared but not built by %q", pkg.name, pkg.build.name)
		}

		names = append(names, pkg.name)
	}

	var pkgs *debian.Index
	pkgs, err = r.resolveClosure(available, names)
	if err != nil {
		var unlisted []string
		var findErr error
		unlisted, findErr = r.findUnlisted(available, names)
		if findErr != nil {
			err = errors.Join(err, fmt.Errorf("cannot find unlisted packages: %w", findErr))
		}
		if len(unlisted) > 0 {
			err = fmt.Errorf("%w\nadd to the definition, because gl builds it but no debian/control names it as a dependency: %s", err, strings.Join(unlisted, ", "))
		}

		return nil, fmt.Errorf("cannot satisfy runtime dependencies of rootfs %q with packages built by gl: %w", r.name, err)
	}

	return pkgs, nil
}

func (r *rootfs) findUnlisted(available *debian.Index, names []string) ([]string, error) {
	closure, err := graph.ReachableSet(names, func(name string) ([]string, error) {
		pkgs := slices.Clone(available.Providers(name))
		pkg := available.Package(name)
		if pkg != nil {
			pkgs = append(pkgs, pkg)
		}

		deps := make(map[string]struct{})
		for _, p := range pkgs {
			maps.Copy(deps, p.Dependencies())
		}

		return slices.Sorted(maps.Keys(deps)), nil
	})
	if err != nil {
		return nil, err
	}

	var unlisted []string
	for _, name := range closure {
		if available.Package(name) != nil || len(available.Providers(name)) > 0 {
			continue
		}

		for _, pkg := range r.builder.providers[name+":"+r.arch] {
			unlisted = append(unlisted, pkg.build.name+":"+pkg.name)
		}
	}
	slices.Sort(unlisted)

	return slices.Compact(unlisted), nil
}

func (r *rootfs) loadTools(ctx context.Context, store cas.CAS, pkgs *debian.Index) (*debian.Index, error) {
	var index *debian.Index
	err := cas.Get(ctx, store, r.toolsHash, func(reader io.Reader) error {
		var inErr error
		index, inErr = debian.LoadIndex(reader)

		return inErr
	})
	if err != nil {
		return nil, fmt.Errorf("cannot get index of temporary tools: %w", explainMissingInput(err))
	}

	tools := debian.NewIndex()
	for _, tool := range index.AllPackages() {
		if pkgs.Package(tool.Package()) == nil {
			tools.Add(tool)
		}
	}

	return tools, nil
}

func (r *rootfs) sourceDateEpoch(pkgs *debian.Index) (string, error) {
	var epoch int64
	for _, pkg := range pkgs.AllPackages() {
		srcPkg := r.builder.packages[pkg.Package()+":"+r.arch].build.name
		changed, err := r.readChangelogDate(srcPkg)
		if err != nil {
			return "", fmt.Errorf("cannot get changelog date of %q: %w", srcPkg, err)
		}

		epoch = max(epoch, changed)
	}

	return strconv.FormatInt(epoch, 10), nil
}

func (r *rootfs) readChangelogDate(srcPkg string) (int64, error) {
	f, err := os.Open(filepath.Join(r.builder.cfg.Packages, srcPkg, "src/debian/changelog"))
	if err != nil {
		return 0, fmt.Errorf("cannot open changelog: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	var topEntry debian.ChangelogEntry
	topEntry, err = r.builder.changelogGrammar.NewParser(f).Next()
	if err != nil {
		return 0, fmt.Errorf("cannot parse changelog top entry: %w", err)
	}

	var date time.Time
	date, err = mail.ParseDate(topEntry.Date)
	if err != nil {
		return 0, fmt.Errorf("cannot parse date %q: %w", topEntry.Date, err)
	}

	err = f.Close()
	if err != nil {
		return 0, fmt.Errorf("cannot close changelog: %w", err)
	}

	return date.Unix(), nil
}

func (*rootfs) extractLayer(ctx context.Context, store cas.CAS, env execenv.ExecEnv, dir, layer string, pkgs *debian.Index, inputs artifact.BlobHashes) error {
	debsDir := filepath.Join(dir, "debs", layer)
	err := env.MakeDir(ctx, debsDir, 0o755, true)
	if err != nil {
		return fmt.Errorf("cannot create debs directory: %w", err)
	}

	layerDir := filepath.Join(dir, layer)
	err = env.MakeDir(ctx, layerDir, 0o755, false)
	if err != nil {
		return fmt.Errorf("cannot create layer directory: %w", err)
	}

	var binPkgs []string
	binPkgs, err = materializeDebs(ctx, store, env, debsDir, pkgs, inputs)
	if err != nil {
		return err
	}

	for _, binPkg := range binPkgs {
		deb := binPkg + ".deb"
		err = cmd.Exec(ctx, env, &cmd.Opts{
			Stdout: os.Stdout,
		}, "dpkg-deb", "-x", filepath.Join(debsDir, deb), layerDir)
		if err != nil {
			return fmt.Errorf("cannot extract %q: %w", deb, err)
		}
	}

	return nil
}

func (*rootfs) unregisterTools(ctx context.Context, env execenv.ExecEnv, dir string) error {
	registries := []string{"usr/lib/mime", "usr/lib/systemd", "usr/lib/sysusers.d", "usr/lib/tmpfiles.d", "usr/share/debianutils/shells.d", "usr/share/doc-base", "usr/share/info", "usr/share/man", "usr/share/menu", "usr/share/pam-configs"}
	for _, registry := range registries {
		err := env.Remove(ctx, filepath.Join(dir, layerTools, registry), true, true)
		if err != nil {
			return fmt.Errorf("cannot remove %q of temporary tools: %w", registry, err)
		}
	}

	for _, mountPoint := range []string{"pkgs", "rootfs"} {
		err := env.MakeDir(ctx, filepath.Join(dir, layerTools, mountPoint), 0o700, false)
		if err != nil {
			return fmt.Errorf("cannot create mount point %q: %w", mountPoint, err)
		}
	}

	return nil
}

func (r *rootfs) configurePackages(ctx context.Context, env execenv.ExecEnv, dir string, pkgs *debian.Index, epoch string) error {
	for _, name := range []string{layerChanges, "work", "root"} {
		err := env.MakeDir(ctx, filepath.Join(dir, name), 0o755, false)
		if err != nil {
			return fmt.Errorf("cannot create %q directory: %w", name, err)
		}
	}

	rootDir := filepath.Join(dir, "root")
	err := env.Mount(ctx, "overlay", rootDir, "overlay", 0, r.overlayOptions(dir, []string{layerPackages, layerTools}, layerChanges, "work"))
	if err != nil {
		return fmt.Errorf("cannot mount overlay on %q: %w", rootDir, err)
	}

	err = env.Mount(ctx, filepath.Join(dir, "debs", layerPackages), filepath.Join(rootDir, "pkgs"), "", syscall.MS_BIND|syscall.MS_REC, "")
	if err != nil {
		return fmt.Errorf("cannot mount pkgs: %w", err)
	}

	var container execenv.ExecEnv
	container, err = r.startContainer(ctx, env, rootDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = container.Stop(context.WithoutCancel(ctx))
	}()

	err = container.Unmount(ctx, "/run", false)
	if err != nil {
		return fmt.Errorf("cannot unmount /run: %w", err)
	}

	dpkgOpts := &cmd.Opts{
		UID:    new(0),
		GID:    new(0),
		Env:    []string{"DEBIAN_FRONTEND=noninteractive", "HOME=/root", "LOGNAME=root", "SOURCE_DATE_EPOCH=" + epoch, "USER=root"},
		Stdout: os.Stdout,
	}

	var essentialPkgs *debian.Index
	essentialPkgs, err = r.resolveEssentials(pkgs)
	if err != nil {
		return fmt.Errorf("cannot resolve essential packages: %w", err)
	}

	var essentialDebs, otherDebs []string
	for _, pkg := range pkgs.AllPackages() {
		deb := "/pkgs/" + pkg.Package() + ".deb"
		if essentialPkgs.Package(pkg.Package()) != nil {
			essentialDebs = append(essentialDebs, deb)
		} else {
			otherDebs = append(otherDebs, deb)
		}
	}

	for _, debs := range [][]string{essentialDebs, otherDebs} {
		if len(debs) == 0 {
			continue
		}

		err = cmd.Exec(ctx, container, dpkgOpts, "/usr/bin/dpkg", append([]string{"--unpack", "--force-depends"}, debs...)...)
		if err != nil {
			return fmt.Errorf("cannot unpack packages: %w", err)
		}

		err = cmd.Exec(ctx, container, dpkgOpts, "/usr/bin/dpkg", "--configure", "--pending")
		if err != nil {
			return fmt.Errorf("cannot configure packages: %w", err)
		}
	}

	err = container.Stop(context.WithoutCancel(ctx))
	if err != nil {
		return fmt.Errorf("cannot stop container: %w", err)
	}

	err = env.Unmount(ctx, rootDir, true)
	if err != nil {
		return fmt.Errorf("cannot unmount %q: %w", rootDir, err)
	}

	return nil
}

func (r *rootfs) resolveEssentials(pkgs *debian.Index) (*debian.Index, error) {
	var names []string
	for _, pkg := range pkgs.EssentialPackages() {
		names = append(names, pkg.Package())
	}

	return r.resolveClosure(pkgs, names)
}

func (r *rootfs) resolveClosure(index *debian.Index, names []string) (*debian.Index, error) {
	requirements := make([]debian.Requirement, 0, len(names))
	for _, name := range names {
		requirements = append(requirements, debian.Requirement{
			Alternatives: []debian.Alternative{{
				Name: name,
			}},
		})
	}

	resolver, err := debian.NewResolver(index, r.arch)
	if err != nil {
		return nil, err
	}

	return resolver.Resolve(requirements)
}

func (r *rootfs) removeLeftovers(ctx context.Context, env execenv.ExecEnv, dir string) error {
	layers := make(map[string]map[string]byte)
	for _, layer := range []string{layerPackages, layerTools, layerChanges} {
		var err error
		layers[layer], err = r.listLayer(ctx, env, filepath.Join(dir, layer))
		if err != nil {
			return fmt.Errorf("cannot list %q: %w", layer, err)
		}
	}

	leftovers := r.findLeftovers(layers[layerPackages], layers[layerTools], layers[layerChanges])
	log.Debug(ctx, "Removing leftovers of temporary tools", "paths", leftovers)
	for _, path := range leftovers {
		err := env.Remove(ctx, filepath.Join(dir, layerChanges, path), false, false)
		if err != nil {
			return fmt.Errorf("cannot remove leftover %q: %w", path, err)
		}
	}

	return nil
}

func (r *rootfs) findLeftovers(packages, tools, changes map[string]byte) []string {
	volatile := []string{"etc/.pwd.lock", "etc/group-", "etc/gshadow-", "etc/ld.so.cache", "etc/machine-id", "etc/passwd-", "etc/shadow-", "etc/subgid-", "etc/subuid-", "var/cache/debconf/config.dat-old", "var/cache/debconf/passwords.dat-old", "var/cache/debconf/templates.dat-old", "var/cache/ldconfig/aux-cache", "var/lib/dbus/machine-id", "var/lib/dpkg/diversions-old", "var/lib/dpkg/lock", "var/lib/dpkg/lock-frontend", "var/lib/dpkg/statoverride-old", "var/lib/dpkg/status-old", "var/lib/dpkg/triggers/Lock"}

	_, hasDpkg := packages["usr/bin/dpkg"]
	onlyInTools := func(path string) bool {
		_, inPackages := packages[path]
		_, inTools := tools[path]

		return inTools && !inPackages
	}

	var leftovers []string
	nonEmptyDirs := make(map[string]struct{})
	for _, path := range slices.Backward(slices.Sorted(maps.Keys(changes))) {
		kind := changes[path]
		_, inPackages := packages[path]
		_, isNonEmpty := nonEmptyDirs[path]

		var isLeftover bool
		switch {
		case slices.Contains(volatile, path), onlyInTools(r.stateDir(path)), strings.HasPrefix(path, "var/lib/dpkg/") && !hasDpkg:
			isLeftover = true

		case kind == entryWhiteout, strings.HasPrefix(path, "run/") && path != "run/lock", strings.HasPrefix(path, "var/log/") && kind != entryDir, strings.HasPrefix(path, "var/tmp/"):
			isLeftover = !inPackages

		default:
			isLeftover = onlyInTools(path) && !isNonEmpty
		}

		if isLeftover {
			leftovers = append(leftovers, path)
		} else {
			nonEmptyDirs[filepath.Dir(path)] = struct{}{}
		}
	}

	return leftovers
}

func (*rootfs) stateDir(path string) string {
	parts := strings.SplitN(path, "/", 4)
	if len(parts) < 3 || parts[0] != "var" {
		return ""
	}

	return strings.Join(parts[:3], "/")
}

func (r *rootfs) packArchive(ctx context.Context, store cas.CAS, env execenv.ExecEnv, dir, epoch string) (string, error) {
	for _, name := range []string{"final_work", "tools_root"} {
		err := env.MakeDir(ctx, filepath.Join(dir, name), 0o755, false)
		if err != nil {
			return "", fmt.Errorf("cannot create %q directory: %w", name, err)
		}
	}

	toolsRoot := filepath.Join(dir, "tools_root")
	err := env.Mount(ctx, "overlay", toolsRoot, "overlay", syscall.MS_RDONLY, r.overlayOptions(dir, []string{layerPackages, layerTools}, "", ""))
	if err != nil {
		return "", fmt.Errorf("cannot mount overlay on %q: %w", toolsRoot, err)
	}

	finalDir := filepath.Join(toolsRoot, "rootfs")
	err = env.Mount(ctx, "overlay", finalDir, "overlay", 0, r.overlayOptions(dir, []string{layerPackages}, layerChanges, "final_work"))
	if err != nil {
		return "", fmt.Errorf("cannot mount overlay on %q: %w", finalDir, err)
	}

	var paths map[string]byte
	paths, err = r.listLayer(ctx, env, finalDir)
	if err != nil {
		return "", fmt.Errorf("cannot list rootfs: %w", err)
	}

	_, hasBash := paths["usr/bin/bash"]
	_, hasSh := paths["usr/bin/sh"]
	if hasBash && !hasSh {
		err = env.Symlink(ctx, "bash", filepath.Join(finalDir, "usr/bin/sh"))
		if err != nil {
			return "", fmt.Errorf("cannot link sh to bash: %w", err)
		}
	}

	var container execenv.ExecEnv
	container, err = r.startContainer(ctx, env, toolsRoot)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = container.Stop(context.WithoutCancel(ctx))
	}()

	_, hasLdconfig := paths["usr/sbin/ldconfig"]
	if hasLdconfig {
		err = cmd.Exec(ctx, container, &cmd.Opts{
			Stdout: os.Stdout,
		}, "/usr/sbin/ldconfig", "-r", "/rootfs")
		if err != nil {
			return "", fmt.Errorf("cannot create library cache: %w", err)
		}

		err = env.Remove(ctx, filepath.Join(finalDir, "var/cache/ldconfig/aux-cache"), true, false)
		if err != nil {
			return "", fmt.Errorf("cannot remove auxiliary library cache: %w", err)
		}
	}

	var hash string
	err = cmd.Pipeline(ctx, container, &cmd.Opts{
		StdoutFunc: func(reader io.Reader) error {
			var inErr error
			hash, inErr = cas.PutFrom(ctx, store, reader, false)

			return inErr
		},
	}, []string{"/usr/bin/tar", "--create", "--directory=/rootfs", "--format=posix", "--mtime=@" + epoch, "--numeric-owner", "--pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime", "--sort=name", "--xattrs", "--xattrs-include=security.capability", "."}, []string{"/usr/bin/gzip", "--no-name"})
	if err != nil {
		return "", fmt.Errorf("cannot pack archive: %w", err)
	}

	err = container.Stop(context.WithoutCancel(ctx))
	if err != nil {
		return "", fmt.Errorf("cannot stop container: %w", err)
	}

	return hash, nil
}

func (*rootfs) overlayOptions(dir string, lowerLayers []string, upperLayer, workDir string) string {
	escaper := strings.NewReplacer(`\`, `\\`, ",", `\,`, ":", `\:`)

	lowerDirs := make([]string, 0, len(lowerLayers))
	for _, layer := range lowerLayers {
		lowerDirs = append(lowerDirs, escaper.Replace(filepath.Join(dir, layer)))
	}

	options := "userxattr,index=off,lowerdir=" + strings.Join(lowerDirs, ":")
	if upperLayer != "" {
		options += ",upperdir=" + escaper.Replace(filepath.Join(dir, upperLayer)) + ",workdir=" + escaper.Replace(filepath.Join(dir, workDir))
	}

	return options
}

func (*rootfs) listLayer(ctx context.Context, env execenv.ExecEnv, layerDir string) (map[string]byte, error) {
	kinds := make(map[string]byte)
	err := cmd.Exec(ctx, env, &cmd.Opts{
		StdoutFunc: func(reader io.Reader) error {
			br := bufio.NewReader(reader)
			for {
				entry, inErr := br.ReadString(0)
				if inErr != nil {
					if errors.Is(inErr, io.EOF) && entry == "" {
						return nil
					}

					return fmt.Errorf("cannot read entry: %w", inErr)
				}

				kinds[entry[1:len(entry)-1]] = entry[0]
			}
		},
	}, "find", layerDir, "-mindepth", "1", "-printf", `%y%P\0`)
	if err != nil {
		return nil, err
	}

	return kinds, nil
}

func (*rootfs) startContainer(ctx context.Context, env execenv.ExecEnv, rootDir string) (execenv.ExecEnv, error) {
	container, err := env.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindContainer,
		Dir:  rootDir,
		Env:  []string{"LANG=C.UTF-8", "SHELL=/bin/sh"},
	})
	if err != nil {
		return nil, fmt.Errorf("cannot start container: %w", err)
	}

	return container, nil
}

func (*rootfs) storePackageList(ctx context.Context, store cas.CAS, pkgs *debian.Index, inputs artifact.BlobHashes) (string, error) {
	return cas.Put(ctx, store, false, func(w io.Writer) error {
		for i, pkg := range pkgs.AllPackages() {
			if i > 0 {
				_, inErr := io.WriteString(w, "\n")
				if inErr != nil {
					return fmt.Errorf("cannot write separator: %w", inErr)
				}
			}

			inErr := cas.GetInto(ctx, store, inputs["control:"+pkg.Package()], w)
			if inErr != nil {
				return fmt.Errorf("cannot get control blob of %q: %w", pkg.Package(), inErr)
			}
		}

		return nil
	})
}
