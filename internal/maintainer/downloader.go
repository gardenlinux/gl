package maintainer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/log"
)

const (
	maxAttempts          = 5
	maxParallelDownloads = 12
	numFilesPerReport    = 100
)

type downloader struct {
	store        cas.CAS
	client       *http.Client
	retryDelay   time.Duration
	stallTimeout time.Duration
}

func newDownloader(store cas.CAS) *downloader {
	return &downloader{
		store: store,
		client: &http.Client{
			Transport: &http.Transport{
				DisableCompression:  true,
				ForceAttemptHTTP2:   true,
				MaxIdleConnsPerHost: maxParallelDownloads,
			},
		},
		retryDelay:   time.Second * 2,
		stallTimeout: time.Minute,
	}
}

func (d *downloader) downloadAll(ctx context.Context, urls map[string][]string) error {
	var missing []string
	for _, hash := range slices.Sorted(maps.Keys(urls)) {
		present, err := d.store.Has(ctx, hash)
		if err != nil {
			return fmt.Errorf("cannot look up %q: %w", hash, err)
		}
		if !present {
			missing = append(missing, hash)
		}
	}
	missingLen := len(missing)
	if missingLen == 0 {
		log.Info(ctx, "Nothing to download", "files", len(urls))

		return nil
	}

	log.Info(ctx, "Downloading", "files", missingLen, "present", len(urls)-missingLen)
	start := time.Now()
	var numFiles int
	var size int64
	err := concurrency.RunGraphLimitedSync(context.WithoutCancel(ctx), missing, noDependencies, func(_ context.Context, hash string) (concurrency.ResultSyncFunc, error) {
		n, inErr := d.download(ctx, hash, urls[hash], true)
		if ctx.Err() != nil {
			return nil, nil
		}
		if inErr != nil {
			return nil, inErr
		}

		return func() error {
			numFiles++
			size += n
			if numFiles%numFilesPerReport == 0 {
				log.Info(ctx, "Downloading", "done", numFiles, "files", missingLen, "MB", size/1_000_000)
			}

			return nil
		}, nil
	}, concurrency.FailureModeContinue, maxParallelDownloads)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("cannot download files: %w", err)
	}
	log.Info(ctx, "Downloaded", "files", numFiles, "MB", size/1_000_000, "elapsed", time.Since(start))

	return nil
}

func noDependencies(string) ([]string, error) {
	return nil, nil
}

func (d *downloader) download(ctx context.Context, hash string, urls []string, pinned bool) (int64, error) {
	present, err := d.store.Has(ctx, hash)
	if err != nil {
		return 0, fmt.Errorf("cannot look up %q: %w", hash, err)
	}
	if present {
		return 0, nil
	}

	var n int64
	err = d.readFirst(ctx, urls, func(r io.Reader) error {
		_, inErr := cas.Put(ctx, d.store, pinned, func(w io.Writer) error {
			h := sha256.New()
			var inInErr error
			n, inInErr = io.Copy(io.MultiWriter(w, h), r)
			if inInErr != nil {
				return fmt.Errorf("cannot copy file: %w", inInErr)
			}

			actualHash := hex.EncodeToString(h.Sum(nil))
			if actualHash != hash {
				return &permanentError{
					reason: fmt.Sprintf("invalid hash: expected %s, got %s", hash, actualHash),
				}
			}

			return nil
		})

		return inErr
	})
	if err != nil {
		return 0, err
	}

	return n, nil
}

func (d *downloader) get(ctx context.Context, url string) ([]byte, error) {
	var content []byte
	err := d.readFirst(ctx, []string{url}, func(r io.Reader) error {
		var inErr error
		content, inErr = io.ReadAll(r)

		return inErr
	})
	if err != nil {
		return nil, err
	}

	return content, nil
}

func (d *downloader) readFirst(ctx context.Context, urls []string, read func(io.Reader) error) error {
	if len(urls) == 0 {
		return errors.New("missing urls")
	}

	errs := make([]error, len(urls))
	for attempt := range maxAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()

			case <-time.After(d.retryDelay * time.Duration(attempt)):
			}
		}

		var retry bool
		for i, url := range urls {
			_, permanent := errors.AsType[*permanentError](errs[i])
			if permanent {
				continue
			}

			err := d.readURL(ctx, url, read)
			if err == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Debug(ctx, "Download failed", "url", url, "attempt", attempt+1, "cause", err.Error())
			errs[i] = fmt.Errorf("cannot download %q: %w", url, err)

			_, permanent = errors.AsType[*permanentError](err)
			retry = retry || !permanent
		}
		if !retry {
			break
		}
	}

	return errors.Join(errs...)
}

type progressReader struct {
	r        io.Reader
	progress func()
}

func (p *progressReader) Read(data []byte) (int, error) {
	n, err := p.r.Read(data)
	p.progress()

	return n, err
}

func (d *downloader) readURL(ctx context.Context, url string, read func(io.Reader) error) error {
	reqCtx, reqCancel := context.WithCancelCause(ctx)
	defer reqCancel(nil)
	stallTimer := time.AfterFunc(d.stallTimeout, func() {
		reqCancel(fmt.Errorf("no data for %s", d.stallTimeout))
	})
	defer stallTimer.Stop()

	err := func() error {
		req, inErr := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
		if inErr != nil {
			return fmt.Errorf("cannot create request: %w", inErr)
		}

		var resp *http.Response
		resp, inErr = d.client.Do(req)
		if inErr != nil {
			return inErr
		}
		defer func() {
			_ = resp.Body.Close()
		}()

		switch resp.StatusCode {
		case http.StatusOK:
			return read(&progressReader{
				r: resp.Body,
				progress: func() {
					stallTimer.Reset(d.stallTimeout)
				},
			})

		case http.StatusNotFound, http.StatusGone:
			return &permanentError{
				reason: resp.Status,
			}

		default:
			return errors.New(resp.Status)
		}
	}()
	if err != nil && reqCtx.Err() != nil {
		return context.Cause(reqCtx)
	}

	return err
}

type permanentError struct {
	reason string
}

func (e *permanentError) Error() string {
	return e.reason
}
