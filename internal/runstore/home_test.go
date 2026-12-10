// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runstore

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestUserHomeRefusesARelativeDirectory(t *testing.T) {
	variable := "HOME"
	if runtime.GOOS == "windows" {
		variable = "LocalAppData"
	}
	t.Setenv(variable, t.TempDir())
	if home, err := UserHome(); err != nil || !filepath.IsAbs(home) {
		t.Fatalf("UserHome = %q, %v, want an absolute path", home, err)
	}
	for _, relative := range []string{".", "state"} {
		t.Setenv(variable, relative)
		home, err := UserHome()
		if err == nil || !strings.Contains(err.Error(), "not an absolute path") {
			t.Errorf("UserHome with %s=%q = %q, %v, want a refusal", variable, relative, home, err)
		}
	}
}

// TestRefusalKeepsTheRetentionOnRecord covers a second server refused in a tree
// whose working server keeps its runs for a time of its own.
func TestRefusalKeepsTheRetentionOnRecord(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	refuse := func() {
		t.Helper()
		failure := StartupFailure{Error: "refusal", Retention: time.Hour}
		if err := WriteStartupFailure(home, root, failure); err != nil {
			t.Fatal(err)
		}
	}
	refuse()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readRetention(store.StateRoot()); err != nil || got != time.Hour {
		t.Fatalf("retention recorded by a refusal alone = %s, %v, want 1h", got, err)
	}
	const month = 720 * time.Hour
	if err := store.RecordRetention(month); err != nil {
		t.Fatal(err)
	}
	refuse()
	if got, err := readRetention(store.StateRoot()); err != nil || got != month {
		t.Errorf("retention after a refusal = %s, %v, want the server's %s", got, err, month)
	}
}

// TestRunRestoresTheWholeStateHome removes the directory of every tree and its
// parents under a live server.
func TestRunRestoresTheWholeStateHome(t *testing.T) {
	base, root := t.TempDir(), t.TempDir()
	home := filepath.Join(base, "state", productDirName)
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordRetention(time.Hour); err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{home, filepath.Dir(home)} {
		if err := os.RemoveAll(removed); err != nil {
			t.Fatal(err)
		}
		handle, err := store.Begin(Meta{TaskID: "just:test"})
		if err != nil {
			t.Fatalf("a run after %s was removed: %v", removed, err)
		}
		if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
			t.Fatal(err)
		}
		if _, err := readRetention(store.StateRoot()); err != nil {
			t.Errorf("the tree came back without its retention: %v", err)
		}
	}
}

// TestUnreadableJournalHidesNoOtherOne puts a tree nobody may read between this
// one and the tree that holds the run.
func TestUnreadableJournalHidesNoOtherOne(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the test needs a directory its own user cannot read")
	}
	home, root := t.TempDir(), t.TempDir()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	// The journals are searched in the order of their names.
	named := func(name string) string {
		t.Helper()
		tree := filepath.Join(t.TempDir(), name)
		if mkdirErr := os.Mkdir(tree, 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		return tree
	}
	closed, _ := storeWithRun(t, home, named("a-closed"), "nobody reads this\n")
	_, runID := storeWithRun(t, home, named("b-open"), "from the open tree\n")
	if err = os.Chmod(closed.StateRoot(), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if chmodErr := os.Chmod(closed.StateRoot(), 0o700); chmodErr != nil {
			t.Error(chmodErr)
		}
	})
	assertForeignLog(t, store, runID, "from the open tree\n")

	_, err = store.Get(uuid.Must(uuid.NewV7()).String())
	if err == nil {
		t.Fatal("unknown run was found")
	}
	for _, want := range []string{"unknown run_id", "could not be read", closed.LogRoot()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unknown run error = %v, want it to mention %q", err, want)
		}
	}
}

// TestCleanupFollowsNoLinkedJournal gives a tree the journal of another one as
// its own, through a link: the runs there stay for their own tree's retention.
func TestCleanupFollowsNoLinkedJournal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require elevated privileges on Windows")
	}
	home, root := t.TempDir(), t.TempDir()
	cleaner, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	stores := make([]*Store, 0, 2)
	for _, retention := range []time.Duration{time.Hour, 720 * time.Hour} {
		tree := t.TempDir()
		store, newErr := NewForWorktree(home, tree, tree)
		if newErr != nil {
			t.Fatal(newErr)
		}
		if recordErr := store.RecordRetention(retention); recordErr != nil {
			t.Fatal(recordErr)
		}
		stores = append(stores, store)
	}
	linked, owner := stores[0], stores[1]
	kept := finishedRun(t, owner, 2*time.Hour)
	if err := os.Remove(linked.LogRoot()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(owner.LogRoot(), linked.LogRoot()); err != nil {
		t.Fatal(err)
	}
	if err := cleaner.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a run was removed through a link to its journal: %v", err)
	}
	if _, err := os.Lstat(linked.LogRoot()); errors.Is(err, os.ErrNotExist) {
		t.Errorf("the link itself was removed: %v", err)
	}
}
