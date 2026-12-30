package artifact

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/gardenlinux/gl/internal/contenthash"
	"github.com/gardenlinux/gl/internal/graph"
)

// Graph is the set of artifacts reachable from a set of targets.
type Graph struct {
	artifacts  map[string]artifact
	identities map[string]string
	keys       []string
	keyIndices map[string]int
}

type artifact struct {
	artifact      Artifact
	ownHash       string
	depends       []string
	includes      []string
	prerequisites []string
}

// buildGraph builds all artifacts reachable from the target keys, validates them, and computes their identities and build order.
func (e *Engine) buildGraph(ctx context.Context, targets []string) (*Graph, error) {
	g := &Graph{
		artifacts: make(map[string]artifact),
	}

	_, err := graph.ReachableSet(targets, func(key string) ([]string, error) {
		origin, inErr := e.registry.origin(key)
		if inErr != nil {
			return nil, fmt.Errorf("cannot determine origin for %q: %w", key, inErr)
		}

		inErr = e.ensureStarted(ctx, e.startedResolvers, origin, origin.Resolver)
		if inErr != nil {
			return nil, inErr
		}

		var a artifact
		a.artifact, inErr = origin.Artifact(key)
		if inErr != nil {
			return nil, fmt.Errorf("cannot resolve %q: %w", key, inErr)
		}
		if a.artifact.Key() != key {
			return nil, fmt.Errorf("invalid artifact key: expected %q, got %q", key, a.artifact.Key())
		}

		a.depends = a.artifact.Depends()
		if !g.isSortedSet(a.depends) {
			return nil, fmt.Errorf("invalid artifact %q: depends not a sorted set", key)
		}

		a.includes = a.artifact.Includes()
		if !g.isSortedSet(a.includes) {
			return nil, fmt.Errorf("invalid artifact %q: includes not a sorted set", key)
		}

		a.ownHash, inErr = a.artifact.Hash()
		if inErr != nil {
			return nil, fmt.Errorf("cannot hash artifact %q: %w", key, inErr)
		}

		g.artifacts[key] = a

		return slices.Concat(a.depends, a.includes), nil
	})
	if err != nil {
		return nil, err
	}

	g.keys = slices.Sorted(maps.Keys(g.artifacts))
	g.keyIndices = make(map[string]int, len(g.keys))
	for i, key := range g.keys {
		g.keyIndices[key] = i
	}

	g.identities, err = contenthash.GraphAll(g.keys, func(k string) (string, error) {
		a := g.artifacts[k]

		return contenthash.Combine(append([]string{a.ownHash}, a.includes...)...), nil
	}, func(k string) ([]string, error) {
		return g.artifacts[k].depends, nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot hash artifacts: %w", err)
	}

	for _, key := range g.keys {
		a := g.artifacts[key]

		a.prerequisites, err = graph.ReachableSet(a.depends, func(k string) ([]string, error) {
			return g.artifacts[k].includes, nil
		})
		if err != nil {
			return nil, err
		}
		a.prerequisites = slices.DeleteFunc(a.prerequisites, func(k string) bool {
			return k == key
		})

		g.artifacts[key] = a
	}

	return g, nil
}

func (*Graph) isSortedSet(s []string) bool {
	for i, v := range s {
		if i > 0 && s[i-1] >= v {
			return false
		}
	}

	return true
}

func (g *Graph) artifact(key string) Artifact {
	return g.artifacts[key].artifact
}

func (g *Graph) identity(key string) string {
	return g.identities[key]
}

func (g *Graph) prerequisites(key string) []string {
	return g.artifacts[key].prerequisites
}
