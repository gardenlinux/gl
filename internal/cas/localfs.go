package cas

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	hashpkg "hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/gardenlinux/gl/internal/module"
)

const localFSType = "LocalFS"

//nolint:gochecknoinits // Required for automatic registration.
func init() {
	module.RegisterImpl(Category, localFSType, NewLocalFS)
	module.RegisterConfigType((*localFS)(nil), &localFSConfig{})
}

type localFS struct {
	*module.Base

	cfg     localFSConfig
	blobDir string
	refDir  string
}

type localFSConfig struct {
	Dir string `mapstructure:"dir"`
}

// NewLocalFS creates a CAS backed by the local filesystem.
func NewLocalFS(b *module.Base) CAS {
	return &localFS{
		Base: b,
	}
}

func (b *localFS) Configure(rawCfg map[string]any) error {
	err := module.ParseConfig(rawCfg, &b.cfg)
	if err != nil {
		return err
	}

	if b.cfg.Dir == "" {
		return errors.New("missing dir")
	}

	b.cfg.Dir, err = filepath.Abs(b.cfg.Dir)
	if err != nil {
		return fmt.Errorf("cannot determine absolute path for dir: %w", err)
	}

	b.blobDir = filepath.Join(b.cfg.Dir, "blob")
	b.refDir = filepath.Join(b.cfg.Dir, "ref")

	return nil
}

func (*localFS) Configurables() []module.Configurable {
	return nil
}

func (b *localFS) Start(context.Context) error {
	err := os.MkdirAll(b.blobDir, 0o700)
	if err != nil {
		return fmt.Errorf("cannot create blob dir: %w", err)
	}

	err = os.MkdirAll(b.refDir, 0o700)
	if err != nil {
		return fmt.Errorf("cannot create ref dir: %w", err)
	}

	return nil
}

func (*localFS) Stop(context.Context) error {
	return nil
}

func (b *localFS) Dir() string {
	return b.cfg.Dir
}

func (b *localFS) Has(_ context.Context, hash string) (bool, error) {
	err := validateHash(hash)
	if err != nil {
		return false, fmt.Errorf("invalid hash: %w", err)
	}

	_, err = os.Stat(b.Path(hash))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("cannot stat blob: %w", err)
	}

	return true, nil
}

func (b *localFS) Get(_ context.Context, hash string) (io.ReadCloser, error) {
	err := validateHash(hash)
	if err != nil {
		return nil, fmt.Errorf("invalid hash: %w", err)
	}

	var f *os.File
	f, err = os.Open(b.Path(hash))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, &NotPresentError{}
		}

		return nil, fmt.Errorf("cannot open blob: %w", err)
	}

	return f, nil
}

func (b *localFS) Put(_ context.Context, pinned bool) (PutWriter, error) {
	f, err := os.CreateTemp(b.blobDir, "blob_*")
	if err != nil {
		return nil, fmt.Errorf("cannot create temporary file: %w", err)
	}

	h := sha256.New()

	return &localFSPutWriter{
		fs:      b,
		pinned:  pinned,
		tmpFile: f,
		h:       h,
		w:       io.MultiWriter(f, h),
	}, nil
}

type localFSPutWriter struct {
	fs     *localFS
	pinned bool

	tmpFile *os.File
	h       hashpkg.Hash
	w       io.Writer

	done bool
	hash string
}

func (pw *localFSPutWriter) Write(p []byte) (int, error) {
	if pw.done {
		return 0, errors.New("cannot write: already released")
	}

	return pw.w.Write(p)
}

func (pw *localFSPutWriter) Hash() (string, error) {
	if pw.done {
		if pw.hash != "" {
			return pw.hash, nil
		}

		return "", errors.New("cannot hash: already released")
	}
	pw.done = true

	digest := hex.EncodeToString(pw.h.Sum(nil))
	path := pw.fs.Path(digest)

	var success bool
	defer func() {
		if success {
			return
		}

		_ = os.Remove(pw.tmpFile.Name())
		if pw.pinned {
			_ = os.Remove(path + ".pin")
		}
	}()

	err := pw.tmpFile.Close()
	if err != nil {
		return "", fmt.Errorf("cannot close temporary file: %w", err)
	}

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return "", fmt.Errorf("cannot create shard directory: %w", err)
	}

	if pw.pinned {
		err = pw.fs.pin(path)
		if err != nil {
			return "", err
		}
	}

	err = os.Rename(pw.tmpFile.Name(), path)
	if err != nil {
		return "", fmt.Errorf("cannot rename temporary file: %w", err)
	}

	pw.hash = digest

	success = true

	return digest, nil
}

