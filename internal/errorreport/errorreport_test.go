package errorreport_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/errorreport"
)

// multiError is a multierror with a message of its own.
type multiError struct {
	msg  string
	errs []error
}

func (e *multiError) Error() string {
	return e.msg
}

func (e *multiError) Unwrap() []error {
	return e.errs
}

// hidingError is a wrap whose message leaves out its cause.
type hidingError struct {
	msg string
	err error
}

func (e *hidingError) Error() string {
	return e.msg
}

func (e *hidingError) Unwrap() error {
	return e.err
}

func TestRender_Nil(t *testing.T) {
	t.Parallel()
	rendered := errorreport.Render(nil)
	require.Equal(t, &errorreport.RenderedError{}, rendered)
	require.Empty(t, rendered.Error())
	require.Empty(t, rendered.Banner())
	require.Nil(t, rendered.CriticalErrors)
}

func TestRender_Tree(t *testing.T) {
	t.Parallel()

	a := errors.New("err-a")
	b := errors.New("err-b")
	c := errors.New("err-c")
	d := errors.New("err-d")

	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "single leaf",
			err:  errors.New("boom"),
			want: "boom",
		},
		{
			name: "linear chain",
			err:  fmt.Errorf("ctx: %w", errors.New("boom")),
			want: "ctx: boom",
		},
		{
			name: "bare join stays at depth zero",
			err:  errors.Join(a, b),
			want: "err-a\nerr-b",
		},
		{
			name: "wrapped join bullets children under header with colon",
			err:  fmt.Errorf("ctx: %w", errors.Join(a, b)),
			want: "ctx:\n- err-a\n- err-b",
		},
		{
			name: "nested multilevel",
			err:  errors.Join(fmt.Errorf("x: %w", errors.Join(a, b)), c),
			want: "x:\n- err-a\n- err-b\nerr-c",
		},
		{
			name: "single-wrap chain above multi collapses to one header",
			err:  fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", errors.Join(a, b))),
			want: "outer: inner:\n- err-a\n- err-b",
		},
		{
			name: "deep nesting bullets indent two spaces per level",
			err:  errors.Join(fmt.Errorf("target: %w", errors.Join(fmt.Errorf("stage: %w", errors.Join(a, b)), c)), d),
			want: "target:\n- stage:\n  - err-a\n  - err-b\n- err-c\nerr-d",
		},
		{
			name: "join right inside a join adds no level",
			err:  fmt.Errorf("ctx: %w", errors.Join(errors.Join(a, b), c)),
			want: "ctx:\n- err-a\n- err-b\n- err-c",
		},
		{
			name: "join of one is printed inline",
			err:  fmt.Errorf("ctx: %w", errors.Join(a)),
			want: "ctx: err-a",
		},
		{
			name: "join of one keeps the list of the join inside it",
			err:  fmt.Errorf("ctx: %w", errors.Join(fmt.Errorf("x: %w", errors.Join(a, b)))),
			want: "ctx: x:\n- err-a\n- err-b",
		},
		{
			name: "joins of one at every level",
			err:  errors.Join(fmt.Errorf("ctx: %w", errors.Join(fmt.Errorf("x: %w", errors.Join(a))))),
			want: "ctx: x: err-a",
		},
		{
			name: "multierror with its own message",
			err:  &multiError{msg: "2 of 5 tasks failed", errs: []error{a, b}},
			want: "2 of 5 tasks failed",
		},
		{
			name: "wrapped multierror with its own message",
			err:  fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", &multiError{msg: "2 of 5 tasks failed", errs: []error{a, b}})),
			want: "outer: inner: 2 of 5 tasks failed",
		},
		{
			name: "multierror with its own message hides the lists inside it",
			err:  &multiError{msg: "1 of 5 tasks failed", errs: []error{fmt.Errorf("x: %w", errors.Join(a, errors.Join(b, c)))}},
			want: "1 of 5 tasks failed",
		},
		{
			name: "multierror with its own message inside a list",
			err:  fmt.Errorf("ctx: %w", errors.Join(fmt.Errorf("x: %w", &multiError{msg: "2 of 5 tasks failed", errs: []error{a, b}}), c)),
			want: "ctx:\n- x: 2 of 5 tasks failed\n- err-c",
		},
		{
			name: "multierror with its own message inside a join of one",
			err:  fmt.Errorf("ctx: %w", errors.Join(nil, &multiError{msg: "2 of 5 tasks failed", errs: []error{a, b}})),
			want: "ctx: 2 of 5 tasks failed",
		},
		{
			name: "multierror whose only child has the same message",
			err: fmt.Errorf("ctx: %w", &multiError{msg: "1 of 5 tasks failed", errs: []error{
				&multiError{msg: "1 of 5 tasks failed", errs: []error{
					&multiError{msg: "1 of 5 tasks failed", errs: []error{a}},
				}},
			}}),
			want: "ctx: 1 of 5 tasks failed",
		},
		{
			name: "same message all the way down",
			err: fmt.Errorf("ctx: %w", &multiError{msg: "boom", errs: []error{
				&multiError{msg: "boom", errs: []error{errors.New("boom")}},
			}}),
			want: "ctx: boom",
		},
		{
			name: "several wrapped errors in one message",
			err:  fmt.Errorf("cannot copy: %w", fmt.Errorf("source: %w, target: %w", a, b)),
			want: "cannot copy: source: err-a, target: err-b",
		},
		{
			name: "nil child is ignored",
			err:  fmt.Errorf("ctx: %w", &multiError{msg: "err-a\nerr-b", errs: []error{a, nil, b}}),
			want: "ctx:\n- err-a\n- err-b",
		},
		{
			name: "multierror without children",
			err:  fmt.Errorf("ctx: %w", &multiError{msg: "nothing inside"}),
			want: "ctx: nothing inside",
		},
		{
			name: "whitespace at the end of a message is kept",
			//nolint:revive // the test is about the newline at the end
			err:  fmt.Errorf("ctx: %w", errors.New("err-a \n")),
			want: "ctx: err-a \n",
		},
		{
			name: "join followed by more text",
			err:  fmt.Errorf("ctx: %w (giving up)", errors.Join(a, b)),
			want: "ctx: err-a\nerr-b (giving up)",
		},
		{
			name: "join inside a wrap that leaves it out",
			err:  fmt.Errorf("ctx: %w", &hidingError{msg: "broken input", err: errors.Join(a, b)}),
			want: "ctx: broken input",
		},
		{
			name: "multierror with its own message in front of its children",
			err:  fmt.Errorf("ctx: %w", &multiError{msg: "2 problems: err-a\nerr-b", errs: []error{a, b}}),
			want: "ctx: 2 problems: err-a\nerr-b",
		},
		{
			name: "header that ends in a line break",
			err:  fmt.Errorf("2 problems:\n%w", errors.Join(a, b)),
			want: "2 problems:\n- err-a\n- err-b",
		},
		{
			name: "message with several lines outside of a list",
			err:  fmt.Errorf("ctx: %w", errors.New("first\nsecond")),
			want: "ctx: first\nsecond",
		},
		{
			name: "message with several lines inside a list",
			err:  fmt.Errorf("ctx: %w", errors.Join(errors.New("first\nsecond\nthird"), c)),
			want: "ctx:\n- first\n  second\n  third\n- err-c",
		},
		{
			name: "message with several lines inside a list of a list",
			err:  fmt.Errorf("ctx: %w", errors.Join(fmt.Errorf("x: %w", errors.Join(errors.New("first\nsecond"), a)), c)),
			want: "ctx:\n- x:\n  - first\n    second\n  - err-a\n- err-c",
		},
		{
			name: "header with several lines inside a list",
			err:  fmt.Errorf("ctx: %w", errors.Join(fmt.Errorf("first\nsecond: %w", errors.Join(a, b)), c)),
			want: "ctx:\n- first\n  second:\n  - err-a\n  - err-b\n- err-c",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rendered := errorreport.Render(tt.err)
			require.Equal(t, tt.want, rendered.Error())
			require.Empty(t, rendered.CriticalErrors)
			require.Empty(t, rendered.Banner())
		})
	}
}

