package cli_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cli"
)

func TestWithVersion(t *testing.T) {
	t.Parallel()
	ctx := cli.WithVersion(context.Background(), "1.2.3")
	require.Equal(t, "1.2.3", cli.Version(ctx))
}

func TestVersion_NotSet(t *testing.T) {
	t.Parallel()
	require.Empty(t, cli.Version(context.Background()))
}

func TestSetup_NilCallbacks(t *testing.T) {
	t.Parallel()
	c, _, err := cli.Setup("test", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, c)
}

func TestSetup_Define(t *testing.T) {
	t.Parallel()
	c, _, err := cli.Setup("test", func(c *cobra.Command) {
		c.PersistentFlags().Bool("myflag", false, "a test flag")
	}, nil)
	require.NoError(t, err)
	f := c.PersistentFlags().Lookup("myflag")
	require.NotNil(t, f)
}

func TestSetup_NoCommand(t *testing.T) {
	t.Parallel()
	c, _, err := cli.Setup("test", nil, nil)
	require.NoError(t, err)
	c.SilenceErrors = true
	c.SilenceUsage = true
	c.SetArgs([]string{})
	err = c.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "no command specified")
}

func TestSetup_Initialize(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	var gotValue string

	c, _, err := cli.Setup("test", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use: "sub",
			RunE: cli.RunFunc(func(ctx context.Context, _ *viper.Viper, _ []string) error {
				gotValue, _ = ctx.Value(ctxKey{}).(string)

				return nil
			}),
		}
		c.AddCommand(sub)
	}, func(ctx context.Context, _ *viper.Viper) (context.Context, error) {
		return context.WithValue(ctx, ctxKey{}, "initialized"), nil
	})
	require.NoError(t, err)
	c.SetArgs([]string{"sub"})
	err = c.Execute()
	require.NoError(t, err)
	require.Equal(t, "initialized", gotValue)
}

func TestSetup_ContextFunc(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}

	c, ctxFunc, err := cli.Setup("test", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use: "sub",
			RunE: cli.RunFunc(func(context.Context, *viper.Viper, []string) error {
				return nil
			}),
		}
		c.AddCommand(sub)
	}, func(ctx context.Context, _ *viper.Viper) (context.Context, error) {
		return context.WithValue(ctx, ctxKey{}, "from-initialize"), nil
	})
	require.NoError(t, err)
	c.SetArgs([]string{"sub"})
	err = c.Execute()
	require.NoError(t, err)

	ctx := ctxFunc()
	val, ok := ctx.Value(ctxKey{}).(string)
	require.True(t, ok)
	require.Equal(t, "from-initialize", val)
}

func TestRunFunc(t *testing.T) {
	t.Parallel()
	var gotArgs []string
	var gotViper *viper.Viper

	c, _, err := cli.Setup("test", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use:  "sub",
			Args: cobra.ArbitraryArgs,
			RunE: cli.RunFunc(func(_ context.Context, v *viper.Viper, args []string) error {
				gotViper = v
				gotArgs = args

				return nil
			}),
		}
		c.AddCommand(sub)
	}, nil)
	require.NoError(t, err)
	c.SetArgs([]string{"sub", "a", "b"})
	err = c.Execute()
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, gotArgs)
	require.NotNil(t, gotViper)
}

func TestRunFunc_InvalidContext(t *testing.T) {
	t.Parallel()
	c := &cobra.Command{
		Use: "bad",
		RunE: cli.RunFunc(func(context.Context, *viper.Viper, []string) error {
			return nil
		}),
	}
	c.SetContext(context.Background())
	err := c.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid context")
}

func TestSetup_ConfigFromEnv(t *testing.T) {
	t.Setenv("TESTCFG_MY_VAR", "from_env")

	var gotValue string
	c, _, err := cli.Setup("testcfg", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use: "sub",
			RunE: cli.RunFunc(func(_ context.Context, v *viper.Viper, _ []string) error {
				gotValue = v.GetString("my-var")

				return nil
			}),
		}
		c.AddCommand(sub)
	}, nil)
	require.NoError(t, err)
	c.SetArgs([]string{"sub"})
	err = c.Execute()
	require.NoError(t, err)
	require.Equal(t, "from_env", gotValue)
}

