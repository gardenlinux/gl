package builder //nolint:testpackage // tests reach into unexported builder state

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/execenv"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

func TestMain(m *testing.M) {
	if os.Getenv("_GL_RUNNER") != "" {
		execenv.RunnerMain()

		return
	}
	m.Run()
}

func testCtx(t *testing.T) context.Context {
	t.Helper()

	return log.Setup(context.Background(), false, true, os.Stderr)
}

func TestNewBuilder(t *testing.T) {
	t.Parallel()
	base := module.NewRoot(nil).Base
	b := NewBuilder(base)
	require.NotNil(t, b)
	require.Same(t, base, b.Base)
}

func TestBuilder_Configure_HappyPath(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()

	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": pkgsDir,
	})
	require.NoError(t, err)
	require.Equal(t, pkgsDir, b.cfg.Packages)
	require.Empty(t, b.cfg.TempDir)
}

func TestBuilder_Configure_AbsolutizesPackages(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": "rel-pkgs",
	})
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(b.cfg.Packages), "packages should be absolutized, got %q", b.cfg.Packages)
}

func TestBuilder_Configure_AbsolutizesTempDir(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
		"temp_dir": "rel-tmp",
	})
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(b.cfg.TempDir), "temp_dir should be absolutized, got %q", b.cfg.TempDir)
}

func TestBuilder_Configure_TempDir_EmptyStaysEmpty(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
	})
	require.NoError(t, err)
	require.Empty(t, b.cfg.TempDir)
}

func TestBuilder_Configure_ParallelDefault(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
	})
	require.NoError(t, err)
	expected := max(1, int(math.Round(math.Sqrt(float64(runtime.NumCPU())))))
	require.Equal(t, expected, b.cfg.Parallel)
}

func TestBuilder_Configure_ParallelExplicit(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
		"parallel": 7,
	})
	require.NoError(t, err)
	require.Equal(t, 7, b.cfg.Parallel)
}

func TestBuilder_Configure_ParallelNegative(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
		"parallel": -1,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "parallel value")
}

func TestBuilder_Configure_MissingPackages(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(make(map[string]any))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing packages")
}

func TestBuilder_Configure_DecodeError(t *testing.T) {
	t.Parallel()
	// "packages" must be a string; mapstructure rejects.
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": 12345,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "decoding failed")
}

func TestBuilder_Configurables(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
	})
	require.NoError(t, err)

	// The builder surfaces its producer; the producer nests the resolver.
	cs := b.Configurables()
	require.Len(t, cs, 1)
	require.Same(t, b.producer, cs[0])
}

func TestBuilder_Stop_NotStarted(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	require.NoError(t, b.producer.Stop(testCtx(t)))
	// Idempotent: a second Stop on a never-started producer is also a no-op.
	require.NoError(t, b.producer.Stop(testCtx(t)))
}

func TestBuilder_StartStop(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
	})
	require.NoError(t, err)

	require.NoError(t, b.producer.Start(testCtx(t)))
	require.NotNil(t, b.env)
	require.NotNil(t, b.localEnv)
	require.NotNil(t, b.origTarRegex)
	require.NotNil(t, b.origAddonRegex)
	if os.Getuid() != 0 {
		require.NotNil(t, b.userNSEnv)
		require.Same(t, b.userNSEnv, b.env)
	} else {
		require.Nil(t, b.userNSEnv)
		require.Same(t, b.localEnv, b.env)
	}

	require.NoError(t, b.producer.Stop(testCtx(t)))
	require.Nil(t, b.env)
	require.Nil(t, b.localEnv)
	require.Nil(t, b.userNSEnv)
}

func TestBuilder_StopIdempotent_AfterStart(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
	})
	require.NoError(t, err)

	require.NoError(t, b.producer.Start(testCtx(t)))
	require.NoError(t, b.producer.Stop(testCtx(t)))
	// Idempotent: subsequent Stops must return nil even though the first Stop
	// did real work (cleared env fields, stopped children).
	require.NoError(t, b.producer.Stop(testCtx(t)))
	require.NoError(t, b.producer.Stop(testCtx(t)))
}