func TestRender_Critical_Transparent(t *testing.T) {
	t.Parallel()

	boom := errors.New("boom")
	rendered := errorreport.Render(errorreport.MarkCritical(boom))
	require.Equal(t, "boom", rendered.Error())
	require.Equal(t, []error{boom}, rendered.CriticalErrors)
	require.Contains(t, rendered.Banner(), "boom")
}

func TestRender_Critical_UnwrapsMarker(t *testing.T) {
	t.Parallel()

	// The private critical marker must not leak: the caller gets back the error it marked, inspectable as usual.
	sentinel := errors.New("sentinel")
	wrapped := fmt.Errorf("context: %w", sentinel)
	rendered := errorreport.Render(errorreport.MarkCritical(wrapped))

	require.Len(t, rendered.CriticalErrors, 1)
	require.Same(t, wrapped, rendered.CriticalErrors[0])
	require.ErrorIs(t, rendered.CriticalErrors[0], sentinel)
}

func TestRender_Critical_MidChainBannerDropsOuterContext(t *testing.T) {
	t.Parallel()

	boom := errors.New("boom")
	rendered := errorreport.Render(fmt.Errorf("ctx: %w", errorreport.MarkCritical(boom)))
	require.Equal(t, "ctx: boom", rendered.Error())
	require.Equal(t, []error{boom}, rendered.CriticalErrors)
	require.Contains(t, rendered.Banner(), "boom")
	require.NotContains(t, rendered.Banner(), "ctx: boom")
}

