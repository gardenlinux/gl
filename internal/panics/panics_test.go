package panics_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/panics"
)

// buggy has a name that a stack can be searched for.
func buggy(value any) {
	panic(value)
}

// withoutTime removes the colors and the time from everything logged.
func withoutTime(logged string) string {
	logged = regexp.MustCompile(`\x1b\[[0-9;]*m`).ReplaceAllString(logged, "")

	return regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d UTC `).ReplaceAllString(logged, "")
}

func TestPanicError(t *testing.T) {
	t.Parallel()
	require.EqualError(t, &panics.PanicError{
		Value: "boom",
	}, "panic: boom")
	require.EqualError(t, &panics.PanicError{
		Value: 42,
	}, "panic: 42")
}

func TestCatchPanic_NoPanic(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &out)

	require.NoError(t, panics.CatchPanic(ctx, func() error { return nil }))

	boom := errors.New("boom")
	require.Same(t, boom, panics.CatchPanic(ctx, func() error { return boom }))
	require.Empty(t, out.String(), "an error is up to the caller")
}

func TestCatchPanic_Panic(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		value    any
		wantText string
	}{
		{
			name:     "text",
			value:    "boom",
			wantText: "panic: boom",
		},
		{
			name:     "error",
			value:    context.Canceled,
			wantText: "panic: context canceled",
		},
		{
			name:     "nil",
			wantText: "panic: " + new(runtime.PanicNilError).Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var out bytes.Buffer
			ctx := log.Setup(context.Background(), false, false, &out)
			err := panics.CatchPanic(ctx, func() error {
				buggy(tt.value)

				return nil
			})

			require.EqualError(t, err, tt.wantText)
			//nolint:testifylint // Intentional exact error assertion.
			require.IsType(t, &panics.PanicError{}, err)

			// Same as what Go prints when it crashes, with an empty line at the end.
			logged := withoutTime(out.String())
			require.Regexp(t, `^ERR `+regexp.QuoteMeta(tt.wantText)+`\n\ngoroutine \d+ \[running\]:\n`, logged)
			require.Contains(t, logged, "panics_test.buggy(")
			require.True(t, strings.HasSuffix(logged, "\n\n"))
			require.Equal(t, 1, strings.Count(logged, "ERR "))
		})
	}
}

// A bug must not pass for an error that somebody expects.
func TestCatchPanic_PanicHidesItsError(t *testing.T) {
	t.Parallel()
	ctx := log.Setup(context.Background(), false, false, &bytes.Buffer{})
	err := panics.CatchPanic(ctx, func() error { panic(context.Canceled) })
	require.NotErrorIs(t, err, context.Canceled)

	panicErr, ok := errors.AsType[*panics.PanicError](err)
	require.True(t, ok)
	require.Equal(t, context.Canceled, panicErr.Value)
}

func TestCatchPanic_PanicLoggedWithContext(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ctx := log.WithValues(log.Setup(context.Background(), false, false, &out), "op", "publish")
	require.Error(t, panics.CatchPanic(ctx, func() error { panic("boom") }))
	require.True(t, strings.HasSuffix(withoutTime(out.String()), "\n op=publish\n"))
}

func TestCatchPanic_Goexit(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &out)
	var returned bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = panics.CatchPanic(ctx, func() error {
			runtime.Goexit()

			return nil
		})
		returned = true
	}()
	<-done
	require.False(t, returned, "the whole goroutine ends")
	require.Empty(t, out.String())
}

// The test runs itself as another process, whose context has no logger.
func TestCatchPanic_PanicWithoutLogger(t *testing.T) {
	t.Parallel()
	const envkWithoutLogger = "PANICS_TEST_WITHOUT_LOGGER"
	if os.Getenv(envkWithoutLogger) != "" {
		_ = panics.CatchPanic(context.Background(), func() error {
			buggy("boom")

			return nil
		})

		return
	}

	//nolint:gosec // test-only spawn of self with controlled args
	c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCatchPanic_PanicWithoutLogger$")
	c.Env = append(os.Environ(), envkWithoutLogger+"=1")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	require.NoError(t, c.Run())
	var logged map[string]string
	require.NoError(t, json.Unmarshal(stderr.Bytes(), &logged))
	require.Regexp(t, `^panic: boom\n\ngoroutine \d+ \[running\]:\n`, logged["message"])
	require.Contains(t, logged["message"], "panics_test.buggy(")
}
