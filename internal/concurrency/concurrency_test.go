package concurrency_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/panics"
)

func ctx() context.Context {
	return log.Setup(context.Background(), false, true, os.Stderr)
}

func loggingCtx(out io.Writer) context.Context {
	return log.Setup(context.Background(), false, false, out)
}

// mode is a way to run tasks. Behavior that does not depend on it is tested in each mode.
type mode struct {
	name   string
	inline bool
	limit  int
}

func modes() []mode {
	return []mode{
		{
			name: "parallel",
		},
		{
			name:   "inline",
			inline: true,
		},
	}
}

// limitedModes returns every mode, also the ones with a limit.
func limitedModes() []mode {
	return append(modes(), mode{
		name:  "limit 1",
		limit: 1,
	}, mode{
		name:  "limit 2",
		limit: 2,
	})
}

// sequential reports whether each task is complete before the next one starts.
func (m mode) sequential() bool {
	return m.inline || m.limit == 1
}

func (m mode) ctx(out io.Writer) context.Context {
	return concurrency.WithInlineMode(loggingCtx(out), m.inline)
}

// outlast blocks a parallel task until text is logged, so that the task completes after the failure that logs it.
// Sequential tasks need no help, since they complete in the order they are started.
func (m mode) outlast(out *logBuffer, text string) error {
	if m.sequential() {
		return nil
	}

	for range 10_000 {
		if strings.Contains(out.String(), text) {
			return nil
		}
		time.Sleep(time.Millisecond)
	}

	return fmt.Errorf("%q was not logged in time", text)
}

// logBuffer collects the log output of concurrent writers.
type logBuffer struct {
	mtx sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	return regexp.MustCompile(`\x1b\[[0-9;]*m`).ReplaceAllString(b.buf.String(), "")
}

// logEntry is either a failed task or, if it has a stack, a panic.
type logEntry struct {
	text  string
	stack string
}

