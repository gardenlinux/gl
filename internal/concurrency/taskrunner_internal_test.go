package concurrency

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/gardenlinux/gl/internal/log"
)

// A task gets its goroutine before it begins. If another one fails in between, it must not begin any more in stop mode. From the outside,
// only the scheduler decides if that happens, so this test goes through the steps itself.
func TestRunTask_FailureBeforeItBegins(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		mode    FailureMode
		wantRan bool
		wantErr string
	}{
		"skip dependents": {
			mode:    FailureModeSkipDependents,
			wantRan: true,
			wantErr: "1 of 3 tasks failed",
		},
		"stop": {
			mode:    FailureModeStop,
			wantErr: "1 of 3 tasks failed, 2 skipped",
		},
		"continue": {
			mode:    FailureModeContinue,
			wantRan: true,
			wantErr: "1 of 3 tasks failed",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, err := NewLimitedTaskRunner(log.Setup(context.Background(), false, true, io.Discard), tt.mode, 2)
			require.NoError(t, err)
			var ran, dependentRan bool

			// Both places are taken, so none of the tasks starts on its own.
			r.numRunningTasks = 2
			failing := r.StartTask(func(context.Context) error { return errors.New("boom") })
			second := r.StartTask(func(context.Context) error {
				ran = true

				return nil
			})
			r.StartTask(func(context.Context) error {
				dependentRan = true

				return nil
			}, second)

			// From here on, the two places belong to the first two tasks, which have not begun yet.
			require.Len(t, r.readyTasks, 2)
			require.Same(t, failing, r.readyTasks[0])
			require.Same(t, second, r.readyTasks[1])
			r.readyTasks = nil
			r.runTask(failing)
			r.runTask(second)

			require.EqualError(t, r.Wait(), tt.wantErr)
			require.Zero(t, r.numRunningTasks, "a task that does not begin has to give up its place")
			require.Equal(t, tt.wantRan, ran)
			require.Equal(t, tt.wantRan, dependentRan)
		})
	}
}
