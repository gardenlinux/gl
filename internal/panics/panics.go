package panics

import (
	"context"
	"fmt"
	"runtime/debug"

	"github.com/gardenlinux/gl/internal/log"
)

// PanicError is the error of a function that panicked.
type PanicError struct {
	Value any
}

func (e *PanicError) Error() string {
	return fmt.Sprintf("panic: %v", e.Value)
}

// CatchPanic runs a function and returns its error. A panic is logged with its stack and returned as a *PanicError.
func CatchPanic(ctx context.Context, run func() error) error {
	var err error
	func() {
		defer func() {
			panicVal := recover()
			if panicVal != nil {
				err = &PanicError{
					Value: panicVal,
				}
				log.ErrorMsgAnyway(ctx, fmt.Sprintf("%v\n\n%s", err, debug.Stack()))
			}
		}()

		err = run()
	}()

	return err
}
