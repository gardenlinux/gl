package artifact_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/artifact"
	"github.com/gardenlinux/gl/internal/cas"
	"github.com/gardenlinux/gl/internal/module"
)

// testCAS builds a real localFS CAS over a temp dir (same construction as cas/localfs_test.go).
func testCAS(t *testing.T) cas.CAS {
	t.Helper()
	store := cas.NewLocalFS(module.NewRoot(nil).Base)
	err := store.Configure(map[string]any{
		"dir": filepath.Join(t.TempDir(), "cas"),
	})
	require.NoError(t, err)
	err = store.Start(context.Background())
	require.NoError(t, err)

	return store
}

// build registers the closure of targets and builds them with a fresh engine over store.
func build(ctx context.Context, t *testing.T, store cas.CAS, targets ...*fakeArtifact) error {
	t.Helper()

	origin, keys := newOrigin(t, targets...)

	engine, err := artifact.NewEngineWithStore(nil, store, origin)
	require.NoError(t, err)

	return engine.Build(ctx, keys)
}

func TestBuild_ProduceAndConsumeByName(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	producer := &fakeArtifact{
		key:     "n:producer",
		ownHash: "producer-own",
		build: func(ctx context.Context, store cas.CAS, _ artifact.BlobHashes) (artifact.Manifest, error) {
			hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte("payload")), false)
			if err != nil {
				return artifact.Manifest{}, err
			}

			return artifact.Manifest{Blobs: []artifact.Blob{{Name: "out", Hash: hash}}}, nil
		},
	}

	var consumed []byte
	consumer := &fakeArtifact{
		key:     "n:consumer",
		ownHash: "consumer-own",
		deps:    []*fakeArtifact{producer},
		build: func(ctx context.Context, store cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
			err := cas.Get(ctx, store, inputs["out"], func(r io.Reader) error {
				var inErr error
				consumed, inErr = io.ReadAll(r)

				return inErr
			})
			if err != nil {
				return artifact.Manifest{}, err
			}

			return artifact.Manifest{}, nil
		},
	}

	err := build(ctx, t, store, consumer)
	require.NoError(t, err)
	require.Equal(t, []byte("payload"), consumed)
}

func TestBuild_CacheHitSkipsBuild(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	newProducer := func(builds *int) *fakeArtifact {
		return &fakeArtifact{
			key:     "n:producer",
			ownHash: "producer-own",
			build: func(ctx context.Context, store cas.CAS, _ artifact.BlobHashes) (artifact.Manifest, error) {
				*builds++
				hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte("payload")), false)
				if err != nil {
					return artifact.Manifest{}, err
				}

				return artifact.Manifest{Blobs: []artifact.Blob{{Name: "out", Hash: hash}}}, nil
			},
		}
	}

	var firstBuilds int
	err := build(ctx, t, store, newProducer(&firstBuilds))
	require.NoError(t, err)
	require.Equal(t, 1, firstBuilds)

	var secondBuilds int
	err = build(ctx, t, store, newProducer(&secondBuilds))
	require.NoError(t, err)
	require.Zero(t, secondBuilds, "already built artifact must not be built again")
}

func TestBuild_ZeroBlobMemoized(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	newGate := func(builds *int) *fakeArtifact {
		return &fakeArtifact{
			key:     "n:gate",
			ownHash: "gate-own",
			build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
				*builds++

				return artifact.Manifest{}, nil
			},
		}
	}

	var firstBuilds int
	err := build(ctx, t, store, newGate(&firstBuilds))
	require.NoError(t, err)
	require.Equal(t, 1, firstBuilds)

	var secondBuilds int
	err = build(ctx, t, store, newGate(&secondBuilds))
	require.NoError(t, err)
	require.Zero(t, secondBuilds, "zero-output artifact must be memoized")
}

