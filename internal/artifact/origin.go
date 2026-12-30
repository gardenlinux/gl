package artifact

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gardenlinux/gl/internal/module"
)

// Origin constructs artifacts for the keys under the prefixes it owns.
type Origin interface {
	Prefixes() []string
	Resolver() module.Module
	Producer() module.Module
	Artifact(key string) (Artifact, error)
}

type registry struct {
	origins map[string]Origin
}

func newRegistry() *registry {
	return &registry{
		origins: make(map[string]Origin),
	}
}

func (r *registry) registerOrigin(origin Origin) error {
	for _, prefix := range origin.Prefixes() {
		if prefix == ":" || !strings.HasSuffix(prefix, ":") {
			return fmt.Errorf("invalid origin prefix %q", prefix)
		}

		for p := range r.origins {
			if strings.HasPrefix(prefix, p) || strings.HasPrefix(p, prefix) {
				return fmt.Errorf("origin prefix %q conflicts with %q", prefix, p)
			}
		}

		r.origins[prefix] = origin
	}

	return nil
}

func (r *registry) origin(key string) (Origin, error) {
	for prefix, origin := range r.origins {
		if strings.HasPrefix(key, prefix) {
			return origin, nil
		}
	}

	return nil, errors.New("no artifact origin")
}
