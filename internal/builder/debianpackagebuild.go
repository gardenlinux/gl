package builder

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/gardenlinux/gl/internal/linux"
	"github.com/gardenlinux/gl/internal/log"
)

type debianPackageBuild struct {
	builder            *Builder
	name               string
	arch               string
	depends            []string
	declaredBinaryPkgs []string
}

func (p *debianPackageBuild) Key() string {
	return "pkg:" + p.name + ":" + p.arch
}

func (p *debianPackageBuild) Hash() (string, error) {
	treeHash, err := contenthash.Tree(filepath.Join(p.builder.cfg.Packages, p.name))
	if err != nil {
		return "", fmt.Errorf("cannot hash package: %w", err)
	}

	return contenthash.Combine(treeHash, p.arch), nil
}

func (p *debianPackageBuild) Depends() []string {
	return p.depends
}

func (*debianPackageBuild) Includes() []string {
	return nil
}

func (p *debianPackageBuild) Build(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
	if p.arch != p.hostArch() {
		return artifact.Manifest{}, fmt.Errorf("cannot build arch %q on host arch %q", p.arch, p.hostArch())
	}

	pkgDir := filepath.Join(p.builder.cfg.Packages, p.name)

	buildDeps, err := p.resolveBuildDeps(ctx, store, pkgDir, inputs)
	if err != nil {
		return artifact.Manifest{}, err
	}

	var tmpDir string
	tmpDir, err = os.MkdirTemp(p.builder.cfg.TempDir, "gl_*")
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot create temporary directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	rootfsDir := filepath.Join(tmpDir, "rootfs")
	err = p.builder.env.MakeDir(ctx, rootfsDir, 0o755, false)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot create rootfs directory %q: %w", rootfsDir, err)
	}
	defer func() {
		_ = p.builder.env.Remove(context.WithoutCancel(ctx), rootfsDir, true, true)
	}()
	err = p.builder.env.ChangeMode(ctx, rootfsDir, 0o755)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot chmod rootfs directory %q: %w", rootfsDir, err)
	}

	var mountNS execenv.ExecEnv
	mountNS, err = p.builder.env.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindMountNS,
	})
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot start mount namespace: %w", err)
	}
	defer func() {
		_ = mountNS.Stop(context.WithoutCancel(ctx))
	}()

	var container execenv.ExecEnv
	container, err = p.buildRootfs(ctx, store, mountNS, rootfsDir, buildDeps, inputs)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot build rootfs: %w", err)
	}
	defer func() {
		_ = container.Stop(context.WithoutCancel(ctx))
	}()

	err = p.extractSource(ctx, store, p.name, pkgDir, rootfsDir)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot extract source: %w", err)
	}

	err = p.stampChangelog(ctx, p.name, pkgDir, rootfsDir)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot stamp changelog: %w", err)
	}

	err = p.regenerateControl(ctx, container, p.name, pkgDir)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot regenerate control: %w", err)
	}

	var debs []string
	debs, err = p.buildBinaryPackages(ctx, rootfsDir, container, p.name, pkgDir)
	if err != nil {
		return artifact.Manifest{}, err
	}

	var result artifact.Manifest
	result, err = p.storeBinaryPackages(ctx, store, container, rootfsDir, debs)
	if err != nil {
		return artifact.Manifest{}, err
	}

	err = container.Stop(context.WithoutCancel(ctx))
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot stop container: %w", err)
	}

	err = mountNS.Stop(context.WithoutCancel(ctx))
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot stop mount namespace: %w", err)
	}

	err = p.builder.env.Remove(ctx, rootfsDir, false, true)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot remove rootfs directory %q: %w", rootfsDir, err)
	}

	err = os.RemoveAll(tmpDir)
	if err != nil {
		return artifact.Manifest{}, fmt.Errorf("cannot remove temporary directory %q: %w", tmpDir, err)
	}

	return result, nil
}

func (*debianPackageBuild) hostArch() string {
	return runtime.GOARCH
}