func TestBuild_FailSoft(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	buildErr := errors.New("boom")
	failing := &fakeArtifact{
		key:     "n:failing",
		ownHash: "failing-own",
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			return artifact.Manifest{}, buildErr
		},
	}
	var dependentBuilt bool
	dependent := &fakeArtifact{
		key:     "n:dependent",
		ownHash: "dependent-own",
		deps:    []*fakeArtifact{failing},
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			dependentBuilt = true

			return artifact.Manifest{}, nil
		},
	}

	var independentBuilt bool
	independent := &fakeArtifact{
		key:     "n:independent",
		ownHash: "independent-own",
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			independentBuilt = true

			return artifact.Manifest{}, nil
		},
	}

	err := build(ctx, t, store, dependent, independent)
	require.EqualError(t, err, "1 of 3 tasks failed, 1 skipped")
	require.ErrorIs(t, err, buildErr)
	require.True(t, independentBuilt, "independent artifact must still build")
	require.False(t, dependentBuilt, "dependent of a failed artifact must be skipped")
}

func TestBuild_IncludesClosureOrdersConsumer(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	var mu sync.Mutex
	var order []string
	record := func(key string) func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
		return func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			mu.Lock()
			order = append(order, key)
			mu.Unlock()

			return artifact.Manifest{}, nil
		}
	}

	// b is included by a; a is a build-dep of c. The consumer-side rule means c must build after b.
	b := &fakeArtifact{
		key:     "n:b",
		ownHash: "b-own",
		build:   record("b"),
	}
	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
		incs:    []*fakeArtifact{b},
		build:   record("a"),
	}
	c := &fakeArtifact{
		key:     "n:c",
		ownHash: "c-own",
		deps:    []*fakeArtifact{a},
		build:   record("c"),
	}

	err := build(ctx, t, store, c)
	require.NoError(t, err)

	require.Less(t, indexOf(order, "b"), indexOf(order, "c"), "b (included by a dep) must build before c")
}

func TestBuild_MutualIncludesNoDeadlock(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	// b and a mutually include each other (legal); c depends on a. Must not deadlock.
	var mu sync.Mutex
	built := make(map[string]struct{})
	record := func(key string) func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
		return func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			mu.Lock()
			built[key] = struct{}{}
			mu.Unlock()

			return artifact.Manifest{}, nil
		}
	}
	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
		build:   record("a"),
	}
	b := &fakeArtifact{
		key:     "n:b",
		ownHash: "b-own",
		build:   record("b"),
	}
	a.incs = []*fakeArtifact{b}
	b.incs = []*fakeArtifact{a}
	c := &fakeArtifact{
		key:     "n:c",
		ownHash: "c-own",
		deps:    []*fakeArtifact{a},
		build:   record("c"),
	}

	err := build(ctx, t, store, c)
	require.NoError(t, err)
	require.Contains(t, built, "a")
	require.Contains(t, built, "b")
	require.Contains(t, built, "c")
}

// Neither depends nor includes have a cycle here, only both together. Nothing may be built then.
func TestBuild_CycleThroughIncludesBuildsNothing(t *testing.T) {
	t.Parallel()

	store := testCAS(t)
	var mu sync.Mutex
	built := make(map[string]struct{})
	record := func(key string) func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
		return func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			mu.Lock()
			defer mu.Unlock()
			built[key] = struct{}{}

			return artifact.Manifest{}, nil
		}
	}
	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
		build:   record("a"),
	}
	c := &fakeArtifact{
		key:     "n:c",
		ownHash: "c-own",
		deps:    []*fakeArtifact{a},
		build:   record("c"),
	}
	b := &fakeArtifact{
		key:     "n:b",
		ownHash: "b-own",
		incs:    []*fakeArtifact{c},
		build:   record("b"),
	}
	a.deps = []*fakeArtifact{b}

	err := build(context.Background(), t, store, a)
	require.ErrorContains(t, err, "cycle")
	require.Empty(t, built)
}

func TestBuild_DuplicateBlobRejected(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
		build: func(ctx context.Context, store cas.CAS, _ artifact.BlobHashes) (artifact.Manifest, error) {
			hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte("x")), false)
			if err != nil {
				return artifact.Manifest{}, err
			}

			return artifact.Manifest{Blobs: []artifact.Blob{{Name: "dup", Hash: hash}, {Name: "dup", Hash: hash}}}, nil
		},
	}

	err := build(ctx, t, store, a)
	require.ErrorContains(t, artifact.TaskError(t, err), `duplicate blob "dup"`)
}

