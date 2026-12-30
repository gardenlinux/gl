package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/debian"
	"github.com/gardenlinux/gl/internal/execenv"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

//nolint:gochecknoinits // Required for automatic registration.
func init() {
	module.RegisterConfigType((*Builder)(nil), &builderConfig{})
}

// Builder builds Debian packages and images.
type Builder struct {
	*module.Base

	cfg builderConfig

	localEnv  execenv.ExecEnv
	userNSEnv execenv.ExecEnv
	env       execenv.ExecEnv

	origTarRegex     *regexp.Regexp
	origAddonRegex   *regexp.Regexp
	changelogGrammar *debian.ChangelogGrammar

	packageBuilds map[string]*debianPackageBuild
	packages      map[string]*debianPackage
	providers     map[string][]*debianPackage
	rootfsPkgs    map[string][]pkgDep

	resolver *builderResolver
	producer *builderProducer
}

type builderConfig struct {
	Packages   string `mapstructure:"packages"`
	Rootfs     string `mapstructure:"rootfs,omitzero"`
	RootfsDeps string `mapstructure:"rootfs_deps,omitzero"`
	Parallel   int    `mapstructure:"parallel,omitzero"`
	TempDir    string `mapstructure:"temp_dir,omitzero"`
}

// builderResolver loads the package definitions so the builder can answer artifact lookups.
type builderResolver struct {
	*module.Base

	builder *Builder
}

func (*builderResolver) Configure(map[string]any) error {
	return nil
}

func (*builderResolver) Configurables() []module.Configurable {
	return nil
}

func (r *builderResolver) Start(ctx context.Context) error {
	err := r.builder.loadPackages(ctx)
	if err != nil {
		return fmt.Errorf("cannot load packages: %w", err)
	}

	err = r.builder.loadRootfses()
	if err != nil {
		return fmt.Errorf("cannot load rootfs definitions: %w", err)
	}

	return nil
}

func (*builderResolver) Stop(context.Context) error {
	return nil
}

// builderProducer holds the execution environment the builder needs to produce packages.
type builderProducer struct {
	*module.Base

	builder *Builder
}

func (*builderProducer) Configure(map[string]any) error {
	return nil
}

func (p *builderProducer) Configurables() []module.Configurable {
	return []module.Configurable{p.builder.resolver}
}

// Start starts the execution environment.
func (p *builderProducer) Start(ctx context.Context) error {
	b := p.builder

	var success bool
	defer func() {
		if success {
			return
		}

		if b.userNSEnv != nil {
			_ = b.userNSEnv.Stop(context.WithoutCancel(ctx))
		}

		if b.localEnv != nil {
			_ = b.localEnv.Stop(context.WithoutCancel(ctx))
		}
	}()

	var err error
	b.origTarRegex, err = regexp.Compile(`\.orig\.tar\.[^.]+$`)
	if err != nil {
		return fmt.Errorf("cannot compile orig tar regex: %w", err)
	}

	b.origAddonRegex, err = regexp.Compile(`\.orig-([^.]+)\.tar\.[^.]+$`)
	if err != nil {
		return fmt.Errorf("cannot compile orig addon tar regex: %w", err)
	}

	b.changelogGrammar, err = debian.NewChangelogGrammar()
	if err != nil {
		return err
	}

	b.localEnv, err = execenv.StartLocal(ctx)
	if err != nil {
		return fmt.Errorf("cannot start local execution environment: %w", err)
	}
	b.env = b.localEnv

	if os.Getuid() != 0 {
		log.Debug(ctx, "Starting user namespace")
		b.userNSEnv, err = b.localEnv.Spawn(ctx, execenv.SpawnOpts{
			Kind: execenv.SpawnKindUserNS,
		})
		if err != nil {
			return fmt.Errorf("cannot start user namespace: %w", err)
		}
		b.env = b.userNSEnv
	}

	success = true

	return nil
}

