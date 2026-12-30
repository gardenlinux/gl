package main

import (
	"context"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestBuildCmd(t *testing.T) {
	t.Parallel()
	c := buildCmd()
	require.Contains(t, c.Use, "build")
	require.Nil(t, c.Flags().Lookup("force"), "gl build must not have a force flag")
}

func TestBuild_ConfigError(t *testing.T) {
	t.Parallel()
	cfg := viper.New()
	err := build(context.Background(), cfg, []string{"pkg:glibc:amd64"})
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid configuration")
}

func TestBuild_NamespaceError(t *testing.T) { //nolint:paralleltest // silenceOutput mutates os.Stdout/os.Stderr
	silenceOutput(t)
	cfg := viper.New()
	cfg.Set("cas", map[string]any{
		"backend": "LocalFS",
		"dir":     t.TempDir(),
	})
	cfg.Set("builder", map[string]any{
		"packages": t.TempDir(),
	})
	err := build(context.Background(), cfg, []string{"pkg:glibc:amd64"})
	require.Error(t, err)
}
