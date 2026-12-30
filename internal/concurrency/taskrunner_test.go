package concurrency_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/concurrency"
	"github.com/gardenlinux/gl/internal/graph"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/panics"
)

func depsOf(m map[string][]string) func(string) ([]string, error) {
	return func(t string) ([]string, error) {
		return m[t], nil
	}
}

type recorder struct {
	mu   sync.Mutex
	done map[string]struct{}
	ran  []string
}

func newRecorder() *recorder {
	return &recorder{
		done: make(map[string]struct{}),
	}
}

func (r *recorder) run(deps map[string][]string) func(context.Context, string) error {
	return func(_ context.Context, t string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, d := range deps[t] {
			_, ok := r.done[d]
			if !ok {
				return errors.New("dependency " + d + " not done before " + t)
			}
		}
		r.done[t] = struct{}{}
		r.ran = append(r.ran, t)

		return nil
	}
}

func TestRunGraph_Empty(t *testing.T) {
	t.Parallel()
	err := concurrency.RunGraph(ctx(), nil, depsOf(nil), func(context.Context, string) error {
		return errors.New("should not run")
	}, concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
}

func TestRunGraph_Single(t *testing.T) {
	t.Parallel()
	var ran atomic.Bool
	err := concurrency.RunGraph(ctx(), []string{"a"}, depsOf(nil), func(context.Context, string) error {
		ran.Store(true)

		return nil
	}, concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.True(t, ran.Load())
}

func TestRunGraph_LinearChain(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"c": {"b"}, "b": {"a"}}
	rec := newRecorder()
	err := concurrency.RunGraph(ctx(), []string{"a", "b", "c"}, depsOf(deps), rec.run(deps), concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Len(t, rec.ran, 3)
}

func TestRunGraph_Diamond(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"b": {"a"}, "c": {"a"}, "d": {"b", "c"}}
	rec := newRecorder()
	err := concurrency.RunGraph(ctx(), []string{"a", "b", "c", "d"}, depsOf(deps), rec.run(deps), concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Len(t, rec.ran, 4)
}

func TestRunGraph_Independent(t *testing.T) {
	t.Parallel()
	rec := newRecorder()
	err := concurrency.RunGraph(ctx(), []string{"a", "b", "c"}, depsOf(nil), rec.run(nil), concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Len(t, rec.ran, 3)
}

func TestRunGraph_DuplicateDependencyIgnored(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"b": {"a", "a"}}
	rec := newRecorder()
	err := concurrency.RunGraph(ctx(), []string{"a", "b"}, depsOf(deps), rec.run(deps), concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Len(t, rec.ran, 2)
}

func TestRunGraph_Parallel(t *testing.T) {
	t.Parallel()
	start := time.Now()
	err := concurrency.RunGraph(ctx(), []string{"a", "b", "c"}, depsOf(nil), func(context.Context, string) error {
		time.Sleep(time.Millisecond * 100)

		return nil
	}, concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Millisecond*250)
}

// These tasks all need each other, so they only get done if nothing limits how many run at once.
func TestRunGraph_NoLimit(t *testing.T) {
	t.Parallel()

	runs := map[string]func([]string, func()) error{
		"graph": func(tasks []string, work func()) error {
			return concurrency.RunGraph(ctx(), tasks, depsOf(nil), func(context.Context, string) error {
				work()

				return nil
			}, concurrency.FailureModeSkipDependents)
		},
		"graph with results": func(tasks []string, work func()) error {
			return concurrency.RunGraphSync(ctx(), tasks, depsOf(nil), func(context.Context, string) (concurrency.ResultSyncFunc, error) {
				work()

				return nil, nil
			}, concurrency.FailureModeSkipDependents)
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const n = 100
			tasks := make([]string, 0, n)
			for i := range n {
				tasks = append(tasks, strconv.Itoa(i))
			}
			var all sync.WaitGroup
			all.Add(n)

			var err error
			requireReturns(t, func() {
				err = run(tasks, func() {
					all.Done()
					all.Wait()
				})
			})
			require.NoError(t, err)
		})
	}
}

func TestRunGraph_LargeFanIn(t *testing.T) {
	t.Parallel()
	const n = 200
	tasks := make([]string, 0, n+1)
	deps := make(map[string][]string)
	tasks = append(tasks, "root")
	for i := range n {
		leaf := fmt.Sprintf("leaf%d", i)
		tasks = append(tasks, leaf)
		deps["root"] = append(deps["root"], leaf)
	}
	rec := newRecorder()
	err := concurrency.RunGraph(ctx(), tasks, depsOf(deps), rec.run(deps), concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Len(t, rec.ran, n+1)
}

// taskLog records the tasks that ran.
type taskLog struct {
	mtx sync.Mutex
	ran []string
}

func (l *taskLog) add(task string) {
	l.mtx.Lock()
	defer l.mtx.Unlock()

	l.ran = append(l.ran, task)
}

func (l *taskLog) sorted() []string {
	l.mtx.Lock()
	defer l.mtx.Unlock()

	return slices.Sorted(slices.Values(l.ran))
}

func TestRunGraph_SkipDependents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tasks   []string
		deps    map[string][]string
		failing []string
		wantErr string
		wantRan []string
	}{
		{
			name:    "chain",
			tasks:   []string{"a", "b", "c", "d", "e"},
			deps:    map[string][]string{"b": {"a"}, "e": {"b"}},
			failing: []string{"a"},
			wantErr: "1 of 5 tasks failed, 2 skipped",
			wantRan: []string{"c", "d"},
		},
		{
			name:    "diamond",
			tasks:   []string{"a", "b", "c", "d", "e"},
			deps:    map[string][]string{"b": {"a"}, "c": {"a"}, "d": {"b", "c"}},
			failing: []string{"a"},
			wantErr: "1 of 5 tasks failed, 3 skipped",
			wantRan: []string{"e"},
		},
		{
			name:    "dependent of two failures is skipped once",
			tasks:   []string{"a", "b", "c", "d"},
			deps:    map[string][]string{"c": {"a", "b"}, "d": {"c"}},
			failing: []string{"a", "b"},
			wantErr: "2 of 4 tasks failed, 2 skipped",
		},
		{
			name:    "dependent of a failure and a success",
			tasks:   []string{"a", "b", "c"},
			deps:    map[string][]string{"c": {"a", "b"}},
			failing: []string{"a"},
			wantErr: "1 of 3 tasks failed, 1 skipped",
			wantRan: []string{"b"},
		},
		{
			name:    "no dependents",
			tasks:   []string{"a", "b"},
			failing: []string{"a", "b"},
			wantErr: "2 of 2 tasks failed",
		},
	}

	for _, tt := range tests {
		for _, m := range limitedModes() {
			t.Run(tt.name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				var ran taskLog
				err := concurrency.RunGraphLimited(m.ctx(out), tt.tasks, depsOf(tt.deps), func(_ context.Context, task string) error {
					if slices.Contains(tt.failing, task) {
						return errors.New("boom-" + task)
					}
					ran.add(task)

					return nil
				}, concurrency.FailureModeSkipDependents, m.limit)

				wantLogged := make([]string, 0, len(tt.failing))
				for _, task := range tt.failing {
					wantLogged = append(wantLogged, "boom-"+task)
				}
				require.EqualError(t, err, tt.wantErr)
				require.Len(t, failedTasks(t, err), len(tt.failing))
				require.ElementsMatch(t, wantLogged, loggedErrors(t, out))
				require.Equal(t, tt.wantRan, ran.sorted())
			})
		}
	}
}

func TestRunGraph_ReturnsTasksErrorItself(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	err := concurrency.RunGraph(ctx(), []string{"a"}, depsOf(nil), func(context.Context, string) error {
		return boom
	}, concurrency.FailureModeSkipDependents)
	require.Equal(t, []error{boom}, failedTasks(t, err))
}

func TestRunGraph_Cycle(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"a": {"b"}, "b": {"a"}}
	var ran atomic.Bool
	err := concurrency.RunGraph(ctx(), []string{"a", "b"}, depsOf(deps), func(context.Context, string) error {
		ran.Store(true)

		return nil
	}, concurrency.FailureModeSkipDependents)
	var cycleErr *graph.CycleError[string]
	require.ErrorAs(t, err, &cycleErr)
	require.False(t, ran.Load())
}

func TestRunGraph_MissingDependency(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"a": {"ghost"}}
	err := concurrency.RunGraph(ctx(), []string{"a"}, depsOf(deps), func(context.Context, string) error {
		return nil
	}, concurrency.FailureModeSkipDependents)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not in the graph")
}

func TestRunGraph_DependenciesCallbackError(t *testing.T) {
	t.Parallel()
	deps := func(t string) ([]string, error) {
		if t == "b" {
			return nil, errors.New("deps-boom")
		}

		return nil, nil
	}
	out := &logBuffer{}
	err := concurrency.RunGraph(loggingCtx(out), []string{"a", "b"}, deps, func(context.Context, string) error {
		return nil
	}, concurrency.FailureModeSkipDependents)
	require.EqualError(t, err, "cannot get task dependencies: deps-boom")
	require.Empty(t, out.String(), "an error that is not a failed task is only returned")
}

func TestRunGraph_InvalidMode(t *testing.T) {
	t.Parallel()
	out := &logBuffer{}
	err := concurrency.RunGraph(loggingCtx(out), []string{"a"}, depsOf(nil), func(context.Context, string) error {
		return nil
	}, concurrency.FailureMode(0))
	require.EqualError(t, err, "invalid failure mode 0")
	require.Empty(t, out.String(), "an error that is not a failed task is only returned")
}

func TestRunGraph_InvalidLimit(t *testing.T) {
	t.Parallel()
	out := &logBuffer{}
	err := concurrency.RunGraphLimited(loggingCtx(out), []string{"a"}, depsOf(nil), func(context.Context, string) error {
		return nil
	}, concurrency.FailureModeSkipDependents, -1)
	require.EqualError(t, err, "invalid limit -1")
	require.Empty(t, out.String(), "an error that is not a failed task is only returned")
}

func TestRunGraph_Inline_DependencyOrder(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"c": {"b"}, "b": {"a"}}
	rec := newRecorder()
	c := concurrency.WithInlineMode(ctx(), true)
	err := concurrency.RunGraph(c, []string{"a", "b", "c"}, depsOf(deps), rec.run(deps), concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, rec.ran)
}

func TestRunGraph_PanicFailsTheTask(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			err := concurrency.RunGraphLimited(m.ctx(out), []string{"a"}, depsOf(nil), func(context.Context, string) error {
				panicInTask("boom")

				return nil
			}, concurrency.FailureModeSkipDependents, m.limit)

			require.EqualError(t, err, "1 of 1 tasks failed")
			requirePanic(t, "boom", err, out)
		})

		t.Run(m.name+" result", func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			err := concurrency.RunGraphLimitedSync(m.ctx(out), []string{"a"}, depsOf(nil),
				func(context.Context, string) (concurrency.ResultSyncFunc, error) {
					return func() error {
						panicInTask("boom")

						return nil
					}, nil
				}, concurrency.FailureModeSkipDependents, m.limit)

			require.EqualError(t, err, "1 of 1 tasks failed")
			requirePanic(t, "boom", err, out)
		})
	}
}

func TestRunGraph_TaskThatDoesNotReturnFails(t *testing.T) {
	t.Parallel()
	out := &logBuffer{}
	var ran taskLog
	var err error
	requireReturns(t, func() {
		// b depends on the task that does not return. d becomes ready only after it, and still has to start.
		deps := map[string][]string{"b": {"a"}, "d": {"c"}}
		err = concurrency.RunGraph(loggingCtx(out), []string{"a", "b", "c", "d"}, depsOf(deps), func(_ context.Context, task string) error {
			if task == "a" {
				runtime.Goexit()
			}
			ran.add(task)

			return mode{}.outlast(out, "task did not return")
		}, concurrency.FailureModeSkipDependents)
	})

	require.EqualError(t, err, "1 of 4 tasks failed, 1 skipped")
	require.Equal(t, []string{"c", "d"}, ran.sorted())
	require.Equal(t, []string{"task did not return"}, loggedErrors(t, out))
}

func TestRunGraph_Inline_TaskThatDoesNotReturnEndsTheCaller(t *testing.T) {
	t.Parallel()
	var returned atomic.Bool
	requireReturns(t, func() {
		_ = concurrency.RunGraph(concurrency.WithInlineMode(ctx(), true), []string{"a"}, depsOf(nil), func(context.Context, string) error {
			runtime.Goexit()

			return nil
		}, concurrency.FailureModeSkipDependents)
		returned.Store(true)
	})
	require.False(t, returned.Load())
}

