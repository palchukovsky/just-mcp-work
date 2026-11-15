// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runnertest

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// CommandSurvivesCancellation checks that build-time cancellation cannot kill
// the returned command. A missing executable avoids running the task itself.
func CommandSurvivesCancellation(
	t *testing.T,
	build func(context.Context) (*exec.Cmd, error),
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd, err := build(ctx)
	if err != nil {
		t.Fatalf("build command: %v", err)
	}
	cancel()
	cmd.Path = filepath.Join(t.TempDir(), "missing-executable")
	// Clear a failed PATH lookup so Start reaches the command's context check.
	cmd.Err = nil
	err = cmd.Start()
	if err == nil {
		if waitErr := cmd.Wait(); waitErr != nil {
			t.Errorf("wait unexpected process: %v", waitErr)
		}
		t.Fatal("missing executable unexpectedly started")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("returned command retained build context: %v", err)
	}
}