func (p *debianPackageBuild) resolveBuildDeps(ctx context.Context, store cas.CAS, pkgDir string, inputs artifact.BlobHashes,
) (*debian.Index, error) {
	localBuildDeps, err := buildLocalIndex(ctx, store, inputs)
	if err != nil {
		return nil, err
	}

	var buildDeps *debian.Index
	buildDeps, err = p.loadUpstreamIndex(ctx, store, pkgDir, p.arch)
	if err != nil {
		return nil, fmt.Errorf("cannot load upstream index: %w", err)
	}
	buildDeps.Merge(localBuildDeps)

	var profiles []string
	profiles, err = p.readBuildProfiles(pkgDir)
	if err != nil {
		return nil, err
	}

	var resolver *debian.Resolver
	resolver, err = debian.NewResolver(buildDeps, p.arch)
	if err != nil {
		return nil, err
	}

	buildDeps, err = resolver.ResolveBuildDeps(filepath.Join(pkgDir, "src/debian/control"), profiles)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve build dependencies: %w", err)
	}

	return buildDeps, nil
}

func buildLocalIndex(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (*debian.Index, error) {
	localBuildDeps := debian.NewIndex()
	for name, hash := range inputs {
		if !strings.HasPrefix(name, "control:") {
			continue
		}
		binPkg := strings.TrimPrefix(name, "control:")

		var index *debian.Index
		err := cas.Get(ctx, store, hash, func(r io.Reader) error {
			var inErr error
			index, inErr = debian.LoadIndex(r)

			return inErr
		})
		if err != nil {
			return nil, fmt.Errorf("cannot get control blob %q: %w", name, err)
		}

		pkgs := index.AllPackages()
		if len(pkgs) != 1 {
			return nil, fmt.Errorf("invalid control blob %q: expected 1 package, got %d", name, len(pkgs))
		}
		if pkgs[0].Package() != binPkg {
			return nil, fmt.Errorf("invalid control blob %q: expected package %q, got %q", name, binPkg, pkgs[0].Package())
		}

		localBuildDeps.Add(pkgs[0])
	}

	return localBuildDeps, nil
}

func (*debianPackageBuild) loadUpstreamIndex(ctx context.Context, store cas.CAS, pkgDir, arch string) (*debian.Index, error) {
	rawBuildDeps, err := os.ReadFile(filepath.Join(pkgDir, "build_deps.yml"))
	if err != nil {
		return nil, fmt.Errorf("cannot read build_deps.yml: %w", err)
	}

	var buildDeps map[string]string
	err = yaml.Unmarshal(rawBuildDeps, &buildDeps)
	if err != nil {
		return nil, fmt.Errorf("cannot parse build_deps.yml: %w", err)
	}

	blobHash, ok := buildDeps[arch]
	if !ok {
		return nil, fmt.Errorf("build_deps.yml has no entry for arch %q", arch)
	}

	var index *debian.Index
	err = cas.Get(ctx, store, blobHash, func(r io.Reader) error {
		var inErr error
		index, inErr = debian.LoadIndex(r)

		return inErr
	})
	if err != nil {
		return nil, fmt.Errorf("cannot get build dependency index: %w", explainMissingInput(err))
	}

	return index, nil
}

func explainMissingInput(err error) error {
	_, ok := errors.AsType[*cas.NotPresentError](err)
	if ok {
		return fmt.Errorf("%w, gl pkg fetch downloads it", err)
	}

	return err
}

func (*debianPackageBuild) readBuildProfiles(pkgDir string) ([]string, error) {
	rawBuild, err := os.ReadFile(filepath.Join(pkgDir, "build.yml"))
	if err != nil {
		return nil, fmt.Errorf("cannot read build.yml: %w", err)
	}

	var build struct {
		BuildProfiles []string `yaml:"build_profiles"`
	}
	err = yaml.Unmarshal(rawBuild, &build)
	if err != nil {
		return nil, fmt.Errorf("cannot parse build.yml: %w", err)
	}

	return build.BuildProfiles, nil
}

func (p *debianPackageBuild) buildRootfs(ctx context.Context, store cas.CAS, env execenv.ExecEnv, dir string, closure *debian.Index,
	inputs artifact.BlobHashes,
) (execenv.ExecEnv, error) {
	log.Debug(ctx, "Building rootfs")

	binPkgs, err := p.extractDebs(ctx, store, env, dir, closure, inputs)
	if err != nil {
		return nil, err
	}

	var container execenv.ExecEnv
	container, err = env.Spawn(ctx, execenv.SpawnOpts{
		Kind: execenv.SpawnKindContainer,
		Dir:  dir,
		Env:  []string{"LANG=C.UTF-8", "SHELL=/bin/sh"},
	})
	if err != nil {
		return nil, fmt.Errorf("cannot start container: %w", err)
	}

	err = p.installBuildDeps(ctx, container, binPkgs)
	if err != nil {
		return nil, err
	}

	pkgsDir := filepath.Join(dir, "pkgs")
	err = env.Unmount(ctx, pkgsDir, true)
	if err != nil {
		return nil, fmt.Errorf("cannot unmount pkgs: %w", err)
	}

	err = env.Remove(ctx, pkgsDir, false, false)
	if err != nil {
		return nil, fmt.Errorf("cannot remove pkgs directory: %w", err)
	}

	err = p.builder.env.ChangeTimes(ctx, dir, time.Unix(0, 0), true)
	if err != nil {
		return nil, fmt.Errorf("cannot zero timestamps: %w", err)
	}

	return container, nil
}

func (p *debianPackageBuild) extractDebs(ctx context.Context, store cas.CAS, env execenv.ExecEnv, dir string, closure *debian.Index,
	inputs artifact.BlobHashes,
) ([]string, error) {
	pkgsDir := filepath.Join(dir, "pkgs")
	err := env.MakeDir(ctx, pkgsDir, 0o700, false)
	if err != nil {
		return nil, fmt.Errorf("cannot create pkgs directory %q: %w", pkgsDir, err)
	}

	err = env.Mount(ctx, "none", pkgsDir, "tmpfs", 0, "mode=0755")
	if err != nil {
		return nil, fmt.Errorf("cannot mount tmpfs on %q: %w", pkgsDir, err)
	}

	var binPkgs []string
	binPkgs, err = materializeDebs(ctx, store, env, pkgsDir, closure, inputs)
	if err != nil {
		return nil, fmt.Errorf("cannot apply resolved index: %w", err)
	}

	for _, binPkg := range binPkgs {
		deb := binPkg + ".deb"
		err = cmd.Exec(ctx, env, &cmd.Opts{
			Stdout: os.Stdout,
		}, "dpkg-deb", "-x", filepath.Join(pkgsDir, deb), dir)
		if err != nil {
			return nil, fmt.Errorf("cannot extract %q: %w", deb, err)
		}
	}

	return binPkgs, nil
}

func materializeDebs(ctx context.Context, store cas.CAS, env execenv.ExecEnv, dir string, closure *debian.Index, inputs artifact.BlobHashes) ([]string, error) {
	localFS, ok := store.(cas.LocalFS)
	pkgs := closure.AllPackages()
	binPkgs := make([]string, 0, len(pkgs))
	for _, pkg := range pkgs {
		deb := pkg.Package() + ".deb"
		target := filepath.Join(dir, deb)

		hash, hasDeb := inputs["deb:"+pkg.Package()]
		if !hasDeb {
			hash = pkg.SHA256()
		}

		if ok {
			path := localFS.Path(hash)

			err := cmd.Pipeline(ctx, env, &cmd.Opts{
				FileOut: target,
			})
			if err != nil {
				return nil, fmt.Errorf("cannot create %q: %w", deb, err)
			}

			err = env.Mount(ctx, path, target, "", syscall.MS_BIND|syscall.MS_RDONLY, "")
			if err != nil {
				return nil, fmt.Errorf("cannot bind mount %q: %w", deb, err)
			}
		} else {
			err := cas.Get(ctx, store, hash, func(r io.Reader) error {
				return cmd.Pipeline(ctx, env, &cmd.Opts{
					Stdin:   r,
					FileOut: target,
				})
			})
			if err != nil {
				return nil, fmt.Errorf("cannot materialize %q: %w", deb, err)
			}
		}

		binPkgs = append(binPkgs, pkg.Package())
	}

	return binPkgs, nil
}

func (*debianPackageBuild) installBuildDeps(ctx context.Context, env execenv.ExecEnv, binPkgs []string) error {
	debPaths := make([]string, 0, len(binPkgs))
	for _, binPkg := range binPkgs {
		debPaths = append(debPaths, "/pkgs/"+binPkg+".deb")
	}
	slices.Sort(debPaths)

	log.Debug(ctx, "Installing rootfs packages", "pkgs", len(binPkgs))
	dpkgOpts := &cmd.Opts{
		UID:    new(0),
		GID:    new(0),
		Env:    []string{"DEBIAN_FRONTEND=noninteractive", "HOME=/root", "LOGNAME=root", "USER=root"},
		Stdout: os.Stdout,
	}

	err := cmd.Exec(ctx, env, dpkgOpts, "/usr/bin/dpkg", append([]string{"--unpack", "--force-depends"}, debPaths...)...)
	if err != nil {
		return fmt.Errorf("cannot unpack build deps: %w", err)
	}

	err = linux.InsertPasswdEntry(ctx, env, "/etc/group", "dev:x:1000:", 3)
	if err != nil {
		return fmt.Errorf("cannot create group: %w", err)
	}

	err = linux.InsertPasswdEntry(ctx, env, "/etc/passwd", "dev:x:1000:1000::/home/dev:/bin/bash", 3)
	if err != nil {
		return fmt.Errorf("cannot create user: %w", err)
	}

	err = env.MakeDir(ctx, "/home/dev", 0o755, false)
	if err != nil {
		return fmt.Errorf("cannot create home directory: %w", err)
	}

	err = env.ChangeOwner(ctx, "/home/dev", 1000, 1000, false)
	if err != nil {
		return fmt.Errorf("cannot chown home directory: %w", err)
	}

	err = cmd.Exec(ctx, env, dpkgOpts, "/usr/bin/dpkg", "--configure", "--pending")
	if err != nil {
		return fmt.Errorf("cannot configure build deps: %w", err)
	}

	return nil
}

func (p *debianPackageBuild) extractSource(ctx context.Context, store cas.CAS, sourcePkg, pkgDir, dir string) error {
	log.Debug(ctx, "Extracting source")

	err := p.builder.env.MakeDir(ctx, filepath.Join(dir, "build"), 0o755, false)
	if err != nil {
		return fmt.Errorf("cannot create source directory: %w", err)
	}
	err = p.builder.env.ChangeMode(ctx, filepath.Join(dir, "build"), 0o755)
	if err != nil {
		return fmt.Errorf("cannot chmod source directory: %w", err)
	}

	srcDir := filepath.Join(dir, "build", sourcePkg)
	err = p.builder.env.CopyTree(ctx, filepath.Join(pkgDir, "src"), srcDir)
	if err != nil {
		return fmt.Errorf("cannot copy package source: %w", err)
	}

	var rawSources []byte
	rawSources, err = os.ReadFile(filepath.Join(pkgDir, "sources.yml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot read sources.yml: %w", err)
	}

	type srcEntry struct {
		Name string `yaml:"name"`
		Hash string `yaml:"hash"`
	}
	type sourcesFile struct {
		Sources []srcEntry `yaml:"sources"`
	}
	var sources sourcesFile
	if rawSources != nil {
		err = yaml.Unmarshal(rawSources, &sources)
		if err != nil {
			return fmt.Errorf("cannot parse sources.yml: %w", err)
		}
	}

	for _, src := range sources.Sources {
		var extractDir string
		if p.builder.origTarRegex.MatchString(src.Name) {
			extractDir = srcDir
		}

		if extractDir == "" {
			match := p.builder.origAddonRegex.FindStringSubmatch(src.Name)
			if match != nil {
				extractDir = filepath.Join(srcDir, match[1])

				err = p.builder.env.MakeDir(ctx, extractDir, 0o755, true)
				if err != nil {
					return fmt.Errorf("cannot create addon directory %q: %w", extractDir, err)
				}
				err = p.builder.env.ChangeMode(ctx, extractDir, 0o755)
				if err != nil {
					return fmt.Errorf("cannot chmod addon directory %q: %w", extractDir, err)
				}
			}
		}

		if extractDir == "" {
			return fmt.Errorf("unrecognized source file %q", src.Name)
		}

		var decompressFlag string
		switch {
		case strings.HasSuffix(src.Name, ".tar.xz"):
			decompressFlag = "-J"

		case strings.HasSuffix(src.Name, ".tar.gz"):
			decompressFlag = "-z"

		case strings.HasSuffix(src.Name, ".tar.bz2"):
			decompressFlag = "-j"

		default:
			return fmt.Errorf("unrecognized compression for %q", src.Name)
		}

		err = cas.Get(ctx, store, src.Hash, func(r io.Reader) error {
			return cmd.Exec(ctx, p.builder.env, &cmd.Opts{
				Stdin:  r,
				Stdout: os.Stdout,
			}, "tar", "-x", decompressFlag, "--no-same-owner", "--strip-components=1", "-C", extractDir)
		})
		if err != nil {
			return fmt.Errorf("cannot extract %q: %w", src.Name, explainMissingInput(err))
		}
	}

	err = p.builder.env.ChangeOwner(ctx, filepath.Join(dir, "build"), 1000, 1000, true)
	if err != nil {
		return fmt.Errorf("cannot change owner of source directory: %w", err)
	}

	return nil
}

func (p *debianPackageBuild) stampChangelog(ctx context.Context, sourcePkg, pkgDir, dir string) error {
	log.Debug(ctx, "Stamping changelog")

	changelog, err := os.ReadFile(filepath.Join(pkgDir, "src/debian/changelog"))
	if err != nil {
		return fmt.Errorf("cannot read changelog: %w", err)
	}

	var topEntry debian.ChangelogEntry
	topEntry, err = p.builder.changelogGrammar.NewParser(bytes.NewReader(changelog)).Next()
	if err != nil {
		return fmt.Errorf("cannot parse changelog top entry: %w", err)
	}

	var srcHash string
	srcHash, err = p.sourceHash(pkgDir)
	if err != nil {
		return err
	}

	target := filepath.Join(dir, "build", sourcePkg, "debian/changelog")
	err = cmd.Pipeline(ctx, p.builder.env, &cmd.Opts{
		Stdin: bytes.NewReader(append([]byte(debian.ChangelogEntry{
			Package:      topEntry.Package,
			Version:      fmt.Sprintf("%s+gl~%.8s", topEntry.Version, srcHash),
			Distribution: "UNRELEASED",
			Urgency:      "medium",
			Body:         "  * Rebuilt.",
			Author:       "nobody <nobody@localhost>",
			Date:         topEntry.Date,
		}.Format()), changelog...)),
		FileOut: target,
	})
	if err != nil {
		return fmt.Errorf("cannot write changelog: %w", err)
	}

	return nil
}

func (*debianPackageBuild) sourceHash(pkgDir string) (string, error) {
	overlayHash, err := contenthash.Tree(filepath.Join(pkgDir, "src"))
	if err != nil {
		return "", fmt.Errorf("cannot hash source tree: %w", err)
	}

	var rawSources []byte
	rawSources, err = os.ReadFile(filepath.Join(pkgDir, "sources.yml"))
	if errors.Is(err, os.ErrNotExist) {
		return contenthash.Combine(overlayHash), nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot read sources.yml: %w", err)
	}

	type srcEntry struct {
		Hash string `yaml:"hash"`
	}
	var sources struct {
		Sources []srcEntry `yaml:"sources"`
	}
	err = yaml.Unmarshal(rawSources, &sources)
	if err != nil {
		return "", fmt.Errorf("cannot parse sources.yml: %w", err)
	}

	parts := make([]string, 0, len(sources.Sources)+1)
	for _, s := range sources.Sources {
		parts = append(parts, s.Hash)
	}
	parts = append(parts, overlayHash)

	return contenthash.Combine(parts...), nil
}

func (*debianPackageBuild) regenerateControl(ctx context.Context, env execenv.ExecEnv, sourcePkg, pkgDir string) error {
	rawBuild, err := os.ReadFile(filepath.Join(pkgDir, "build.yml"))
	if err != nil {
		return fmt.Errorf("cannot read build.yml: %w", err)
	}

	var build struct {
		PkgType string `yaml:"pkg_type"`
	}
	err = yaml.Unmarshal(rawBuild, &build)
	if err != nil {
		return fmt.Errorf("cannot parse build.yml: %w", err)
	}

	if build.PkgType == "" || build.PkgType == "debian" {
		return nil
	}
	if build.PkgType != "debian-kernel" {
		return fmt.Errorf("invalid build.yml: invalid pkg_type: expected debian or debian-kernel, got %q", build.PkgType)
	}

	log.Debug(ctx, "Regenerating control")
	makeOpts := cmd.Opts{
		Dir:    "/build/" + sourcePkg,
		UID:    new(1000),
		GID:    new(1000),
		Env:    []string{"HOME=/home/dev", "LOGNAME=dev", "USER=dev"},
		Stdout: os.Stdout,
	}
	err = cmd.Exec(ctx, env, &makeOpts, "/usr/bin/make", "-f", "debian/rules", "debian/control-real")
	if err != nil {
		return err
	}

	var control []byte
	control, err = os.ReadFile(filepath.Join(pkgDir, "src/debian/control"))
	if err != nil {
		return fmt.Errorf("cannot read control: %w", err)
	}

	diffOpts := makeOpts
	diffOpts.Stdin = bytes.NewReader(control)
	err = cmd.Exec(ctx, env, &diffOpts, "/usr/bin/diff", "--unified", "-", "debian/control")
	if err != nil {
		return fmt.Errorf("control in the package definition differs from the regenerated one: %w", err)
	}

	return nil
}

func (p *debianPackageBuild) buildBinaryPackages(ctx context.Context, dir string, env execenv.ExecEnv, sourcePkg, pkgDir string,
) ([]string, error) {
	rawBuild, err := os.ReadFile(filepath.Join(pkgDir, "build.yml"))
	if err != nil {
		return nil, fmt.Errorf("cannot read build.yml: %w", err)
	}

	var build struct {
		BuildProfiles   []string `yaml:"build_profiles"`
		BuildOptions    []string `yaml:"build_options"`
		ExtraBuildEnv   []string `yaml:"extra_build_env"`
		IgnoredPackages []string `yaml:"ignored_packages"`
	}
	err = yaml.Unmarshal(rawBuild, &build)
	if err != nil {
		return nil, fmt.Errorf("cannot parse build.yml: %w", err)
	}

	for _, entry := range build.ExtraBuildEnv {
		if !strings.Contains(entry, "=") {
			return nil, fmt.Errorf("cannot parse build.yml: invalid entry %q", entry)
		}
	}

	log.Debug(ctx, "Running dpkg-buildpackage")
	buildProfiles := strings.Join(build.BuildProfiles, " ")
	buildOptions := strings.Join(append([]string{"parallel=" + strconv.Itoa(p.builder.cfg.Parallel)}, build.BuildOptions...), " ")

	buildEnv := make([]string, 0, len(build.ExtraBuildEnv)+6)
	buildEnv = append(buildEnv, "DEBIAN_FRONTEND=noninteractive", "DEB_BUILD_OPTIONS="+buildOptions, "DEB_BUILD_PROFILES="+buildProfiles,
		"HOME=/home/dev", "LOGNAME=dev", "USER=dev")
	buildEnv = append(buildEnv, build.ExtraBuildEnv...)

	err = cmd.Exec(ctx, env, &cmd.Opts{
		Dir:    "/build/" + sourcePkg,
		UID:    new(1000),
		GID:    new(1000),
		Env:    buildEnv,
		Stdout: os.Stdout,
	}, "/usr/bin/dpkg-buildpackage", "-b", "--no-sign", ".")
	if err != nil {
		return nil, fmt.Errorf("cannot build package: %w", err)
	}

	srcDir := filepath.Join(dir, "build")
	var debs []string
	debs, err = p.listDebs(ctx, p.builder.env, srcDir)
	if err != nil {
		return nil, err
	}

	for _, ignoredPkg := range build.IgnoredPackages {
		err = p.builder.env.Remove(ctx, filepath.Join(srcDir, sourcePkg, "debian/"+ignoredPkg+".substvars"), true, false)
		if err != nil {
			return nil, fmt.Errorf("cannot remove substvars for %q: %w", ignoredPkg, err)
		}

		for i, deb := range debs {
			if strings.HasPrefix(deb, ignoredPkg+"_") {
				err = p.builder.env.Remove(ctx, filepath.Join(srcDir, deb), false, false)
				if err != nil {
					return nil, fmt.Errorf("cannot remove %q: %w", deb, err)
				}
				debs = slices.Delete(debs, i, i+1)

				break
			}
		}
	}

	return debs, nil
}

func (*debianPackageBuild) listDebs(ctx context.Context, env execenv.ExecEnv, dir string) ([]string, error) {
	var debs []string
	err := cmd.Pipeline(ctx, env, &cmd.Opts{
		Walk:           dir,
		WalkDepthLimit: 1,
		StdoutFunc: func(r io.Reader) error {
			sc := bufio.NewScanner(r)
			sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
				if atEOF && len(data) == 0 {
					return 0, nil, nil
				}

				i := bytes.IndexByte(data, 0)
				if i >= 0 {
					return i + 1, data[:i], nil
				}

				if atEOF {
					return len(data), data, nil
				}

				return 0, nil, nil
			})
			for sc.Scan() {
				p := sc.Bytes()
				if bytes.HasSuffix(p, []byte(".deb")) {
					debs = append(debs, string(p))
				}
			}
			inErr := sc.Err()
			if inErr != nil {
				return fmt.Errorf("cannot read walk output: %w", inErr)
			}

			return nil
		},
	})
	if err != nil {
		return nil, fmt.Errorf("cannot list debs: %w", err)
	}

	return debs, nil
}

