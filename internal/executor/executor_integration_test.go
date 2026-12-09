// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestExecuteCapturesSuccessAndNonzero(t *testing.T) {
	for _, test := range []struct {
		name string
		mode string
		ok   bool
		code int
	}{
		{name: "success", mode: "success", ok: true, code: 0},
		{name: "nonzero", mode: "nonzero", ok: false, code: 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := runstore.NewForWorktree(t.TempDir(), root, root)
			if err != nil {
				t.Fatal(err)
			}
			handle, err := store.Begin(runstore.Meta{TaskID: "test:helper"})
			if err != nil {
				t.Fatal(err)
			}
			cmd := helperCommand(test.mode, "")
			result, err := Execute(
				context.Background(),
				cmd,
				handle,
				// Grace keeps its default: it bounds the output drain the assertions below read.
				Config{Timeout: 5 * time.Second},
			)
			if err != nil {
				t.Fatal(err)
			}
			if result.OK != test.ok || result.ExitCode == nil || *result.ExitCode != test.code {
				t.Fatalf("result = %#v", result)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf(`"exit_code":%d`, test.code); !strings.Contains(
				string(encoded),
				want,
			) {
				t.Fatalf("finished receipt = %s, want %s", encoded, want)
			}
			stdout, err := store.ReadLog(result.RunID, "stdout", 0, 1024)
			if err != nil || !strings.Contains(string(stdout), "stdout\n") {
				t.Fatalf("stdout = %q, %v", stdout, err)
			}
			stderr, err := store.ReadLog(result.RunID, "stderr", 0, 1024)
			if err != nil || string(stderr) != "stderr\n" {
				t.Fatalf("stderr = %q, %v", stderr, err)
			}
		})
	}
}

func TestExecuteCancellation(t *testing.T) {
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{TaskID: "test:cancel"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	result, err := Execute(
		ctx,
		helperCommand("tree", ""),
		handle,
		Config{Timeout: time.Second, Grace: 20 * time.Millisecond},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != runstore.StatusCancelled {
		t.Fatalf("result = %#v, want cancelled", result)
	}
}

func TestExecutePreCancelledDoesNotStartProcess(t *testing.T) {
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{TaskID: "test:pre-cancel"})
	if err != nil {
		t.Fatal(err)
	}
	markerPath := filepath.Join(root, "marker")
	cmd := helperCommand("marker", "")
	cmd.Env = append(cmd.Env, "JMW_EXECUTOR_MARKER="+markerPath)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := Execute(ctx, cmd, handle, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != runstore.StatusCancelled {
		t.Fatalf("result = %#v, want cancelled", result)
	}
	if cmd.Process != nil {
		t.Fatalf("process started with PID %d", cmd.Process.Pid)
	}
	if result.Message != ctx.Err().Error() || result.Message != StatusMessage(handle.Meta) {
		t.Fatalf("message = %q, want %q", result.Message, ctx.Err().Error())
	}
	if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("marker stat error = %v, want not exist", statErr)
	}
}

func TestExecutorHelperProcess(_ *testing.T) {
	mode := os.Getenv("JMW_EXECUTOR_HELPER")
	if mode == "" {
		return
	}
	//nolint:errcheck // The helper exits immediately when test output is unavailable.
	_, _ = os.Stdout.WriteString("stdout\n")
	//nolint:errcheck // The helper exits immediately when test output is unavailable.
	_, _ = os.Stderr.WriteString("stderr\n")
	pid := os.Getpid()
	switch mode {
	case "success":
		return
	case "nonzero":
		os.Exit(7)
	case "marker":
		// #nosec G304,G703 -- the test controls its temporary marker path.
		if err := os.WriteFile(os.Getenv("JMW_EXECUTOR_MARKER"), []byte("started"), 0o600); err != nil {
			os.Exit(2)
		}
		return
	case "sleep":
	case "child":
		configureHelperChild()
	case "tree":
		child := helperCommand("child", "")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		pid = child.Process.Pid
	default:
		os.Exit(3)
	}
	if path := os.Getenv("JMW_EXECUTOR_CHILD_PID"); path != "" {
		if err := writeHelperPID(path, pid); err != nil {
			os.Exit(2)
		}
	}
	for {
		time.Sleep(time.Hour)
	}
}

func helperCommand(mode, pidPath string) *exec.Cmd {
	// #nosec G204,G702 -- fixed test binary and helper selector.
	cmd := exec.CommandContext(
		context.Background(),
		os.Args[0],
		"-test.run=TestExecutorHelperProcess",
	)
	cmd.Env = append(
		os.Environ(),
		"JMW_EXECUTOR_HELPER="+mode,
		"JMW_EXECUTOR_CHILD_PID="+pidPath,
	)
	return cmd
}

func stringPID(pid int) string {
	return fmt.Sprint(pid)
}

// writeHelperPID publishes pid at path atomically, so a reader sees either no
// file or the complete number.
func writeHelperPID(path string, pid int) error {
	tmp := path + ".tmp"
	// #nosec G304,G703 -- the test controls its temporary PID file path.
	if err := os.WriteFile(tmp, []byte(stringPID(pid)), 0o600); err != nil {
		return fmt.Errorf("write PID file: %w", err)
	}
	// #nosec G703 -- the test controls its temporary PID file path.
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("publish PID file: %w", err)
	}
	return nil
}

// cancelAfterFileExists cancels once path exists and returns when ctx is done.
func cancelAfterFileExists(ctx context.Context, cancel context.CancelFunc, path string) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := os.Stat(path); err == nil {
				cancel()
				return
			}
		}
	}
}
