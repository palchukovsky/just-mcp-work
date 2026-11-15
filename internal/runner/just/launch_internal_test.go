// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package just

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestBuildCommandCancelsHungDump(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake just executable requires a POSIX shell")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("build:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "just")
	ready := filepath.Join(dir, "ready")
	// The grandchild holds both output pipes after cancellation kills its parent.
	script := "#!/bin/sh\nsleep 5 &\necho ready > \"$PWD/ready\"\nwait\n"
	// #nosec G306 -- this fixed test fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancelTimeout := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancelTimeout()
	buildCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan error, 1)
	go func() {
		_, err := newRunner(binary, runner.ModeSafe).BuildCommand(
			buildCtx,
			dir,
			runner.Task{
				ID:     "just:build",
				Runner: "just",
				Name:   "build",
				Meta:   map[string]any{"namepath": "build", "confirm": false},
			},
			nil,
		)
		done <- err
	}()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("dump exited before cancellation: %v", err)
		case <-ctx.Done():
			t.Fatal("fake just did not enter discovery")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cause := errors.New("discovery stopped by caller")
	cancel(cause)
	select {
	case err := <-done:
		if !errors.Is(err, cause) {
			t.Fatalf("cancelled dump error = %v, want wrapped cancellation cause", err)
		}
	case <-time.After(runner.DiscoveryWaitDelay + time.Second):
		t.Fatal("cancelled discovery did not return while grandchild held output pipes")
	}
}
