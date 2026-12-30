package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/gl"
)

func TestNew_Valid(t *testing.T) {
	t.Parallel()
	cfg := viper.New()
	cfg.Set("cas", map[string]any{
		"backend": "LocalFS",
		"dir":     t.TempDir(),
	})
	cfg.Set("builder", map[string]any{
		"packages": t.TempDir(),
	})
	g, err := gl.New(cfg.AllSettings())
	require.NoError(t, err)
	require.NotNil(t, g)
	require.Len(t, g.Configurables(), 1)
}

func TestNew_MissingBuilder(t *testing.T) {
	t.Parallel()
	cfg := viper.New()
	_, err := gl.New(cfg.AllSettings())
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
}

func TestNew_DecodeError(t *testing.T) {
	t.Parallel()
	cfg := viper.New()
	cfg.Set("builder", "not-a-map")
	_, err := gl.New(cfg.AllSettings())
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
}

func TestAdvCmd(t *testing.T) {
	t.Parallel()
	c := advCmd()
	require.Equal(t, "adv", c.Use)
	require.True(t, c.HasSubCommands())

	sub, _, err := c.Find([]string{"build_pkg"})
	require.NoError(t, err)
	require.Contains(t, sub.Use, "build_pkg")
}

func TestBuildPkgCmd(t *testing.T) {
	t.Parallel()
	c := buildPkgCmd()
	require.Contains(t, c.Use, "build_pkg")
	f := c.Flags().Lookup("force")
	require.NotNil(t, f)
	require.Equal(t, "false", f.DefValue)
}

func TestBuildPkg_ConfigError(t *testing.T) {
	t.Parallel()
	cfg := viper.New()
	err := buildPkg(context.Background(), cfg, []string{"target"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
}

func TestBuildPkg_NamespaceError(t *testing.T) { //nolint:paralleltest // silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	cfg := viper.New()
	cfg.Set("cas", map[string]any{
		"backend": "LocalFS",
		"dir":     t.TempDir(),
	})
	cfg.Set("builder", map[string]any{
		"packages": t.TempDir(),
	})
	err := buildPkg(context.Background(), cfg, []string{"target"})
	require.Error(t, err)
}

func TestBuildPkg_StartError(t *testing.T) { //nolint:paralleltest // silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	// Point cas.dir at a path whose parent is a regular file → MkdirAll fails inside Start.
	parent := filepath.Join(t.TempDir(), "blocker")
	err := os.WriteFile(parent, []byte("blocker"), 0o600)
	require.NoError(t, err)

	cfg := viper.New()
	cfg.Set("cas", map[string]any{
		"backend": "LocalFS",
		"dir":     filepath.Join(parent, "cas"),
	})
	cfg.Set("builder", map[string]any{
		"packages": t.TempDir(),
	})
	err = buildPkg(context.Background(), cfg, []string{"target"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot start")
}
