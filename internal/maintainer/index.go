package maintainer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"runtime"
	"strings"

	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/cmd"
	"github.com/gardenlinux/gl/internal/concurrency"
)

type toolIndex struct {
	name  string
	tools []tool
	hash  string
}

type deb struct {
	control string
	size    int64
}

func readDebs(ctx context.Context, store cas.CAS, hashes []string) (map[string]deb, error) {
	debs := make(map[string]deb, len(hashes))
	err := concurrency.RunGraphLimitedSync(ctx, hashes, noDependencies, func(ctx context.Context, hash string) (concurrency.ResultSyncFunc, error) {
		d, inErr := readDeb(ctx, store, hash)
		if inErr != nil {
			return nil, fmt.Errorf("cannot read package %q: %w", hash, inErr)
		}

		return func() error {
			debs[hash] = d

			return nil
		}, nil
	}, concurrency.FailureModeStop, runtime.NumCPU())
	if err != nil {
		return nil, fmt.Errorf("cannot read packages: %w", err)
	}

	return debs, nil
}

func readDeb(ctx context.Context, store cas.CAS, hash string) (deb, error) {
	var size int64
	err := cas.Get(ctx, store, hash, func(r io.Reader) error {
		var inErr error
		seeker, ok := r.(io.Seeker)
		if ok {
			size, inErr = seeker.Seek(0, io.SeekEnd)
		} else {
			size, inErr = io.Copy(io.Discard, r)
		}

		return inErr
	})
	if err != nil {
		return deb{}, fmt.Errorf("cannot get size: %w", err)
	}

	var control bytes.Buffer
	err = cas.Get(ctx, store, hash, func(r io.Reader) error {
		return cmd.Exec(ctx, nil, &cmd.Opts{
			Stdin:  r,
			Stdout: &control,
		}, "dpkg-deb", "--field", "-")
	})
	if err != nil {
		return deb{}, fmt.Errorf("cannot get control file: %w", err)
	}

	return deb{
		control: control.String(),
		size:    size,
	}, nil
}

func (i toolIndex) store(ctx context.Context, store cas.CAS, debs map[string]deb) error {
	text, err := i.format(debs)
	if err != nil {
		return err
	}

	h := sha256.Sum256([]byte(text))
	hash := hex.EncodeToString(h[:])
	if hash != i.hash {
		return fmt.Errorf("invalid hash: expected %s, got %s", i.hash, hash)
	}

	var present bool
	present, err = store.Has(ctx, hash)
	if err != nil {
		return fmt.Errorf("cannot look up index: %w", err)
	}
	if present {
		return nil
	}

	_, err = cas.PutFrom(ctx, store, strings.NewReader(text), true)
	if err != nil {
		return fmt.Errorf("cannot put index: %w", err)
	}

	return nil
}

func (i toolIndex) format(debs map[string]deb) (string, error) {
	stanzas := make([]string, 0, len(i.tools))
	for _, t := range i.tools {
		file := t.Files[0]
		if len(file.URLs) == 0 {
			return "", fmt.Errorf("invalid tool %q: missing urls", t.Name)
		}

		_, path, ok := strings.Cut(file.URLs[0], "/pool/")
		if !ok {
			return "", fmt.Errorf("invalid tool %q: no pool directory in %q", t.Name, file.URLs[0])
		}

		d := debs[file.SHA256]
		stanzas = append(stanzas, fmt.Sprintf("%sFilename: pool/%s\nSize: %d\nSHA256: %s\n", d.control, path, d.size, file.SHA256))
	}

	return strings.Join(stanzas, "\n"), nil
}