// Stop stops the execution environment.
func (p *builderProducer) Stop(ctx context.Context) error {
	b := p.builder

	var errs []error

	if b.userNSEnv != nil {
		err := b.userNSEnv.Stop(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot stop user namespace: %w", err))
		}
		b.userNSEnv = nil
	}

	if b.localEnv != nil {
		err := b.localEnv.Stop(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot stop local execution environment: %w", err))
		}
		b.localEnv = nil
	}

	b.env = nil

	return errors.Join(errs...)
}

// NewBuilder creates a builder.
func NewBuilder(b *module.Base) *Builder {
	builder := &Builder{
		Base:          b,
		packageBuilds: make(map[string]*debianPackageBuild),
		packages:      make(map[string]*debianPackage),
		providers:     make(map[string][]*debianPackage),
		rootfsPkgs:    make(map[string][]pkgDep),
	}
	builder.resolver = &builderResolver{
		Base:    module.NewBase(b, true),
		builder: builder,
	}
	builder.producer = &builderProducer{
		Base:    module.NewBase(b, true),
		builder: builder,
	}

	return builder
}

// Configure recursively configures a builder.
func (b *Builder) Configure(rawCfg map[string]any) error {
	err := module.ParseConfig(rawCfg, &b.cfg)
	if err != nil {
		return err
	}

	if b.cfg.Packages == "" {
		return errors.New("missing packages")
	}
	b.cfg.Packages, err = filepath.Abs(b.cfg.Packages)
	if err != nil {
		return fmt.Errorf("cannot determine absolute path for packages: %w", err)
	}

	if (b.cfg.Rootfs == "") != (b.cfg.RootfsDeps == "") {
		return errors.New("rootfs and rootfs_deps must both be set or empty")
	}
	if b.cfg.Rootfs != "" {
		b.cfg.Rootfs, err = filepath.Abs(b.cfg.Rootfs)
		if err != nil {
			return fmt.Errorf("cannot determine absolute path for rootfs: %w", err)
		}
		b.cfg.RootfsDeps, err = filepath.Abs(b.cfg.RootfsDeps)
		if err != nil {
			return fmt.Errorf("cannot determine absolute path for rootfs_deps: %w", err)
		}
	}

	if b.cfg.Parallel < 0 {
		return fmt.Errorf("parallel value %d must be >= 0", b.cfg.Parallel)
	}
	if b.cfg.Parallel == 0 {
		b.cfg.Parallel = max(1, int(math.Round(math.Sqrt(float64(runtime.NumCPU())))))
	}

	if b.cfg.TempDir != "" {
		b.cfg.TempDir, err = filepath.Abs(b.cfg.TempDir)
		if err != nil {
			return fmt.Errorf("cannot determine absolute path for temp_dir: %w", err)
		}
	}

	return nil
}

// Configurables returns configurable entities in support of the module system.
func (b *Builder) Configurables() []module.Configurable {
	return []module.Configurable{b.producer}
}

// PackagesDir returns the directory with the package definitions.
func (b *Builder) PackagesDir() string {
	return b.cfg.Packages
}

// RootfsDepsPath returns the file with the hashes of the indices of the rootfs tools, or an empty string if there is none.
func (b *Builder) RootfsDepsPath() string {
	return b.cfg.RootfsDeps
}

// Prefixes returns the artifact key prefixes the builder is the origin for.
func (*Builder) Prefixes() []string {
	return []string{"pkg:", "deb:", "rootfs:"}
}

// Resolver returns the module that loads the package definitions.
func (b *Builder) Resolver() module.Module {
	return b.resolver
}

// Producer returns the module that holds the execution environment.
func (b *Builder) Producer() module.Module {
	return b.producer
}

