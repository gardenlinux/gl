package main

import (
	"context"
	"runtime"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/gardenlinux/gl/internal/cli"
	"github.com/gardenlinux/gl/internal/gl"
)

func pkgCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "pkg",
		Short: "Maintain package definitions",
		Args:  cobra.NoArgs,
	}

	c.AddCommand(fetchPkgsCmd())
	c.AddCommand(importPkgsCmd())
	c.AddCommand(lockPkgsCmd())

	return c
}

func fetchPkgsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "fetch [<name>...]",
		Short: "Download the inputs of packages, or of all packages and the rootfs",
		RunE:  cli.RunFunc(fetchPkgs),
	}

	c.Flags().StringSlice("arch", []string{runtime.GOARCH}, "architectures of the build tools")

	return c
}

func fetchPkgs(ctx context.Context, cfg *viper.Viper, args []string) error {
	g, err := gl.New(cfg.AllSettings())
	if err != nil {
		return err
	}

	return g.FetchInputs(ctx, args, cfg.GetStringSlice("arch"))
}

func importPkgsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "import <name>...",
		Short: "Bring packages to a new version from Debian and keep our own changes",
		Args:  cobra.MinimumNArgs(1),
		RunE:  cli.RunFunc(importPkgs),
	}

	c.Flags().String("snapshot", "", "time of a Debian snapshot to import from, instead of the current archive")
	c.Flags().String("suite", "", "Debian suite to import from, instead of the configured one")
	c.Flags().String("version", "", "version to import, instead of the newest one")

	return c
}

func importPkgs(ctx context.Context, cfg *viper.Viper, args []string) error {
	g, err := gl.New(cfg.AllSettings())
	if err != nil {
		return err
	}

	return g.ImportPackages(ctx, args, cfg.GetString("suite"), cfg.GetString("snapshot"), cfg.GetString("version"))
}

func lockPkgsCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "lock [<name>...]",
		Short: "Pin the build tools of packages, or the tools of the rootfs",
		RunE:  cli.RunFunc(lockPkgs),
	}

	c.Flags().StringSlice("arch", []string{runtime.GOARCH}, "architectures of the tools")
	c.Flags().Bool("rootfs", false, "also pin the tools that assemble the root filesystems")
	c.Flags().String("snapshot", "", "time of the Debian snapshot with the tools, instead of the configured one")
	c.Flags().String("suite", "", "Debian suite with the tools, instead of the configured one")

	return c
}

func lockPkgs(ctx context.Context, cfg *viper.Viper, args []string) error {
	g, err := gl.New(cfg.AllSettings())
	if err != nil {
		return err
	}

	return g.LockTools(ctx, args, cfg.GetBool("rootfs"), cfg.GetStringSlice("arch"), cfg.GetString("suite"), cfg.GetString("snapshot"))
}