// builderRoot holds nothing but a builder, so that a test can start it through the module framework like gl does.
type builderRoot struct {
	*module.Root

	builder *Builder
}

func (r *builderRoot) Configure(rawCfg map[string]any) error {
	r.builder = NewBuilder(module.NewBase(r.Base, true))

	return r.builder.Configure(rawCfg)
}

func (r *builderRoot) Configurables() []module.Configurable {
	return []module.Configurable{r.builder}
}

// Unless gl runs as root, a process does the work of the environment. A task starts it, and the context of that task ends right after the
// start. So the process only survives if it has a context of its own.
func TestBuilder_EnvironmentOutlivesItsStart(t *testing.T) {
	t.Parallel()
	r := &builderRoot{}
	r.Root = module.NewRoot(r)
	require.NoError(t, r.Init(map[string]any{
		"packages": t.TempDir(),
	}))

	stop, err := r.Start(testCtx(t), false, r.builder.producer)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = stop(testCtx(t))
	})

	// The process would not end at once.
	dir := t.TempDir()
	for range 20 {
		_, err = r.builder.env.MakeTempDir(testCtx(t), dir, "build")
		require.NoError(t, err)
		time.Sleep(time.Millisecond)
	}
	require.NoError(t, stop(testCtx(t)))
}

// newStore returns a started LocalFS CAS backed by a temp dir. The build
// pipeline no longer owns a CAS; the engine injects one, so tests supply this
// store explicitly to the pipeline methods and seed blobs into it.
func newStore(t *testing.T) cas.CAS {
	t.Helper()
	store, err := module.ConfigureModule(module.NewRoot(nil).Base, cas.Category, map[string]any{
		"backend": "LocalFS",
		"dir":     t.TempDir(),
	})
	require.NoError(t, err)
	require.NoError(t, store.Start(testCtx(t)))
	t.Cleanup(func() {
		_ = store.Stop(testCtx(t))
	})

	return store
}

// startedBuilder returns a builder whose exec env is started.
func startedBuilder(t *testing.T) *Builder {
	t.Helper()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": t.TempDir(),
	})
	require.NoError(t, err)

	require.NoError(t, b.producer.Start(testCtx(t)))
	t.Cleanup(func() {
		_ = b.producer.Stop(testCtx(t))
	})

	return b
}

// newTestBuilder creates a configured Builder for unit tests of helpers that
// need cfg.Packages. The returned builder's exec env is not started; callers
// must avoid methods that invoke it.
func newTestBuilder(t *testing.T, pkgsDir string) *Builder {
	t.Helper()
	b := NewBuilder(module.NewRoot(nil).Base)
	err := b.Configure(map[string]any{
		"packages": pkgsDir,
	})
	require.NoError(t, err)

	return b
}

func writePkg(t *testing.T, root, name, buildYML string) {
	t.Helper()
	writePkgDeclaring(t, root, name, buildYML, name)
}

// writePkgDeclaring writes a package whose debian/control declares the given binary names (Architecture: any).
func writePkgDeclaring(t *testing.T, root, name, buildYML string, binaries ...string) {
	t.Helper()
	pkgDir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build.yml"), []byte(buildYML), 0o644))

	stanzas := make([]string, 0, len(binaries)+1)
	stanzas = append(stanzas, "Source: "+name)
	for _, binary := range binaries {
		stanzas = append(stanzas, "Package: "+binary+"\nArchitecture: any\nDescription: test")
	}
	control := strings.Join(stanzas, "\n\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "src", "debian", "control"), []byte(control), 0o644))
}

func TestSplitDepEntry(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in         string
		wantSource string
		wantBinary string
	}{
		{"glibc", "glibc", ""},
		{"glibc:libc6-dev", "glibc", "libc6-dev"},
		{"glibc:libc6:weird", "glibc", "libc6:weird"},
	}
	b := new(Builder)
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			source, binary := b.splitDepEntry(tc.in)
			require.Equal(t, tc.wantSource, source)
			require.Equal(t, tc.wantBinary, binary)
		})
	}
}

