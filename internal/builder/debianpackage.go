package builder

import (
	"context"
	"fmt"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/contenthash"
)

type debianPackage struct {
	builder        *Builder
	name           string
	arch           string
	build          *debianPackageBuild
	siblings       []string
	runtimeDepends []string
}

func (p *debianPackage) Key() string {
	return "deb:" + p.name + ":" + p.arch
}

func (*debianPackage) Hash() (string, error) {
	return contenthash.Combine(), nil
}

func (p *debianPackage) Depends() []string {
	return []string{p.build.Key()}
}

func (p *debianPackage) Includes() []string {
	return p.siblings
}

func (p *debianPackage) Build(_ context.Context, _ cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
	debHash, deb := inputs["deb:"+p.name]
	controlHash, control := inputs["control:"+p.name]
	_, unbuiltdeb := inputs["unbuiltdeb:"+p.name]

	switch {
	case deb && control:
		return artifact.Manifest{
			Blobs: []artifact.Blob{
				{
					Name: "deb:" + p.name,
					Hash: debHash,
				},
				{
					Name: "control:" + p.name,
					Hash: controlHash,
				},
			},
		}, nil

	case unbuiltdeb:
		return artifact.Manifest{}, nil

	default:
		return artifact.Manifest{}, fmt.Errorf("invalid input: %q is neither built nor marked unbuilt by %q", p.name, p.build.name)
	}
}
