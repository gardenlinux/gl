package log_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/log"
)

func TestSetup_DebugLevel(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), true, false, &buf)
	log.Debug(ctx, "debug msg")
	require.Contains(t, buf.String(), "debug msg")
}

func TestSetup_InfoLevel(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &buf)

	log.Debug(ctx, "should not appear")
	require.NotContains(t, buf.String(), "should not appear")

	log.Info(ctx, "should appear")
	require.Contains(t, buf.String(), "should appear")
}

func TestSetup_Silent(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), true, true, &buf)
	log.Info(ctx, "info msg")
	log.Error(ctx, errors.New("err"))
	log.Debug(ctx, "debug msg")
	require.Empty(t, buf.String())
}

func TestInfo(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &buf)
	log.Info(ctx, "hello info", "key", "val")
	out := buf.String()
	require.Contains(t, out, "hello info")
	require.Contains(t, out, "key")
	require.Contains(t, out, "val")
}

func TestDebug(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), true, false, &buf)
	log.Debug(ctx, "debug detail", "k", 42)
	out := buf.String()
	require.Contains(t, out, "debug detail")
	require.Contains(t, out, "k")
	require.Contains(t, out, "42")
}

func TestError(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &buf)
	log.Error(ctx, errors.New("something broke"), "ctx_key", "ctx_val")
	out := buf.String()
	require.Contains(t, out, "something broke")
	require.Contains(t, out, "ctx_key")
}

func TestErrorMsg(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &buf)
	log.ErrorMsg(ctx, "bad thing happened", "detail", "xyz")
	out := buf.String()
	require.Contains(t, out, "bad thing happened")
	require.Contains(t, out, "detail")
}

func TestWithValues(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &buf)
	ctx = log.WithValues(ctx, "component", "test")
	log.Info(ctx, "msg")
	out := buf.String()
	require.Contains(t, out, "component")
	require.Contains(t, out, "test")
}

func TestErrorAnyway_WithLogger(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.Setup(context.Background(), false, false, &buf)
	log.ErrorAnyway(ctx, errors.New("test error"))
	require.Contains(t, buf.String(), "test error")
}

func TestErrorMsgAnyway_WithLogger(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	ctx := log.WithValues(log.Setup(context.Background(), false, false, &buf), "component", "test")
	log.ErrorMsgAnyway(ctx, "bad thing happened", "detail", "xyz")
	out := buf.String()
	require.Contains(t, out, "bad thing happened")
	require.Contains(t, out, "component")
	require.Contains(t, out, "detail")
}

func TestErrorAnyway_WithoutLogger(t *testing.T) { //nolint:paralleltest // mutates os.Stderr
	stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	origStderr := os.Stderr
	os.Stderr = stderr
	t.Cleanup(func() {
		os.Stderr = origStderr
		_ = stderr.Close()
	})

	log.ErrorAnyway(context.Background(), errors.New("fallback error"))
	log.ErrorMsgAnyway(context.Background(), "fallback message", "detail", "xyz")
	out, err := os.ReadFile(stderr.Name())
	require.NoError(t, err)
	require.Contains(t, string(out), "fallback error")
	require.Contains(t, string(out), "fallback message")
	require.Contains(t, string(out), "detail")
}
