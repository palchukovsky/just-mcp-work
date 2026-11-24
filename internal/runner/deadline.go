// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Deadline bounds one runner subprocess call made for discovery or before a
// task starts. TaskTimeout says Timeout is the task's own timeout, lower
// than the discovery deadline; it changes only the expiry message.
type Deadline struct {
	Timeout     time.Duration
	TaskTimeout bool
}

// CallContext bounds ctx by d for the call named by step. On expiry the
// context's cause is "<step> exceeded its <Timeout> deadline", or
// "<step> exceeded its task timeout of <Timeout>" when d.TaskTimeout.
func CallContext(
	ctx context.Context,
	step string,
	d Deadline,
) (context.Context, context.CancelFunc) {
	message := fmt.Sprintf("%s exceeded its %s deadline", step, d.Timeout)
	if d.TaskTimeout {
		message = fmt.Sprintf("%s exceeded its task timeout of %s", step, d.Timeout)
	}
	cause := &callDeadlineError{message: message}
	callCtx, cancel := context.WithTimeoutCause(ctx, d.Timeout, cause)
	return context.WithValue(callCtx, callDeadlineKey{}, cause), cancel
}

type callDeadlineError struct {
	message string
}

func (e *callDeadlineError) Error() string { return e.message }

type callDeadlineKey struct{}

// CallDeadlineExceeded reports whether this call's own deadline expired.
// The per-call marker distinguishes a propagated parent deadline from this call's.
func CallDeadlineExceeded(ctx context.Context) bool {
	var cause *callDeadlineError
	return errors.As(context.Cause(ctx), &cause) && ctx.Value(callDeadlineKey{}) == cause
}

// AttachCause treats this call's deadline expiry as an error, including late success.
func AttachCause(ctx context.Context, err error) error {
	if !CallDeadlineExceeded(ctx) {
		return err
	}
	cause := context.Cause(ctx)
	if err == nil {
		return cause //nolint:wrapcheck // The cause already names the step and its deadline.
	}
	if !errors.Is(err, cause) {
		return fmt.Errorf("%w: %w", cause, err)
	}
	return err
}
