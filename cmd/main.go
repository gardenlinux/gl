package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/gardenlinux/gl/internal/cli"
	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/errorreport"
	"github.com/gardenlinux/gl/internal/gl"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/module"
)

var version = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	errFinished := errors.New("finished")
	var logWG sync.WaitGroup
	mainCmd, cmdCtx, err := cli.Setup("gl", func(c *cobra.Command) {
		c.Use = "gl"
		c.Short = "GL - Garden Linux toolkit"
		c.Version = version
		c.PersistentFlags().Bool("debug", false, "log at debug level")
		c.PersistentFlags().Bool("glacial", false, "disable all parallelism")
		c.PersistentFlags().String("config-file", "", "path to configuration file")
		c.AddCommand(buildCmd())
		c.AddCommand(pkgCmd())
		c.AddCommand(advCmd())
	}, func(ctx context.Context, cfg *viper.Viper) (context.Context, error) {
		keys, inErr := module.ConfigKeys((*gl.GL)(nil), module.MaxSliceLen(cfg.AllSettings()))
		if inErr != nil {
			return ctx, inErr
		}

		for _, key := range keys {
			inErr = cfg.BindEnv(key)
			if inErr != nil {
				return ctx, fmt.Errorf("cannot bind env for %q: %w", key, inErr)
			}
		}

		ctx = log.Setup(ctx, cfg.GetBool("debug"), false, os.Stderr)
		if cfg.GetBool("glacial") {
			ctx = concurrency.WithInlineMode(ctx, true)
		}
		ctx = cli.WithVersion(ctx, version)

		logWG.Add(1)
		context.AfterFunc(ctx, func() {
			defer logWG.Done()

			cause := context.Cause(ctx)
			if errors.Is(cause, errFinished) {
				return
			}

			log.Info(ctx, "Stopping", "cause", cause.Error())
		})

		return ctx, nil
	})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		return 1
	}

	ctx, cancel := context.WithCancelCause(mainCmd.Context())
	var stop context.CancelFunc
	ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer func() {
		cancel(errFinished)
		stop()
		logWG.Wait()
	}()

	err = mainCmd.ExecuteContext(ctx)
	ctx = cmdCtx()
	if err != nil {
		renderedErr := errorreport.Render(err)
		log.ErrorAnyway(ctx, renderedErr)

		banner := renderedErr.Banner()
		if banner != "" {
			log.ErrorMsg(ctx, banner)
		}

		return 1
	}

	return 0
}