func TestReadBuildDepends_NotInSourceBinaryFormat(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", "depends: [bare-name]\n")

	b := newTestBuilder(t, pkgsDir)
	_, err := b.readBuildDepends("p")
	require.Error(t, err)
	require.Contains(t, err.Error(), "<source>:<binary>")
}

func TestReadBuildDepends_Malformed(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "p", ":::not yaml")

	b := newTestBuilder(t, pkgsDir)
	_, err := b.readBuildDepends("p")
	require.Error(t, err)
}

func TestBuilder_Prefixes(t *testing.T) {
	t.Parallel()
	require.Equal(t, []string{"pkg:", "deb:", "rootfs:"}, new(Builder).Prefixes())
}

func TestBuilder_Artifact(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	art, err := b.Artifact("pkg:glibc:amd64")
	require.NoError(t, err)
	require.Equal(t, "pkg:glibc:amd64", art.Key())
	require.Same(t, b.packageBuilds["glibc:amd64"], art)
}

func TestBuilder_ArtifactUnknownPackage(t *testing.T) {
	t.Parallel()
	b := newTestBuilder(t, t.TempDir())
	require.NoError(t, b.loadPackages(testCtx(t)))

	_, err := b.Artifact("pkg:nonexistent:amd64")
	require.Error(t, err)
	require.Contains(t, err.Error(), `unknown package build "nonexistent:amd64"`)
}

func TestBuilder_ArtifactMalformedKey(t *testing.T) {
	t.Parallel()
	b := newTestBuilder(t, t.TempDir())

	for _, key := range []string{"image:glibc:amd64", "pkg:glibc", "pkg:glibc:amd64:extra", "deb:libc6", "glibc"} {
		_, err := b.Artifact(key)
		require.Error(t, err, key)
		require.Contains(t, err.Error(), "invalid artifact key", key)
	}
}

func TestLoadPackages_CreatesPackagePerDeclaredBinary(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc6", "libc6-dev")
	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	// One package per declared binary per supported arch.
	for _, arch := range []string{"amd64", "arm64"} {
		libc6 := b.packages["libc6:"+arch]
		require.NotNil(t, libc6, arch)
		require.Equal(t, "deb:libc6:"+arch, libc6.Key())
		require.Same(t, b.packageBuilds["glibc:"+arch], libc6.build, "package points at its producing build")

		// Siblings: libc6 includes libc6-dev (and not itself).
		require.Len(t, libc6.siblings, 1)
		require.Equal(t, "deb:libc6-dev:"+arch, libc6.siblings[0])
	}
}

func TestLoadPackages_DebArtifactRouting(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc6", "libc6-dev")
	b := newTestBuilder(t, pkgsDir)
	require.NoError(t, b.loadPackages(testCtx(t)))

	art, err := b.Artifact("deb:libc6:arm64")
	require.NoError(t, err)
	require.Equal(t, "deb:libc6:arm64", art.Key())
	require.Same(t, b.packages["libc6:arm64"], art)

	_, err = b.Artifact("deb:nonexistent:arm64")
	require.Error(t, err)
	require.Contains(t, err.Error(), `unknown package "nonexistent:arm64"`)
}

func TestLoadPackages_UndeclaredDependencyFailsLoud(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	// attr build-depends on glibc:libc6-dev, but glibc declares only libc6.
	writePkg(t, pkgsDir, "attr", "depends: [glibc:libc6-dev]\n")
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc6")
	b := newTestBuilder(t, pkgsDir)

	err := b.loadPackages(testCtx(t))
	require.Error(t, err)
	require.Contains(t, err.Error(), "libc6-dev")
}