func (p *debianPackageBuild) storeBinaryPackages(ctx context.Context, store cas.CAS, container execenv.ExecEnv, rootfsDir string,
	debs []string,
) (artifact.Manifest, error) {
	srcDir := filepath.Join(rootfsDir, "build")

	built := make(map[string]struct{})
	var blobs []artifact.Blob
	for _, deb := range debs {
		var debHash string
		err := cmd.Pipeline(ctx, p.builder.env, &cmd.Opts{
			FileIn: filepath.Join(srcDir, deb),
			StdoutFunc: func(r io.Reader) error {
				var inErr error
				debHash, inErr = cas.PutFrom(ctx, store, r, false)

				return inErr
			},
		})
		if err != nil {
			return artifact.Manifest{}, fmt.Errorf("cannot put %q: %w", deb, err)
		}

		var control bytes.Buffer
		err = cmd.Exec(ctx, container, &cmd.Opts{
			Stdout: &control,
		}, "/usr/bin/dpkg-deb", "-f", "/build/"+deb)
		if err != nil {
			return artifact.Manifest{}, fmt.Errorf("cannot read control of %q: %w", deb, err)
		}
		stanza := control.String() + "SHA256: " + debHash + "\n"

		var index *debian.Index
		index, err = debian.LoadIndex(strings.NewReader(stanza))
		if err != nil {
			return artifact.Manifest{}, fmt.Errorf("cannot parse control of %q: %w", deb, err)
		}

		pkgs := index.AllPackages()
		if len(pkgs) != 1 {
			return artifact.Manifest{}, fmt.Errorf("invalid control of %q: expected 1 package, got %d", deb, len(pkgs))
		}

		var controlHash string
		controlHash, err = cas.Put(ctx, store, false, func(w io.Writer) error {
			_, inErr := io.WriteString(w, stanza)

			return inErr
		})
		if err != nil {
			return artifact.Manifest{}, fmt.Errorf("cannot put control blob %q: %w", deb, err)
		}

		binPkg := pkgs[0].Package()
		built[binPkg] = struct{}{}
		blobs = append(blobs, artifact.Blob{
			Name: "deb:" + binPkg,
			Hash: debHash,
		}, artifact.Blob{
			Name: "control:" + binPkg,
			Hash: controlHash,
		})
	}

	var emptyHash string
	for _, binPkg := range p.declaredBinaryPkgs {
		_, ok := built[binPkg]
		if ok {
			continue
		}

		if emptyHash == "" {
			var err error
			emptyHash, err = cas.Put(ctx, store, false, func(io.Writer) error {
				return nil
			})
			if err != nil {
				return artifact.Manifest{}, fmt.Errorf("cannot put unbuilt package blob: %w", err)
			}
		}

		blobs = append(blobs, artifact.Blob{
			Name: "unbuiltdeb:" + binPkg,
			Hash: emptyHash,
		})
	}

	return artifact.Manifest{
		Blobs: blobs,
	}, nil
}
