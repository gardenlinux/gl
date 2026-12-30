package concurrency

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/gardenlinux/gl/internal/graph"
	"github.com/gardenlinux/gl/internal/log"
	"github.com/gardenlinux/gl/internal/panics"
)

// RunGraph runs one task per key, each after its dependencies, reacting to failures per mode. Their context ends when it returns.
func RunGraph[T comparable](ctx context.Context, keys []T, dependencies func(T) ([]T, error),
	run func(context.Context, T) error, mode FailureMode,
) error {
	return RunGraphLimited(ctx, keys, dependencies, run, mode, 0)
}

// RunGraphLimited is like RunGraph but runs up to limit tasks at a time, any number if limit is 0.
func RunGraphLimited[T comparable](ctx context.Context, keys []T, dependencies func(T) ([]T, error), run func(context.Context, T) error,
	mode FailureMode, limit int,
) error {
	return RunGraphLimitedSync(ctx, keys, dependencies, func(ctx context.Context, key T) (ResultSyncFunc, error) {
		return nil, run(ctx, key)
	}, mode, limit)
}

// RunGraphSync is like RunGraph but each task returns a ResultSyncFunc to sync its result.
func RunGraphSync[T comparable](ctx context.Context, keys []T, dependencies func(T) ([]T, error),
	run func(context.Context, T) (ResultSyncFunc, error), mode FailureMode,
) error {
	return RunGraphLimitedSync(ctx, keys, dependencies, run, mode, 0)
}

// RunGraphLimitedSync is like RunGraphSync but runs up to limit tasks at a time, any number if limit is 0.
func RunGraphLimitedSync[T comparable](ctx context.Context, keys []T, dependencies func(T) ([]T, error),
	run func(context.Context, T) (ResultSyncFunc, error), mode FailureMode, limit int,
) error {
	r, err := NewLimitedTaskRunner(ctx, mode, limit)
	if err != nil {
		return err
	}
	defer r.Close()

	_, err = r.StartGraphSync(keys, dependencies, run)
	if err != nil {
		return err
	}

	return r.Wait()
}

// TaskRunner runs tasks that can depend on each other. More tasks can be started while others run.
type TaskRunner struct {
	ctx    context.Context
	cancel context.CancelFunc
	mode   FailureMode
	limit  int
	inline bool

	tasksMtx        sync.Mutex
	tasksCond       *sync.Cond
	readyTasks      []*Task
	numTasks        int
	numStartedTasks int
	numRunningTasks int
	stopping        bool
	errs            []error

	resultMtx sync.Mutex
}

// FailureMode controls how a TaskRunner reacts to a task that fails.
type FailureMode int

const (
	// FailureModeSkipDependents skips the transitive dependents of a failed task and runs the rest.
	FailureModeSkipDependents FailureMode = iota + 1
	// FailureModeStop stops starting new tasks after the first failure.
	FailureModeStop
	// FailureModeContinue keeps starting tasks regardless of failures.
	FailureModeContinue
)

// Task is a task of a TaskRunner that other tasks can depend on.
type Task struct {
	runner *TaskRunner
	run    func(context.Context) (ResultSyncFunc, error)

	numOpenDeps int
	dependents  []*Task
	state       taskState
}

type taskState int

const (
	taskStateOpen taskState = iota
	taskStateSucceeded
	taskStateFailed
)

// NewTaskRunner creates a TaskRunner that runs any number of tasks at a time, reacting to failures per mode.
func NewTaskRunner(ctx context.Context, mode FailureMode) (*TaskRunner, error) {
	return NewLimitedTaskRunner(ctx, mode, 0)
}

// NewLimitedTaskRunner is like NewTaskRunner but runs up to limit tasks at a time, any number if limit is 0.
func NewLimitedTaskRunner(ctx context.Context, mode FailureMode, limit int) (*TaskRunner, error) {
	switch mode {
	case FailureModeSkipDependents, FailureModeStop, FailureModeContinue:

	default:
		return nil, fmt.Errorf("invalid failure mode %d", mode)
	}

	if limit < 0 {
		return nil, fmt.Errorf("invalid limit %d", limit)
	}

	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(ctx)

	inline, _ := ctx.Value(ctxkInline{}).(bool)
	if inline {
		limit = 1
	}

	r := &TaskRunner{
		ctx:    ctx,
		cancel: cancel,
		mode:   mode,
		limit:  limit,
		inline: inline,
	}
	r.tasksCond = sync.NewCond(&r.tasksMtx)

	return r, nil
}

// StartGraph starts one task per key, each after its dependencies. If the graph is invalid, none of them starts.
func (r *TaskRunner) StartGraph[T comparable](keys []T, dependencies func(T) ([]T, error), run func(context.Context, T) error,
) (map[T]*Task, error) {
	return r.StartGraphSync(keys, dependencies, func(ctx context.Context, key T) (ResultSyncFunc, error) {
		return nil, run(ctx, key)
	})
}

