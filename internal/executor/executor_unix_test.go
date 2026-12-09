// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

//go:build !windows

package executor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"golang.org/x/sys/unix"
)

func TestExecuteTimeoutKillsProcessGroup(t *testing.T) {
	// The executor arms its timer when it spawns the helper and the test cannot
	// delay it, so an attempt whose timeout fired before the helper started its
	// child proves nothing about the group. Double the timeout until one does.
	for timeout := 80 * time.Millisecond; timeout <= 10*time.Second; timeout *= 2 {
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		result := executeTree(context.Background(), t, pidFile, timeout)
		if result.Status != runstore.StatusTimeout {
			t.Fatalf("result = %#v, want timeout", result)
		}
		if _, err := os.Stat(pidFile); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		requireChildGone(t, pidFile)
		return
	}
	t.Fatal("helper never started its child before the timeout fired")
}

func TestExecuteCancellationKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cancelAfterFileExists(ctx, cancel, pidFile)
	// The timeout only bounds a helper that never starts its child.
	result := executeTree(ctx, t, pidFile, 10*time.Second)
	if result.Status != runstore.StatusCancelled {
		t.Fatalf("result = %#v, want cancelled", result)
	}
	requireChildGone(t, pidFile)
}

func TestProcessGroupGoneAcceptsRecycledGroupNumber(t *testing.T) {
	for _, test := range []struct {
		err  error
		name string
		want bool
	}{
		{name: "no such process", err: syscall.ESRCH, want: true},
		{name: "recycled group number", err: syscall.EPERM, want: true},
		{name: "wrapped recycled group number", err: fmt.Errorf("probe: %w", syscall.EPERM), want: true},
		{name: "invalid argument", err: syscall.EINVAL, want: false},
		{name: "unrelated failure", err: errors.New("failed"), want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := processGroupGone(test.err); got != test.want {
				t.Fatalf("processGroupGone(%v) = %v, want %v", test.err, got, test.want)
			}
		})
	}
}

func TestStopReturnsWhenProcessGroupExitsOnSIGTERM(t *testing.T) {
	const grace = 10 * time.Second
	if elapsed := stopHelperProcess(t, "sleep", grace); elapsed >= grace/2 {
		t.Fatalf("stop took %s, want less than %s after SIGTERM", elapsed, grace/2)
	}
}

func TestStopWaitsForGraceBeforeSIGKILL(t *testing.T) {
	const grace = time.Second
	if elapsed := stopHelperProcess(t, "child", grace); elapsed < grace {
		t.Fatalf("stop took %s, want at least %s before SIGKILL", elapsed, grace)
	}
}

// A process that only leads its own group stays in the client's session, keeps
// the client's terminal and is stopped by SIGTTIN on its first read from it.
func TestStartGivesTheProcessItsOwnSession(t *testing.T) {
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{TaskID: "test:session"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := Start(helperCommand("sleep", ""), handle, Config{Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	pid := run.Meta().PID
	session, sessionErr := unix.Getsid(pid)
	group, groupErr := unix.Getpgid(pid)
	if stopErr := run.Stop(); stopErr != nil {
		t.Fatal(stopErr)
	}
	if sessionErr != nil || groupErr != nil {
		t.Fatalf("read process session and group: %v, %v", sessionErr, groupErr)
	}
	if session != pid || group != pid {
		t.Fatalf("session = %d, group = %d, want both to be the process %d", session, group, pid)
	}
}

func stopHelperProcess(t *testing.T, mode string, grace time.Duration) time.Duration {
	t.Helper()
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{TaskID: "test:stop"})
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(root, "helper.pid")
	run, err := Start(helperCommand(mode, pidFile), handle, Config{Timeout: time.Minute, Grace: grace})
	if err != nil {
		t.Fatal(err)
	}
	ready, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cancelAfterFileExists(ready, cancel, pidFile)
	_, readyErr := os.Stat(pidFile)

	started := time.Now()
	stopErr := run.StopWithReason("stopped by test")
	elapsed := time.Since(started)
	if readyErr != nil {
		t.Fatalf("helper did not publish its PID: %v", readyErr)
	}
	if stopErr != nil {
		t.Fatal(stopErr)
	}
	if status := run.Meta().Status; status != runstore.StatusCancelled {
		t.Fatalf("final status = %s, want %s", status, runstore.StatusCancelled)
	}
	requireChildGone(t, pidFile)
	return elapsed
}

func executeTree(
	ctx context.Context,
	t *testing.T,
	pidFile string,
	timeout time.Duration,
) runstore.Meta {
	t.Helper()
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{TaskID: "test:tree"})
	if err != nil {
		t.Fatal(err)
	}
	result, err := Execute(
		ctx,
		helperCommand("tree", pidFile),
		handle,
		Config{Timeout: timeout, Grace: 20 * time.Millisecond},
	)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func requireChildGone(t *testing.T, pidFile string) {
	t.Helper()
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("helper did not write child PID: %v", err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("child process %d survived termination", pid)
}