func (pw *localFSPutWriter) Release() error {
	if pw.done {
		return nil
	}
	pw.done = true

	closeErr := pw.tmpFile.Close()

	removeErr := os.Remove(pw.tmpFile.Name())
	if errors.Is(removeErr, fs.ErrNotExist) {
		removeErr = nil
	}

	if closeErr != nil {
		closeErr = fmt.Errorf("cannot close temporary file: %w", closeErr)
	}
	if removeErr != nil {
		removeErr = fmt.Errorf("cannot remove temporary file: %w", removeErr)
	}

	return errors.Join(closeErr, removeErr)
}

func (b *localFS) HasRef(_ context.Context, ref string) (bool, error) {
	err := validateHash(ref)
	if err != nil {
		return false, fmt.Errorf("invalid ref: %w", err)
	}

	_, err = os.Stat(b.refPath(ref))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}

		return false, fmt.Errorf("cannot stat ref: %w", err)
	}

	return true, nil
}

func (b *localFS) GetRef(_ context.Context, ref string) (string, error) {
	err := validateHash(ref)
	if err != nil {
		return "", fmt.Errorf("invalid ref: %w", err)
	}

	var data []byte
	data, err = os.ReadFile(b.refPath(ref))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", &NotPresentError{}
		}

		return "", fmt.Errorf("cannot read ref: %w", err)
	}

	hash := string(data)
	err = validateHash(hash)
	if err != nil {
		return "", fmt.Errorf("invalid stored hash: %w", err)
	}

	return hash, nil
}

func (b *localFS) SetRef(_ context.Context, ref, hash string, pinned bool) error {
	err := validateHash(ref)
	if err != nil {
		return fmt.Errorf("invalid ref: %w", err)
	}

	err = validateHash(hash)
	if err != nil {
		return fmt.Errorf("invalid hash: %w", err)
	}

	var t *os.File
	t, err = os.CreateTemp(b.refDir, "ref_*")
	if err != nil {
		return fmt.Errorf("cannot create temporary file: %w", err)
	}
	defer func() {
		_ = t.Close()
		_ = os.Remove(t.Name())
	}()

	_, err = t.WriteString(hash)
	if err != nil {
		return fmt.Errorf("cannot write ref: %w", err)
	}

	err = t.Close()
	if err != nil {
		return fmt.Errorf("cannot close temporary file: %w", err)
	}

	path := b.refPath(ref)

	err = os.MkdirAll(filepath.Dir(path), 0o700)
	if err != nil {
		return fmt.Errorf("cannot create shard dir: %w", err)
	}

	err = os.Rename(t.Name(), path)
	if err != nil {
		return fmt.Errorf("cannot rename temporary file: %w", err)
	}

	if pinned {
		return b.pin(path)
	}

	return nil
}

func (b *localFS) refPath(ref string) string {
	return filepath.Join(b.refDir, ref[:2], ref[2:])
}

func (b *localFS) Clean(context.Context) error {
	err := b.sweepUnpinned(b.blobDir)
	if err != nil {
		return fmt.Errorf("cannot clean blob dir: %w", err)
	}

	err = b.sweepUnpinned(b.refDir)
	if err != nil {
		return fmt.Errorf("cannot clean ref dir: %w", err)
	}

	return nil
}

func (*localFS) sweepUnpinned(path string) error {
	root, err := os.OpenRoot(path)
	if err != nil {
		return fmt.Errorf("cannot open root: %w", err)
	}
	defer func() {
		_ = root.Close()
	}()

	pinned := make(map[string]struct{})
	var candidates []string
	err = fs.WalkDir(root.FS(), ".", func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("cannot read %q: %w", p, walkErr)
		}

		if entry.IsDir() {
			return nil
		}

		c, ok := strings.CutSuffix(p, ".pin")
		if ok {
			pinned[c] = struct{}{}

			return nil
		}

		candidates = append(candidates, p)

		return nil
	})
	if err != nil {
		return fmt.Errorf("cannot walk directory: %w", err)
	}

	for _, c := range candidates {
		_, ok := pinned[c]
		if ok {
			continue
		}

		err = root.Remove(c)
		if err != nil {
			return fmt.Errorf("cannot remove entry: %w", err)
		}
	}

	err = root.Close()
	if err != nil {
		return fmt.Errorf("cannot close root: %w", err)
	}

	return nil
}

func (b *localFS) Path(hash string) string {
	return filepath.Join(b.blobDir, hash[:2], hash[2:])
}

func (*localFS) pin(path string) error {
	err := os.WriteFile(path+".pin", nil, 0o600)
	if err != nil {
		return fmt.Errorf("cannot write pin marker: %w", err)
	}

	return nil
}