// A result function runs in the goroutine of its task, so runtime.Goexit only ends that one.
func TestRunGraphSync_ResultThatDoesNotReturnFails(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		if m.inline {
			continue
		}

		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var synced []string
			deps := map[string][]string{"b": {"a"}}
			var err error
			requireReturns(t, func() {
				err = concurrency.RunGraphLimitedSync(m.ctx(out), []string{"a", "b", "c", "d"}, depsOf(deps),
					func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
						return func() error {
							if task == "a" {
								runtime.Goexit()
							}
							synced = append(synced, task)

							return nil
						}, nil
					}, concurrency.FailureModeSkipDependents, m.limit)
			})

			require.EqualError(t, err, "1 of 4 tasks failed, 1 skipped")
			require.Equal(t, []string{"task did not return"}, loggedErrors(t, out))
			require.ElementsMatch(t, []string{"c", "d"}, synced)
		})
	}
}

func TestRunGraph_Stop(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var ran taskLog
			var started sync.WaitGroup
			started.Add(1)
			tasks := []string{"a", "b", "c", "d"}

			// b depends on the failure. d becomes ready only after it, so it must not start either.
			deps := map[string][]string{"b": {"a"}, "d": {"c"}}
			err := concurrency.RunGraphLimited(m.ctx(out), tasks, depsOf(deps), func(_ context.Context, task string) error {
				if task == "a" {
					if !m.sequential() {
						started.Wait()
					}

					return errors.New("boom-a")
				}
				ran.add(task)
				started.Done()

				return m.outlast(out, "boom-a")
			}, concurrency.FailureModeStop, m.limit)

			wantErr := "1 of 4 tasks failed, 2 skipped"
			wantRan := []string{"c"}
			if m.sequential() {
				wantErr = "1 of 4 tasks failed, 3 skipped"
				wantRan = nil
			}
			require.EqualError(t, err, wantErr)
			require.Equal(t, []string{"boom-a"}, loggedErrors(t, out))
			require.ElementsMatch(t, wantRan, ran.sorted())
		})
	}
}

func TestRunGraph_Stop_KeepsLaterFailures(t *testing.T) {
	t.Parallel()

	// All three have to run at the same time.
	concurrentModes := []mode{
		{
			name: "parallel",
		},
		{
			name:  "limit 3",
			limit: 3,
		},
	}
	for _, m := range concurrentModes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			errA := errors.New("boom-a")
			errB := errors.New("boom-b")
			var ran taskLog
			var started sync.WaitGroup
			started.Add(2)
			tasks := []string{"a", "b", "c", "d"}
			deps := map[string][]string{"c": {"a"}}
			err := concurrency.RunGraphLimited(m.ctx(out), tasks, depsOf(deps), func(_ context.Context, task string) error {
				switch task {
				case "a":
					started.Wait()

					return errA
				case "b":
					started.Done()
					inErr := m.outlast(out, "boom-a")
					if inErr != nil {
						return inErr
					}

					return errB
				case "d":
					started.Done()
					inErr := m.outlast(out, "boom-b")
					if inErr != nil {
						return inErr
					}
					panic("panic-d")
				default:
					ran.add(task)

					return nil
				}
			}, concurrency.FailureModeStop, m.limit)

			require.EqualError(t, err, "3 of 4 tasks failed, 1 skipped")
			require.Equal(t, []error{
				errA, errB, &panics.PanicError{
					Value: "panic-d",
				},
			}, failedTasks(t, err))
			require.Equal(t, []string{"boom-a", "boom-b", "panic: panic-d"}, loggedErrors(t, out))
			require.Empty(t, ran.sorted())
		})
	}
}

func TestRunGraphSync_Stop_SyncsLaterResults(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var synced []string
			var started sync.WaitGroup
			started.Add(1)
			deps := map[string][]string{"c": {"b"}}
			err := concurrency.RunGraphLimitedSync(m.ctx(out), []string{"a", "b", "c"}, depsOf(deps),
				func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
					if task == "a" {
						if !m.sequential() {
							started.Wait()
						}

						return nil, errors.New("boom-a")
					}
					started.Done()

					return func() error {
						synced = append(synced, task)

						return nil
					}, m.outlast(out, "boom-a")
				}, concurrency.FailureModeStop, m.limit)

			wantErr := "1 of 3 tasks failed, 1 skipped"
			wantSynced := []string{"b"}
			if m.sequential() {
				wantErr = "1 of 3 tasks failed, 2 skipped"
				wantSynced = nil
			}
			require.EqualError(t, err, wantErr)
			require.Equal(t, wantSynced, synced)
		})
	}
}

func TestRunGraph_Continue(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var ran taskLog
			tasks := []string{"a", "b", "c"}
			deps := map[string][]string{"b": {"a"}}
			err := concurrency.RunGraphLimited(m.ctx(out), tasks, depsOf(deps), func(_ context.Context, task string) error {
				if task == "a" {
					return errors.New("boom-a")
				}
				ran.add(task)

				return nil
			}, concurrency.FailureModeContinue, m.limit)

			require.EqualError(t, err, "1 of 3 tasks failed")
			require.Equal(t, []string{"boom-a"}, loggedErrors(t, out))
			require.Equal(t, []string{"b", "c"}, ran.sorted())
		})
	}
}

func TestRunGraphSync_ResultsSerialized(t *testing.T) {
	t.Parallel()
	deps := map[string][]string{"b": {"a"}, "c": {"a"}}
	var mu sync.Mutex
	var order []string
	err := concurrency.RunGraphSync(ctx(), []string{"a", "b", "c"}, depsOf(deps),
		func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
			return func() error {
				mu.Lock()
				defer mu.Unlock()
				order = append(order, task)

				return nil
			}, nil
		}, concurrency.FailureModeSkipDependents)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, order, 3)
	require.Equal(t, "a", order[0])
}

func TestRunGraphSync_EveryFailureAppliesMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mode    concurrency.FailureMode
		wantErr string
		wantRan []string
	}{
		{
			name:    "skip dependents",
			mode:    concurrency.FailureModeSkipDependents,
			wantErr: "1 of 4 tasks failed, 1 skipped",
			wantRan: []string{"a", "c", "d"},
		},
		{
			name:    "stop",
			mode:    concurrency.FailureModeStop,
			wantErr: "1 of 4 tasks failed, 2 skipped",
			wantRan: []string{"a", "c"},
		},
		{
			name:    "continue",
			mode:    concurrency.FailureModeContinue,
			wantErr: "1 of 4 tasks failed",
			wantRan: []string{"a", "b", "c", "d"},
		},
	}
	failures := []struct {
		name       string
		run        func() (concurrency.ResultSyncFunc, error)
		wantLogged string
	}{
		{
			name:       "error",
			run:        func() (concurrency.ResultSyncFunc, error) { return nil, errors.New("boom") },
			wantLogged: "boom",
		},
		{
			name:       "result error",
			run:        func() (concurrency.ResultSyncFunc, error) { return func() error { return errors.New("boom") }, nil },
			wantLogged: "boom",
		},
		{
			name:       "panic",
			run:        func() (concurrency.ResultSyncFunc, error) { panic("boom") },
			wantLogged: "panic: boom",
		},
		{
			name:       "result panic",
			run:        func() (concurrency.ResultSyncFunc, error) { return func() error { panic("boom") }, nil },
			wantLogged: "panic: boom",
		},
	}

	for _, tt := range tests {
		for _, failure := range failures {
			for _, m := range limitedModes() {
				t.Run(tt.name+" "+failure.name+" "+m.name, func(t *testing.T) {
					t.Parallel()
					out := &logBuffer{}
					var ran taskLog
					var started sync.WaitGroup
					started.Add(1)
					deps := map[string][]string{"b": {"a"}, "d": {"c"}}
					err := concurrency.RunGraphLimitedSync(m.ctx(out), []string{"a", "b", "c", "d"}, depsOf(deps),
						func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
							ran.add(task)
							if task == "a" {
								if !m.sequential() {
									started.Wait()
								}

								return failure.run()
							}
							if task == "c" {
								started.Done()
							}

							return nil, m.outlast(out, " ERR error=")
						}, tt.mode, m.limit)

					wantErr := tt.wantErr
					wantRan := tt.wantRan
					if tt.mode == concurrency.FailureModeStop && m.sequential() {
						wantErr = "1 of 4 tasks failed, 3 skipped"
						wantRan = []string{"a"}
					}
					require.EqualError(t, err, wantErr)
					require.EqualError(t, failedTasks(t, err)[0], failure.wantLogged)
					require.Equal(t, []string{failure.wantLogged}, loggedErrors(t, out))
					require.Equal(t, wantRan, ran.sorted())
				})
			}
		}
	}
}

func failureModes() map[string]concurrency.FailureMode {
	return map[string]concurrency.FailureMode{
		"skip dependents": concurrency.FailureModeSkipDependents,
		"stop":            concurrency.FailureModeStop,
		"continue":        concurrency.FailureModeContinue,
	}
}

// smallGraphs returns the dependencies of every graph of four tasks. A task can only depend on the ones listed before it.
func smallGraphs(tasks []string) []map[string][]string {
	graphs := make([]map[string][]string, 0, 1<<6)
	for edges := range 1 << 6 {
		deps := make(map[string][]string)
		edge := 1
		for i, task := range tasks {
			for _, d := range tasks[:i] {
				if edges&edge != 0 {
					deps[task] = append(deps[task], d)
				}
				edge <<= 1
			}
		}
		graphs = append(graphs, deps)
	}

	return graphs
}

// failureCombinations returns every way in which tasks can work, fail in their function, or fail in their result function.
func failureCombinations(tasks []string) []map[string]string {
	combinations := []map[string]string{{}}
	for _, task := range tasks {
		longer := make([]map[string]string, 0, len(combinations)*3)
		for _, c := range combinations {
			for _, failure := range []string{"", "function", "result function"} {
				extended := maps.Clone(c)
				extended[task] = failure
				longer = append(longer, extended)
			}
		}
		combinations = longer
	}

	return combinations
}

// graphRun runs the tasks of a graph and collects every rule that is broken.
type graphRun struct {
	deps    map[string][]string
	failing map[string]string
	mode    concurrency.FailureMode
	inline  bool
	variant int
	out     *logBuffer

	mtx        sync.Mutex
	numStarts  map[string]int
	outcomes   map[string]string
	workedLate map[string]struct{}
	wantLogged []string
	broken     []string
}

// fail ends a function of a task with an error, a panic, or an exit. They have to be treated alike, so the variant just mixes them.
func (r *graphRun) fail(task string, inResult bool) error {
	r.outcomes[task] = "failed"

	// An exit in the goroutine of the caller would end that one.
	numWays := 3
	if r.inline || inResult {
		numWays = 2
	}
	switch (r.variant + int(task[0])) % numWays {
	case 0:
		r.wantLogged = append(r.wantLogged, "boom-"+task)

		return errors.New("boom-" + task)
	case 1:
		r.wantLogged = append(r.wantLogged, "panic: boom-"+task)
		panic("boom-" + task)
	default:
		r.wantLogged = append(r.wantLogged, "task did not return")
		runtime.Goexit()

		return nil
	}
}

func (r *graphRun) run(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	r.numStarts[task]++
	for _, d := range r.deps[task] {
		_, workedLate := r.workedLate[d]
		switch {
		case r.outcomes[d] == "failed" && r.mode == concurrency.FailureModeContinue:
		case r.outcomes[d] != "worked":
			r.broken = append(r.broken, fmt.Sprintf("%s started although its dependency %s has outcome %q", task, d, r.outcomes[d]))
		case workedLate && r.mode == concurrency.FailureModeStop:
			r.broken = append(r.broken, task+" started after the stop")
		}
	}

	if r.failing[task] == "function" {
		return nil, r.fail(task, false)
	}

	return func() error {
		r.mtx.Lock()
		defer r.mtx.Unlock()

		if r.failing[task] == "result function" {
			return r.fail(task, true)
		}
		r.outcomes[task] = "worked"

		// Dependents start right after this function. If a failed task is logged by now, they must not.
		if strings.Contains(r.out.String(), " ERR error=") {
			r.workedLate[task] = struct{}{}
		}

		return nil
	}, nil
}

