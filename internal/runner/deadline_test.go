// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestCallContext(t *testing.T) {
	for _, taskTimeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("taskTimeout=%t", taskTimeout), func(t *testing.T) {
			ctx, cancel := CallContext(context.Background(), "runner call", Deadline{
				Timeout: time.Millisecond, TaskTimeout: taskTimeout,
			})
			defer cancel()
			<-ctx.Done()
			want := "runner call exceeded its 1ms deadline"
			if taskTimeout {
				want = "runner call exceeded its task timeout of 1ms"
			}
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) || context.Cause(ctx).Error() != want {
				t.Fatalf("expiry = %v, cause=%v, want %q", ctx.Err(), context.Cause(ctx), want)
			}
		})
	}
}

func TestAttachCause(t *testing.T) {
	cause := errors.New("runner call expired")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	wrapped := fmt.Errorf("runner: %w", cause)
	other := errors.New("runner failed")
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", want: cause.Error()},
		{name: "already wrapped", err: wrapped, want: wrapped.Error()},
		{name: "unwrapped", err: other, want: "runner call expired: runner failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := AttachCause(ctx, tc.err)
			if got.Error() != tc.want || !errors.Is(got, cause) {
				t.Fatalf("attached cause = %v, want %q wrapping cause", got, tc.want)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Fatalf("attached cause lost runner error: %v", got)
			}
		})
	}
	if got := AttachCause(context.Background(), nil); got != nil {
		t.Fatalf("no error or cause = %v, want nil", got)
	}
	if got := AttachCause(context.Background(), other); !errors.Is(got, other) {
		t.Fatalf("no cause = %v, want original error", got)
	}
}
