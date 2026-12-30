package main

import (
	"context"
	"runtime"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/gardenlinux/gl/internal/cli"
	"github.com/gardenlinux/gl/internal/gl"
	"github.com/gardenlinux/gl/internal/log"
)

func advCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "adv",
		Short: "Advanced",
		Args:  cobra.NoArgs,
	}

	c.AddCommand(buildPkgCmd())

	return c
}

func buildPkgCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "build_pkg <target>",
		Short: "Build package",
		Args:  cobra.ExactArgs(1),
		RunE:  cli.RunFunc(buildPkg),
	}

	c.Flags().String("arch", runtime.GOARCH, "target architecture")
	c.Flags().BoolP("force", "f", false, "rebuild even if already built")

	return c
}

func buildPkg(ctx context.Context, cfg *viper.Viper, args []string) error {
	log.Info(ctx, "GL", "version", version)

	g, err := gl.New(cfg.AllSettings())
	if err != nil {
		return err
	}

	return g.BuildOne(ctx, "pkg:"+args[0]+":"+cfg.GetString("arch"), cfg.GetBool("force"))
}
