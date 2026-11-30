package exceptionutil

import (
	"context"
	"errors"
	"fmt"
)

// ContextCancellationError is ctx's error with its cause when the cause says
// more, nil while ctx is live.
func ContextCancellationError(ctx context.Context) error {
	if ctx == nil {
		return errors.New("embedded planner: nil context")
	}
	err := ctx.Err()
	if err == nil {
		return nil
	}
	cause := context.Cause(ctx)
	if cause == nil || cause == err {
		return err
	}
	return fmt.Errorf("%w: %w", err, cause)
}

// IsContextCancellation reports whether err is a context cancellation or
// deadline.
func IsContextCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
