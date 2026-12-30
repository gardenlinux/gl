package main

import (
	"context"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/gardenlinux/gl/internal/cli"
	"github.com/gardenlinux/gl/internal/gl"
	"github.com/gardenlinux/gl/internal/log"
)

func buildCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "build <key>...",
		Short: "Build artifacts",
		Args:  cobra.MinimumNArgs(1),
		RunE:  cli.RunFunc(build),
	}
}

func build(ctx context.Context, cfg *viper.Viper, args []string) error {
	log.Info(ctx, "GL", "version", version)

	g, err := gl.New(cfg.AllSettings())
	if err != nil {
		return err
	}

	return g.Build(ctx, args)
}