func TestRender_Critical_MultipleDepths(t *testing.T) {
	t.Parallel()

	errA := errors.New("m-a")
	errB := errors.New("m-b")
	err := errors.Join(
		fmt.Errorf("group: %w", errorreport.MarkCritical(errA)),
		errorreport.MarkCritical(errB),
	)
	rendered := errorreport.Render(err)
	require.Equal(t, []error{errA, errB}, rendered.CriticalErrors)

	banner := rendered.Banner()
	require.Contains(t, banner, "m-a")
	require.Contains(t, banner, "m-b")
	require.Contains(t, rendered.Error(), "group: m-a")
	require.Contains(t, rendered.Error(), "m-b")
}

func TestRender_Critical_InsideOwnMessage(t *testing.T) {
	t.Parallel()

	criticals := make([]error, 0, 6)
	for i := range 6 {
		criticals = append(criticals, fmt.Errorf("critical-%d", i))
	}

	// Critical errors are found at any depth below a message that hides them, in the order of the tree.
	err := errors.Join(
		fmt.Errorf("ctx: %w", &multiError{msg: "4 of 5 tasks failed", errs: []error{
			errorreport.MarkCritical(criticals[0]),
			errors.New("harmless"),
			fmt.Errorf("join: %w", errors.Join(errorreport.MarkCritical(criticals[1]), errors.New("harmless"))),
			fmt.Errorf("nested: %w", &multiError{msg: "2 of 2 tasks failed", errs: []error{
				fmt.Errorf("x: %w", errorreport.MarkCritical(criticals[2])),
				errors.Join(errorreport.MarkCritical(criticals[3])),
			}}),
			errorreport.MarkCritical(
				fmt.Errorf("copy: source: %w, target: %w", errors.New("harmless"), errorreport.MarkCritical(criticals[4])),
			),
		}}),
		errorreport.MarkCritical(criticals[5]),
	)
	rendered := errorreport.Render(err)

	require.Equal(t, "ctx: 4 of 5 tasks failed\ncritical-5", rendered.Error())
	require.Len(t, rendered.CriticalErrors, 7)
	require.EqualError(t, rendered.CriticalErrors[4], "copy: source: harmless, target: critical-4")
	require.Equal(t, criticals, slices.Delete(rendered.CriticalErrors, 4, 5))
}