// taskError returns the error of the only package that failed to load. Loading must return its tasks error unwrapped.
func taskError(t *testing.T, err error) error {
	t.Helper()

	type multiUnwrapper interface {
		Unwrap() []error
	}
	tasksErr, ok := err.(multiUnwrapper)
	require.True(t, ok, "expected a tasks error, got %T", err)
	require.Len(t, tasksErr.Unwrap(), 1)

	return tasksErr.Unwrap()[0]
}

func TestLoadPackages_DuplicateBinaryPackageFailsLoud(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	// Two sources both declaring a binary package named libc6 collide.
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc6")
	writePkgDeclaring(t, pkgsDir, "altglibc", "", "libc6")
	b := newTestBuilder(t, pkgsDir)

	err := b.loadPackages(testCtx(t))
	require.ErrorContains(t, taskError(t, err), "produced by both")
}

func TestLoadPackages_DependencyWrongSourceFailsLoud(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	// attr build-depends on glibc:libc6, but libc6 is actually produced by otherglibc.
	writePkg(t, pkgsDir, "attr", "depends: [glibc:libc6]\n")
	writePkgDeclaring(t, pkgsDir, "otherglibc", "", "libc6")
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc")
	b := newTestBuilder(t, pkgsDir)

	err := b.loadPackages(testCtx(t))
	require.Error(t, err)
	require.Contains(t, err.Error(), "built by")
}

func TestLoadPackages_SkipsNonDirEntries(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkgDeclaring(t, pkgsDir, "glibc", "", "libc6")
	require.NoError(t, os.WriteFile(filepath.Join(pkgsDir, "stray-file"), []byte("x"), 0o644))
	b := newTestBuilder(t, pkgsDir)

	require.NoError(t, b.loadPackages(testCtx(t)))
	require.NotNil(t, b.packages["libc6:arm64"])
}

func TestBuilder_Resolver_LoadsPackages(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	writePkg(t, pkgsDir, "glibc", "")
	b := newTestBuilder(t, pkgsDir)

	err := b.resolver.Start(testCtx(t))
	require.NoError(t, err)

	art, err := b.Artifact("pkg:glibc:amd64")
	require.NoError(t, err)
	require.Equal(t, "pkg:glibc:amd64", art.Key())

	require.NoError(t, b.resolver.Stop(testCtx(t)))
}

func TestBuilder_Resolver_LoadError(t *testing.T) {
	t.Parallel()
	b := newTestBuilder(t, filepath.Join(t.TempDir(), "does-not-exist"))

	err := b.resolver.Start(testCtx(t))
	require.ErrorContains(t, err, "cannot load packages")
}

func TestBuilder_ModuleSurface(t *testing.T) {
	t.Parallel()
	b := NewBuilder(module.NewRoot(nil).Base)

	require.NotNil(t, b.Resolver())
	require.NotNil(t, b.Producer())

	require.NoError(t, b.resolver.Configure(nil))
	require.Nil(t, b.resolver.Configurables())

	require.NoError(t, b.producer.Configure(nil))
	require.Equal(t, []module.Configurable{b.resolver}, b.producer.Configurables())
}

func TestLoadPackages_ReadBuildDependsError(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(pkgsDir, "p"), 0o755)) // package dir, no build.yml

	b := newTestBuilder(t, pkgsDir)
	err := b.loadPackages(testCtx(t))
	require.ErrorContains(t, taskError(t, err), "cannot read build.yml")
}

func TestLoadPackages_BinaryPackagesError(t *testing.T) {
	t.Parallel()
	pkgsDir := t.TempDir()
	pkgDir := filepath.Join(pkgsDir, "p")
	require.NoError(t, os.MkdirAll(filepath.Join(pkgDir, "src", "debian"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, "build.yml"), []byte("depends: []\n"), 0o644))
	// no debian/control file

	b := newTestBuilder(t, pkgsDir)
	err := b.loadPackages(testCtx(t))
	require.ErrorContains(t, taskError(t, err), "cannot get declared binary packages")
}
