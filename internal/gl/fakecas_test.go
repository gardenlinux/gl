package gl_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/gl"
	"github.com/gardenlinux/gl/internal/module"
)

// fakeCAS is a test-only CAS backend whose Stop always fails, to exercise GL.build's stop-error path.
// Registered in TestMain. On an empty-target build only Start and Stop run; the rest are unused stubs.
type fakeCAS struct {
	*module.Base
}

func newFakeCAS(b *module.Base) cas.CAS {
	return &fakeCAS{Base: b}
}

func (*fakeCAS) Configure(map[string]any) error       { return nil }
func (*fakeCAS) Configurables() []module.Configurable { return nil }
func (*fakeCAS) Start(context.Context) error          { return nil }
func (*fakeCAS) Stop(context.Context) error           { return errors.New("fake stop boom") }
func (*fakeCAS) Dir() string                          { return "" }

func (*fakeCAS) Has(context.Context, string) (bool, error) {
	return false, nil
}

func (*fakeCAS) Get(context.Context, string) (io.ReadCloser, error) {
	return nil, errors.New("unused")
}

func (*fakeCAS) Put(context.Context, bool) (cas.PutWriter, error) {
	return nil, errors.New("unused")
}

func (*fakeCAS) HasRef(context.Context, string) (bool, error) {
	return false, nil
}

func (*fakeCAS) GetRef(context.Context, string) (string, error) {
	return "", errors.New("unused")
}

func (*fakeCAS) SetRef(context.Context, string, string, bool) error {
	return nil
}

func (*fakeCAS) Clean(context.Context) error {
	return nil
}

func TestGL_Build_StopError(t *testing.T) {
	t.Parallel()
	raw := map[string]any{
		"cas":     map[string]any{"backend": "FakeStopErrorCAS"},
		"builder": map[string]any{"packages": t.TempDir()},
	}
	g, err := gl.New(raw)
	require.NoError(t, err)

	err = g.Build(testCtx(t), nil)
	require.ErrorContains(t, err, "cannot stop")
}