func TestRender_Critical_OwnMessageItself(t *testing.T) {
	t.Parallel()

	tasksErr := &multiError{msg: "2 of 5 tasks failed", errs: []error{errors.New("a"), errors.New("b")}}
	rendered := errorreport.Render(fmt.Errorf("ctx: %w", errorreport.MarkCritical(tasksErr)))
	require.Equal(t, "ctx: 2 of 5 tasks failed", rendered.Error())
	require.Equal(t, []error{tasksErr}, rendered.CriticalErrors)
}

func TestRender_Critical_ThroughJoinOfOne(t *testing.T) {
	t.Parallel()

	outer := errors.Join(errorreport.MarkCritical(errors.New("boom")))
	rendered := errorreport.Render(errorreport.MarkCritical(outer))
	require.Equal(t, "boom", rendered.Error())
	require.Equal(t, []error{outer, errors.New("boom")}, rendered.CriticalErrors)
}

// sample is an error, the list that Render must print for it if it's a join, and the critical errors that Render must find in it.
type sample struct {
	err       error
	header    string
	items     []sample
	criticals []error
}

// want is what Render must print for a sample. A join is a list below its header, and every other error is its own message.
func (s sample) want(depth int) string {
	var bullet string
	if depth > 0 {
		bullet = strings.Repeat("  ", depth-1) + "- "
	}
	lineBreak := "\n" + strings.Repeat("  ", depth)

	if len(s.items) == 0 {
		return bullet + strings.ReplaceAll(s.err.Error(), "\n", lineBreak)
	}

	var parts []string
	if s.header != "" {
		parts = append(parts, bullet+strings.ReplaceAll(s.header, "\n", lineBreak))
		depth++
	}
	for _, item := range s.items {
		parts = append(parts, item.want(depth))
	}

	return strings.Join(parts, "\n")
}

// buildSample builds a sample whose messages contain the given name, so that no two parts of an error read the same.
type buildSample func(name string) sample

// wrapSample puts an error into every kind of error that holds one.
func wrapSample(build buildSample) []buildSample {
	// inFront puts text in front of an error, so a join stays a join and gets a longer header.
	inFront := func(separator string) buildSample {
		return func(name string) sample {
			inner := build(name + "i")
			s := inner
			s.err = fmt.Errorf("%s:%s%w", name, separator, inner.err)
			s.header = name + ":"
			if inner.header != "" {
				s.header += separator + inner.header
			}

			return s
		}
	}
	// ownMessage gives an error a message that is not just the one of the error inside, so it's never a join.
	ownMessage := func(put func(name string, err error) error) buildSample {
		return func(name string) sample {
			inner := build(name + "i")

			return sample{
				err:       put(name, inner.err),
				criticals: inner.criticals,
			}
		}
	}

	return []buildSample{
		inFront(" "),
		inFront("\n"),
		ownMessage(func(name string, err error) error { return fmt.Errorf("%s: %w (after %s)", name, err, name) }),
		ownMessage(func(name string, err error) error { return &hidingError{msg: name, err: err} }),
		ownMessage(func(name string, err error) error { return &multiError{msg: name + " 1 of 2", errs: []error{err}} }),
		func(name string) sample {
			s := build(name + "i")
			s.err = errors.Join(s.err)

			return s
		},
		func(name string) sample {
			s := build(name + "i")
			s.criticals = append([]error{s.err}, s.criticals...)
			s.err = errorreport.MarkCritical(s.err)

			return s
		},
	}
}

// pairSamples puts two errors into every kind of error that holds several.
func pairSamples(buildLeft, buildRight buildSample) []buildSample {
	pair := func(isJoin bool, put func(name string, left, right error) error) buildSample {
		return func(name string) sample {
			left := buildLeft(name + "l")
			right := buildRight(name + "r")
			s := sample{
				err:       put(name, left.err, right.err),
				criticals: slices.Concat(left.criticals, right.criticals),
			}
			if isJoin {
				s.items = []sample{left, right}
			}

			return s
		}
	}

	return []buildSample{
		pair(true, func(_ string, left, right error) error { return errors.Join(left, right) }),
		pair(false, func(name string, left, right error) error { return fmt.Errorf("%s: %w, and %w", name, left, right) }),
		pair(false, func(name string, left, right error) error {
			return &multiError{msg: name + " 2 of 2", errs: []error{left, right}}
		}),
		pair(false, func(name string, left, right error) error {
			return &multiError{msg: fmt.Sprintf("%s:\n%v\n%v", name, left, right), errs: []error{left, right}}
		}),
	}
}

