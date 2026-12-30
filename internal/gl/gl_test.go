package gl_test

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/builder"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/execenv"
	"github.com/gardenlinux/gl/internal/gl"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

func TestMain(m *testing.M) {
	if os.Getenv("_GL_RUNNER") != "" {
		execenv.RunnerMain()

		return
	}
	module.RegisterImpl(cas.Category, "FakeStopErrorCAS", newFakeCAS)
	m.Run()
}

func testCtx(t *testing.T) context.Context {
	t.Helper()

	return log.Setup(context.Background(), false, true, os.Stderr)
}

func TestNew_BuildsTree(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)
	require.NotNil(t, g)
	require.NotNil(t, g.Base)
	require.Len(t, g.Configurables(), 1)
}

func TestNew_MissingBuilder(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
	}
	_, err := gl.New(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing builder")
}

func TestNew_MissingCAS(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	_, err := gl.New(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing CAS")
}

func TestNew_UnknownCASType(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "DoesNotExist",
			"dir":     t.TempDir(),
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	_, err := gl.New(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot configure CAS")
	require.Contains(t, err.Error(), `unknown type "DoesNotExist"`)
}

func TestNew_CASImplError(t *testing.T) {
	t.Parallel()
	// LocalFS requires "dir"; omitting it triggers the implementation's validation.
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	_, err := gl.New(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot configure CAS")
	require.Contains(t, err.Error(), "missing dir")
}

func TestNew_BuilderError_Propagates(t *testing.T) {
	t.Parallel()
	// Builder needs packages; missing packages should propagate via "cannot configure builder".
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
		"builder": make(map[string]any),
	}
	_, err := gl.New(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot configure builder")
	require.Contains(t, err.Error(), "missing packages")
}

func TestNew_BadRawShape(t *testing.T) {
	t.Parallel()
	// raw["builder"] is a string instead of a map — mapstructure rejects.
	raw := map[string]any{
		"builder": "not-a-map",
	}
	_, err := gl.New(raw)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
}

func TestGL_Configurables(t *testing.T) {
	t.Parallel()
	g := newGL(t)
	cs := g.Configurables()
	require.Len(t, cs, 1)
	engine, ok := cs[0].(*artifact.Engine)
	require.True(t, ok, "expected the sole configurable to be the Engine")

	engineChildren := engine.Configurables()
	require.Len(t, engineChildren, 2)
	_, ok = engineChildren[1].(*builder.Builder)
	require.True(t, ok, "expected the Builder to be the Engine's child")
}

func newGL(t *testing.T) *gl.GL {
	t.Helper()
	g, err := gl.New(map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	})
	require.NoError(t, err)

	return g
}

func TestConfigKeys(t *testing.T) {
	t.Parallel()
	keys, err := module.ConfigKeys((*gl.GL)(nil), 0)
	require.NoError(t, err)
	slices.Sort(keys)
	require.Equal(t, []string{
		"builder.packages",
		"builder.parallel",
		"builder.rootfs",
		"builder.rootfs_deps",
		"builder.temp_dir",
		"cas.backend",
		"cas.dir",
		"cas.id",
		"debian.archive_url",
		"debian.keyring",
		"debian.snapshot",
		"debian.snapshot_url",
		"debian.suite",
	}, keys)
}

func TestGL_Build_EmptyTargetsRunsLifecycle(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)

	require.NoError(t, g.Build(testCtx(t), nil))
}

func TestGL_Build_StartError(t *testing.T) {
	t.Parallel()
	notADir := t.TempDir() + "/notadir"
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     notADir + "/cas", // under a regular file: MkdirAll fails at Start
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)

	err = g.Build(testCtx(t), nil)
	require.ErrorContains(t, err, "cannot start")
}

func TestGL_Build_UnknownTargetErrors(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)

	err = g.Build(testCtx(t), []string{"pkg:does-not-exist:amd64"})
	require.ErrorContains(t, err, "cannot build")
}

func TestGL_BuildOne_UnknownTargetErrors(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas": map[string]any{
			"backend": "LocalFS",
			"dir":     t.TempDir(),
		},
		"builder": map[string]any{
			"packages": t.TempDir(),
		},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)

	err = g.BuildOne(testCtx(t), "pkg:does-not-exist:amd64", false)
	require.ErrorContains(t, err, "cannot build")
}

func debianConfig() map[string]any {
	return map[string]any{
		"archive_url":  "http://127.0.0.1:1/debian",
		"snapshot_url": "http://127.0.0.1:1",
		"keyring":      "keyring.gpg",
		"suite":        "testing",
		"snapshot":     "20260611T120000Z",
	}
}

func TestNew_Debian(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas":     map[string]any{"backend": "LocalFS", "dir": t.TempDir()},
		"builder": map[string]any{"packages": t.TempDir()},
		"debian":  debianConfig(),
	}
	g, err := gl.New(raw)
	require.NoError(t, err)
	require.Len(t, g.Configurables(), 2)

	for key := range debianConfig() {
		incomplete := debianConfig()
		delete(incomplete, key)
		raw["debian"] = incomplete
		_, err = gl.New(raw)
		require.ErrorContains(t, err, "cannot configure debian: missing "+key)
	}
}

func TestGL_FetchInputs(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas":     map[string]any{"backend": "LocalFS", "dir": t.TempDir() + "/cas"},
		"builder": map[string]any{"packages": t.TempDir()},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)
	require.ErrorContains(t, g.FetchInputs(testCtx(t), nil, []string{"arm64"}), "missing debian in the configuration")

	raw["debian"] = debianConfig()
	g, err = gl.New(raw)
	require.NoError(t, err)
	require.NoError(t, g.FetchInputs(testCtx(t), nil, []string{"arm64"}), "without packages there is nothing to do")
	require.ErrorContains(t, g.FetchInputs(testCtx(t), []string{"unknown"}, []string{"arm64"}), "cannot fetch inputs: cannot get tools of")
}

func TestGL_ImportPackagesAndLockTools(t *testing.T) {
	t.Parallel()
	g, err := gl.New(map[string]any{
		"cas":     map[string]any{"backend": "LocalFS", "dir": t.TempDir() + "/cas"},
		"builder": map[string]any{"packages": t.TempDir()},
		"debian":  debianConfig(),
	})
	require.NoError(t, err)
	require.ErrorContains(t, g.ImportPackages(testCtx(t), []string{"pkg"}, "", "bad", ""), `cannot import packages: invalid snapshot "bad"`)
	require.ErrorContains(t, g.LockTools(testCtx(t), []string{"pkg"}, false, []string{"arm64"}, "", "bad"), `cannot lock tools: invalid snapshot "bad"`)
}