// Artifact returns the package build for a pkg:<name>:<arch> key, the package for a deb: key, or the root filesystem for a rootfs: key.
func (b *Builder) Artifact(key string) (artifact.Artifact, error) {
	prefix, id, ok := strings.Cut(key, ":")
	if !ok || strings.Count(id, ":") != 1 {
		return nil, errors.New("invalid artifact key: must have the form <prefix>:<name>:<arch>")
	}

	switch prefix {
	case "pkg":
		var build *debianPackageBuild
		build, ok = b.packageBuilds[id]
		if !ok {
			return nil, fmt.Errorf("unknown package build %q", id)
		}

		return build, nil

	case "deb":
		var pkg *debianPackage
		pkg, ok = b.packages[id]
		if !ok {
			return nil, fmt.Errorf("unknown package %q", id)
		}

		return pkg, nil

	case "rootfs":
		name, arch, _ := strings.Cut(id, ":")
		var pkgs []pkgDep
		pkgs, ok = b.rootfsPkgs[name]
		if !ok {
			return nil, fmt.Errorf("unknown rootfs %q", name)
		}

		r, err := newRootfs(b, name, arch, pkgs)
		if err != nil {
			return nil, fmt.Errorf("invalid rootfs %q: %w", name, err)
		}

		return r, nil

	default:
		return nil, fmt.Errorf("invalid artifact key: unknown prefix %q", prefix)
	}
}

type pkgDep struct {
	source string
	binary string
}

func (b *Builder) loadPackages(ctx context.Context) error {
	entries, err := os.ReadDir(b.cfg.Packages)
	if err != nil {
		return fmt.Errorf("cannot read packages directory: %w", err)
	}

	buildDeps := make(map[*debianPackageBuild][]pkgDep)
	var loadPackages *concurrency.TaskRunner
	loadPackages, err = concurrency.NewTaskRunner(ctx, concurrency.FailureModeContinue)
	if err != nil {
		return err
	}
	defer loadPackages.Close()

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		srcPkg := entry.Name()
		loadPackages.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
			depends, inErr := b.readBuildDepends(srcPkg)
			if inErr != nil {
				return nil, fmt.Errorf("cannot get dependencies of %q: %w", srcPkg, inErr)
			}

			deps := make([]pkgDep, 0, len(depends))
			for _, dep := range depends {
				sourceName, binaryName := b.splitDepEntry(dep)
				deps = append(deps, pkgDep{
					source: sourceName,
					binary: binaryName,
				})
			}

			var arches []string
			arches, inErr = b.sourceArches(srcPkg, b.supportedArches())
			if inErr != nil {
				return nil, fmt.Errorf("cannot get arches of %q: %w", srcPkg, inErr)
			}

			ctrl := filepath.Join(b.cfg.Packages, srcPkg, "src/debian/control")
			var binPkgs map[string][]debian.BinaryPackage
			binPkgs, inErr = debian.BinaryPackages(ctrl, arches)
			if inErr != nil {
				return nil, fmt.Errorf("cannot get declared binary packages of %q: %w", srcPkg, inErr)
			}

			return func() error {
				for arch, pkgs := range binPkgs {
					build := &debianPackageBuild{
						builder:            b,
						name:               srcPkg,
						arch:               arch,
						declaredBinaryPkgs: make([]string, 0, len(pkgs)),
					}
					b.packageBuilds[srcPkg+":"+arch] = build
					buildDeps[build] = deps

					for _, binPkg := range pkgs {
						existingPkg, ok := b.packages[binPkg.Name+":"+arch]
						if ok {
							return fmt.Errorf("binary package %q is produced by both %q and %q", binPkg.Name+":"+arch, existingPkg.build.name, srcPkg)
						}

						pkg := &debianPackage{
							builder:        b,
							name:           binPkg.Name,
							arch:           arch,
							build:          build,
							runtimeDepends: binPkg.Depends,
						}
						b.packages[binPkg.Name+":"+arch] = pkg
						build.declaredBinaryPkgs = append(build.declaredBinaryPkgs, binPkg.Name)
						for _, name := range append([]string{binPkg.Name}, binPkg.Provides...) {
							b.providers[name+":"+arch] = append(b.providers[name+":"+arch], pkg)
						}
					}
				}

				return nil
			}, nil
		})
	}
	err = loadPackages.Wait()
	if err != nil {
		return err
	}

	for build, deps := range buildDeps {
		build.depends = make([]string, 0, len(deps))
		for _, dep := range deps {
			pkg, ok := b.packages[dep.binary+":"+build.arch]
			if !ok {
				return fmt.Errorf("invalid dependency: %q build-depends on %q:%q which is not built for %s", build.name, dep.source,
					dep.binary, build.arch)
			}
			if pkg.build.name != dep.source {
				return fmt.Errorf("invalid dependency: %q build-depends on %q:%q but it is built by %q", build.name, dep.source, dep.binary,
					pkg.build.name)
			}

			build.depends = append(build.depends, pkg.Key())
		}

		slices.Sort(build.depends)
		build.depends = slices.Compact(build.depends)
	}

	for _, pkg := range b.packages {
		pkg.siblings = make([]string, 0, len(pkg.build.declaredBinaryPkgs)-1)
		for _, sibling := range pkg.build.declaredBinaryPkgs {
			if sibling == pkg.name {
				continue
			}

			pkg.siblings = append(pkg.siblings, b.packages[sibling+":"+pkg.arch].Key())
		}

		slices.Sort(pkg.siblings)
		pkg.siblings = slices.Compact(pkg.siblings)
	}

	return nil
}