// StartGraphSync is like StartGraph but each task returns a ResultSyncFunc to sync its result.
func (r *TaskRunner) StartGraphSync[T comparable](keys []T, dependencies func(T) ([]T, error),
	run func(context.Context, T) (ResultSyncFunc, error),
) (map[T]*Task, error) {
	allKeys := make(map[T]struct{}, len(keys))
	for _, key := range keys {
		allKeys[key] = struct{}{}
	}

	keyDeps := make(map[T][]T, len(allKeys))
	sortedKeys, err := graph.ReverseTopologicalSort(keys, func(key T) ([]T, error) {
		deps, inErr := dependencies(key)
		if inErr != nil {
			return nil, fmt.Errorf("cannot get task dependencies: %w", inErr)
		}

		for _, dep := range deps {
			_, ok := allKeys[dep]
			if !ok {
				return nil, errors.New("task depends on a task that is not in the graph")
			}
		}
		keyDeps[key] = deps

		return deps, nil
	})
	if err != nil {
		return nil, err
	}

	tasks := make(map[T]*Task, len(sortedKeys))
	for _, key := range sortedKeys {
		deps := make([]*Task, 0, len(keyDeps[key]))
		for _, dep := range keyDeps[key] {
			deps = append(deps, tasks[dep])
		}

		tasks[key] = r.StartTaskSync(func(ctx context.Context) (ResultSyncFunc, error) {
			return run(ctx, key)
		}, deps...)
	}

	return tasks, nil
}

// StartTask starts a task as soon as the given tasks are complete, or right away without any.
func (r *TaskRunner) StartTask(run func(context.Context) error, deps ...*Task) *Task {
	return r.StartTaskSync(func(ctx context.Context) (ResultSyncFunc, error) {
		return nil, run(ctx)
	}, deps...)
}

// StartTaskSync is like StartTask but the task returns a ResultSyncFunc to sync its result.
func (r *TaskRunner) StartTaskSync(run func(context.Context) (ResultSyncFunc, error), deps ...*Task) *Task {
	var err error
	for _, dep := range deps {
		if dep == nil {
			err = errors.New("invalid dependency: must not be nil")

			break
		}

		if dep.runner != r {
			err = errors.New("invalid dependency: task belongs to another runner")

			break
		}
	}
	if err != nil {
		run = func(context.Context) (ResultSyncFunc, error) {
			return nil, fmt.Errorf("cannot start task: %w", err)
		}
		deps = nil
	}

	t := &Task{
		runner: r,
		run:    run,
	}

	var readyTasks []*Task
	func() {
		r.tasksMtx.Lock()
		defer r.tasksMtx.Unlock()

		r.numTasks++
		for _, dep := range deps {
			if dep.state == taskStateSucceeded || (dep.state == taskStateFailed && r.mode == FailureModeContinue) {
				continue
			}

			dep.dependents = append(dep.dependents, t)
			t.numOpenDeps++
		}
		if t.numOpenDeps == 0 {
			r.readyTasks = append(r.readyTasks, t)
		}
		readyTasks = r.popReadyTasks()
	}()
	r.startTasks(readyTasks)

	return t
}

func (r *TaskRunner) startTasks(tasks []*Task) {
	for _, t := range tasks {
		if r.inline {
			r.runTask(t)
		} else {
			go r.runTask(t)
		}
	}
}

func (r *TaskRunner) runTask(t *Task) {
	defer func() {
		var readyTasks []*Task
		func() {
			r.tasksMtx.Lock()
			defer r.tasksMtx.Unlock()

			r.numRunningTasks--
			readyTasks = r.popReadyTasks()
			r.tasksCond.Broadcast()
		}()
		r.startTasks(readyTasks)
	}()

	var stopping bool
	func() {
		r.tasksMtx.Lock()
		defer r.tasksMtx.Unlock()

		stopping = r.stopping
		if stopping {
			return
		}

		r.numStartedTasks++
	}()
	if stopping {
		return
	}

	err := errors.New("task did not return")
	defer func() {
		r.tasksMtx.Lock()
		defer r.tasksMtx.Unlock()

		t.state = taskStateSucceeded
		if err != nil {
			log.Error(r.ctx, err)
			r.errs = append(r.errs, err)
			t.state = taskStateFailed

			switch r.mode {
			case FailureModeSkipDependents:
				return

			case FailureModeStop:
				r.stopping = true

				return
			}
		}

		for _, d := range t.dependents {
			d.numOpenDeps--
			if d.numOpenDeps == 0 {
				r.readyTasks = append(r.readyTasks, d)
			}
		}
		t.dependents = nil
	}()

	err = panics.CatchPanic(r.ctx, func() error {
		inErr := r.ctx.Err()
		if inErr != nil {
			return fmt.Errorf("cannot start task: %w", inErr)
		}

		var rf ResultSyncFunc
		rf, inErr = t.run(r.ctx)
		if inErr != nil {
			return inErr
		}

		if rf == nil {
			return nil
		}

		r.resultMtx.Lock()
		defer r.resultMtx.Unlock()

		return rf()
	})
}

func (r *TaskRunner) popReadyTasks() []*Task {
	numPoppedTasks := len(r.readyTasks)
	if r.limit > 0 {
		numPoppedTasks = min(numPoppedTasks, r.limit-r.numRunningTasks)
	}

	tasks := r.readyTasks[:numPoppedTasks]
	r.readyTasks = r.readyTasks[numPoppedTasks:]
	r.numRunningTasks += numPoppedTasks

	return tasks
}

// Wait waits until no task runs and none is ready to run, and returns an error if any task failed.
func (r *TaskRunner) Wait() error {
	r.tasksMtx.Lock()
	defer r.tasksMtx.Unlock()

	for r.numRunningTasks > 0 {
		r.tasksCond.Wait()
	}

	return newTasksError(r.errs, r.numTasks, r.numTasks-r.numStartedTasks)
}

// Close ends the runner. It cancels the tasks that are not complete and waits for them to end, and no other task can run after it.
func (r *TaskRunner) Close() {
	r.cancel()
	_ = r.Wait()
}