// check adds the rules broken by the end of the run and returns what has to be returned.
func (r *graphRun) check(tasks []string) string {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	var notStarted []string
	for _, task := range tasks {
		switch {
		case r.numStarts[task] == 0:
			notStarted = append(notStarted, task)

		case r.numStarts[task] > 1:
			r.broken = append(r.broken, fmt.Sprintf("%s started %d times", task, r.numStarts[task]))

		case r.outcomes[task] == "":
			r.broken = append(r.broken, fmt.Sprintf("the result function of %s did not run", task))
		}
	}

	for _, task := range notStarted {
		blocked := slices.ContainsFunc(r.deps[task], func(d string) bool { return r.outcomes[d] != "worked" })
		switch {
		case r.mode == concurrency.FailureModeSkipDependents && blocked:
		case r.mode == concurrency.FailureModeStop && len(r.wantLogged) > 0:
		default:
			r.broken = append(r.broken, task+" did not start for no reason")
		}
	}

	wantErr := fmt.Sprintf("%d of %d tasks failed", len(r.wantLogged), len(tasks))
	if len(notStarted) > 0 {
		wantErr += fmt.Sprintf(", %d skipped", len(notStarted))
	}

	return wantErr
}

// Whatever goes wrong in a task is logged before the next one starts, if only one runs at a time.
func TestRunGraphSync_SequentialFailuresLoggedAtOnce(t *testing.T) {
	t.Parallel()

	failures := map[string]func() (concurrency.ResultSyncFunc, error){
		"error":        func() (concurrency.ResultSyncFunc, error) { return nil, errors.New("boom") },
		"result error": func() (concurrency.ResultSyncFunc, error) { return func() error { return errors.New("boom") }, nil },
		"panic":        func() (concurrency.ResultSyncFunc, error) { panic("boom") },
		"result panic": func() (concurrency.ResultSyncFunc, error) { return func() error { panic("boom") }, nil },
	}
	for _, m := range limitedModes() {
		if !m.sequential() {
			continue
		}

		for name, fail := range failures {
			t.Run(m.name+" "+name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				loggedAtStart := make(map[string]string)
				err := concurrency.RunGraphLimitedSync(m.ctx(out), []string{"a", "b"}, depsOf(nil),
					func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
						loggedAtStart[task] = out.String()
						if task == "a" {
							return fail()
						}

						return nil, nil
					}, concurrency.FailureModeSkipDependents, m.limit)

				require.EqualError(t, err, "1 of 2 tasks failed")
				require.Empty(t, loggedAtStart["a"])
				require.Contains(t, loggedAtStart["b"], " ERR error=")
				require.Contains(t, loggedAtStart["b"], "boom")
			})
		}
	}
}

func TestRunGraph_InlineIgnoresLimit(t *testing.T) {
	t.Parallel()

	var numRunning, maxRunning int
	inlineCtx := concurrency.WithInlineMode(ctx(), true)
	err := concurrency.RunGraphLimited(inlineCtx, []string{"a", "b", "c"}, depsOf(nil), func(context.Context, string) error {
		numRunning++
		maxRunning = max(maxRunning, numRunning)
		time.Sleep(time.Millisecond)
		numRunning--

		return nil
	}, concurrency.FailureModeSkipDependents, 3)
	require.NoError(t, err)
	require.Equal(t, 1, maxRunning)
}

// Every small graph runs with every limit, and its tasks finish in every order. Never more tasks run than allowed, and no task waits
// although it could run.
func TestRunGraph_LimitEverySmallGraph(t *testing.T) {
	t.Parallel()

	tasks := []string{"a", "b", "c", "d"}
	for limit := range len(tasks) + 2 {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			t.Parallel()

			for _, deps := range smallGraphs(tasks) {
				for _, order := range orders(len(tasks)) {
					synctest.Test(t, func(t *testing.T) {
						begin := time.Now()
						var mtx sync.Mutex
						starts := make(map[string]time.Duration)
						ends := make(map[string]time.Duration)
						err := concurrency.RunGraphLimited(ctx(), tasks, depsOf(deps), func(_ context.Context, task string) error {
							mtx.Lock()
							starts[task] = time.Since(begin)
							mtx.Unlock()

							// No two tasks end at the same moment, because no two sums of different powers of two are equal.
							time.Sleep(time.Millisecond << order[slices.Index(tasks, task)])

							mtx.Lock()
							ends[task] = time.Since(begin)
							mtx.Unlock()

							return nil
						}, concurrency.FailureModeSkipDependents, limit)
						require.NoError(t, err)

						broken := brokenLimitRules(deps, limit, starts, ends)
						require.Empty(t, broken, "dependencies %v, order %v", deps, order)
					})
				}
			}
		})
	}
}

// orders returns every order of the numbers below n.
func orders(n int) [][]int {
	if n == 0 {
		return [][]int{nil}
	}

	var all [][]int
	for _, shorter := range orders(n - 1) {
		for i := range n {
			all = append(all, slices.Insert(slices.Clone(shorter), i, n-1))
		}
	}

	return all
}

// brokenLimitRules returns the rules that a run broke in which the tasks started and ended at the given times.
func brokenLimitRules(deps map[string][]string, limit int, starts, ends map[string]time.Duration) []string {
	numRunningAt := func(moment time.Duration) int {
		numRunning := 0
		for task, start := range starts {
			if start <= moment && moment < ends[task] {
				numRunning++
			}
		}

		return numRunning
	}

	var broken []string
	for task, start := range starts {
		if limit > 0 && numRunningAt(start) > limit {
			broken = append(broken, fmt.Sprintf("%d tasks run after the start of %s", numRunningAt(start), task))
		}

		var ready time.Duration
		for _, d := range deps[task] {
			ready = max(ready, ends[d])
		}
		if start < ready {
			broken = append(broken, task+" started before its dependencies were complete")
		}

		// The number of running tasks only changes when one ends, so these are all the moments at which the task could have started.
		for _, moment := range append(slices.Collect(maps.Values(ends)), 0) {
			if ready <= moment && moment < start && (limit == 0 || numRunningAt(moment) < limit) {
				broken = append(broken, fmt.Sprintf("%s waited at %v while %d tasks ran", task, moment, numRunningAt(moment)))
			}
		}
	}

	return broken
}

// Every small graph is checked against the rules of the failure modes, so that no case depends on somebody thinking of it.
func TestRunGraphSync_EverySmallGraph(t *testing.T) {
	t.Parallel()

	tasks := []string{"a", "b", "c", "d"}
	for name, mode := range failureModes() {
		for _, m := range limitedModes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()

				for i, deps := range smallGraphs(tasks) {
					for j, failing := range failureCombinations(tasks) {
						out := &logBuffer{}
						r := &graphRun{
							deps:       deps,
							failing:    failing,
							mode:       mode,
							inline:     m.inline,
							variant:    i + j,
							out:        out,
							numStarts:  make(map[string]int),
							outcomes:   make(map[string]string),
							workedLate: make(map[string]struct{}),
						}
						err := concurrency.RunGraphLimitedSync(m.ctx(out), tasks, depsOf(deps), r.run, mode, m.limit)

						wantErr := r.check(tasks)
						require.Empty(t, r.broken, "dependencies %v, failing %v", deps, failing)
						require.ElementsMatch(t, r.wantLogged, loggedErrors(t, out), "dependencies %v, failing %v", deps, failing)
						if len(r.wantLogged) == 0 {
							require.NoError(t, err, "dependencies %v, failing %v", deps, failing)

							continue
						}
						require.EqualError(t, err, wantErr, "dependencies %v, failing %v", deps, failing)
					}
				}
			})
		}
	}
}

func TestRunGraph_TaskListedTwiceRunsOnce(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var ran taskLog
			tasks := []string{"a", "b", "a"}
			deps := map[string][]string{"b": {"a"}}
			err := concurrency.RunGraphLimited(m.ctx(out), tasks, depsOf(deps), func(_ context.Context, task string) error {
				ran.add(task)

				return errors.New("boom-" + task)
			}, concurrency.FailureModeSkipDependents, m.limit)

			require.EqualError(t, err, "1 of 2 tasks failed, 1 skipped")
			require.Equal(t, []string{"a"}, ran.sorted())
			require.Equal(t, []string{"boom-a"}, loggedErrors(t, out))
		})
	}
}

func TestRunGraph_FailureLoggedWithRunnerContext(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			c := log.WithValues(m.ctx(out), "op", "build")
			err := concurrency.RunGraph(c, []string{"a"}, depsOf(nil), func(context.Context, string) error {
				return errors.New("boom")
			}, concurrency.FailureModeSkipDependents)
			require.Error(t, err)
			require.Contains(t, out.String(), "error=boom op=build")
		})
	}
}

func TestRunGraph_Nested(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			boom := errors.New("boom")
			err := concurrency.RunGraphLimited(m.ctx(out), []string{"outer", "last"}, depsOf(map[string][]string{"last": {"outer"}}),
				func(ctx context.Context, _ string) error {
					inErr := concurrency.RunGraph(ctx, []string{"a", "b"}, depsOf(nil), func(_ context.Context, task string) error {
						if task == "a" {
							return boom
						}

						return nil
					}, concurrency.FailureModeSkipDependents)
					if inErr != nil {
						return fmt.Errorf("cannot do inner work: %w", inErr)
					}

					return nil
				}, concurrency.FailureModeSkipDependents, m.limit)

			require.EqualError(t, err, "1 of 2 tasks failed, 1 skipped")
			require.ErrorIs(t, err, boom)
			require.Equal(t, []string{"boom", "cannot do inner work: 1 of 2 tasks failed"}, loggedErrors(t, out))
		})
	}
}

func TestRunGraph_CancelCauseDropped(t *testing.T) {
	t.Parallel()
	cause := errors.New("terminated signal received")

	tests := []struct {
		name       string
		finish     func(ctx context.Context) error
		wantErr    string
		wantLogged []string
	}{
		{
			name: "interrupted",
			finish: func(ctx context.Context) error {
				return fmt.Errorf("cannot work: %w", ctx.Err())
			},
			wantErr:    "2 of 2 tasks failed",
			wantLogged: []string{"cannot work: context canceled", "cannot work: context canceled"},
		},
		{
			name: "finished anyway",
			finish: func(context.Context) error {
				return nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			cancelCtx, cancel := context.WithCancelCause(loggingCtx(out))
			var started sync.WaitGroup
			started.Add(2)
			go func() {
				started.Wait()
				cancel(cause)
			}()
			err := concurrency.RunGraph(cancelCtx, []string{"a", "b"}, depsOf(nil), func(ctx context.Context, _ string) error {
				started.Done()
				<-ctx.Done()

				return tt.finish(ctx)
			}, concurrency.FailureModeSkipDependents)

			require.Equal(t, tt.wantLogged, loggedErrors(t, out))
			if tt.wantErr == "" {
				require.NoError(t, err)

				return
			}
			require.EqualError(t, err, tt.wantErr)
			require.NotErrorIs(t, err, cause)
		})
	}
}

func TestRunGraph_CancelStartsNoDependents(t *testing.T) {
	t.Parallel()
	cause := errors.New("terminated signal received")

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			cancelCtx, cancel := context.WithCancelCause(m.ctx(out))
			var ran taskLog
			var err error
			requireReturns(t, func() {
				tasks := []string{"a", "b", "c"}
				deps := map[string][]string{"b": {"a"}, "c": {"b"}}
				err = concurrency.RunGraphLimited(cancelCtx, tasks, depsOf(deps), func(_ context.Context, task string) error {
					ran.add(task)
					cancel(cause)

					return nil
				}, concurrency.FailureModeSkipDependents, m.limit)
			})

			require.EqualError(t, err, "1 of 3 tasks failed, 1 skipped")
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, cause)
			require.Equal(t, []string{"a"}, ran.sorted())
			require.Equal(t, []string{"cannot start task: context canceled"}, loggedErrors(t, out))
		})
	}
}

// cancelPoint is where a run is canceled, in the function or in the result function of a task. No task means before the run.
type cancelPoint struct {
	task     string
	inResult bool
}

func cancelPoints(tasks []string) []cancelPoint {
	points := make([]cancelPoint, 0, len(tasks)*2+1)
	points = append(points, cancelPoint{})
	for _, task := range tasks {
		for _, inResult := range []bool{false, true} {
			points = append(points, cancelPoint{
				task:     task,
				inResult: inResult,
			})
		}
	}

	return points
}

// dependsOn reports whether task depends on target, directly or through other tasks.
func dependsOn(deps map[string][]string, task, target string) bool {
	return slices.ContainsFunc(deps[task], func(d string) bool { return d == target || dependsOn(deps, d, target) })
}

// canceledRun runs the tasks of a graph, cancels the run at a given point, and collects every rule that is broken.
// No task fails by itself.
type canceledRun struct {
	deps       map[string][]string
	mode       concurrency.FailureMode
	sequential bool
	point      cancelPoint
	cancel     context.CancelFunc

	mtx       sync.Mutex
	canceled  bool
	numStarts map[string]int
	numSyncs  map[string]int
	broken    []string
}

