// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runnertest

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

func TestCommandSurvivesCancellation(t *testing.T) {
	t.Run("retained context", func(t *testing.T) {
		err := checkCommandSurvivesCancellation(
			t.Context(), t.TempDir(), func(ctx context.Context) (*exec.Cmd, error) {
				return exec.CommandContext(ctx, "unused-test-command"), nil
			},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("retained build context = %v, want context.Canceled", err)
		}
	})
	t.Run("detached context", func(t *testing.T) {
		CommandSurvivesCancellation(t, func(ctx context.Context) (*exec.Cmd, error) {
			return exec.CommandContext(context.WithoutCancel(ctx), "unused-test-command"), nil
		})
	})
}
