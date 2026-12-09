// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package executor

import (
	"context"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestAwaitKeepsZeroExitWhenDrainingOutputFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture holds the pipe open with a POSIX background process")
	}
	root := t.TempDir()
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{})
	if err != nil {
		t.Fatal(err)
	}
	// The background sleep inherits stdout and outlives the shell, so draining
	// the pipe cannot finish within Grace: Wait reports ErrWaitDelay for a
	// process that exited zero. That is the shape Windows reaches on its own.
	command := exec.CommandContext(context.Background(), "sh", "-c", "sleep 30 & echo out")
	run, err := Start(command, handle, Config{
		Timeout:  time.Minute,
		TailSize: 4096,
		Grace:    50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	result := run.Wait(context.Background())
	if result.Status != runstore.StatusOK || result.ExitCode != 0 {
		t.Fatalf("result = %#v, want a zero exit reported as ok", result)
	}
	if got := result.Error; !strings.Contains(got, "WaitDelay") {
		t.Fatalf("recorded error = %q, want the wait error kept", got)
	}
	if got := result.Error; !strings.Contains(got, "capturing task output failed:") {
		t.Fatalf("recorded error = %q, want the capture failure named", got)
	}
}

func TestDeniedWriteReportsOnlyScopedRefusals(t *testing.T) {
	const refusal = "sh: refused: Operation not permitted"
	for _, testCase := range []struct {
		name   string
		status runstore.Status
		stderr string
		want   string
		scope  []string
	}{
		{name: "unscoped", status: runstore.StatusOK, stderr: refusal},
		{name: "silent", status: runstore.StatusOK, scope: []string{"/scope"}},
		{
			name:   "other error",
			status: runstore.StatusOK,
			scope:  []string{"/scope"},
			stderr: "sh: refused: Permission denied",
		},
		{
			name:   "failed run",
			status: runstore.StatusNonzero,
			scope:  []string{"/scope"},
			stderr: refusal,
		},
		{
			name:   "refused line among others",
			status: runstore.StatusOK,
			scope:  []string{"/scope"},
			stderr: "first\n" + refusal + "\nlast\n",
			want:   `"` + refusal + `"`,
		},
		{
			name:   "long line",
			status: runstore.StatusOK,
			scope:  []string{"/scope"},
			stderr: refusal + strings.Repeat("x", 1024),
			want:   refusal + strings.Repeat("x", 512-len(refusal)) + `..."`,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			err := deniedWrite(testCase.status, testCase.scope, testCase.stderr)
			if testCase.want == "" {
				if err != nil {
					t.Fatalf("deniedWrite = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("deniedWrite = %v, want it to quote %s", err, testCase.want)
			}
		})
	}
}

func TestRunMetaReturnsDeepCopy(t *testing.T) {
	run := &Run{meta: runstore.Meta{
		Args:       []string{"argument"},
		EnvNames:   []string{"NAME"},
		WriteScope: []string{"/scope"},
	}}

	snapshot := run.Meta()
	snapshot.Args[0] = "changed argument"
	snapshot.EnvNames[0] = "CHANGED"
	snapshot.WriteScope[0] = "/changed-scope"

	meta := run.Meta()
	if !slices.Equal(meta.Args, []string{"argument"}) {
		t.Fatalf("Meta Args after caller mutation = %q, want independent copy", meta.Args)
	}
	if !slices.Equal(meta.EnvNames, []string{"NAME"}) {
		t.Fatalf("Meta EnvNames after caller mutation = %q, want independent copy", meta.EnvNames)
	}
	if !slices.Equal(meta.WriteScope, []string{"/scope"}) {
		t.Fatalf("Meta WriteScope after caller mutation = %q, want independent copy", meta.WriteScope)
	}
}

func TestTailRetainsNewestBytes(t *testing.T) {
	tail := NewTail(5)
	assertWrite(t, tail, "abc")
	if tail.Truncated() {
		t.Fatal("short initial write was marked truncated")
	}
	assertWrite(t, tail, "def")
	if got := tail.String(); got != "bcdef" {
		t.Fatalf("tail = %q, want %q", got, "bcdef")
	}
	if !tail.Truncated() {
		t.Fatal("overflow was not marked truncated")
	}
}

func TestTailExactCapacityIsNotTruncated(t *testing.T) {
	tail := NewTail(5)
	assertWrite(t, tail, "abcde")
	if got := tail.String(); got != "abcde" {
		t.Fatalf("tail = %q, want %q", got, "abcde")
	}
	if tail.Truncated() {
		t.Fatal("exact-capacity initial write was marked truncated")
	}
}

func TestTailOversizedAndZeroCapacity(t *testing.T) {
	tail := NewTail(4)
	assertWrite(t, tail, "abcdefgh")
	if got := tail.String(); got != "efgh" || !tail.Truncated() {
		t.Fatalf("oversized tail = %q, truncated = %v", got, tail.Truncated())
	}

	empty := NewTail(-1)
	assertWrite(t, empty, "discarded")
	if got := empty.String(); got != "" || !empty.Truncated() {
		t.Fatalf("zero-capacity tail = %q, truncated = %v", got, empty.Truncated())
	}
}

func assertWrite(t *testing.T, tail *Tail, value string) {
	t.Helper()
	n, err := tail.Write([]byte(value))
	if err != nil || n != len(value) {
		t.Fatalf("Write(%q) = %d, %v", value, n, err)
	}
}