func (r *canceledRun) reach(point cancelPoint) {
	if point == r.point {
		r.canceled = true
		r.cancel()
	}
}

func (r *canceledRun) run(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	// Any other parallel task can be canceled between its start and this line.
	mustNotStart := r.sequential || r.point.task == "" || dependsOn(r.deps, task, r.point.task)
	if r.canceled && mustNotStart {
		r.broken = append(r.broken, task+" started after the cancel")
	}
	r.numStarts[task]++
	r.reach(cancelPoint{
		task: task,
	})

	return func() error {
		r.mtx.Lock()
		defer r.mtx.Unlock()

		r.numSyncs[task]++
		r.reach(cancelPoint{
			task:     task,
			inResult: true,
		})

		return nil
	}, nil
}

// check adds the rules broken by the end of the run and returns what has to be returned if numFailed failures were logged.
func (r *canceledRun) check(tasks []string, numFailed int) string {
	r.mtx.Lock()
	defer r.mtx.Unlock()

	numNotStarted := 0
	numReady := 0
	for _, task := range tasks {
		if r.numStarts[task] > 1 || r.numSyncs[task] != r.numStarts[task] {
			r.broken = append(r.broken,
				fmt.Sprintf("%s started %d times, its result function %d times", task, r.numStarts[task], r.numSyncs[task]))
		}
		if r.numStarts[task] > 0 {
			continue
		}

		numNotStarted++
		if !slices.ContainsFunc(r.deps[task], func(d string) bool { return r.numStarts[d] == 0 }) {
			numReady++
		}
	}
	if numNotStarted == 0 && numFailed == 0 {
		return ""
	}

	// The tasks that did not start failed if it was their turn, and were skipped otherwise.
	var broken bool
	switch r.mode {
	case concurrency.FailureModeSkipDependents:
		broken = numFailed != numReady
	case concurrency.FailureModeStop:
		broken = numFailed == 0 || numFailed > numReady
	case concurrency.FailureModeContinue:
		broken = numFailed != numNotStarted
	}
	if broken {
		r.broken = append(r.broken,
			fmt.Sprintf("%d tasks failed, %d did not start, %d of them were ready", numFailed, numNotStarted, numReady))
	}

	wantErr := fmt.Sprintf("%d of %d tasks failed", numFailed, len(tasks))
	if numNotStarted > numFailed {
		wantErr += fmt.Sprintf(", %d skipped", numNotStarted-numFailed)
	}

	return wantErr
}

// Every small graph is canceled at every point, so that no hang depends on somebody thinking of it.
func TestRunGraphSync_CancelEverySmallGraph(t *testing.T) {
	t.Parallel()

	tasks := []string{"a", "b", "c", "d"}
	for name, mode := range failureModes() {
		for _, m := range limitedModes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()

				for _, deps := range smallGraphs(tasks) {
					for _, point := range cancelPoints(tasks) {
						out := &logBuffer{}
						cancelCtx, cancel := context.WithCancel(m.ctx(out))
						r := &canceledRun{
							deps:       deps,
							mode:       mode,
							sequential: m.sequential(),
							point:      point,
							cancel:     cancel,
							numStarts:  make(map[string]int),
							numSyncs:   make(map[string]int),
						}
						r.reach(cancelPoint{})

						var err error
						requireReturns(t, func() {
							err = concurrency.RunGraphLimitedSync(cancelCtx, tasks, depsOf(deps), r.run, mode, m.limit)
						}, "dependencies %v, canceled at %+v", deps, point)

						logged := loggedErrors(t, out)
						wantErr := r.check(tasks, len(logged))
						require.Empty(t, r.broken, "dependencies %v, canceled at %+v", deps, point)
						for _, text := range logged {
							require.Equal(t, "cannot start task: context canceled", text)
						}
						if wantErr == "" {
							require.NoError(t, err, "dependencies %v, canceled at %+v", deps, point)

							continue
						}
						require.EqualError(t, err, wantErr, "dependencies %v, canceled at %+v", deps, point)
						require.ErrorIs(t, err, context.Canceled)
					}
				}
			})
		}
	}
}

func TestNewTaskRunner_WithoutTasks(t *testing.T) {
	t.Parallel()

	r, err := concurrency.NewTaskRunner(ctx(), concurrency.FailureModeContinue)
	require.NoError(t, err)
	require.NoError(t, r.Wait())
	r.Close()
}

// These tasks all need each other, so they only get done if nothing limits how many run at once.
func TestNewTaskRunner_NoLimit(t *testing.T) {
	t.Parallel()

	r, err := concurrency.NewTaskRunner(ctx(), concurrency.FailureModeContinue)
	require.NoError(t, err)
	const n = 100
	var all sync.WaitGroup
	all.Add(n)
	for range n {
		r.StartTask(func(context.Context) error {
			all.Done()
			all.Wait()

			return nil
		})
	}
	requireReturns(t, func() {
		err = r.Wait()
	})
	require.NoError(t, err)
}

func TestStartTask_Parallel(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 0)
	start := time.Now()
	for range 3 {
		r.StartTask(func(context.Context) error {
			time.Sleep(time.Millisecond * 100)

			return nil
		})
	}
	err := r.Wait()
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Millisecond*250)
}

func TestStartTask_Inline(t *testing.T) {
	t.Parallel()
	c := concurrency.WithInlineMode(ctx(), true)
	r := newRunner(c, concurrency.FailureModeContinue, 0)

	var order []int
	r.StartTask(func(context.Context) error { order = append(order, 1); return nil })
	r.StartTask(func(context.Context) error { order = append(order, 2); return nil })
	r.StartTask(func(context.Context) error { order = append(order, 3); return nil })
	err := r.Wait()
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3}, order)
}

func TestStartTask_AllSuccess(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			r.StartTask(func(context.Context) error { return nil })
			r.StartTask(func(context.Context) error { return nil })
			require.NoError(t, r.Wait())
			require.Empty(t, out.String())
		})
	}
}

func TestStartTask_Failures(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			err1 := errors.New("err1")
			err2 := errors.New("err2")

			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			r.StartTask(func(context.Context) error { return err1 })
			r.StartTask(func(context.Context) error { return nil })
			r.StartTask(func(context.Context) error { return err2 })
			err := r.Wait()

			require.EqualError(t, err, "2 of 3 tasks failed")
			require.ElementsMatch(t, []error{err1, err2}, failedTasks(t, err))
			require.ElementsMatch(t, []string{"err1", "err2"}, loggedErrors(t, out))
		})
	}
}

func TestStartTask_FailureLoggedBeforeWait(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			r.StartTask(func(context.Context) error { return errors.New("boom") })
			require.Eventually(t, func() bool {
				return strings.Contains(out.String(), "boom")
			}, time.Second*10, time.Millisecond)
			require.Error(t, r.Wait())
		})
	}
}

func TestStartTask_FailureLoggedWithRunnerContext(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			r := newRunner(log.WithValues(m.ctx(out), "op", "publish"), concurrency.FailureModeContinue, 0)
			r.StartTask(func(context.Context) error { return errors.New("boom") })
			require.Error(t, r.Wait())
			require.Contains(t, out.String(), "error=boom op=publish")
		})
	}
}

func TestStartTask_WaitTwice(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			r.StartTask(func(context.Context) error { return errors.New("boom") })
			require.EqualError(t, r.Wait(), "1 of 1 tasks failed")
			require.EqualError(t, r.Wait(), "1 of 1 tasks failed")
			require.Equal(t, []string{"boom"}, loggedErrors(t, out))
		})
	}
}

func TestStartTask_ConcurrentGo(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 0)

	var wg sync.WaitGroup
	for i := range 100 {
		wg.Go(func() {
			r.StartTask(func(context.Context) error {
				if i%2 == 0 {
					return nil
				}

				return errors.New("boom")
			})
		})
	}
	wg.Wait()

	err := r.Wait()
	require.EqualError(t, err, "50 of 100 tasks failed")
	require.Len(t, failedTasks(t, err), 50)
}

func TestStartTask_Limited_Limit1(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 1)
	var running atomic.Int32
	var maxRunning atomic.Int32

	for range 3 {
		r.StartTask(func(context.Context) error {
			cur := running.Add(1)
			for {
				old := maxRunning.Load()
				if cur <= old || maxRunning.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(time.Millisecond * 50)
			running.Add(-1)

			return nil
		})
	}
	err := r.Wait()
	require.NoError(t, err)
	require.Equal(t, int32(1), maxRunning.Load())
}

func TestStartTask_Limited_Limit0(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 0)
	start := time.Now()
	for range 3 {
		r.StartTask(func(context.Context) error {
			time.Sleep(time.Millisecond * 50)

			return nil
		})
	}
	err := r.Wait()
	require.NoError(t, err)
	require.Less(t, time.Since(start), time.Millisecond*120)
}

func TestStartTask_Limited_FailureDoesNotStopTheRest(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 2)
	var ran atomic.Int32
	for i := range 10 {
		r.StartTask(func(context.Context) error {
			ran.Add(1)
			if i < 3 {
				return errors.New("boom")
			}

			return nil
		})
	}
	require.EqualError(t, r.Wait(), "3 of 10 tasks failed")
	require.Equal(t, int32(10), ran.Load())
}

func TestStartTaskSync_Parallel(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 0)
	var resultCalled atomic.Int32

	for range 3 {
		r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
			time.Sleep(time.Millisecond * 50)

			return func() error {
				resultCalled.Add(1)

				return nil
			}, nil
		})
	}
	err := r.Wait()
	require.NoError(t, err)
	require.Equal(t, int32(3), resultCalled.Load())
}

func TestStartTaskSync_Inline(t *testing.T) {
	t.Parallel()
	c := concurrency.WithInlineMode(ctx(), true)
	r := newRunner(c, concurrency.FailureModeContinue, 0)

	var order []int
	r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
		order = append(order, 1)

		return func() error { order = append(order, 2); return nil }, nil
	})
	r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
		order = append(order, 3)

		return func() error { order = append(order, 4); return nil }, nil
	})
	err := r.Wait()
	require.NoError(t, err)
	require.Equal(t, []int{1, 2, 3, 4}, order)
}

func TestStartTaskSync_NilResultFunc(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newRunner(m.ctx(&logBuffer{}), concurrency.FailureModeContinue, 0)
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return nil, nil
			})
			require.NoError(t, r.Wait())
		})
	}
}

func TestStartTaskSync_ResultsSerialized(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newRunner(m.ctx(&logBuffer{}), concurrency.FailureModeContinue, 0)

			// Nothing guards the slice, so overlapping result functions are a data race.
			var results []string
			for i := range 50 {
				r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
					return func() error {
						results = append(results, strconv.Itoa(i))
						if i < 10 {
							return errors.New("boom")
						}

						return nil
					}, nil
				})
			}
			require.EqualError(t, r.Wait(), "10 of 50 tasks failed")
			require.Len(t, results, 50, "a failed result must not stop the remaining ones")
		})
	}
}

func TestStartTaskSync_Failures(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			runErr := errors.New("run failed")
			resultErr := errors.New("result failed")

			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return nil, runErr
			})
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return func() error { return resultErr }, nil
			})
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return func() error { return nil }, nil
			})
			err := r.Wait()

			require.EqualError(t, err, "2 of 3 tasks failed")
			require.ElementsMatch(t, []error{runErr, resultErr}, failedTasks(t, err))
			require.ElementsMatch(t, []string{"run failed", "result failed"}, loggedErrors(t, out))
		})
	}
}

func TestStartTaskSync_FailedRunDropsItsResult(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var resultCalled atomic.Bool
			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return func() error {
					resultCalled.Store(true)

					return errors.New("result failed")
				}, errors.New("run failed")
			})
			require.EqualError(t, r.Wait(), "1 of 1 tasks failed")
			require.False(t, resultCalled.Load())
			require.Equal(t, []string{"run failed"}, loggedErrors(t, out))
		})
	}
}

func TestStartTaskSync_Limited_Limit1(t *testing.T) {
	t.Parallel()
	r := newRunner(ctx(), concurrency.FailureModeContinue, 1)
	var ran atomic.Int32
	for range 3 {
		r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
			ran.Add(1)

			return nil, nil
		})
	}
	require.NoError(t, r.Wait())
	require.Equal(t, int32(3), ran.Load())
}

