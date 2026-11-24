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
	parent, cancelParent := context.WithCancelCause(context.Background())
	cancelParent(errors.New("client cancelled"))
	child, cancelChild := CallContext(parent, "child", Deadline{Timeout: time.Second})
	defer cancelChild()
	expiredParent, cancelExpiredParent := context.WithTimeoutCause(
		context.Background(), time.Millisecond, errors.New("parent expired"),
	)
	defer cancelExpiredParent()
	<-expiredParent.Done()
	expiredChild, cancelExpiredChild := CallContext(
		expiredParent, "child", Deadline{Timeout: time.Second},
	)
	defer cancelExpiredChild()
	nested, cancelNested := CallContext(ctx, "nested call", Deadline{Timeout: time.Second})
	defer cancelNested()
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
		own     bool
		combine bool
	}{
		{name: "own expiry nil", ctx: ctx, want: cause, own: true},
		{name: "own expiry wrapped", ctx: ctx, err: wrapped, want: wrapped, own: true},
		{
			name: "own expiry unwrapped", ctx: ctx, err: other, own: true, combine: true,
			want: fmt.Errorf("%w: %w", cause, other),
		},
		{name: "parent cancellation", ctx: child, err: other, want: other},
		{name: "parent cancellation nil", ctx: child},
		{name: "parent expiry", ctx: expiredChild, err: other, want: other},
		{name: "parent call expiry", ctx: nested, err: other, want: other},
		{name: "no expiry", ctx: active, err: other, want: other},
		{name: "nil", ctx: context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := AttachCause(tc.ctx, tc.err)
			if CallDeadlineExceeded(tc.ctx) != tc.own {
				t.Fatalf("own deadline expiry = %t, want %t", CallDeadlineExceeded(tc.ctx), tc.own)
			}
			if !tc.combine {
				//nolint:errorlint // Identity proves the original error was returned unchanged.
				if got != tc.want {
					t.Fatalf("attached cause = %v, want unchanged %v", got, tc.want)
				}
			} else if got == nil || got.Error() != tc.want.Error() {
				t.Fatalf("attached cause = %v, want %q", got, tc.want)
			}
			if tc.own && !errors.Is(got, cause) {
				t.Fatalf("attached cause lost deadline: %v", got)
			}
			if tc.err != nil && !errors.Is(got, tc.err) {
				t.Fatalf("attached cause lost runner error: %v", got)
			}
		})
	}
}
