// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runstore

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

func TestWriteStartupFailureCreatesAndReplacesRecord(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	path := startupFailurePath(t, home, root)
	first := StartupFailure{
		Time:    time.Date(2026, time.September, 8, 10, 0, 0, 0, time.UTC),
		Version: "v0.6.0",
		Commit:  "abcdef0",
		Args:    []string{"--root", root},
		Root:    root,
		Options: map[string]string{"timeout": "15m0s"},
		Error:   "first refusal",
	}
	if err := WriteStartupFailure(home, root, first); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("record mode = %o, want 600", got)
		}
	}
	if got := readStartupFailure(t, path); !reflect.DeepEqual(got, first) {
		t.Fatalf("startup failure = %#v, want %#v", got, first)
	}

	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	second := first
	second.Time = first.Time.Add(time.Minute)
	second.Args = []string{"--unknown"}
	second.Error = "second refusal"
	if err := WriteStartupFailure(home, root, second); err != nil {
		t.Fatal(err)
	}
	if got := readStartupFailure(t, path); !reflect.DeepEqual(got, second) {
		t.Fatalf("replacement startup failure = %#v, want %#v", got, second)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("replacement mode = %o, want 600", got)
		}
	}
}

func TestWriteStartupFailureRefusesDirectorySymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require elevated privileges on Windows")
	}
	for _, test := range []struct {
		link func(home, tree string) string
		name string
	}{
		{name: "state home", link: func(home, _ string) string { return home }},
		{name: "tree state", link: func(_, tree string) string { return tree }},
	} {
		t.Run(test.name, func(t *testing.T) {
			home, root, target := filepath.Join(t.TempDir(), "state"), t.TempDir(), t.TempDir()
			link := test.link(home, filepath.Dir(startupFailurePath(t, home, root)))
			if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := WriteStartupFailure(home, root, StartupFailure{Error: "refusal"}); err == nil {
				t.Fatal("WriteStartupFailure succeeded through a directory symlink")
			}
			entries, err := os.ReadDir(target)
			if err != nil || len(entries) != 0 {
				t.Fatalf("symlink target entries = %v, %v, want none", entries, err)
			}
		})
	}
}

func TestStartupFailureOfMissingRootIsRecorded(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(t.TempDir(), "missing")
	if err := WriteStartupFailure(home, root, StartupFailure{Error: "no such root"}); err != nil {
		t.Fatal(err)
	}
	if got := readStartupFailure(t, startupFailurePath(t, home, root)); got.Error != "no such root" {
		t.Fatalf("startup failure = %#v", got)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recording a refusal created the missing root: %v", err)
	}
}

func TestRemoveStartupFailureRemovesOnlyExistingRecord(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	path := startupFailurePath(t, home, root)
	if err := WriteStartupFailure(home, root, StartupFailure{Error: "refusal"}); err != nil {
		t.Fatal(err)
	}
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveStartupFailure(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup failure still exists: %v", err)
	}
	if err := store.RemoveStartupFailure(); err != nil {
		t.Fatalf("remove missing startup failure: %v", err)
	}
}

func TestStartupFailureIsInvisibleToRunLedger(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	path := startupFailurePath(t, home, root)
	if err := WriteStartupFailure(home, root, StartupFailure{Error: "refusal"}); err != nil {
		t.Fatal(err)
	}
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.ListRecentPage(10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Runs) != 0 || page.Scanned != 0 || page.SkippedMetadata != 0 ||
		page.SkippedIdentity != 0 || page.More {
		t.Fatalf("startup failure appeared in run ledger: %#v", page)
	}
	if err := store.Cleanup(time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("cleanup removed startup failure: %v", err)
	}
}

func startupFailurePath(t *testing.T, home, root string) string {
	t.Helper()
	tree, err := TreeStateDir(home, root)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(tree, "startup-error.json")
}

func readStartupFailure(t *testing.T, path string) StartupFailure {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var failure StartupFailure
	if err := json.Unmarshal(data, &failure); err != nil {
		t.Fatal(err)
	}
	return failure
}