// A task keeps its place until its result function is done, so the next one starts only then.
func TestStartTaskSync_Limited_ResultKeepsThePlace(t *testing.T) {
	t.Parallel()

	for _, inline := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline %v", inline), func(t *testing.T) {
			t.Parallel()
			r := newRunner(concurrency.WithInlineMode(ctx(), inline), concurrency.FailureModeContinue, 1)
			const resultDuration = time.Millisecond * 10
			begin := time.Now()
			starts := make([]time.Duration, 3)
			for i := range starts {
				r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
					starts[i] = time.Since(begin)

					return func() error {
						time.Sleep(resultDuration)

						return nil
					}, nil
				})
			}

			require.NoError(t, r.Wait())
			require.GreaterOrEqual(t, starts[1], resultDuration)
			require.GreaterOrEqual(t, starts[2], resultDuration*2)
		})
	}
}

func TestStartTask_Nested(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			boom1 := errors.New("boom1")
			boom2 := errors.New("boom2")

			outer := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			outer.StartTask(func(ctx context.Context) error {
				inner := newRunner(ctx, concurrency.FailureModeContinue, 0)
				inner.StartTask(func(context.Context) error { return boom1 })
				inner.StartTask(func(context.Context) error { return boom2 })
				inner.StartTask(func(context.Context) error { return nil })
				err := inner.Wait()
				if err != nil {
					return fmt.Errorf("cannot do inner work: %w", err)
				}

				return nil
			})
			outer.StartTask(func(context.Context) error { return nil })
			err := outer.Wait()

			// The inner runner is a single failed task of the outer one, logged there as one line.
			require.EqualError(t, err, "1 of 2 tasks failed")
			require.Len(t, failedTasks(t, err), 1)
			require.ErrorIs(t, err, boom1)
			require.ErrorIs(t, err, boom2)

			logged := loggedErrors(t, out)
			require.Len(t, logged, 3)
			require.ElementsMatch(t, []string{"boom1", "boom2"}, logged[:2])
			require.Equal(t, "cannot do inner work: 2 of 3 tasks failed", logged[2])
		})
	}
}

func TestStartTaskSync_Nested(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			boom := errors.New("boom")

			outer := newRunner(m.ctx(out), concurrency.FailureModeContinue, 0)
			outer.StartTaskSync(func(ctx context.Context) (concurrency.ResultSyncFunc, error) {
				inner := newRunner(ctx, concurrency.FailureModeContinue, 0)
				inner.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
					return func() error { return boom }, nil
				})

				return nil, inner.Wait()
			})
			err := outer.Wait()

			require.EqualError(t, err, "1 of 1 tasks failed")
			require.ErrorIs(t, err, boom)
			require.Equal(t, []string{"boom", "1 of 1 tasks failed"}, loggedErrors(t, out))
		})
	}
}

type waiter interface {
	Wait() error
}

// starters returns one function per place in a task where work can run. Each creates a runner and starts a single task.
func starters() map[string]func(context.Context, func(context.Context) error) waiter {
	return map[string]func(context.Context, func(context.Context) error) waiter{
		"task": func(ctx context.Context, work func(context.Context) error) waiter {
			r := newRunner(ctx, concurrency.FailureModeContinue, 0)
			r.StartTask(work)

			return r
		},
		"limited task": func(ctx context.Context, work func(context.Context) error) waiter {
			r := newRunner(ctx, concurrency.FailureModeContinue, 1)
			r.StartTask(work)

			return r
		},
		"sync task": func(ctx context.Context, work func(context.Context) error) waiter {
			r := newRunner(ctx, concurrency.FailureModeContinue, 0)
			r.StartTaskSync(func(ctx context.Context) (concurrency.ResultSyncFunc, error) {
				return nil, work(ctx)
			})

			return r
		},
		"limited sync task": func(ctx context.Context, work func(context.Context) error) waiter {
			r := newRunner(ctx, concurrency.FailureModeContinue, 1)
			r.StartTaskSync(func(ctx context.Context) (concurrency.ResultSyncFunc, error) {
				return nil, work(ctx)
			})

			return r
		},
		"result function": func(ctx context.Context, work func(context.Context) error) waiter {
			r := newRunner(ctx, concurrency.FailureModeContinue, 0)
			r.StartTaskSync(func(ctx context.Context) (concurrency.ResultSyncFunc, error) {
				return func() error { return work(ctx) }, nil
			})

			return r
		},
	}
}

func TestStartTask_CancelCauseDropped(t *testing.T) {
	t.Parallel()
	cause := errors.New("terminated signal received")

	for name, start := range starters() {
		t.Run(name+" interrupted", func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			cancelCtx, cancel := context.WithCancelCause(loggingCtx(out))
			started := make(chan struct{})
			r := start(cancelCtx, func(ctx context.Context) error {
				close(started)
				<-ctx.Done()

				return fmt.Errorf("cannot work: %w", ctx.Err())
			})
			<-started
			cancel(cause)
			err := r.Wait()

			require.EqualError(t, err, "1 of 1 tasks failed")
			require.ErrorIs(t, err, context.Canceled)
			require.NotErrorIs(t, err, cause)
			require.Equal(t, []string{"cannot work: context canceled"}, loggedErrors(t, out))
		})

		t.Run(name+" finished anyway", func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			cancelCtx, cancel := context.WithCancelCause(loggingCtx(out))
			started := make(chan struct{})
			r := start(cancelCtx, func(ctx context.Context) error {
				close(started)
				<-ctx.Done()

				return nil
			})
			<-started
			cancel(cause)

			require.NoError(t, r.Wait())
			require.Empty(t, out.String())
		})
	}
}

func TestStartTask_CancelReachesRunningTask(t *testing.T) {
	t.Parallel()

	for name, start := range starters() {
		for _, m := range modes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				cancelCtx, cancel := context.WithCancel(m.ctx(out))
				defer cancel()
				err := start(cancelCtx, func(ctx context.Context) error {
					cancel()

					return ctx.Err()
				}).Wait()

				require.EqualError(t, err, "1 of 1 tasks failed")
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, []string{"context canceled"}, loggedErrors(t, out))
			})
		}
	}
}

func TestStartTask_NothingStartsAfterCancel(t *testing.T) {
	t.Parallel()
	cause := errors.New("terminated signal received")

	for name, start := range starters() {
		for _, m := range modes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				cancelCtx, cancel := context.WithCancelCause(m.ctx(out))
				cancel(cause)
				var ran atomic.Bool
				err := start(cancelCtx, func(context.Context) error {
					ran.Store(true)

					return nil
				}).Wait()

				require.False(t, ran.Load())
				require.EqualError(t, err, "1 of 1 tasks failed")
				require.ErrorIs(t, err, context.Canceled)
				require.NotErrorIs(t, err, cause)
				require.Equal(t, []string{"cannot start task: context canceled"}, loggedErrors(t, out))
			})
		}
	}
}

func TestStartTask_NothingStartsAfterDeadline(t *testing.T) {
	t.Parallel()
	out := &logBuffer{}
	deadlineCtx, cancel := context.WithDeadline(loggingCtx(out), time.Now().Add(-time.Second))
	defer cancel()
	r := newRunner(deadlineCtx, concurrency.FailureModeContinue, 0)
	r.StartTask(func(context.Context) error { return nil })

	require.ErrorIs(t, r.Wait(), context.DeadlineExceeded)
	require.Equal(t, []string{"cannot start task: context deadline exceeded"}, loggedErrors(t, out))
}

// runners returns a constructor per way to start a task. Each returns the runner and a function that starts a task with it.
func runners() map[string]func(context.Context, int) (func(func()), waiter) {
	return map[string]func(context.Context, int) (func(func()), waiter){
		"task": func(ctx context.Context, limit int) (func(func()), waiter) {
			r := newRunner(ctx, concurrency.FailureModeContinue, limit)

			return func(work func()) {
				r.StartTask(func(context.Context) error {
					work()

					return nil
				})
			}, r
		},
		"sync task": func(ctx context.Context, limit int) (func(func()), waiter) {
			r := newRunner(ctx, concurrency.FailureModeContinue, limit)

			return func(work func()) {
				r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
					work()

					return nil, nil
				})
			}, r
		},
	}
}

func TestStartTask_Limited_CancelReachesQueuedTasks(t *testing.T) {
	t.Parallel()

	for name, newRunner := range runners() {
		for _, m := range modes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				cancelCtx, cancel := context.WithCancel(m.ctx(out))
				defer cancel()
				queued := make(chan struct{})
				start, r := newRunner(cancelCtx, 1)
				start(func() {
					// An inline task runs before the others are queued.
					if !m.inline {
						<-queued
					}
					cancel()
				})
				var ran atomic.Int32
				for range 5 {
					start(func() { ran.Add(1) })
				}
				close(queued)

				require.EqualError(t, r.Wait(), "5 of 6 tasks failed")
				require.Zero(t, ran.Load())
				require.Equal(t, slices.Repeat([]string{"cannot start task: context canceled"}, 5), loggedErrors(t, out))
			})
		}
	}
}

func TestStartTask_ForgottenWaitLeaksNothing(t *testing.T) {
	t.Parallel()

	endings := map[string]func(context.Context) error{
		"failure": func(context.Context) error { return errors.New("boom") },
		"panic":   func(context.Context) error { panic("boom") },
		"exit": func(context.Context) error {
			runtime.Goexit()

			return nil
		},
	}
	for name, start := range starters() {
		for ending, work := range endings {
			t.Run(name+" "+ending, func(t *testing.T) {
				t.Parallel()

				// Every goroutine of the runner holds the log output. Once the output is collected, none of them is left.
				out := &logBuffer{}
				collected := make(chan struct{})
				runtime.AddCleanup(out, func(done chan struct{}) { close(done) }, collected)
				start(loggingCtx(out), work)

				require.Eventually(t, func() bool {
					runtime.GC()
					select {
					case <-collected:
						return true
					default:
						return false
					}
				}, time.Second*10, time.Millisecond)
			})
		}
	}
}

func TestStartTask_PanicFailsTheTask(t *testing.T) {
	t.Parallel()

	for name, start := range starters() {
		for _, m := range modes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				r := start(m.ctx(out), func(context.Context) error {
					panicInTask("boom")

					return nil
				})
				for range 2 {
					err := r.Wait()
					require.EqualError(t, err, "1 of 1 tasks failed")
					requirePanic(t, "boom", err, out)
				}
			})
		}
	}
}

func TestStartTask_PanicLoggedWithRunnerContext(t *testing.T) {
	t.Parallel()

	for name, start := range starters() {
		for _, m := range modes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				require.Error(t, start(log.WithValues(m.ctx(out), "op", "publish"), func(context.Context) error { panic("boom") }).Wait())
				require.Equal(t, 2, strings.Count(out.String(), " op=publish\n"), "expected it on the panic and on the failed task")
			})
		}
	}
}

// Both ends of a pipe are tasks of one runner. If a third task goes wrong between them, the second one still has to start.
func TestStartTask_TasksThatNeedEachOther(t *testing.T) {
	t.Parallel()

	breakdowns := map[string]func(){
		"panic": func() { panic("boom") },
		"exit":  runtime.Goexit,
	}
	for name, newRunner := range runners() {
		for breakdownName, breakDown := range breakdowns {
			t.Run(name+" "+breakdownName, func(t *testing.T) {
				t.Parallel()
				start, runner := newRunner(loggingCtx(&logBuffer{}), 0)
				r, w := io.Pipe()
				start(func() {
					_, err := w.Write([]byte("text"))
					_ = w.CloseWithError(err)
				})
				brokenDown := make(chan struct{})
				start(func() {
					defer close(brokenDown)
					breakDown()
				})
				<-brokenDown
				var read atomic.Value
				start(func() {
					text, _ := io.ReadAll(r)
					read.Store(string(text))
				})
				var err error
				requireReturns(t, func() {
					err = runner.Wait()
				})

				require.EqualError(t, err, "1 of 3 tasks failed")
				require.Equal(t, "text", read.Load())
			})
		}
	}
}

// A failed require in a task ends its goroutine with runtime.Goexit, so the task never returns.
func TestStartTask_TaskThatDoesNotReturnFails(t *testing.T) {
	t.Parallel()

	for name, start := range starters() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			r := start(loggingCtx(out), func(context.Context) error {
				runtime.Goexit()

				return nil
			})

			require.EqualError(t, r.Wait(), "1 of 1 tasks failed")
			require.EqualError(t, r.Wait(), "1 of 1 tasks failed")
			require.Equal(t, []string{"task did not return"}, loggedErrors(t, out))
		})
	}
}