func TestBuild_EmptyBlobNameRejected(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
		build: func(ctx context.Context, store cas.CAS, _ artifact.BlobHashes) (artifact.Manifest, error) {
			hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte("x")), false)
			if err != nil {
				return artifact.Manifest{}, err
			}

			return artifact.Manifest{Blobs: []artifact.Blob{{Name: "", Hash: hash}}}, nil
		},
	}

	err := build(ctx, t, store, a)
	require.ErrorContains(t, artifact.TaskError(t, err), "missing blob name")
}

// siblingProducer builds an artifact that emits one blob per name (content = name).
func siblingProducer(key string, names []string) *fakeArtifact {
	return &fakeArtifact{
		key:     key,
		ownHash: key + "-own",
		build: func(ctx context.Context, store cas.CAS, _ artifact.BlobHashes) (artifact.Manifest, error) {
			blobs := make([]artifact.Blob, 0, len(names))
			for _, name := range names {
				hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte(name)), false)
				if err != nil {
					return artifact.Manifest{}, err
				}
				blobs = append(blobs, artifact.Blob{Name: name, Hash: hash})
			}

			return artifact.Manifest{
				Blobs: blobs,
			}, nil
		},
	}
}

// capturingConsumer depends on producer and records the BlobHashes it is handed.
func capturingConsumer(producer *fakeArtifact, got *artifact.BlobHashes) *fakeArtifact {
	return &fakeArtifact{
		key:     "n:consumer",
		ownHash: "consumer-own",
		deps:    []*fakeArtifact{producer},
		build: func(_ context.Context, _ cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
			*got = inputs

			return artifact.Manifest{}, nil
		},
	}
}

func TestBuild_DeliversAllSourceBlobs(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	producer := siblingProducer("n:producer", []string{"a", "b", "c"})
	var got artifact.BlobHashes
	consumer := capturingConsumer(producer, &got)

	err := build(ctx, t, store, consumer)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c"}, keys(got), "depending on a source must deliver every blob it produced")
}

func TestBuild_DeliversAllSourceBlobsOnCacheHit(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	// First run builds the producer, populating its manifest in the store.
	producer := siblingProducer("n:producer", []string{"a", "b", "c"})
	err := build(ctx, t, store, producer)
	require.NoError(t, err)

	// Second run: producer is a cache hit (fresh objects), so its blobs come from the reloaded manifest.
	hitProducer := siblingProducer("n:producer", []string{"a", "b", "c"})
	var got artifact.BlobHashes
	consumer := capturingConsumer(hitProducer, &got)

	err = build(ctx, t, store, consumer)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c"}, keys(got), "whole-source delivery must work when the producer is a cache hit")
}

func TestBuild_UnionsSourceBlobsAcrossSources(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	first := siblingProducer("n:first", []string{"a", "b", "c"})
	second := siblingProducer("n:second", []string{"x", "y"})

	var got artifact.BlobHashes
	consumer := &fakeArtifact{
		key:     "n:consumer",
		ownHash: "consumer-own",
		deps:    []*fakeArtifact{first, second},
		build: func(_ context.Context, _ cas.CAS, inputs artifact.BlobHashes) (artifact.Manifest, error) {
			got = inputs

			return artifact.Manifest{}, nil
		},
	}

	err := build(ctx, t, store, consumer)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b", "c", "x", "y"}, keys(got), "every depended source's full blob set must be delivered")
}

func TestBuild_ConflictingPrerequisiteBlobRejected(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	// Two prerequisites emit the same blob name with different content — resolveInputs must reject it.
	emitShared := func(key, content string) *fakeArtifact {
		return &fakeArtifact{
			key:     key,
			ownHash: key + "-own",
			build: func(ctx context.Context, store cas.CAS, _ artifact.BlobHashes) (artifact.Manifest, error) {
				hash, err := cas.PutFrom(ctx, store, bytes.NewReader([]byte(content)), false)
				if err != nil {
					return artifact.Manifest{}, err
				}

				return artifact.Manifest{Blobs: []artifact.Blob{{Name: "shared", Hash: hash}}}, nil
			},
		}
	}
	first := emitShared("n:first", "one")
	second := emitShared("n:second", "two")
	consumer := &fakeArtifact{
		key:     "n:consumer",
		ownHash: "consumer-own",
		deps:    []*fakeArtifact{first, second},
	}

	err := build(ctx, t, store, consumer)
	require.ErrorContains(t, artifact.TaskError(t, err), `blob "shared" has different hashes across prerequisites`)
}