func TestSetup_ConfigFromFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "testfilecfg.yaml")
	err := os.WriteFile(cfgPath, []byte("some-key: file_value\n"), 0o644)
	require.NoError(t, err)

	var gotValue string
	c, _, err := cli.Setup("testfilecfg", func(c *cobra.Command) {
		c.PersistentFlags().String("config-file", "", "config file path")
		sub := &cobra.Command{
			Use: "sub",
			RunE: cli.RunFunc(func(_ context.Context, v *viper.Viper, _ []string) error {
				gotValue = v.GetString("some-key")

				return nil
			}),
		}
		c.AddCommand(sub)
	}, nil)
	require.NoError(t, err)
	c.SetArgs([]string{"sub", "--config-file", cfgPath})
	err = c.Execute()
	require.NoError(t, err)
	require.Equal(t, "file_value", gotValue)
}

func TestSetup_ConfigFileMissing_Explicit(t *testing.T) {
	t.Parallel()
	c, _, err := cli.Setup("test", func(c *cobra.Command) {
		c.PersistentFlags().String("config-file", "", "")
		sub := &cobra.Command{
			Use:  "sub",
			RunE: cli.RunFunc(func(context.Context, *viper.Viper, []string) error { return nil }),
		}
		c.AddCommand(sub)
	}, nil)
	require.NoError(t, err)
	c.SilenceErrors = true
	c.SilenceUsage = true
	c.SetArgs([]string{"sub", "--config-file", "/nonexistent/path.yaml"})
	err = c.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot read config file")
}

func TestSetup_ConfigFileMissing_Implicit(t *testing.T) {
	t.Parallel()
	c, _, err := cli.Setup("testnofile", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use:  "sub",
			RunE: cli.RunFunc(func(context.Context, *viper.Viper, []string) error { return nil }),
		}
		c.AddCommand(sub)
	}, nil)
	require.NoError(t, err)
	c.SetArgs([]string{"sub"})
	err = c.Execute()
	require.NoError(t, err)
}

func TestSetup_Initialize_Error(t *testing.T) {
	t.Parallel()
	c, _, err := cli.Setup("test", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use: "sub",
			RunE: cli.RunFunc(func(context.Context, *viper.Viper, []string) error {
				return nil
			}),
		}
		c.AddCommand(sub)
	}, func(context.Context, *viper.Viper) (context.Context, error) {
		return nil, errors.New("initialize failed")
	})
	require.NoError(t, err)
	c.SilenceErrors = true
	c.SilenceUsage = true
	c.SetArgs([]string{"sub"})
	err = c.Execute()
	require.Error(t, err)
	require.Contains(t, err.Error(), "initialize failed")
}

func TestSetup_ShellCompletion_BypassesPreRun(t *testing.T) {
	t.Parallel()
	// Shell completion routes through cobra.ShellCompRequestCmd; PersistentPreRunE must early-return
	// (no flag bind, no config read, no initialize).
	var initCalled bool
	c, _, err := cli.Setup("test", func(c *cobra.Command) {
		sub := &cobra.Command{
			Use:  "sub",
			RunE: cli.RunFunc(func(context.Context, *viper.Viper, []string) error { return nil }),
		}
		c.AddCommand(sub)
	}, func(context.Context, *viper.Viper) (context.Context, error) {
		initCalled = true

		return nil, errors.New("must not be called")
	})
	require.NoError(t, err)
	c.SilenceErrors = true
	c.SilenceUsage = true
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SetArgs([]string{cobra.ShellCompRequestCmd, "sub", ""})
	err = c.Execute()
	require.NoError(t, err)
	require.False(t, initCalled, "initialize must not run during shell completion")
}
