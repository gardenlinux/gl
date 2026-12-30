package cas

import (
	"context"
	"fmt"
	"io"

	"github.com/gardenlinux/gl/internal/linux"
	"github.com/gardenlinux/gl/internal/module"
)

// Category is the module framework registry for CAS implementations.
//
//nolint:gochecknoglobals // Required for automatic registration.
var Category = module.NewCategory[CAS]("backend")

// NotPresentError is returned when the requested blob or ref is not stored.
type NotPresentError struct{}

func (*NotPresentError) Error() string {
	return "not present"
}

// CAS is a content-addressable store with blobs indexed by SHA256 and a ref to SHA256 map.
type CAS interface {
	module.Module

	Dir() string

	Has(ctx context.Context, hash string) (bool, error)
	Get(ctx context.Context, hash string) (io.ReadCloser, error)
	Put(ctx context.Context, pinned bool) (PutWriter, error)

	HasRef(ctx context.Context, ref string) (bool, error)
	GetRef(ctx context.Context, ref string) (string, error)
	SetRef(ctx context.Context, ref, hash string, pinned bool) error

	Clean(ctx context.Context) error
}

// PutWriter is the streaming sink returned by CAS.Put. Hash finalizes. Release abandons unless Hash already finalized.
type PutWriter interface {
	io.Writer

	Hash() (string, error)
	Release() error
}

// LocalFS is an optional CAS capability that exposes blobs at host filesystem paths.
type LocalFS interface {
	Path(hash string) string
}

// Get retrieves the blob identified by hash from store and passes a reader to read. The reader is closed when read returns.
func Get(ctx context.Context, store CAS, hash string, read func(io.Reader) error) error {
	r, err := store.Get(ctx, hash)
	if err != nil {
		return err
	}
	defer func() {
		_ = r.Close()
	}()

	err = read(r)
	if err != nil {
		return err
	}

	err = r.Close()
	if err != nil {
		return fmt.Errorf("cannot close blob: %w", err)
	}

	return nil
}

// GetInto retrieves the blob identified by hash from store and copies it into w.
func GetInto(ctx context.Context, store CAS, hash string, w io.Writer) error {
	return Get(ctx, store, hash, func(r io.Reader) error {
		_, inErr := io.Copy(linux.HideAppendFile(w), r)
		if inErr != nil {
			return fmt.Errorf("cannot copy blob: %w", inErr)
		}

		return nil
	})
}

// Put stores the blob produced by write writing into the supplied writer. The blob is finalized and pinned only when write returns nil.
func Put(ctx context.Context, store CAS, pinned bool, write func(io.Writer) error) (string, error) {
	pw, err := store.Put(ctx, pinned)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = pw.Release()
	}()

	err = write(linux.HideAppendFile(pw))
	if err != nil {
		return "", err
	}

	return pw.Hash()
}

// PutFrom stores the blob obtained by reading r to completion.
func PutFrom(ctx context.Context, store CAS, r io.Reader, pinned bool) (string, error) {
	return Put(ctx, store, pinned, func(w io.Writer) error {
		_, inErr := io.Copy(w, r)
		if inErr != nil {
			return fmt.Errorf("cannot copy blob: %w", inErr)
		}

		return nil
	})
}

func validateHash(s string) error {
	if len(s) != 64 {
		return fmt.Errorf("hash must be 64 chars, got %d", len(s))
	}

	for i, c := range s {
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !ok {
			return fmt.Errorf("hash[%d]: non-hex character %q", i, c)
		}
	}

	return nil
}
