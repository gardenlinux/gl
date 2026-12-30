package maintainer //nolint:testpackage // The tests reach into unexported state.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/log"
)

func newTestDownloader(t *testing.T) *downloader {
	t.Helper()
	d := newDownloader(newStore(t))
	d.retryDelay = time.Millisecond

	return d
}

func TestDownload_FallsBackToTheNextURL(t *testing.T) {
	t.Parallel()
	server := newFakeServer(t)
	d := newTestDownloader(t)
	urls := []string{server.url + "/gone", server.add("/wrong", "wrong"), server.add("/right", "right")}
	n, err := d.download(testCtx(t), sha256Of("right"), urls, true)
	require.NoError(t, err)
	require.EqualValues(t, 5, n)
	requirePinned(t, d.store, sha256Of("right"))
	requireAbsent(t, d.store, sha256Of("wrong"))
	require.Equal(t, []string{"/gone", "/wrong", "/right"}, server.popRequests())

	n, err = d.download(testCtx(t), sha256Of("right"), urls, true)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Empty(t, server.popRequests())
}

func TestDownload_RetriesOnlyWhatMayWorkLater(t *testing.T) {
	t.Parallel()
	server := newFakeServer(t)
	d := newTestDownloader(t)
	server.refusals["/busy"] = 2
	_, err := d.download(testCtx(t), sha256Of("x"), []string{server.url + "/gone", server.add("/busy", "x")}, true)
	require.NoError(t, err)
	require.Equal(t, []string{"/gone", "/busy", "/busy", "/busy"}, server.popRequests())
}

func TestDownload_GivesUp(t *testing.T) {
	t.Parallel()
	server := newFakeServer(t)
	d := newTestDownloader(t)
	server.refusals["/busy"] = 1000
	_, err := d.download(testCtx(t), sha256Of("x"), []string{server.url + "/busy", server.add("/wrong", "wrong"), server.url + "/gone"}, true)
	require.ErrorContains(t, err, `/busy": 503 Service Unavailable`)
	require.ErrorContains(t, err, `/wrong": invalid hash: expected `+sha256Of("x")+", got "+sha256Of("wrong"))
	require.ErrorContains(t, err, `/gone": 404 Not Found`)
	require.Len(t, server.popRequests(), maxAttempts+2)

	_, err = d.download(testCtx(t), sha256Of("x"), nil, true)
	require.ErrorContains(t, err, "missing urls")
	_, err = d.download(testCtx(t), "no hash", nil, true)
	require.ErrorContains(t, err, "cannot look up")
	_, err = d.get(testCtx(t), "::")
	require.ErrorContains(t, err, "cannot create request")
}

func TestDownload_Stall(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("half of it"))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	d := newTestDownloader(t)
	d.stallTimeout = 20 * time.Millisecond
	_, err := d.get(testCtx(t), server.URL)
	require.ErrorContains(t, err, "no data for 20ms")

	d.stallTimeout = time.Minute
	ctx, cancel := context.WithTimeout(testCtx(t), 50*time.Millisecond)
	defer cancel()
	_, err = d.get(ctx, server.URL)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	d.retryDelay = time.Minute
	server.Close()
	ctx, cancel = context.WithTimeout(testCtx(t), 50*time.Millisecond)
	defer cancel()
	_, err = d.get(ctx, server.URL)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a cancel ends the wait for the next attempt")
}

func TestDownloadAll_CancelIsOneError(t *testing.T) {
	t.Parallel()
	var logged bytes.Buffer
	ctx, cancel := context.WithCancel(log.Setup(context.Background(), false, false, &logged))
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	urls := make(map[string][]string)
	for i := range 100 {
		urls[sha256Of(strconv.Itoa(i))] = []string{server.URL}
	}
	err := newTestDownloader(t).downloadAll(ctx, urls)
	require.Equal(t, context.Canceled, err)
	require.NotContains(t, logged.String(), "context canceled")
}

func TestDownload_ServerThatCompresses(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write([]byte("bytes of a .tar.gz"))
	}))
	t.Cleanup(server.Close)
	_, err := newTestDownloader(t).download(testCtx(t), sha256Of("bytes of a .tar.gz"), []string{server.URL}, false)
	require.NoError(t, err, "a downloaded archive stays compressed, whatever the server says about it")
}