func (b *Builder) readBuildDepends(sourcePkg string) ([]string, error) {
	rawBuild, err := os.ReadFile(filepath.Join(b.cfg.Packages, sourcePkg, "build.yml"))
	if err != nil {
		return nil, fmt.Errorf("cannot read build.yml: %w", err)
	}

	var build struct {
		Depends []string `yaml:"depends"`
	}
	err = yaml.Unmarshal(rawBuild, &build)
	if err != nil {
		return nil, fmt.Errorf("cannot parse build.yml: %w", err)
	}

	for _, dep := range build.Depends {
		if !strings.Contains(dep, ":") {
			return nil, fmt.Errorf("invalid build.yml: depends entry %q must be in <source>:<binary> format", dep)
		}
	}

	return build.Depends, nil
}

func (*Builder) splitDepEntry(depEntry string) (string, string) {
	sourceName, binaryName, _ := strings.Cut(depEntry, ":")

	return sourceName, binaryName
}

func (*Builder) sourceArches(_ string, candidates []string) ([]string, error) {
	return candidates, nil
}

func (*Builder) supportedArches() []string {
	return []string{"amd64", "arm64"}
}

func (b *Builder) loadRootfses() error {
	if b.cfg.Rootfs == "" {
		return nil
	}

	entries, err := os.ReadDir(b.cfg.Rootfs)
	if err != nil {
		return fmt.Errorf("cannot read rootfs directory: %w", err)
	}

	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".yml")
		if !ok {
			continue
		}

		b.rootfsPkgs[name], err = b.readRootfsPackages(name)
		if err != nil {
			return fmt.Errorf("cannot get packages of rootfs %q: %w", name, err)
		}
	}

	return nil
}

func (b *Builder) readRootfsPackages(name string) ([]pkgDep, error) {
	rawRootfs, err := os.ReadFile(filepath.Join(b.cfg.Rootfs, name+".yml"))
	if err != nil {
		return nil, fmt.Errorf("cannot read definition: %w", err)
	}

	var rootfs struct {
		Packages []string `yaml:"packages"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(rawRootfs))
	dec.KnownFields(true)
	err = dec.Decode(&rootfs)
	if err != nil {
		return nil, fmt.Errorf("cannot parse definition: %w", err)
	}
	if len(rootfs.Packages) == 0 {
		return nil, errors.New("invalid definition: missing packages")
	}

	pkgs := make([]pkgDep, 0, len(rootfs.Packages))
	for _, entry := range rootfs.Packages {
		sourceName, binaryName := b.splitDepEntry(entry)
		if sourceName == "" || binaryName == "" {
			return nil, fmt.Errorf("invalid definition: packages entry %q must be in <source>:<binary> format", entry)
		}

		pkgs = append(pkgs, pkgDep{
			source: sourceName,
			binary: binaryName,
		})
	}

	return pkgs, nil
}