func keys(m artifact.BlobHashes) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}

	return names
}

func oneTargetBuild(ctx context.Context, t *testing.T, store cas.CAS, target *fakeArtifact) error {
	t.Helper()

	origin, keys := newOrigin(t, target)

	engine, err := artifact.NewEngineWithStore(nil, store, origin)
	require.NoError(t, err)

	return engine.BuildOne(ctx, keys[0], false)
}

func TestBuildOne_FailsWhenDependencyNotBuilt(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	var depBuilt, targetBuilt bool
	dep := &fakeArtifact{
		key:     "n:dep",
		ownHash: "dep-own",
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			depBuilt = true

			return artifact.Manifest{}, nil
		},
	}
	target := &fakeArtifact{
		key:     "n:target",
		ownHash: "target-own",
		deps:    []*fakeArtifact{dep},
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			targetBuilt = true

			return artifact.Manifest{}, nil
		},
	}

	err := oneTargetBuild(ctx, t, store, target)
	require.EqualError(t, artifact.TaskError(t, err), `dependency "n:dep" not built`)
	require.False(t, depBuilt, "dumb engine must not build a dependency")
	require.False(t, targetBuilt, "target must not build once a dependency is missing")
}

func TestBuildOne_BuildsTargetWhenDependencyPresent(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	newTarget := func(targetBuilt *bool) *fakeArtifact {
		dep := &fakeArtifact{
			key:     "n:dep",
			ownHash: "dep-own",
		}

		return &fakeArtifact{
			key:     "n:target",
			ownHash: "target-own",
			deps:    []*fakeArtifact{dep},
			build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
				*targetBuilt = true

				return artifact.Manifest{}, nil
			},
		}
	}

	// Pre-build the whole graph with a normal engine so dep's ref is present.
	var ignored bool
	require.NoError(t, build(ctx, t, store, newTarget(&ignored)))

	// Now a dumb build finds dep present and builds only the target.
	var targetBuilt bool
	err := oneTargetBuild(ctx, t, store, newTarget(&targetBuilt))
	require.NoError(t, err)
}

func TestBuildOne_LoneTargetBuilds(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	var built bool
	target := &fakeArtifact{
		key:     "n:target",
		ownHash: "target-own",
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			built = true

			return artifact.Manifest{}, nil
		},
	}

	err := oneTargetBuild(ctx, t, store, target)
	require.NoError(t, err)
	require.True(t, built, "a lone target with no dependencies must build under dumb mode")
}

func TestBuildOne_ForceRebuildsCachedTarget(t *testing.T) {
	t.Parallel()
	store := testCAS(t)
	ctx := context.Background()

	var builds int
	target := &fakeArtifact{
		key:     "n:target",
		ownHash: "target-own",
		build: func(context.Context, cas.CAS, artifact.BlobHashes) (artifact.Manifest, error) {
			builds++

			return artifact.Manifest{}, nil
		},
	}
	origin, keys := newOrigin(t, target)

	engine, err := artifact.NewEngineWithStore(nil, store, origin)
	require.NoError(t, err)

	require.NoError(t, engine.BuildOne(ctx, keys[0], false))
	require.Equal(t, 1, builds)

	// Without force, the cached target is skipped.
	require.NoError(t, engine.BuildOne(ctx, keys[0], false))
	require.Equal(t, 1, builds, "already built target must be skipped without force")

	// With force, the cached target is rebuilt.
	require.NoError(t, engine.BuildOne(ctx, keys[0], true))
	require.Equal(t, 2, builds, "force must rebuild the target even when already built")
}

func indexOf(order []string, key string) int {
	for i, k := range order {
		if k == key {
			return i
		}
	}

	return -1
}

// failCAS wraps a real CAS and forces one method to fail, for exercising the engine's store-error paths.
type failCAS struct {
	cas.CAS

	setRefErr error
	getRefErr error
	putErr    error
	getErr    error
}

