package artifact

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegistry_DispatchesByPrefix(t *testing.T) {
	t.Parallel()

	pkg := &fakeOrigin{prefixes: []string{"pkg:"}}
	aws := &fakeOrigin{prefixes: []string{"aws:prod:", "aws:staging:"}}

	r := newRegistry()
	require.NoError(t, r.registerOrigin(pkg))
	require.NoError(t, r.registerOrigin(aws))

	for key, want := range map[string]*fakeOrigin{
		"pkg:glibc:arm64":    pkg,
		"aws:prod:bucket":    aws,
		"aws:staging:bucket": aws,
	} {
		origin, err := r.origin(key)
		require.NoError(t, err)
		require.Same(t, want, origin, "key %q routed to wrong origin", key)
	}
}

func TestRegistry_UnknownPrefix(t *testing.T) {
	t.Parallel()

	r := newRegistry()
	require.NoError(t, r.registerOrigin(&fakeOrigin{prefixes: []string{"pkg:"}}))

	_, err := r.origin("rootfs:base:arm64")
	require.ErrorContains(t, err, "no artifact origin")
}

func TestRegistry_InvalidPrefix(t *testing.T) {
	t.Parallel()

	for _, prefix := range []string{"pkg", ":", ""} {
		r := newRegistry()
		err := r.registerOrigin(&fakeOrigin{prefixes: []string{prefix}})
		require.ErrorContains(t, err, "invalid origin prefix")
	}
}

func TestRegistry_ConflictingPrefix(t *testing.T) {
	t.Parallel()

	// aws: is a prefix of aws:prod: — ambiguous, must be rejected either way round.
	broad := &fakeOrigin{prefixes: []string{"aws:"}}
	narrow := &fakeOrigin{prefixes: []string{"aws:prod:"}}

	r := newRegistry()
	require.NoError(t, r.registerOrigin(narrow))
	err := r.registerOrigin(broad)
	require.ErrorContains(t, err, "conflicts")

	r = newRegistry()
	require.NoError(t, r.registerOrigin(broad))
	err = r.registerOrigin(narrow)
	require.ErrorContains(t, err, "conflicts")
}

func TestRegistry_ExactDuplicatePrefix(t *testing.T) {
	t.Parallel()

	r := newRegistry()
	require.NoError(t, r.registerOrigin(&fakeOrigin{prefixes: []string{"pkg:"}}))
	err := r.registerOrigin(&fakeOrigin{prefixes: []string{"pkg:"}})
	require.ErrorContains(t, err, "conflicts")
}

func TestRegistry_SiblingPrefixesNoConflict(t *testing.T) {
	t.Parallel()

	// aws: is NOT a prefix of awsx: (the trailing colon prevents a false match).
	r := newRegistry()
	require.NoError(t, r.registerOrigin(&fakeOrigin{prefixes: []string{"aws:"}}))
	require.NoError(t, r.registerOrigin(&fakeOrigin{prefixes: []string{"awsx:"}}))
}
