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
	ctx, cancel := CallContext(
		context.Background(),
		"runner call",
		Deadline{Timeout: time.Millisecond},
	)
	defer cancel()
	<-ctx.Done()
	cause := context.Cause(ctx)
	wrapped := fmt.Errorf("runner: %w", cause)
	other := errors.New("runner failed")
	active, cancelActive := CallContext(
		context.Background(),
		"active call",
		Deadline{Timeout: time.Hour},
	)
	defer cancelActive()
	for _, tc := range []struct {
		ctx     context.Context
		err     error
		want    error
		name    string
		combine bool
		done    bool
	}{
		{name: "own expiry nil", ctx: ctx, want: cause, done: true},
		{name: "own expiry wrapped", ctx: ctx, err: wrapped, want: wrapped, done: true},
		{
			name: "own expiry unwrapped", ctx: ctx, err: other, combine: true, done: true,
			want: fmt.Errorf("%w: %w", cause, other),
		},
		{name: "no expiry", ctx: active, err: other, want: other},
		{name: "nil", ctx: context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, got := AttachCause(tc.ctx, tc.err)
			if done != tc.done {
				t.Fatalf("context done = %t, want %t", done, tc.done)
			}
			if !tc.combine {
				//nolint:errorlint // Identity proves the original error was returned unchanged.
				if got != tc.want {
					t.Fatalf("attached cause = %v, want unchanged %v", got, tc.want)
				}
			} else if got == nil || got.Error() != tc.want.Error() {
				t.Fatalf("attached cause = %v, want %q", got, tc.want)
			}
			if context.Cause(tc.ctx) != nil && !errors.Is(got, cause) {
				t.Fatalf("attached cause lost deadline: %v", got)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Fatalf("attached cause lost runner error: %v", got)
			}
		})
	}
}

type observedContext struct {
	context.Context
	observations int
}

func (ctx *observedContext) Value(key any) any {
	ctx.observations++
	return ctx.Context.Value(key)
}

func (ctx *observedContext) Err() error {
	ctx.observations++
	return ctx.Context.Err() //nolint:wrapcheck // Preserve the observed context's exact error.
}

func TestAttachCauseBeforeExpiry(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	observed := &observedContext{Context: ctx}
	err := errors.New("runner failed before expiry")
	done, got := AttachCause(observed, err)
	cause := errors.New("runner call expired")
	cancel(cause)
	if observed.observations != 1 {
		t.Fatalf("context observations = %d, want 1", observed.observations)
	}
	if done {
		t.Fatal("completed call became expired after the observation")
	}
	//nolint:errorlint // Identity proves the error agrees with the original observation.
	if got != err {
		t.Fatalf("attached cause = %v, want unchanged %v", got, err)
	}
	done, got = AttachCause(observed, err)
	if !done || !errors.Is(got, cause) || !errors.Is(got, err) {
		t.Fatalf("attached cause after cancellation = %t, %v, want cause and error", done, got)
	}
}