func (f *failCAS) SetRef(ctx context.Context, ref, hash string, pinned bool) error {
	if f.setRefErr != nil {
		return f.setRefErr
	}

	return f.CAS.SetRef(ctx, ref, hash, pinned)
}

func (f *failCAS) GetRef(ctx context.Context, ref string) (string, error) {
	if f.getRefErr != nil {
		return "", f.getRefErr
	}

	return f.CAS.GetRef(ctx, ref)
}

func (f *failCAS) Get(ctx context.Context, hash string) (io.ReadCloser, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}

	return f.CAS.Get(ctx, hash)
}

func (f *failCAS) Put(ctx context.Context, pinned bool) (cas.PutWriter, error) {
	if f.putErr != nil {
		return nil, f.putErr
	}

	return f.CAS.Put(ctx, pinned)
}

func TestBuild_SetRefError(t *testing.T) {
	t.Parallel()
	store := &failCAS{
		CAS:       testCAS(t),
		setRefErr: errors.New("boom"),
	}

	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
	}
	err := build(context.Background(), t, store, a)
	require.ErrorContains(t, artifact.TaskError(t, err), "cannot set manifest ref")
}

func TestBuild_StoreManifestError(t *testing.T) {
	t.Parallel()
	store := &failCAS{
		CAS:    testCAS(t),
		putErr: errors.New("boom"),
	}

	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
	}
	err := build(context.Background(), t, store, a)
	require.ErrorContains(t, artifact.TaskError(t, err), "cannot put manifest")
}

func TestBuild_LoadManifestError(t *testing.T) {
	t.Parallel()
	backing := testCAS(t)
	ctx := context.Background()

	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
	}
	// First build populates the ref, so the second build takes the cache-hit path.
	err := build(ctx, t, backing, a)
	require.NoError(t, err)

	store := &failCAS{
		CAS:       backing,
		getRefErr: errors.New("boom"),
	}
	err = build(ctx, t, store, a)
	require.ErrorContains(t, artifact.TaskError(t, err), "cannot get manifest ref")
}

func TestBuild_GetManifestError(t *testing.T) {
	t.Parallel()
	backing := testCAS(t)
	ctx := context.Background()

	a := &fakeArtifact{
		key:     "n:a",
		ownHash: "a-own",
	}
	// First build populates the ref, so the second build takes the cache-hit path.
	err := build(ctx, t, backing, a)
	require.NoError(t, err)

	// Ref present, but reading the manifest blob fails.
	store := &failCAS{
		CAS:    backing,
		getErr: errors.New("boom"),
	}
	err = build(ctx, t, store, a)
	require.ErrorContains(t, artifact.TaskError(t, err), "cannot get manifest: ")
}

func TestBuild_GraphError(t *testing.T) {
	t.Parallel()

	// The origin owns the "n:" prefix so resolution and provisioning pass, but it has no node for the key, so building the graph fails.
	engine, err := artifact.NewEngineWithStore(nil, testCAS(t), newMapOrigin(map[string]artifact.Artifact{}, nil))
	require.NoError(t, err)

	err = engine.Build(context.Background(), []string{"n:missing"})
	require.ErrorContains(t, err, "cannot build artifact graph")
}

func TestBuild_UnknownOriginError(t *testing.T) {
	t.Parallel()

	engine, err := artifact.NewEngineWithStore(nil, testCAS(t))
	require.NoError(t, err)

	// No origin owns the key, so resolving it during the graph-build walk fails.
	err = engine.Build(context.Background(), []string{"n:missing"})
	require.ErrorContains(t, err, `cannot determine origin for "n:missing"`)
	require.ErrorContains(t, err, "no artifact origin")
}

func TestBuild_ResolverStartError(t *testing.T) {
	t.Parallel()

	startErr := errors.New("boom")
	origin := newMapOrigin(map[string]artifact.Artifact{}, func(context.Context) error {
		return startErr
	})

	engine, err := artifact.NewEngineWithStore(nil, testCAS(t), origin)
	require.NoError(t, err)

	err = engine.Build(context.Background(), []string{"n:x"})
	require.ErrorContains(t, err, "cannot start")
	require.ErrorIs(t, err, startErr)
}
