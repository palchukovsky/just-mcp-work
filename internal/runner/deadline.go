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
	deadline := fmt.Errorf("%s exceeded its %s deadline", step, d.Timeout)
	if d.TaskTimeout {
		deadline = fmt.Errorf("%s exceeded its task timeout of %s", step, d.Timeout)
	}
	return context.WithTimeoutCause(ctx, d.Timeout, deadline)
}

// AttachCause attaches the context's cause unless err already wraps it.
func AttachCause(ctx context.Context, err error) error {
	cause := context.Cause(ctx)
	if err == nil {
		return cause //nolint:wrapcheck // The cause already names the step and its deadline.
	}
	if cause != nil && !errors.Is(err, cause) {
		return fmt.Errorf("%w: %w", cause, err)
	}
	return err
}
