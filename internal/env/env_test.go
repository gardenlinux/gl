package env_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/env"
)

const reexecKey = "GLENV_TEST_REEXEC_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(reexecKey) == "1" {
		os.Exit(runReexecChild())
	}
	m.Run()
}

func TestClean(t *testing.T) {
	const prefix = "GLENVCLEANTEST_"

	tests := []struct {
		name    string
		set     map[string]string
		prefix  string
		removed []string
		kept    []string
	}{
		{
			name:    "unsets every variable matching the prefix",
			set:     map[string]string{prefix + "A": "1", prefix + "B": "2"},
			prefix:  prefix,
			removed: []string{prefix + "A", prefix + "B"},
		},
		{
			name:    "keeps variables that do not match the prefix",
			set:     map[string]string{prefix + "A": "1", "GLENVKEEP_A": "keep"},
			prefix:  prefix,
			removed: []string{prefix + "A"},
			kept:    []string{"GLENVKEEP_A"},
		},
		{
			name:    "matches on prefix rather than exact name",
			set:     map[string]string{prefix + "X": "1", prefix + "XRAY": "2"},
			prefix:  prefix + "X",
			removed: []string{prefix + "X", prefix + "XRAY"},
		},
		{
			name:   "does nothing when no variable matches",
			set:    map[string]string{"GLENVKEEP_A": "keep"},
			prefix: prefix,
			kept:   []string{"GLENVKEEP_A"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.set {
				t.Setenv(k, v)
			}

			env.Clean(tt.prefix)

			for _, k := range tt.removed {
				_, ok := os.LookupEnv(k)
				require.Falsef(t, ok, "expected %q to be unset", k)
			}
			for _, k := range tt.kept {
				v, ok := os.LookupEnv(k)
				require.Truef(t, ok, "expected %q to remain set", k)
				require.Equalf(t, tt.set[k], v, "expected %q to keep its value", k)
			}
		})
	}
}

// TestCleanToleratesMalformedEntry re-execs the test binary with a '='-less
// environ entry, which os.Setenv cannot produce in-process, to exercise Clean's
// skip of an unparseable entry.
func TestCleanToleratesMalformedEntry(t *testing.T) {
	t.Parallel()

	childEnv := []string{
		reexecKey + "=1",
		"GLENVMATCH_A=1",
		"GLKEEP=1",
		"BARE",
		"PATH=" + os.Getenv("PATH"),
	}
	gocoverdir := os.Getenv("GOCOVERDIR")
	if gocoverdir != "" {
		childEnv = append(childEnv, "GOCOVERDIR="+gocoverdir)
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // re-exec of this test binary; os.Args[0] is not attacker-controlled
	cmd.Env = childEnv

	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "re-exec child failed: %s", out)
}

func runReexecChild() int {
	var malformed bool
	for _, envVar := range os.Environ() {
		if !strings.Contains(envVar, "=") {
			malformed = true
		}
	}
	if !malformed {
		_, _ = os.Stderr.WriteString("setup invalid: no malformed environ entry present\n")

		return 2
	}

	env.Clean("GLENVMATCH_")

	if _, ok := os.LookupEnv("GLENVMATCH_A"); ok {
		_, _ = os.Stderr.WriteString("GLENVMATCH_A was not unset\n")

		return 1
	}
	if _, ok := os.LookupEnv("GLKEEP"); !ok {
		_, _ = os.Stderr.WriteString("GLKEEP was unexpectedly unset\n")

		return 1
	}

	return 0
}