// logEntries returns everything logged so far, in order. Every entry must be a failed task or a panic.
func logEntries(t *testing.T, out *logBuffer) []logEntry {
	t.Helper()

	logged := out.String()
	starts := regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d UTC `).FindAllStringIndex(logged, -1)
	entries := make([]logEntry, 0, len(starts))
	for i, start := range starts {
		end := len(logged)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		entry, ok := strings.CutPrefix(logged[start[1]:end], "ERR ")
		require.True(t, ok, "unexpected log entry %q", logged[start[0]:end])

		value, isError := strings.CutPrefix(entry, "error=")
		if !isError {
			text, stack, hasStack := strings.Cut(entry, "\n\n")
			require.True(t, hasStack && strings.HasPrefix(text, "panic: "), "unexpected log entry %q", entry)
			entries = append(entries, logEntry{
				text:  text,
				stack: stack,
			})

			continue
		}

		quoted, err := strconv.QuotedPrefix(value)
		if err != nil {
			value, _, _ = strings.Cut(strings.TrimSuffix(value, "\n"), " ")
			entries = append(entries, logEntry{
				text: value,
			})

			continue
		}
		value, err = strconv.Unquote(quoted)
		require.NoError(t, err)
		entries = append(entries, logEntry{
			text: value,
		})
	}

	return entries
}

// loggedErrors returns the text of every failed task logged so far, in order.
func loggedErrors(t *testing.T, out *logBuffer) []string {
	t.Helper()

	var texts []string
	for _, entry := range logEntries(t, out) {
		if entry.stack == "" {
			texts = append(texts, entry.text)
		}
	}

	return texts
}

// loggedPanics returns every panic logged so far, in order.
func loggedPanics(t *testing.T, out *logBuffer) []logEntry {
	t.Helper()

	return slices.DeleteFunc(logEntries(t, out), func(entry logEntry) bool { return entry.stack == "" })
}

// requirePanic checks that the only failed task behind err panicked in panicInTask, and that the panic and the failure were logged once.
func requirePanic(t *testing.T, value any, err error, out *logBuffer) {
	t.Helper()

	wantErr := &panics.PanicError{
		Value: value,
	}
	require.Equal(t, []error{wantErr}, failedTasks(t, err))
	require.Equal(t, []string{wantErr.Error()}, loggedErrors(t, out))

	logged := loggedPanics(t, out)
	require.Len(t, logged, 1)
	require.Equal(t, wantErr.Error(), logged[0].text)
	require.Contains(t, logged[0].stack, "concurrency_test.panicInTask(")
}

// failedTasks returns the errors that err itself holds, without looking through any wrapper.
func failedTasks(t *testing.T, err error) []error {
	t.Helper()

	type multiUnwrapper interface {
		Unwrap() []error
	}
	tasksErr, ok := err.(multiUnwrapper)
	require.True(t, ok, "expected a tasks error, got %T", err)

	return tasksErr.Unwrap()
}

// requireReturns fails the test if run hangs.
func requireReturns(t *testing.T, run func(), msgAndArgs ...any) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		defer close(done)
		run()
	}()

	select {
	case <-done:
	case <-time.After(time.Second * 10):
		require.Fail(t, "hung", msgAndArgs...)
	}
}

// yield lets the other goroutines run, so that whatever can overlap does. A result function that others wait for cannot sleep in a test
// with a virtual clock, because that stands still while a goroutine waits for a mutex.
func yield() {
	for range 20 {
		runtime.Gosched()
	}
}

// panicInTask has a name that a stack can be searched for.
func panicInTask(panicVal any) {
	panic(panicVal)
}

// newRunner creates a runner with a mode and a limit that are known to be valid.
func newRunner(ctx context.Context, mode concurrency.FailureMode, limit int) *concurrency.TaskRunner {
	r, err := concurrency.NewLimitedTaskRunner(ctx, mode, limit)
	if err != nil {
		panic(err)
	}

	return r
}

// In inline mode, a task has run by the time it is started.
func TestWithInlineMode(t *testing.T) {
	t.Parallel()

	for _, inline := range []bool{false, true} {
		started := make(chan struct{})
		r := newRunner(concurrency.WithInlineMode(ctx(), inline), concurrency.FailureModeContinue, 0)
		var hasRun bool
		r.StartTask(func(context.Context) error {
			if !inline {
				<-started
			}
			hasRun = true

			return nil
		})
		require.Equal(t, inline, inline && hasRun)
		close(started)
		require.NoError(t, r.Wait())
		require.True(t, hasRun)
	}
}

// A panic is a failed task of the runner it happens in. Whatever that runs in only sees a runner that failed.
func TestPanic_Nested(t *testing.T) {
	t.Parallel()

	runners := map[string]func(context.Context, func(context.Context) error) error{
		"graph": func(ctx context.Context, work func(context.Context) error) error {
			return concurrency.RunGraph(ctx, []string{"a"}, depsOf(nil), func(ctx context.Context, _ string) error {
				return work(ctx)
			}, concurrency.FailureModeSkipDependents)
		},
		"graph result": func(ctx context.Context, work func(context.Context) error) error {
			return concurrency.RunGraphSync(ctx, []string{"a"}, depsOf(nil),
				func(ctx context.Context, _ string) (concurrency.ResultSyncFunc, error) {
					return func() error { return work(ctx) }, nil
				}, concurrency.FailureModeSkipDependents)
		},
	}
	for name, start := range starters() {
		runners[name] = func(ctx context.Context, work func(context.Context) error) error {
			return start(ctx, work).Wait()
		}
	}

	for outerName, runOuter := range runners {
		for innerName, runInner := range runners {
			for _, m := range modes() {
				t.Run(innerName+" in "+outerName+" "+m.name, func(t *testing.T) {
					t.Parallel()
					out := &logBuffer{}
					err := runOuter(m.ctx(out), func(ctx context.Context) error {
						innerOut := &logBuffer{}
						inErr := runInner(log.Setup(ctx, false, false, innerOut), func(context.Context) error {
							panicInTask("boom")

							return nil
						})
						requirePanic(t, "boom", inErr, innerOut)

						return inErr
					})

					require.EqualError(t, err, "1 of 1 tasks failed")
					require.Equal(t, []string{"1 of 1 tasks failed"}, loggedErrors(t, out))
					require.Empty(t, loggedPanics(t, out))
					panicErr, ok := errors.AsType[*panics.PanicError](err)
					require.True(t, ok)
					require.Equal(t, "boom", panicErr.Value)
				})
			}
		}
	}
}

// endingRun runs tasks that end in given ways and collects every rule that is broken.
type endingRun struct {
	endings   map[string]string
	durations map[string]time.Duration
	cancel    context.CancelFunc

	mtx       sync.Mutex
	numStarts map[string]int
	running   map[string]struct{}
	failures  []string
	canceled  bool
	broken    []string
}

func (r *endingRun) enter(what string) {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	r.running[what] = struct{}{}
}

func (r *endingRun) leave(what string) {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	delete(r.running, what)
}

// run is the function of a task. The task ends here, or in the result function if its ending says so.
func (r *endingRun) run(task string) (concurrency.ResultSyncFunc, error) {
	r.enter(task)
	defer r.leave(task)

	r.mtx.Lock()
	r.numStarts[task]++
	if r.canceled {
		r.broken = append(r.broken, task+" started after the cancel")
	}
	r.mtx.Unlock()

	time.Sleep(r.durations[task])
	ending, inResult := strings.CutPrefix(r.endings[task], "result ")
	if !inResult {
		return nil, r.end(task, ending)
	}

	return func() error {
		r.enter("result of " + task)
		defer r.leave("result of " + task)

		time.Sleep(time.Microsecond * 100)

		return r.end(task, ending)
	}, nil
}

func (r *endingRun) end(task, ending string) error {
	r.mtx.Lock()
	switch ending {
	case "fails":
		r.failures = append(r.failures, "boom-"+task)
	case "exits":
		r.failures = append(r.failures, "task did not return")
	case "panics":
		r.failures = append(r.failures, "panic: panic-"+task)
	case "cancels":
		r.canceled = true
	}
	r.mtx.Unlock()

	switch ending {
	case "fails":
		return errors.New("boom-" + task)
	case "exits":
		runtime.Goexit()
	case "panics":
		panic("panic-" + task)
	case "cancels":
		r.cancel()
	}

	return nil
}

// check adds the rules broken by the end of the run, which returned err after it logged the given entries.
func (r *endingRun) check(err error, logged []logEntry) {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	if len(r.running) > 0 {
		r.broken = append(r.broken, fmt.Sprintf("still running at the end: %v", slices.Sorted(maps.Keys(r.running))))
	}

	want := slices.Clone(r.failures)
	for task := range r.endings {
		switch {
		case r.numStarts[task] == 0 && r.canceled:
			want = append(want, "cannot start task: context canceled")
		case r.numStarts[task] != 1:
			r.broken = append(r.broken, fmt.Sprintf("%s started %d times", task, r.numStarts[task]))
		}
	}
	slices.Sort(want)

	var gotErrors, gotPanics, returned []string
	for _, entry := range logged {
		switch {
		case entry.stack == "":
			gotErrors = append(gotErrors, entry.text)
		case strings.Contains(entry.stack, "concurrency_test.(*endingRun).end("):
			gotPanics = append(gotPanics, entry.text)
		default:
			r.broken = append(r.broken, "the stack does not show where it panicked")
		}
	}
	slices.Sort(gotErrors)
	slices.Sort(gotPanics)
	wantPanics := slices.DeleteFunc(slices.Clone(want), func(text string) bool { return !strings.HasPrefix(text, "panic: ") })
	if !slices.Equal(gotErrors, want) || !slices.Equal(gotPanics, wantPanics) {
		r.broken = append(r.broken,
			fmt.Sprintf("logged the errors %q and the panics %q, expected %q and %q", gotErrors, gotPanics, want, wantPanics))
	}

	if len(want) == 0 {
		if err != nil {
			r.broken = append(r.broken, fmt.Sprintf("returned %q, expected no error", err))
		}

		return
	}
	wantErr := fmt.Sprintf("%d of %d tasks failed", len(want), len(r.endings))
	type multiUnwrapper interface {
		Unwrap() []error
	}
	tasksErr, ok := err.(multiUnwrapper)
	if ok {
		for _, taskErr := range tasksErr.Unwrap() {
			returned = append(returned, taskErr.Error())
		}
		slices.Sort(returned)
	}
	if !ok || err.Error() != wantErr || !slices.Equal(returned, want) {
		r.broken = append(r.broken, fmt.Sprintf("returned %v with %q, expected %s with %q", err, returned, wantErr, want))
	}
}

// endingRunner is a way to run tasks. Its start function hands them over, with a pause after each, and returns the wait function.
type endingRunner struct {
	name    string
	inline  bool
	endings []string
	pauses  []time.Duration
	start   func(ctx context.Context, r *endingRun, tasks []string, pause time.Duration) func() error
}

func endingRunners() []endingRunner {
	startGraph := func(ctx context.Context, r *endingRun, tasks []string, _ time.Duration) func() error {
		return func() error {
			return concurrency.RunGraphSync(ctx, tasks, depsOf(nil),
				func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
					return r.run(task)
				}, concurrency.FailureModeSkipDependents)
		}
	}
	startTasks := func(limit int) func(context.Context, *endingRun, []string, time.Duration) func() error {
		return func(ctx context.Context, r *endingRun, tasks []string, pause time.Duration) func() error {
			runner := newRunner(ctx, concurrency.FailureModeContinue, limit)
			for _, task := range tasks {
				runner.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) { return r.run(task) })
				time.Sleep(pause)
			}

			return runner.Wait
		}
	}

	// A function that exits in the goroutine of the caller ends that one, so there it is not among the endings.
	inlineEndings := []string{"works", "fails", "panics", "cancels", "result works", "result fails", "result panics", "result cancels"}
	endings := slices.Concat(inlineEndings, []string{"exits", "result exits"})

	// With a pause, some tasks are started after others have ended. This one never lets two tasks end at the same moment.
	pauses := []time.Duration{0, time.Microsecond * 1300}
	noPause := []time.Duration{0}

	tasksWithLimit := func(limit int) endingRunner {
		return endingRunner{
			name:    fmt.Sprintf("tasks limit %d", limit),
			endings: endings,
			pauses:  pauses,
			start:   startTasks(limit),
		}
	}

	return []endingRunner{
		{
			name:    "graph",
			endings: endings,
			pauses:  noPause,
			start:   startGraph,
		},
		{
			name:    "inline graph",
			inline:  true,
			endings: inlineEndings,
			pauses:  noPause,
			start:   startGraph,
		},
		{
			name:    "inline tasks",
			inline:  true,
			endings: inlineEndings,
			pauses:  noPause,
			start:   startTasks(0),
		},
		tasksWithLimit(0),
		tasksWithLimit(1),
		tasksWithLimit(2),
	}
}

// Three tasks end in every combination of ways and in every order. Every task runs, every failure is logged once and returned, every panic
// is also logged with its stack, and nothing runs any more when the caller continues.
func TestEveryEnding(t *testing.T) {
	t.Parallel()

	tasks := []string{"a", "b", "c"}
	orders := [][]int{{1, 2, 4}, {1, 4, 2}, {2, 1, 4}, {2, 4, 1}, {4, 1, 2}, {4, 2, 1}}
	for _, runner := range endingRunners() {
		for _, pause := range runner.pauses {
			t.Run(fmt.Sprintf("%s pause %v", runner.name, pause), func(t *testing.T) {
				t.Parallel()

				n := len(runner.endings)
				for combination := range n * n * n {
					for _, order := range orders {
						synctest.Test(t, func(t *testing.T) {
							out := &logBuffer{}
							cancelCtx, cancel := context.WithCancel(concurrency.WithInlineMode(loggingCtx(out), runner.inline))
							defer cancel()
							r := &endingRun{
								endings:   make(map[string]string),
								durations: make(map[string]time.Duration),
								cancel:    cancel,
								numStarts: make(map[string]int),
								running:   make(map[string]struct{}),
							}
							rest := combination
							for i, task := range tasks {
								r.endings[task] = runner.endings[rest%n]
								rest /= n
								r.durations[task] = time.Millisecond * time.Duration(order[i])
							}

							err := runner.start(cancelCtx, r, tasks, pause)()
							r.check(err, logEntries(t, out))
							require.Empty(t, r.broken, "endings %v, durations %v", r.endings, r.durations)
						})
					}
				}
			})
		}
	}
}

func TestLoggedErrors(t *testing.T) {
	t.Parallel()
	out := &logBuffer{}
	c := loggingCtx(out)

	require.Empty(t, loggedErrors(t, out))

	log.Error(c, errors.New("plain"))
	log.Error(c, errors.New(`two words with "quotes"`))
	log.Error(c, errors.New("two\nlines"), "key", "value")
	log.Error(c, errors.New("plain"), "key", "value")
	require.Equal(t, []string{"plain", `two words with "quotes"`, "two\nlines", "plain"}, loggedErrors(t, out))
}