func TestRender_EverySmallError(t *testing.T) {
	t.Parallel()

	oneLine := func(name string) sample {
		return sample{err: errors.New(name)}
	}
	twoLines := func(name string) sample {
		return sample{err: errors.New(name + "\n" + name + "2")}
	}

	const numBuilds = 52224
	builds := make([]buildSample, 0, numBuilds)
	builds = append(builds, oneLine, twoLines)
	for range 2 {
		smaller := builds
		for _, left := range smaller {
			builds = append(builds, wrapSample(left)...)
			for _, right := range smaller {
				builds = append(builds, pairSamples(left, right)...)
			}
		}
	}
	for _, build := range slices.Clone(builds) {
		builds = append(builds, wrapSample(build)...)
		builds = append(builds, pairSamples(build, twoLines)...)
	}
	require.Len(t, builds, numBuilds)

	for _, build := range builds {
		s := build("e")
		rendered := errorreport.Render(s.err)
		require.Equal(t, s.want(0), rendered.Error(), "error: %q", s.err)
		require.Equal(t, s.criticals, rendered.CriticalErrors, "error: %q", s.err)
	}
}

// runTasks fails the tasks that have an error and returns the real error of RunGraph.
func runTasks(deps map[string][]string, errs map[string]error, tasks ...string) error {
	return concurrency.RunGraph(context.Background(), tasks, func(task string) ([]string, error) {
		return deps[task], nil
	}, func(_ context.Context, task string) error {
		return errs[task]
	}, concurrency.FailureModeSkipDependents)
}

func TestRender_TasksErrors(t *testing.T) {
	t.Parallel()

	canceled := fmt.Errorf("cannot download object: %w", context.Canceled)
	oneTask := map[string]error{"a": errors.New("cannot download object: unexpected EOF")}
	unfinished := map[string][]string{"group": {"amd64", "arm64"}}

	tests := []struct {
		name          string
		err           error
		want          string
		wantCriticals []string
	}{
		{
			name: "failed task with a skipped dependent",
			err: fmt.Errorf("cannot publish targets: %w", runTasks(unfinished, map[string]error{
				"amd64": errors.New("cannot publish container-amd64 to Container: unexpected EOF"),
			}, "amd64", "arm64", "group")),
			want: "cannot publish targets: 1 of 3 tasks failed, 1 skipped",
		},
		{
			name: "tasks error inside a tasks error",
			err: fmt.Errorf("cannot publish targets: %w", runTasks(nil, map[string]error{
				"rbsc": fmt.Errorf("cannot publish aws-arm64 to RBSC: %w", runTasks(nil, map[string]error{
					"raw": canceled,
					"tar": canceled,
				}, "raw", "tar")),
			}, "rbsc")),
			want: "cannot publish targets: 1 of 1 tasks failed",
		},
		{
			name: "unwrapped tasks error with the same counts inside a tasks error",
			err: fmt.Errorf("cannot publish targets: %w", runTasks(nil, map[string]error{
				"a": runTasks(nil, oneTask, "a", "b", "c", "d", "e"),
			}, "a", "b", "c", "d", "e")),
			want: "cannot publish targets: 1 of 5 tasks failed",
		},
		{
			name: "critical task",
			err: fmt.Errorf("cannot publish targets: %w", runTasks(nil, map[string]error{
				"a": errorreport.MarkCritical(errors.New("cannot put manifest for aws-amd64: SlowDown")),
			}, "a", "b", "c")),
			want:          "cannot publish targets: 1 of 3 tasks failed",
			wantCriticals: []string{"cannot put manifest for aws-amd64: SlowDown"},
		},
		{
			name: "tasks error joined with a later critical error",
			err: errors.Join(
				fmt.Errorf("cannot publish targets: %w", runTasks(nil, oneTask, "a", "b", "c")),
				errorreport.MarkCritical(errors.New("cannot maintain state: SlowDown")),
			),
			want:          "cannot publish targets: 1 of 3 tasks failed\ncannot maintain state: SlowDown",
			wantCriticals: []string{"cannot maintain state: SlowDown"},
		},
		{
			name: "start joined with a failed rollback",
			err: fmt.Errorf("cannot start: %w", errors.Join(
				runTasks(map[string][]string{"b": {"a"}}, oneTask, "a", "b", "c"),
				fmt.Errorf("cannot stop: %w", runTasks(nil, oneTask, "a", "b", "c")),
			)),
			want: "cannot start:\n- 1 of 3 tasks failed, 1 skipped\n- cannot stop: 1 of 3 tasks failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rendered := errorreport.Render(tt.err)
			require.Equal(t, tt.want, rendered.Error())

			require.Len(t, rendered.CriticalErrors, len(tt.wantCriticals))
			for i, want := range tt.wantCriticals {
				require.EqualError(t, rendered.CriticalErrors[i], want)
				require.Contains(t, rendered.Banner(), want)
			}
		})
	}
}