// An inline task runs in the goroutine of the caller and ends that one too. The caller's deferred functions still have to learn that the
// task failed.
func TestStartTask_Inline_TaskThatDoesNotReturnFails(t *testing.T) {
	t.Parallel()

	constructors := runners()
	constructors["result function"] = func(ctx context.Context, limit int) (func(func()), waiter) {
		r := newRunner(ctx, concurrency.FailureModeContinue, limit)

		return func(work func()) {
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return func() error {
					work()

					return nil
				}, nil
			})
		}, r
	}
	for name, newRunner := range constructors {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			start, r := newRunner(concurrency.WithInlineMode(loggingCtx(out), true), 0)

			var err error
			var loggedBeforeWait string
			var returned bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() {
					loggedBeforeWait = out.String()
					err = r.Wait()
				}()

				start(func() {})
				start(runtime.Goexit)
				returned = true
			}()
			<-done

			require.False(t, returned)
			require.EqualError(t, err, "1 of 2 tasks failed")
			require.Contains(t, loggedBeforeWait, "task did not return")
			require.Equal(t, []string{"task did not return"}, loggedErrors(t, out))
		})
	}
}

func TestStartTask_BreakdownsKeepTheOtherTasks(t *testing.T) {
	t.Parallel()

	breakdowns := map[string]func(){
		"panic: boom":         func() { panic("boom") },
		"task did not return": runtime.Goexit,
	}
	for name, newRunner := range runners() {
		for wantLogged, breakDown := range breakdowns {
			for _, limit := range []int{0, 1} {
				t.Run(fmt.Sprintf("%s %s limit %d", name, wantLogged, limit), func(t *testing.T) {
					t.Parallel()
					out := &logBuffer{}
					start, r := newRunner(loggingCtx(out), limit)
					for range 3 {
						start(breakDown)
					}
					var numReturned atomic.Int32
					for range 20 {
						start(func() { numReturned.Add(1) })
					}

					require.EqualError(t, r.Wait(), "3 of 23 tasks failed")
					require.Equal(t, int32(20), numReturned.Load())
					require.Equal(t, slices.Repeat([]string{wantLogged}, 3), loggedErrors(t, out))
				})
			}
		}
	}
}

func TestStartTaskSync_BreakdownsKeepTheOtherResults(t *testing.T) {
	t.Parallel()

	breakdowns := map[string]func(){
		"panic: boom":         func() { panic("boom") },
		"task did not return": runtime.Goexit,
	}
	for wantLogged, breakDown := range breakdowns {
		t.Run(wantLogged, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			r := newRunner(loggingCtx(out), concurrency.FailureModeContinue, 0)

			// All of these need their turn after the breakdown.
			breakingDown := make(chan struct{})
			var numResults atomic.Int32
			for range 50 {
				r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
					<-breakingDown

					return func() error {
						numResults.Add(1)

						return nil
					}, nil
				})
			}
			r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
				return func() error {
					close(breakingDown)
					breakDown()

					return nil
				}, nil
			})
			var err error
			requireReturns(t, func() {
				err = r.Wait()
			})

			require.EqualError(t, err, "1 of 51 tasks failed")
			require.Equal(t, int32(50), numResults.Load())
			require.Equal(t, []string{wantLogged}, loggedErrors(t, out))
		})
	}
}

func TestNewTaskRunner_InvalidConfig(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			for _, failureMode := range []concurrency.FailureMode{-1, 0, 4} {
				wantErr := fmt.Sprintf("invalid failure mode %d", failureMode)
				r, err := concurrency.NewTaskRunner(m.ctx(out), failureMode)
				require.EqualError(t, err, wantErr)
				require.Nil(t, r)

				r, err = concurrency.NewLimitedTaskRunner(m.ctx(out), failureMode, 1)
				require.EqualError(t, err, wantErr)
				require.Nil(t, r)
			}

			r, err := concurrency.NewLimitedTaskRunner(m.ctx(out), concurrency.FailureModeStop, -1)
			require.EqualError(t, err, "invalid limit -1")
			require.Nil(t, r)
			require.Empty(t, out.String(), "an error that is not a failed task is only returned")
		})
	}
}

// An invalid graph starts nothing, not even the tasks that are fine. The other tasks of the runner go on.
func TestStartGraph_InvalidStartsNothing(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		deps    func(string) ([]string, error)
		wantErr string
	}{
		"cycle": {
			deps:    depsOf(map[string][]string{"b": {"c"}, "c": {"b"}}),
			wantErr: "cycle",
		},
		"missing dependency": {
			deps:    depsOf(map[string][]string{"c": {"x"}}),
			wantErr: "task depends on a task that is not in the graph",
		},
		"dependencies error": {
			deps: func(task string) ([]string, error) {
				if task == "c" {
					return nil, errors.New("boom")
				}

				return nil, nil
			},
			wantErr: "cannot get task dependencies: boom",
		},
	}
	for name, tt := range tests {
		for _, m := range limitedModes() {
			t.Run(name+" "+m.name, func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				var ran taskLog
				r := newRunner(m.ctx(out), concurrency.FailureModeStop, m.limit)
				returned := make(chan struct{})
				before := r.StartTask(func(context.Context) error {
					if !m.inline {
						<-returned
					}
					ran.add("before")

					return nil
				})
				tasks, err := r.StartGraph([]string{"a", "b", "c"}, tt.deps, func(_ context.Context, task string) error {
					ran.add(task)

					return nil
				})
				close(returned)
				r.StartTask(func(context.Context) error {
					ran.add("after")

					return nil
				}, before)

				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, tasks)
				require.NoError(t, r.Wait())
				require.Equal(t, []string{"after", "before"}, ran.sorted())
				require.Empty(t, out.String(), "an error that is not a failed task is only returned")
			})
		}
	}
}

func TestStartGraph_TasksCanBeDependencies(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			var ran taskLog
			r := newRunner(m.ctx(&logBuffer{}), concurrency.FailureModeSkipDependents, m.limit)
			deps := map[string][]string{"b": {"a"}}
			tasks, err := r.StartGraph([]string{"b", "a", "b"}, depsOf(deps), func(_ context.Context, task string) error {
				time.Sleep(time.Millisecond)
				ran.add(task)

				return nil
			})
			require.NoError(t, err)
			require.Len(t, tasks, 2)

			var ranBefore []string
			r.StartTask(func(context.Context) error {
				ranBefore = ran.sorted()

				return nil
			}, tasks["a"], tasks["b"])
			require.NoError(t, r.Wait())
			require.Equal(t, []string{"a", "b"}, ranBefore)
		})
	}
}

// The function of a graph can start more tasks, because the runner exists before the first task starts.
func TestStartGraph_FunctionCanStartTasks(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()

			for range 100 {
				var ran taskLog
				record := func(task string) func(context.Context) error {
					return func(context.Context) error {
						ran.add(task)

						return nil
					}
				}
				r := newRunner(m.ctx(&logBuffer{}), concurrency.FailureModeSkipDependents, m.limit)
				deps := map[string][]string{"b": {"a"}, "c": {"a"}}
				_, err := r.StartGraph([]string{"a", "b", "c"}, depsOf(deps), func(ctx context.Context, task string) error {
					more := r.StartTask(record("more of " + task))
					r.StartTask(record("last of "+task), more)

					return record(task)(ctx)
				})
				require.NoError(t, err)
				require.NoError(t, r.Wait())
				wantRan := []string{"a", "b", "c", "last of a", "last of b", "last of c", "more of a", "more of b", "more of c"}
				require.Equal(t, wantRan, ran.sorted())
			}
		})
	}
}

// A runner knows no keys, so two graphs on it can have the same ones.
func TestStartGraph_SeveralGraphs(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			var ran taskLog
			record := func(graph string) func(context.Context, string) error {
				return func(_ context.Context, task string) error {
					ran.add(graph + " " + task)

					return nil
				}
			}
			r := newRunner(m.ctx(&logBuffer{}), concurrency.FailureModeSkipDependents, m.limit)
			first, err := r.StartGraph([]string{"a", "b"}, depsOf(map[string][]string{"b": {"a"}}), record("first"))
			require.NoError(t, err)
			var second map[string]*concurrency.Task
			second, err = r.StartGraph([]string{"a", "b"}, depsOf(map[string][]string{"a": {"b"}}), record("second"))
			require.NoError(t, err)

			var ranBefore []string
			r.StartTask(func(context.Context) error {
				ranBefore = ran.sorted()

				return nil
			}, first["b"], second["a"])
			require.NoError(t, r.Wait())
			require.Equal(t, []string{"first a", "first b", "second a", "second b"}, ranBefore)
		})
	}
}

// A running task can start a whole graph. If that is invalid, only the task fails.
func TestStartGraph_FromRunningTask(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		for _, valid := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s valid %v", m.name, valid), func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				var ran taskLog
				deps := map[string][]string{"b": {"a"}}
				if !valid {
					deps["a"] = []string{"b"}
				}
				r := newRunner(m.ctx(out), concurrency.FailureModeSkipDependents, m.limit)
				r.StartTask(func(context.Context) error {
					_, inErr := r.StartGraphSync([]string{"a", "b"}, depsOf(deps),
						func(_ context.Context, task string) (concurrency.ResultSyncFunc, error) {
							return func() error {
								ran.add(task)

								return nil
							}, nil
						})

					return inErr
				})
				err := r.Wait()

				if valid {
					require.NoError(t, err)
					require.Equal(t, []string{"a", "b"}, ran.sorted())

					return
				}
				require.EqualError(t, err, "1 of 1 tasks failed")
				require.Empty(t, ran.sorted())
				require.Len(t, loggedErrors(t, out), 1)
			})
		}
	}
}

func TestStartTask_AfterCompleteTask(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mode     concurrency.FailureMode
		firstErr error
		wantErr  string
		wantRan  []string
	}{
		{
			mode:    concurrency.FailureModeSkipDependents,
			wantRan: []string{"b", "c"},
		},
		{
			mode:     concurrency.FailureModeSkipDependents,
			firstErr: errors.New("boom"),
			wantErr:  "1 of 4 tasks failed, 2 skipped",
			wantRan:  []string{"d"},
		},
		{
			mode:     concurrency.FailureModeStop,
			firstErr: errors.New("boom"),
			wantErr:  "1 of 4 tasks failed, 3 skipped",
		},
		{
			mode:     concurrency.FailureModeContinue,
			firstErr: errors.New("boom"),
			wantErr:  "1 of 4 tasks failed",
			wantRan:  []string{"b", "c", "d"},
		},
	}
	for _, tt := range tests {
		for _, m := range limitedModes() {
			t.Run(fmt.Sprintf("mode %d error %v %s", tt.mode, tt.firstErr, m.name), func(t *testing.T) {
				t.Parallel()
				var ran taskLog
				record := func(task string) func(context.Context) error {
					return func(context.Context) error {
						ran.add(task)

						return nil
					}
				}
				r := newRunner(m.ctx(&logBuffer{}), tt.mode, m.limit)
				a := r.StartTask(func(context.Context) error { return tt.firstErr })
				firstErr := r.Wait()
				require.Equal(t, tt.firstErr == nil, firstErr == nil)

				b := r.StartTask(record("b"), a)
				r.StartTask(record("c"), a, b)
				if tt.firstErr != nil {
					r.StartTask(record("d"))
				}
				err := r.Wait()
				if tt.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tt.wantErr)
				}
				require.ElementsMatch(t, tt.wantRan, ran.sorted())
			})
		}
	}
}

func TestStartTask_AfterRunningTask(t *testing.T) {
	t.Parallel()

	for _, limit := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			t.Parallel()
			r := newRunner(ctx(), concurrency.FailureModeSkipDependents, limit)
			release := make(chan struct{})
			var released, ran atomic.Bool
			a := r.StartTask(func(context.Context) error {
				<-release

				return nil
			})
			// The same dependency twice changes nothing.
			b := r.StartTask(func(context.Context) error {
				if !released.Load() {
					return errors.New("started too early")
				}

				return nil
			}, a, a)
			r.StartTask(func(context.Context) error {
				ran.Store(true)

				return nil
			}, b)
			time.Sleep(time.Millisecond * 10)
			require.False(t, ran.Load())
			released.Store(true)
			close(release)

			require.NoError(t, r.Wait())
			require.True(t, ran.Load())
		})
	}
}

