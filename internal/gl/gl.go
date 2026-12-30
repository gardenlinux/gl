package gl

import (
	"context"
	"errors"
	"fmt"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/builder"
	"github.com/gardenlinux/gl/internal/env"
	"github.com/gardenlinux/gl/internal/module"
)

//nolint:gochecknoinits // Required for automatic config type registration.
func init() {
	env.Clean("DEBUG")
	env.Clean("DEFAULT_")
	env.Clean("DYNAMIC_")
	env.Clean("HTTPS_")
	env.Clean("HTTP_")
	env.Clean("NO_PROXY")
	env.Clean("REGION_")
	env.Clean("SSLKEYLOGFILE")
	env.Clean("SSL_")
	env.Clean("SYSTEM_")
	env.Clean("TMPDIR")
	env.Clean("XDG_")
	env.Clean("http_")
	env.Clean("https_")
	env.Clean("no_proxy")

	module.RegisterConfigType((*GL)(nil), &glConfig{})
}

// GL is the root of the module system and contains everything else.
type GL struct {
	*module.Root

	engine *artifact.Engine
}

type glConfig struct {
	//nolint:revive,nolintlint // The remain tag overrides the -, which is necessary to avoid an implicit name.
	Engine  module.Slot[*artifact.Engine] `mapstructure:"-,remain"`
	Builder module.Slot[*builder.Builder] `mapstructure:"builder"`
}

// New creates and configures a GL from raw configuration.
func New(rawCfg map[string]any) (*GL, error) {
	g := &GL{}
	g.Root = module.NewRoot(g)
	err := g.Init(rawCfg)
	if err != nil {
		return nil, err
	}

	return g, nil
}

// Configure recursively configures a GL.
func (g *GL) Configure(rawCfg map[string]any) error {
	var cfg glConfig
	err := module.ParseConfig(rawCfg, &cfg)
	if err != nil {
		return err
	}

	if cfg.Builder == nil {
		return errors.New("missing builder")
	}
	b := builder.NewBuilder(module.NewBase(g.Base, true))
	err = b.Configure(cfg.Builder)
	if err != nil {
		return fmt.Errorf("cannot configure builder: %w", err)
	}

	g.engine, err = artifact.NewEngine(module.NewBase(g.Base, false), b)
	if err != nil {
		return fmt.Errorf("cannot create engine: %w", err)
	}
	err = g.engine.Configure(cfg.Engine)
	if err != nil {
		return fmt.Errorf("cannot configure engine: %w", err)
	}

	return nil
}

// Configurables returns configurable entities in support of the module system.
func (g *GL) Configurables() []module.Configurable {
	return []module.Configurable{g.engine}
}

// Build builds all artifacts reachable from targets, building missing dependencies.
func (g *GL) Build(ctx context.Context, targets []string) error {
	return g.build(ctx, func(engine *artifact.Engine) error {
		inErr := engine.Build(ctx, targets)
		if inErr != nil {
			return fmt.Errorf("cannot build artifacts: %w", inErr)
		}

		return nil
	})
}

// BuildOne builds a single target, failing on any unbuilt dependency. Setting force rebuilds even if already built.
func (g *GL) BuildOne(ctx context.Context, target string, force bool) error {
	return g.build(ctx, func(engine *artifact.Engine) error {
		inErr := engine.BuildOne(ctx, target, force)
		if inErr != nil {
			return fmt.Errorf("cannot build %q: %w", target, inErr)
		}

		return nil
	})
}

// build starts the module tree, hands the engine to build, then stops.
func (g *GL) build(ctx context.Context, build func(*artifact.Engine) error) error {
	stop, err := g.Start(ctx, true, g)
	if err != nil {
		return fmt.Errorf("cannot start: %w", err)
	}
	defer func() {
		_ = stop(context.WithoutCancel(ctx))
	}()

	err = build(g.engine)
	if err != nil {
		return err
	}

	err = stop(context.WithoutCancel(ctx))
	if err != nil {
		return fmt.Errorf("cannot stop: %w", err)
	}

	return nil
}