func TestBanner_MultipleCriticals(t *testing.T) {
	t.Parallel()

	rendered := &errorreport.RenderedError{
		CriticalErrors: []error{errors.New("first"), errors.New("second")},
	}
	banner := rendered.Banner()

	heavyDivider := strings.Repeat("=", 80)
	lightDivider := strings.Repeat("-", 80)

	// Errors render verbatim, separated by a light divider, framed by heavy dividers.
	require.Contains(t, banner, "\n"+heavyDivider+"\nfirst\n"+lightDivider+"\nsecond\n"+heavyDivider)
	require.True(t, strings.HasSuffix(banner, "\n"+heavyDivider))
	require.NotContains(t, banner, "  - ")
}

func TestBanner_SingleCritical(t *testing.T) {
	t.Parallel()

	rendered := &errorreport.RenderedError{
		CriticalErrors: []error{errors.New("only")},
	}
	banner := rendered.Banner()

	heavyDivider := strings.Repeat("=", 80)
	lightDivider := strings.Repeat("-", 80)

	// A single critical needs no light divider.
	require.Contains(t, banner, "\n"+heavyDivider+"\nonly\n"+heavyDivider)
	require.NotContains(t, banner, lightDivider)
}

func TestBanner_PreservesErrorVerbatim(t *testing.T) {
	t.Parallel()

	// The banner must not mangle an error string, including embedded newlines.
	rendered := &errorreport.RenderedError{
		CriticalErrors: []error{errors.New("line one\nline two")},
	}
	require.Contains(t, rendered.Banner(), "line one\nline two")
}

func TestBanner_StartsWithNewline(t *testing.T) {
	t.Parallel()

	// A leading newline lets a caller prepend text (e.g. "note: "+banner) and keep the art intact.
	rendered := &errorreport.RenderedError{
		CriticalErrors: []error{errors.New("boom")},
	}
	require.True(t, strings.HasPrefix(rendered.Banner(), "\n"))
}

func TestBanner_EmptyWhenNoCriticals(t *testing.T) {
	t.Parallel()
	require.Empty(t, (&errorreport.RenderedError{}).Banner())
}

func TestMarkCritical_Nil(t *testing.T) {
	t.Parallel()
	require.NoError(t, errorreport.MarkCritical(nil))
}

func TestMarkCritical_Transparent(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("sentinel")
	marked := errorreport.MarkCritical(fmt.Errorf("wrapped: %w", sentinel))

	require.ErrorIs(t, marked, sentinel)
	require.Equal(t, "wrapped: sentinel", marked.Error())
}

// nilCauseError is a single-wrap error whose cause is nil, to exercise the nil-cause break.
type nilCauseError struct{}

func (nilCauseError) Error() string {
	return "wrap with no cause"
}

func (nilCauseError) Unwrap() error {
	return nil
}

func TestRender_WrapWithNilCause(t *testing.T) {
	t.Parallel()

	rendered := errorreport.Render(nilCauseError{})
	require.Equal(t, "wrap with no cause", rendered.Error())
}
