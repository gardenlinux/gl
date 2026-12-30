package concurrency

import (
	"context"
	"fmt"
)

type (
	ctxkInline struct{}
)

// WithInlineMode stores an inline mode into the context.
func WithInlineMode(ctx context.Context, inline bool) context.Context {
	return context.WithValue(ctx, ctxkInline{}, inline)
}

// ResultSyncFunc is a function that runs synchronized to process a result.
type ResultSyncFunc func() error

type tasksError struct {
	errs       []error
	numTasks   int
	numSkipped int
}

func newTasksError(errs []error, numTasks, numSkipped int) error {
	if len(errs) == 0 {
		return nil
	}

	return &tasksError{
		errs:       errs,
		numTasks:   numTasks,
		numSkipped: numSkipped,
	}
}

func (e *tasksError) Error() string {
	msg := fmt.Sprintf("%d of %d tasks failed", len(e.errs), e.numTasks)
	if e.numSkipped > 0 {
		msg += fmt.Sprintf(", %d skipped", e.numSkipped)
	}

	return msg
}

func (e *tasksError) Unwrap() []error {
	return e.errs
}
