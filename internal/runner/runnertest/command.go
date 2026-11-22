// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runnertest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// CommandSurvivesCancellation checks that build-time cancellation cannot kill
// the returned command. A missing working directory prevents it from starting.
func CommandSurvivesCancellation(
	t *testing.T,
	build func(context.Context) (*exec.Cmd, error),
) {
	t.Helper()
	if err := checkCommandSurvivesCancellation(t.Context(), t.TempDir(), build); err != nil {
		t.Fatalf("check command cancellation: %v", err)
	}
}

func checkCommandSurvivesCancellation(
	ctx context.Context,
	tempDir string,
	build func(context.Context) (*exec.Cmd, error),
) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate test executable: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, err := build(ctx)
	if err != nil {
		return fmt.Errorf("build command: %w", err)
	}
	cancel()
	probe := *cmd
	probe.Path = executable
	probe.Err = nil
	probe.Dir = filepath.Join(tempDir, "missing-working-directory")
	// Without platform attributes, StartProcess checks the directory itself.
	probe.SysProcAttr = nil
	err = probe.Start()
	if err == nil {
		killErr := probe.Process.Kill()
		waitErr := probe.Wait()
		return errors.Join(errors.New("command unexpectedly started"), killErr, waitErr)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("returned command retained build context: %w", err)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("start command with missing working directory: %w", err)
	}
	return nil
}
