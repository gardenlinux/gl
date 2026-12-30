package artifact

import (
	"context"

	"github.com/gardenlinux/gl/internal/cas"
)

// Artifact is a node in the build graph that can build itself and whose content fingerprint changes whenever it or any dependency changes.
type Artifact interface {
	Key() string
	Hash() (string, error)
	Depends() []string
	Includes() []string
	Build(ctx context.Context, store cas.CAS, inputs BlobHashes) (Manifest, error)
}

// BlobHashes maps a blob name to its hash.
type BlobHashes map[string]string

// Manifest is the set of blobs an artifact build produces.
type Manifest struct {
	Blobs []Blob
}

// Blob is a blob produced by an artifact build.
type Blob struct {
	Name string
	Hash string
}