// A dependency that can only be a bug fails the task at once. The runner itself goes on.
func TestStartTask_InvalidDependency(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var ran taskLog
			record := func(task string) func(context.Context) error {
				return func(context.Context) error {
					ran.add(task)

					return nil
				}
			}
			foreign := newRunner(ctx(), concurrency.FailureModeSkipDependents, 0).StartTask(record("foreign"))
			r := newRunner(m.ctx(out), concurrency.FailureModeSkipDependents, m.limit)
			good := r.StartTask(record("good"))
			bad := r.StartTask(record("nil"), good, nil)
			r.StartTask(record("other runner"), foreign)
			r.StartTask(record("other runner, then nil"), foreign, nil)
			r.StartTask(record("dependent"), bad)
			r.StartTask(record("last"), good)

			const nilErr = "cannot start task: invalid dependency: must not be nil"
			const foreignErr = "cannot start task: invalid dependency: task belongs to another runner"
			require.EqualError(t, r.Wait(), "3 of 6 tasks failed, 1 skipped")
			require.ElementsMatch(t, []string{nilErr, foreignErr, foreignErr}, loggedErrors(t, out))
			require.Subset(t, []string{"foreign", "good", "last"}, ran.sorted())
			require.Subset(t, ran.sorted(), []string{"good", "last"})
		})
	}
}

// A running task can start others, from its function and from its result function, and they count like all the others.
func TestStartTask_FromRunningTask(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		for _, inResult := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s in result %v", m.name, inResult), func(t *testing.T) {
				t.Parallel()
				out := &logBuffer{}
				var order taskLog
				r := newRunner(m.ctx(out), concurrency.FailureModeSkipDependents, m.limit)
				grow := func() {
					page := r.StartTask(func(context.Context) error {
						order.add("page")

						return nil
					})
					upload := r.StartTask(func(context.Context) error {
						order.add("upload")

						return errors.New("boom")
					}, page)
					r.StartTask(func(context.Context) error {
						order.add("publish")

						return nil
					}, page, upload)
				}
				r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
					if !inResult {
						grow()
					}

					return func() error {
						if inResult {
							grow()
						}

						return nil
					}, nil
				})

				var err error
				requireReturns(t, func() {
					err = r.Wait()
				})
				require.EqualError(t, err, "1 of 4 tasks failed, 1 skipped")
				require.Equal(t, []string{"page", "upload"}, order.sorted())
				require.Equal(t, []string{"boom"}, loggedErrors(t, out))
			})
		}
	}
}

// Everything runs in the goroutine of the caller, so a task that is started by another one has to wait until that is complete.
func TestStartTask_Inline_FromRunningTask(t *testing.T) {
	t.Parallel()

	r := newRunner(concurrency.WithInlineMode(ctx(), true), concurrency.FailureModeSkipDependents, 0)
	var order []string
	r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
		order = append(order, "a starts")
		b := r.StartTask(func(context.Context) error {
			order = append(order, "b")

			return nil
		})
		r.StartTask(func(context.Context) error {
			order = append(order, "c")

			return nil
		}, b)
		order = append(order, "a ends")

		return func() error {
			order = append(order, "result of a")

			return nil
		}, nil
	})
	require.Equal(t, []string{"a starts", "a ends", "result of a", "b", "c"}, order)
	require.NoError(t, r.Wait())
}

// Inline tasks run in the goroutine that starts them. If that is another one than the one that waits, Wait still has to wait.
func TestWait_InlineTaskOfAnotherGoroutine(t *testing.T) {
	t.Parallel()

	r := newRunner(concurrency.WithInlineMode(ctx(), true), concurrency.FailureModeSkipDependents, 0)
	running := make(chan struct{})
	release := make(chan struct{})
	go r.StartTask(func(context.Context) error {
		close(running)
		<-release

		return errors.New("boom")
	})
	<-running
	var secondRan atomic.Bool
	r.StartTask(func(context.Context) error {
		secondRan.Store(true)

		return nil
	})
	require.False(t, secondRan.Load(), "only one inline task runs at a time")

	waited := make(chan error, 1)
	go func() { waited <- r.Wait() }()
	select {
	case err := <-waited:
		require.Fail(t, "Wait returned while a task was running", "error: %v", err)
	case <-time.After(time.Millisecond * 20):
	}
	close(release)
	require.EqualError(t, <-waited, "1 of 2 tasks failed")
	require.True(t, secondRan.Load())
}

// Many goroutines start tasks that depend on whatever is there already.
func TestStartTask_ConcurrentDependencies(t *testing.T) {
	t.Parallel()

	for _, limit := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			t.Parallel()
			r := newRunner(ctx(), concurrency.FailureModeSkipDependents, limit)

			type entry struct {
				task *concurrency.Task
				done *atomic.Bool
			}
			var mtx sync.Mutex
			var entries []entry
			var numRun atomic.Int32
			var starters sync.WaitGroup
			for i := range 8 {
				starters.Go(func() {
					//nolint:gosec // random test input needs no secure source
					random := rand.New(rand.NewPCG(uint64(i), 1))
					for range 200 {
						mtx.Lock()
						var deps []entry
						for range min(random.IntN(4), len(entries)) {
							deps = append(deps, entries[random.IntN(len(entries))])
						}
						mtx.Unlock()

						depTasks := make([]*concurrency.Task, 0, len(deps))
						for _, d := range deps {
							depTasks = append(depTasks, d.task)
						}
						done := &atomic.Bool{}
						task := r.StartTask(func(context.Context) error {
							for _, d := range deps {
								if !d.done.Load() {
									return errors.New("a dependency is not complete")
								}
							}
							numRun.Add(1)
							done.Store(true)

							return nil
						}, depTasks...)

						mtx.Lock()
						entries = append(entries, entry{
							task: task,
							done: done,
						})
						mtx.Unlock()
					}
				})
			}
			starters.Wait()

			require.NoError(t, r.Wait())
			require.Equal(t, int32(1600), numRun.Load())
		})
	}
}

// growingRun is a random graph that nobody knows at the start. The caller starts the first tasks, and running tasks start the others.
type growingRun struct {
	deps     [][]int
	failing  []bool
	inResult bool
	batch    int
	mode     concurrency.FailureMode
	runner   *concurrency.TaskRunner

	mtx            sync.Mutex
	tasks          []*concurrency.Task
	starts         map[int]time.Duration
	complete       map[int]struct{}
	failed         map[int]struct{}
	running        int
	mostAtOnce     int
	runningResults int
	broken         []string
}

// grow starts the next tasks. A task only depends on ones that are listed before it. An inline task runs before StartTask returns it, so
// the ones that it starts cannot depend on it.
func (g *growingRun) grow(numTasks int, begin time.Time, durations []time.Duration) {
	g.mtx.Lock()
	defer g.mtx.Unlock()

	for range numTasks {
		i := len(g.tasks)
		if i == len(g.deps) {
			return
		}

		g.deps[i] = slices.DeleteFunc(g.deps[i], func(d int) bool { return g.tasks[d] == nil })
		deps := make([]*concurrency.Task, 0, len(g.deps[i]))
		for _, d := range g.deps[i] {
			deps = append(deps, g.tasks[d])
		}
		g.tasks = append(g.tasks, nil)
		run := func(context.Context) (concurrency.ResultSyncFunc, error) { return g.run(i, begin, durations) }

		// An inline task runs right here, unless another one is running.
		g.mtx.Unlock()
		task := g.runner.StartTaskSync(run, deps...)
		g.mtx.Lock()
		g.tasks[i] = task
	}
}

func (g *growingRun) run(i int, begin time.Time, durations []time.Duration) (concurrency.ResultSyncFunc, error) {
	g.mtx.Lock()
	_, startedBefore := g.starts[i]
	if startedBefore {
		g.broken = append(g.broken, fmt.Sprintf("%d started twice", i))
	}
	g.starts[i] = time.Since(begin)
	for _, d := range g.deps[i] {
		_, complete := g.complete[d]
		_, failed := g.failed[d]
		if !complete && (!failed || g.mode != concurrency.FailureModeContinue) {
			g.broken = append(g.broken, fmt.Sprintf("%d started before %d was complete", i, d))
		}
	}
	g.running++
	g.mostAtOnce = max(g.mostAtOnce, g.running)
	g.mtx.Unlock()

	time.Sleep(durations[i])
	if !g.inResult {
		g.grow(g.batch, begin, durations)
	}

	g.mtx.Lock()
	defer g.mtx.Unlock()
	g.running--
	if g.failing[i] {
		g.failed[i] = struct{}{}

		return nil, errors.New("boom")
	}

	return func() error {
		g.mtx.Lock()
		g.runningResults++
		if g.runningResults > 1 {
			g.broken = append(g.broken, "two result functions ran at once")
		}
		g.mtx.Unlock()

		yield()
		if g.inResult {
			g.grow(g.batch, begin, durations)
		}

		g.mtx.Lock()
		defer g.mtx.Unlock()
		g.runningResults--
		g.complete[i] = struct{}{}

		return nil
	}, nil
}

// check adds the rules broken by the end of the run and returns what has to be returned.
func (g *growingRun) check(maxAtOnce int) string {
	g.mtx.Lock()
	defer g.mtx.Unlock()

	if maxAtOnce > 0 && g.mostAtOnce > maxAtOnce {
		g.broken = append(g.broken, fmt.Sprintf("%d tasks ran at once", g.mostAtOnce))
	}
	blocked := make(map[int]struct{})
	for i := range g.tasks {
		isBlocked := g.mode != concurrency.FailureModeContinue && slices.ContainsFunc(g.deps[i], func(d int) bool {
			_, dBlocked := blocked[d]
			_, dFailed := g.failed[d]

			return dBlocked || dFailed
		})
		if isBlocked {
			blocked[i] = struct{}{}
		}
		_, started := g.starts[i]
		stopped := g.mode == concurrency.FailureModeStop && len(g.failed) > 0
		if started == isBlocked && (!stopped || started) {
			g.broken = append(g.broken, fmt.Sprintf("%d started %v, blocked %v", i, started, isBlocked))
		}
	}
	if len(g.failed) == 0 {
		return ""
	}

	wantErr := fmt.Sprintf("%d of %d tasks failed", len(g.failed), len(g.tasks))
	if len(g.starts) < len(g.tasks) {
		wantErr += fmt.Sprintf(", %d skipped", len(g.tasks)-len(g.starts))
	}

	return wantErr
}

func TestStartTask_GrowingGraphs(t *testing.T) {
	t.Parallel()

	for shard := range 8 {
		t.Run(strconv.Itoa(shard), func(t *testing.T) {
			t.Parallel()
			//nolint:gosec // random test input needs no secure source
			random := rand.New(rand.NewPCG(uint64(shard), 2))
			for range 300 {
				numTasks := 1 + random.IntN(20)
				density := random.Float64() / 2
				failRate := random.Float64() * random.Float64() / 2
				endTogether := random.IntN(2) == 0 // Tasks that end at the same moment compete for their result functions.
				g := &growingRun{
					inResult: random.IntN(2) == 0,
					batch:    1 + random.IntN(4),
					mode:     []concurrency.FailureMode{concurrency.FailureModeSkipDependents, concurrency.FailureModeStop, concurrency.FailureModeContinue}[random.IntN(3)],
					starts:   make(map[int]time.Duration),
					complete: make(map[int]struct{}),
					failed:   make(map[int]struct{}),
				}
				durations := make([]time.Duration, 0, numTasks)
				for i := range numTasks {
					var deps []int
					for d := range i {
						if random.Float64() < density {
							deps = append(deps, d)
						}
					}
					g.deps = append(g.deps, deps)
					g.failing = append(g.failing, random.Float64() < failRate)
					duration := time.Duration(1 + random.Int64N(1e9))
					if endTogether {
						duration = duration.Truncate(time.Second/4) + time.Second/4
					}
					durations = append(durations, duration)
				}
				limit := random.IntN(4)
				inline := random.IntN(4) == 0
				numFirst := 1 + random.IntN(numTasks)

				synctest.Test(t, func(t *testing.T) {
					g.runner = newRunner(concurrency.WithInlineMode(loggingCtx(io.Discard), inline), g.mode, limit)
					g.grow(numFirst, time.Now(), durations)
					err := g.runner.Wait()

					maxAtOnce := limit
					if inline {
						maxAtOnce = 1
					}
					wantErr := g.check(maxAtOnce)
					require.Empty(t, g.broken,
						"dependencies %v, failing %v, mode %d, limit %d, inline %v", g.deps, g.failing, g.mode, limit, inline)
					if wantErr == "" {
						require.NoError(t, err)

						return
					}
					require.EqualError(t, err, wantErr)
				})
			}
		})
	}
}

// Tasks see everything that the context of the caller has, and also why it was canceled.
func TestStartTask_Context(t *testing.T) {
	t.Parallel()

	type key struct{}
	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			cause := errors.New("terminated signal received")
			callerCtx, cancel := context.WithCancelCause(context.WithValue(m.ctx(&logBuffer{}), key{}, "value"))
			r := newRunner(callerCtx, concurrency.FailureModeContinue, m.limit)
			var value any
			var errBefore, errAfter, causeAfter error
			r.StartTask(func(ctx context.Context) error {
				value = ctx.Value(key{})
				errBefore = ctx.Err()
				cancel(cause)
				errAfter = ctx.Err()
				causeAfter = context.Cause(ctx)

				return nil
			})

			require.NoError(t, r.Wait())
			require.Equal(t, "value", value)
			require.NoError(t, errBefore)
			require.Equal(t, context.Canceled, errAfter)
			require.Equal(t, cause, causeAfter)
		})
	}
}

// Only the caller cancels tasks. One that fails, panics or exits leaves the others alone, whatever the failure mode is.
func TestStartTask_FailureCancelsNothing(t *testing.T) {
	t.Parallel()

	endings := map[string]func() error{
		"boom":        func() error { return errors.New("boom") },
		"panic: boom": func() error { panic("boom") },
		"task did not return": func() error {
			runtime.Goexit()

			return nil
		},
	}
	for wantLogged, end := range endings {
		for modeName, failureMode := range failureModes() {
			for _, inResult := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s mode %s in result %v", wantLogged, modeName, inResult), func(t *testing.T) {
					t.Parallel()
					out := &logBuffer{}
					r := newRunner(loggingCtx(out), failureMode, 0)
					running := make(chan struct{})
					r.StartTask(func(ctx context.Context) error {
						close(running)
						inErr := mode{}.outlast(out, "error=")
						if inErr != nil {
							return inErr
						}

						return ctx.Err()
					})
					<-running
					r.StartTaskSync(func(context.Context) (concurrency.ResultSyncFunc, error) {
						if inResult {
							return end, nil
						}

						return nil, end()
					})

					require.EqualError(t, r.Wait(), "1 of 2 tasks failed")
					require.Equal(t, []string{wantLogged}, loggedErrors(t, out))
				})
			}
		}
	}
}

// The context of the tasks lives until Close, also past a Wait. Close always ends it, and the runner with it.
func TestClose_AfterWait(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		for _, taskErr := range []error{nil, errors.New("boom")} {
			t.Run(fmt.Sprintf("%s error %v", m.name, taskErr), func(t *testing.T) {
				t.Parallel()
				callerCtx, cancel := context.WithCancel(m.ctx(&logBuffer{}))
				defer cancel()
				r := newRunner(callerCtx, concurrency.FailureModeContinue, m.limit)
				var taskCtx context.Context
				r.StartTask(func(ctx context.Context) error {
					//nolint:fatcontext // the test looks at the context after the function has returned
					taskCtx = ctx

					return taskErr
				})
				require.Equal(t, taskErr == nil, r.Wait() == nil)
				require.NoError(t, taskCtx.Err())

				r.Close()
				r.Close()
				require.ErrorIs(t, taskCtx.Err(), context.Canceled)
				require.NoError(t, callerCtx.Err())

				var ran bool
				r.StartTask(func(context.Context) error {
					ran = true

					return nil
				})
				require.ErrorIs(t, r.Wait(), context.Canceled)
				require.False(t, ran)
			})
		}
	}
}

// The functions that run a whole graph close their runner, so the context of the tasks ends when they return.
func TestRunGraph_ContextEndsWithIt(t *testing.T) {
	t.Parallel()

	for _, m := range modes() {
		for _, taskErr := range []error{nil, errors.New("boom")} {
			t.Run(fmt.Sprintf("%s error %v", m.name, taskErr), func(t *testing.T) {
				t.Parallel()
				var taskCtx context.Context
				err := concurrency.RunGraph(m.ctx(&logBuffer{}), []string{"a"}, depsOf(nil), func(ctx context.Context, _ string) error {
					//nolint:fatcontext // the test looks at the context after the function has returned
					taskCtx = ctx

					return taskErr
				}, concurrency.FailureModeSkipDependents)

				require.Equal(t, taskErr == nil, err == nil)
				require.ErrorIs(t, taskCtx.Err(), context.Canceled)
			})
		}
	}
}

// Without Wait, everything ends before Close returns. Running tasks are told through their context, and nothing new starts.
func TestClose_WithoutWait(t *testing.T) {
	t.Parallel()

	tests := []struct {
		limit        int
		wantDuration time.Duration
		wantRan      []string
		wantLogged   []string
		wantErr      string
	}{
		{
			wantDuration: time.Minute,
			wantRan:      []string{"heeds", "heeds ends", "ignores", "ignores ends"},
			wantLogged:   []string{"cannot work: context canceled"},
			wantErr:      "1 of 3 tasks failed, 1 skipped",
		},
		{
			limit:        1,
			wantDuration: time.Second,
			wantRan:      []string{"heeds", "heeds ends"},
			wantLogged:   []string{"cannot work: context canceled", "cannot start task: context canceled"},
			wantErr:      "2 of 3 tasks failed, 1 skipped",
		},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("limit %d", tt.limit), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				out := &logBuffer{}
				callerCtx, cancel := context.WithCancel(loggingCtx(out))
				defer cancel()
				r := newRunner(callerCtx, concurrency.FailureModeSkipDependents, tt.limit)
				var ran taskLog
				heeds := r.StartTask(func(ctx context.Context) error {
					ran.add("heeds")
					<-ctx.Done()
					time.Sleep(time.Second)
					ran.add("heeds ends")

					return fmt.Errorf("cannot work: %w", context.Cause(ctx))
				})
				r.StartTask(func(context.Context) error {
					ran.add("ignores")
					time.Sleep(time.Minute)
					ran.add("ignores ends")

					return nil
				})
				r.StartTask(func(context.Context) error {
					ran.add("dependent")

					return nil
				}, heeds)
				synctest.Wait()

				start := time.Now()
				r.Close()
				require.Equal(t, tt.wantDuration, time.Since(start))
				require.Equal(t, tt.wantRan, ran.sorted())
				require.Equal(t, tt.wantLogged, loggedErrors(t, out))
				require.NoError(t, callerCtx.Err(), "the context of the caller is not the runner's to cancel")

				start = time.Now()
				r.Close()
				require.EqualError(t, r.Wait(), tt.wantErr)
				require.Zero(t, time.Since(start))
				require.Equal(t, tt.wantLogged, loggedErrors(t, out))
			})
		})
	}
}

// This is what Close is for. However the caller ends before Wait, no task runs any more by then.
func TestClose_EarlyEndOfTheCaller(t *testing.T) {
	t.Parallel()

	endings := map[string]func(*concurrency.TaskRunner) error{
		"invalid graph": func(r *concurrency.TaskRunner) error {
			_, err := r.StartGraph([]string{"a"}, depsOf(map[string][]string{"a": {"a"}}), nil)

			return err
		},
		"panic": func(*concurrency.TaskRunner) error { panic("boom") },
		"exit": func(*concurrency.TaskRunner) error {
			runtime.Goexit()

			return nil
		},
	}
	for name, end := range endings {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var numRunning atomic.Int32
				var waited bool
				work := func() error {
					r := newRunner(ctx(), concurrency.FailureModeContinue, 2)
					defer r.Close()

					for range 5 {
						r.StartTask(func(ctx context.Context) error {
							numRunning.Add(1)
							defer numRunning.Add(-1)
							<-ctx.Done()
							time.Sleep(time.Second)

							return nil
						})
					}
					synctest.Wait()
					require.Equal(t, int32(2), numRunning.Load())

					err := end(r)
					if err != nil {
						return err
					}
					waited = true

					return r.Wait()
				}

				numLeft := int32(-1)
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer func() {
						numLeft = numRunning.Load()
						_ = recover()
					}()
					_ = work()
				}()
				<-done
				require.Zero(t, numLeft)
				require.False(t, waited)
			})
		})
	}
}

// Wait only covers what was started before it. Whatever is started later gets canceled again.
func TestClose_TasksStartedAfterWait(t *testing.T) {
	t.Parallel()

	for _, limit := range []int{0, 1} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			t.Parallel()
			r := newRunner(ctx(), concurrency.FailureModeContinue, limit)
			r.StartTask(func(context.Context) error { return nil })
			require.NoError(t, r.Wait())

			running := make(chan struct{})
			var ended atomic.Bool
			r.StartTask(func(ctx context.Context) error {
				close(running)
				<-ctx.Done()
				ended.Store(true)

				return ctx.Err()
			})
			requireReturns(t, func() { <-running })
			requireReturns(t, r.Close)
			require.True(t, ended.Load())
			require.EqualError(t, r.Wait(), "1 of 2 tasks failed")
		})
	}
}

// Another goroutine can start a task at the very moment when Wait ends. Either Wait still covers that task, or Close does.
func TestClose_TaskStartedAsWaitEnds(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			for range 1000 {
				r := newRunner(m.ctx(io.Discard), concurrency.FailureModeContinue, m.limit)
				var firstEnds, begun, ended atomic.Bool
				added := make(chan struct{})
				go func() {
					defer close(added)
					for !firstEnds.Load() {
						runtime.Gosched()
					}
					//nolint:gosec // random test input needs no secure source
					for range rand.IntN(400) {
						_ = firstEnds.Load()
					}
					r.StartTask(func(context.Context) error {
						begun.Store(true)
						time.Sleep(time.Microsecond * 50)
						ended.Store(true)

						return nil
					})
				}()
				r.StartTask(func(context.Context) error {
					time.Sleep(time.Microsecond)
					firstEnds.Store(true)

					return nil
				})
				_ = r.Wait()
				for !begun.Load() {
					runtime.Gosched()
				}
				r.Close()
				require.True(t, ended.Load(), "a task runs on after Close")
				<-added
			}
		})
	}
}

// A task can start others and then end its goroutine. In inline mode that is the goroutine of the caller. The others still have to run in
// every mode, even if each of them ends the goroutine again.
func TestStartTask_AfterTheGoroutineEnds(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			r := newRunner(m.ctx(io.Discard), concurrency.FailureModeContinue, m.limit)
			var numRan atomic.Int32
			requireReturns(t, func() {
				defer r.Close()
				r.StartTask(func(context.Context) error {
					for range 3 {
						r.StartTask(func(context.Context) error {
							numRan.Add(1)
							runtime.Goexit()

							return nil
						})
					}
					runtime.Goexit()

					return nil
				})
				_ = r.Wait()
			})
			require.EqualValues(t, 3, numRan.Load())
			require.EqualError(t, r.Wait(), "4 of 4 tasks failed")
		})
	}
}

// Inline tasks that a running task has started run inside each other, so the stack grows with their number.
func TestStartTask_ManyFromRunningTask(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			const numTasks = 10_000
			r := newRunner(m.ctx(io.Discard), concurrency.FailureModeContinue, m.limit)
			var numRan atomic.Int32
			r.StartTask(func(context.Context) error {
				for range numTasks {
					r.StartTask(func(context.Context) error {
						numRan.Add(1)

						return nil
					})
				}

				return nil
			})
			require.NoError(t, r.Wait())
			require.EqualValues(t, numTasks, numRan.Load())
		})
	}
}

func TestClose_NothingStartsAfterwards(t *testing.T) {
	t.Parallel()

	for _, m := range limitedModes() {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			out := &logBuffer{}
			var ran taskLog
			r := newRunner(m.ctx(out), concurrency.FailureModeContinue, m.limit)
			r.Close()

			// Without tasks, there is nothing to remember. The runner still has to stay canceled.
			require.NoError(t, r.Wait())
			r.StartTask(func(context.Context) error {
				ran.add("task")

				return nil
			})
			_, err := r.StartGraph([]string{"a", "b"}, depsOf(map[string][]string{"b": {"a"}}), func(_ context.Context, task string) error {
				ran.add(task)

				return nil
			})
			require.NoError(t, err)

			err = r.Wait()
			require.EqualError(t, err, "3 of 3 tasks failed")
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, ran.sorted())
			require.Equal(t, slices.Repeat([]string{"cannot start task: context canceled"}, 3), loggedErrors(t, out))
		})
	}
}

// Somebody else can cancel the tasks while the caller waits, and the caller hears about it.
func TestClose_WhileTheCallerWaits(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		out := &logBuffer{}
		r := newRunner(loggingCtx(out), concurrency.FailureModeSkipDependents, 1)
		for range 3 {
			r.StartTask(func(ctx context.Context) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Minute):
					return nil
				}
			})
		}
		waited := make(chan error, 1)
		go func() { waited <- r.Wait() }()

		time.Sleep(time.Second * 90)
		r.Close()
		require.EqualError(t, <-waited, "2 of 3 tasks failed")
		require.Equal(t, []string{"context canceled", "cannot start task: context canceled"}, loggedErrors(t, out))
	})
}
