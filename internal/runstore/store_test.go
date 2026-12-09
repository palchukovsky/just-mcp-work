// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runstore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
)

//nolint:gocyclo,govet // This end-to-end test keeps metadata and paging assertions together.
func TestBeginFinishMetadataAndPagedLogs(t *testing.T) {
	worktreeRoot := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(worktreeRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	worktreeRoot, err := filepath.EvalSymlinks(worktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewForWorktree(t.TempDir(), t.TempDir(), worktreeRoot)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{
		WorktreeRoot: filepath.Join(t.TempDir(), "wrong-worktree"),
		ProjectPath:  "project",
		Runner:       "just",
		TaskID:       "just:test",
		Args:         []string{"one"},
		CWD:          worktreeRoot,
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := uuid.Parse(handle.Meta.RunID)
	if err != nil || parsed.Version() != 7 {
		t.Fatalf("run ID %q is not UUIDv7: %v", handle.Meta.RunID, err)
	}
	if handle.Meta.Status != StatusRunning || handle.Meta.StartedAt.IsZero() {
		t.Fatalf("initial metadata = %#v", handle.Meta)
	}
	if handle.Meta.AIProfile.Declared() {
		t.Fatalf("default AI profile = %#v, want none", handle.Meta.AIProfile)
	}
	if handle.Meta.OwnerPID != os.Getpid() {
		t.Fatalf("owner PID = %d, want %d", handle.Meta.OwnerPID, os.Getpid())
	}
	if (runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows") &&
		handle.Meta.OwnerIdentity == "" {
		t.Fatalf("owner process identity is empty: %#v", handle.Meta)
	}
	if !processMatches(handle.Meta.OwnerPID, handle.Meta.OwnerIdentity) {
		t.Fatalf("owner process identity does not match: %#v", handle.Meta)
	}
	if _, err := handle.Stdout().Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Stderr().Write([]byte("problem")); err != nil {
		t.Fatal(err)
	}
	page, err := store.ReadLog(handle.Meta.RunID, "stdout", 2, 3)
	if err != nil || string(page) != "cde" {
		t.Fatalf("ReadLog page = %q, %v", page, err)
	}
	if err := handle.Finish(StatusNonzero, 7, "exit status 7", false, true); err != nil {
		t.Fatal(err)
	}
	meta, err := store.Get(handle.Meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Status != StatusNonzero ||
		meta.WorktreeRoot != worktreeRoot ||
		meta.AIProfile.Declared() ||
		meta.ExitCode != 7 ||
		meta.StdoutBytes != 6 ||
		meta.StderrBytes != 7 ||
		!meta.StderrTruncated {
		t.Fatalf("final metadata = %#v", meta)
	}
	if meta.EndedAt.IsZero() || meta.EndedAt.Before(meta.StartedAt) {
		t.Fatalf("invalid run timestamps: %#v", meta)
	}
}

func TestBeginCopiesSliceMetadata(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"argument"}
	envNames := []string{"NAME"}
	writeScope := []string{"/scope"}
	handle, err := store.Begin(Meta{Args: args, EnvNames: envNames, WriteScope: writeScope})
	if err != nil {
		t.Fatal(err)
	}
	// The run is never finished here, so the log files stay open and Windows
	// refuses to remove the temporary directory.
	t.Cleanup(func() {
		if closeErr := errors.Join(handle.stdout.Close(), handle.stderr.Close()); closeErr != nil {
			t.Error(closeErr)
		}
	})
	args[0] = "changed argument"
	envNames[0] = "CHANGED"
	writeScope[0] = "/changed-scope"
	if got := handle.Meta.Args; len(got) != 1 || got[0] != "argument" {
		t.Fatalf("handle Args after caller mutation = %q, want independent copy", got)
	}
	if got := handle.Meta.EnvNames; len(got) != 1 || got[0] != "NAME" {
		t.Fatalf("handle EnvNames after caller mutation = %q, want independent copy", got)
	}
	if got := handle.Meta.WriteScope; len(got) != 1 || got[0] != "/scope" {
		t.Fatalf("handle WriteScope after caller mutation = %q, want independent copy", got)
	}
}

func TestBeginPersistsOnlyCanonicalAIProfile(t *testing.T) {
	store, err := NewForWorktree(t.TempDir(), t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	codex, err := aiprofile.Parse("codex")
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "agent:codex", AIProfile: codex})
	if err != nil {
		t.Fatal(err)
	}
	// The run is never finished here, so the log files stay open and Windows
	// refuses to remove the temporary directory.
	t.Cleanup(func() {
		if closeErr := errors.Join(handle.stdout.Close(), handle.stderr.Close()); closeErr != nil {
			t.Error(closeErr)
		}
	})
	if handle.Meta.AIProfile != codex {
		t.Fatalf("run AI profile = %#v, want %#v", handle.Meta.AIProfile, codex)
	}

	invalid := codex
	invalid.Transport = "native"
	if _, err = store.Begin(Meta{AIProfile: invalid}); err == nil {
		t.Fatal("Begin accepted a modified AI profile")
	}
}

// TestStoreKeepsAnUndeclaredAIProfileAbsent pins that a run started without a
// declared profile carries none: meta.json has no ai_profile key, and reading
// it back, alone or in a listing, does not invent a profile.
func TestStoreKeepsAnUndeclaredAIProfileAbsent(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:undeclared-profile"})
	if err != nil {
		t.Fatal(err)
	}
	if err = handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(handle.dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"ai_profile"`) {
		t.Fatalf("meta.json records a profile for an undeclared run:\n%s", data)
	}

	meta, err := store.Get(handle.Meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.AIProfile.Declared() {
		t.Fatalf("undeclared AI profile = %#v, want none", meta.AIProfile)
	}
	page, err := store.ListRecent(1)
	if err != nil || len(page.Runs) != 1 || page.Runs[0].Meta.AIProfile.Declared() {
		t.Fatalf("ListRecent = %#v, %v, want a run without a profile", page, err)
	}
}

// TestStoreReadsARecordedUnknownAIProfileAsAbsent covers the upgrade over runs
// already on disk: a record written by a release that declared the retired
// unknown family reads back without a profile, alone and in a listing, so that
// family reaches no receipt while the record sits out its retention.
func TestStoreReadsARecordedUnknownAIProfileAsAbsent(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:unknown-profile"})
	if err != nil {
		t.Fatal(err)
	}
	if err = handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	mutatePersistedMetadata(
		t,
		filepath.Join(handle.dir, "meta.json"),
		func(metadata map[string]any) {
			metadata["ai_profile"] = map[string]any{
				"family":          "unknown",
				"profile_id":      "jmw/unknown",
				"profile_version": "1",
				"transport":       "mcp-stdio",
			}
		},
	)

	meta, err := store.Get(handle.Meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.AIProfile.Declared() {
		t.Fatalf("recorded unknown AI profile = %#v, want none", meta.AIProfile)
	}
	page, err := store.ListRecent(1)
	if err != nil || len(page.Runs) != 1 || page.Runs[0].Meta.AIProfile.Declared() {
		t.Fatalf("ListRecent = %#v, %v, want a run without a profile", page, err)
	}
}

//nolint:gocyclo // The regression covers every read and cleanup path for one stored run.
func TestStoreReadsAndCleansUpCompletedStaleRunWithFutureAIProfile(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:future-profile"})
	if err != nil {
		t.Fatal(err)
	}
	const logText = "future-profile output"
	if _, err = handle.Stdout().Write([]byte(logText)); err != nil {
		t.Fatal(err)
	}
	if err = handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	handle.Meta.EndedAt = time.Now().UTC().Add(-2 * time.Hour)
	if err = store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}

	futureProfile := aiprofile.Profile{
		Family:    aiprofile.Family("future-family"),
		ID:        "future/profile",
		Version:   "42",
		Transport: "future-transport",
	}
	mutatePersistedMetadata(
		t,
		filepath.Join(handle.dir, "meta.json"),
		func(metadata map[string]any) {
			metadata["ai_profile"] = map[string]any{
				"family":          futureProfile.Family,
				"profile_id":      futureProfile.ID,
				"profile_version": futureProfile.Version,
				"transport":       futureProfile.Transport,
			}
		},
	)

	// The record stays readable and reaches every path below; only the family
	// it names, which this release cannot present, is not passed on.
	meta, err := store.Get(handle.Meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.AIProfile.Declared() {
		t.Fatalf("Get AI profile = %#v, want none for %#v", meta.AIProfile, futureProfile)
	}
	logData, err := store.ReadLog(handle.Meta.RunID, "stdout", 0, int64(len(logText)))
	if err != nil || string(logData) != logText {
		t.Fatalf("ReadLog = %q, %v, want %q", logData, err, logText)
	}
	page, err := store.ListRecent(1)
	if err != nil || len(page.Runs) != 1 ||
		page.Runs[0].Meta.RunID != handle.Meta.RunID ||
		page.Runs[0].Meta.AIProfile.Declared() {
		t.Fatalf("ListRecent = %#v, %v, want future-profile run without a profile", page, err)
	}

	if err = store.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(handle.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired future-profile run still exists: %v", err)
	}
}

//nolint:gocyclo // The table checks direct and paged reads for each identity state.
func TestStoreRequiresMatchingPersistedWorktreeIdentity(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		mutate    func(map[string]any, string)
		wantError string
	}{
		{
			name: "missing",
			mutate: func(metadata map[string]any, _ string) {
				delete(metadata, "worktree_root")
			},
			wantError: "missing required worktree_root",
		},
		{
			name: "mismatched",
			mutate: func(metadata map[string]any, root string) {
				metadata["worktree_root"] = filepath.Join(root, "other-worktree")
			},
			wantError: "does not match store worktree root",
		},
		{
			name:   "matching",
			mutate: func(map[string]any, string) {},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := NewForWorktree(t.TempDir(), root, root)
			if err != nil {
				t.Fatal(err)
			}
			handle, err := store.Begin(Meta{
				WorktreeRoot: filepath.Join(root, "caller-supplied"),
				TaskID:       "just:identity",
			})
			if err != nil {
				t.Fatal(err)
			}
			if handle.Meta.WorktreeRoot != store.WorktreeRoot() {
				t.Fatalf(
					"begin worktree root = %q, want store identity %q",
					handle.Meta.WorktreeRoot,
					store.WorktreeRoot(),
				)
			}
			if _, writeErr := handle.Stdout().Write([]byte("identity-output")); writeErr != nil {
				t.Fatal(writeErr)
			}
			if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
				t.Fatal(finishErr)
			}
			metaPath := filepath.Join(store.LogRoot(), handle.Meta.RunID, "meta.json")
			data, err := os.ReadFile(metaPath)
			if err != nil {
				t.Fatal(err)
			}
			var metadata map[string]any
			if decodeErr := json.Unmarshal(data, &metadata); decodeErr != nil {
				t.Fatal(decodeErr)
			}
			testCase.mutate(metadata, root)
			data, err = json.Marshal(metadata)
			if err != nil {
				t.Fatal(err)
			}
			if writeErr := os.WriteFile(metaPath, data, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}

			_, _, existingErr := store.existingRun(handle.Meta.RunID)
			meta, getErr := store.Get(handle.Meta.RunID)
			page, listErr := store.ListRecent(10)
			log, readErr := store.ReadLog(handle.Meta.RunID, "stdout", 0, 64)
			tail, tailErr := store.ReadLogTail(handle.Meta.RunID, "stdout", 64)
			state, stateErr := store.LogState(handle.Meta.RunID)
			zeroTail, zeroTailErr := store.ReadLogTail(handle.Meta.RunID, "stdout", 0)
			if zeroTailErr != nil || zeroTail != nil {
				t.Fatalf("zero-byte tail = %q, %v", zeroTail, zeroTailErr)
			}
			if testCase.wantError == "" {
				if existingErr != nil || getErr != nil || listErr != nil ||
					readErr != nil || tailErr != nil || stateErr != nil ||
					meta.WorktreeRoot != store.WorktreeRoot() || len(page.Runs) != 1 ||
					page.Runs[0].Meta.WorktreeRoot != store.WorktreeRoot() ||
					string(log) != "identity-output" || string(tail) != "identity-output" ||
					state.StdoutBytes != int64(len("identity-output")) {
					t.Fatalf(
						"matching reads = %#v, %#v, %q, %q, %#v, %v, %v, %v, %v, %v, %v",
						meta,
						page,
						log,
						tail,
						state,
						existingErr,
						getErr,
						listErr,
						readErr,
						tailErr,
						stateErr,
					)
				}
				return
			}
			if listErr != nil || len(page.Runs) != 0 ||
				page.Scanned != 1 || page.SkippedIdentity != 1 {
				t.Fatalf("ListRecent = %#v, %v, want one identity skip", page, listErr)
			}
			for method, methodErr := range map[string]error{
				"existingRun": existingErr,
				"Get":         getErr,
				"ReadLog":     readErr,
				"ReadLogTail": tailErr,
				"LogState":    stateErr,
			} {
				if methodErr == nil || !strings.Contains(methodErr.Error(), testCase.wantError) {
					t.Errorf("%s error = %v, want %q", method, methodErr, testCase.wantError)
				}
			}
		})
	}
}

func TestTreesKeepSeparateLedgersAndReadEachOthersRuns(t *testing.T) {
	base, home := t.TempDir(), t.TempDir()
	mainRoot := filepath.Join(base, "main")
	worktreeRoot := filepath.Join(mainRoot, ".wt", "feature")
	if err := os.MkdirAll(worktreeRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	mainStore, mainRun := storeWithRun(t, home, mainRoot, "from the main checkout\n")
	worktreeStore, worktreeRun := storeWithRun(t, home, worktreeRoot, "from the worktree\n")
	if mainStore.StateRoot() == worktreeStore.StateRoot() ||
		mainStore.LogRoot() == worktreeStore.LogRoot() {
		t.Fatalf(
			"state roots overlap: main=%q/%q worktree=%q/%q",
			mainStore.StateRoot(),
			mainStore.LogRoot(),
			worktreeStore.StateRoot(),
			worktreeStore.LogRoot(),
		)
	}
	for _, store := range []*Store{mainStore, worktreeStore} {
		page, err := store.ListRecent(10)
		if err != nil || len(page.Runs) != 1 {
			t.Fatalf("ledger of %s = %#v, %v, want its own run alone", store.Root(), page, err)
		}
	}
	meta, err := worktreeStore.Get(mainRun)
	if err != nil || meta.WorktreeRoot != mainStore.WorktreeRoot() {
		t.Fatalf("main run read from the worktree store = %#v, %v", meta, err)
	}
	assertForeignLog(t, mainStore, worktreeRun, "from the worktree\n")
}

// storeWithRun opens the store of root and leaves one finished run in it.
func storeWithRun(t *testing.T, home, root, output string) (*Store, string) {
	t.Helper()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(handle.Stdout(), output); err != nil {
		t.Fatal(err)
	}
	if err = handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	return store, handle.Meta.RunID
}

// assertForeignLog reads want as the stdout of a run that another store keeps:
// as a page, by a search and from the path the store gives.
func assertForeignLog(t *testing.T, store *Store, runID, want string) {
	t.Helper()
	log, err := store.ReadLog(runID, "stdout", 0, 64)
	if err != nil || string(log) != want {
		t.Fatalf("foreign run log = %q, %v, want %q", log, err, want)
	}
	found, err := store.SearchLog(
		context.Background(),
		runID,
		"stdout",
		0,
		regexp.MustCompile("from"),
		LogSearchOptions{MaxMatches: 1, TextBudget: 64},
	)
	if err != nil || len(found.Matches) != 1 {
		t.Fatalf("foreign run search = %#v, %v", found, err)
	}
	stdoutPath, _, err := store.LogPaths(runID)
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- the path is created by this test's store.
	data, err := os.ReadFile(stdoutPath)
	if err != nil || !filepath.IsAbs(stdoutPath) || string(data) != want {
		t.Fatalf("log path %q holds %q, %v, want %q", stdoutPath, data, err, want)
	}
}

func TestUnknownRunNamesTheSearchedLedgers(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.Must(uuid.NewV7()).String()
	_, err = store.Get(runID)
	if err == nil {
		t.Fatal("unknown run was found")
	}
	for _, want := range []string{runID, store.LogRoot(), store.Home()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unknown run error = %v, want it to name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "lstat") {
		t.Errorf("unknown run error leaks a file system call: %v", err)
	}
}

func TestStoreAndRefusalWriteNothingIntoTheTree(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	if err := WriteStartupFailure(home, root, StartupFailure{Error: "refusal"}); err != nil {
		t.Fatal(err)
	}
	storeWithRun(t, home, root, "output\n")
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("tree entries = %v, %v, want none", entries, err)
	}
}

//nolint:gocyclo // One scenario follows a removed tree from its last run to its removal.
func TestCleanupCoversEveryTree(t *testing.T) {
	home, root, removed := t.TempDir(), t.TempDir(), t.TempDir()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewForWorktree(home, removed, removed)
	if err != nil {
		t.Fatal(err)
	}
	if recordErr := other.RecordRetention(time.Hour); recordErr != nil {
		t.Fatal(recordErr)
	}
	old := time.Now().UTC().Add(-2 * time.Hour)
	expired, err := other.Begin(Meta{TaskID: "just:expired"})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := other.Begin(Meta{TaskID: "just:fresh"})
	if err != nil {
		t.Fatal(err)
	}
	for _, handle := range []*Handle{expired, fresh} {
		if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
			t.Fatal(finishErr)
		}
	}
	expired.Meta.EndedAt = old
	if writeErr := other.writeMeta(expired.dir, expired.Meta); writeErr != nil {
		t.Fatal(writeErr)
	}
	if cleanupErr := store.Cleanup(time.Hour); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	if _, statErr := os.Stat(expired.dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expired run of another tree still exists: %v", statErr)
	}
	if _, statErr := os.Stat(fresh.dir); statErr != nil {
		t.Fatalf("fresh run of another tree was removed: %v", statErr)
	}

	fresh.Meta.EndedAt = old
	if writeErr := other.writeMeta(fresh.dir, fresh.Meta); writeErr != nil {
		t.Fatal(writeErr)
	}
	if cleanupErr := store.Cleanup(time.Hour); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	if _, statErr := os.Stat(other.StateRoot()); statErr != nil {
		t.Fatalf("a tree that lost its last run just now was removed: %v", statErr)
	}
	for _, dir := range []string{
		other.LogRoot(),
		other.StateRoot(),
		store.LogRoot(),
		store.StateRoot(),
	} {
		if timeErr := os.Chtimes(dir, old, old); timeErr != nil {
			t.Fatal(timeErr)
		}
	}
	if cleanupErr := store.Cleanup(time.Hour); cleanupErr != nil {
		t.Fatal(cleanupErr)
	}
	if _, statErr := os.Stat(other.StateRoot()); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("idle tree still exists: %v", statErr)
	}
	if _, statErr := os.Stat(store.LogRoot()); statErr != nil {
		t.Fatalf("cleanup removed the ledger of its own tree: %v", statErr)
	}

	if page, listErr := other.ListRecent(1); listErr != nil || len(page.Runs) != 0 {
		t.Fatalf("list of a removed ledger = %#v, %v, want none", page, listErr)
	}
	restored, err := other.Begin(Meta{TaskID: "just:restored"})
	if err != nil {
		t.Fatalf("begin after the ledger was removed: %v", err)
	}
	if err := restored.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
}

// TestCleanupKeepsEachTreeForItsOwnRetention cleans a tree whose server keeps
// runs for a month from the server of another tree, which keeps them an hour.
func TestCleanupKeepsEachTreeForItsOwnRetention(t *testing.T) {
	home, shortRoot, longRoot := t.TempDir(), t.TempDir(), t.TempDir()
	short, err := NewForWorktree(home, shortRoot, shortRoot)
	if err != nil {
		t.Fatal(err)
	}
	long, err := NewForWorktree(home, longRoot, longRoot)
	if err != nil {
		t.Fatal(err)
	}
	const month = 720 * time.Hour
	if err := long.RecordRetention(month); err != nil {
		t.Fatal(err)
	}
	kept, expired := finishedRun(t, long, 2*time.Hour), finishedRun(t, long, month+time.Hour)
	own := finishedRun(t, short, 2*time.Hour)
	if err := short.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("a run inside its own tree's retention was removed: %v", err)
	}
	for _, dir := range []string{expired, own} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a run past its own tree's retention still exists: %v", err)
		}
	}
}

// TestCleanupLeavesATreeThatIsBeingCreated stops where a starting server stands
// between the tree directory and the log directory inside it.
func TestCleanupLeavesATreeThatIsBeingCreated(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := makeTreeDir(home, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := recordRetention(tree, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := store.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tree); err != nil {
		t.Fatalf("the directory of a starting server was removed: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(tree, old, old); err != nil {
		t.Fatal(err)
	}
	if err := store.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directory of a server that never came up still exists: %v", err)
	}
}

// TestCleanupLeavesATreeWithoutAUsableRetention covers trees nobody can date: the
// cleanup names each one and still cleans the others.
func TestCleanupLeavesATreeWithoutAUsableRetention(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		recorded string
		want     string
	}{
		{name: "none", want: "no retention is recorded for"},
		{name: "not a duration", recorded: "month\n", want: `the retention "month"`},
		{name: "not positive", recorded: "0s\n", want: `the retention "0s"`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home, root := t.TempDir(), t.TempDir()
			store, err := NewForWorktree(home, root, root)
			if err != nil {
				t.Fatal(err)
			}
			// The trees are cleaned in the order of their names.
			expired := make([]string, 0, 3)
			for _, name := range []string{"a-dated", "b-undated", "c-dated"} {
				tree := filepath.Join(t.TempDir(), name)
				if mkdirErr := os.Mkdir(tree, 0o750); mkdirErr != nil {
					t.Fatal(mkdirErr)
				}
				other, newErr := NewForWorktree(home, tree, tree)
				if newErr != nil {
					t.Fatal(newErr)
				}
				record := testCase.recorded
				if name != "b-undated" {
					record = "1h0m0s\n"
				}
				path := filepath.Join(other.StateRoot(), retentionName)
				if record != "" {
					if writeErr := os.WriteFile(path, []byte(record), 0o600); writeErr != nil {
						t.Fatal(writeErr)
					}
				}
				expired = append(expired, finishedRun(t, other, 2*time.Hour))
			}
			err = store.Cleanup(time.Hour)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Errorf("Cleanup error = %v, want it to mention %q", err, testCase.want)
			}
			if _, statErr := os.Stat(expired[1]); statErr != nil {
				t.Errorf("a run nobody can date was removed: %v", statErr)
			}
			for _, dir := range []string{expired[0], expired[2]} {
				if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("an expired run beside it still exists: %v", statErr)
				}
			}
		})
	}
}

// finishedRun records a run that ended age ago and returns its directory.
func finishedRun(t *testing.T, store *Store, age time.Duration) string {
	t.Helper()
	handle, err := store.Begin(Meta{TaskID: "just:test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	handle.Meta.EndedAt = time.Now().UTC().Add(-age)
	if err := store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}
	return handle.dir
}

// TestRunRestoresTheRetentionOfItsTree looks for the record when it is made and
// after a run that follows the removal of the whole tree.
func TestRunRestoresTheRetentionOfItsTree(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, retention := range []time.Duration{time.Hour, 720 * time.Hour} {
		if err := store.RecordRetention(retention); err != nil {
			t.Fatal(err)
		}
		if got, err := readRetention(store.StateRoot()); err != nil || got != retention {
			t.Errorf("recorded retention = %s, %v, want %s", got, err, retention)
		}
		if err := os.RemoveAll(store.StateRoot()); err != nil {
			t.Fatal(err)
		}
		handle, err := store.Begin(Meta{TaskID: "just:test"})
		if err != nil {
			t.Fatal(err)
		}
		if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
			t.Fatal(err)
		}
		if got, err := readRetention(store.StateRoot()); err != nil || got != retention {
			t.Errorf("retention restored by a run = %s, %v, want %s", got, err, retention)
		}
	}
	if err := store.RecordRetention(0); err == nil {
		t.Error("a retention that is not positive was recorded")
	}
}

// TestIdleTreeComesBackWhileAnotherServerCleansIt starts a server and a run in a
// tree idle past its retention while another server removes that tree.
func TestIdleTreeComesBackWhileAnotherServerCleansIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file that one server reads cannot be removed by another one on Windows")
	}
	home, root, idleRoot := t.TempDir(), t.TempDir(), t.TempDir()
	cleaner, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	idle, err := NewForWorktree(home, idleRoot, idleRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := cleaner.RecordRetention(time.Hour); err != nil {
		t.Fatal(err)
	}
	for name, restore := range map[string]func() error{
		"start": func() error {
			started, err := NewForWorktree(home, idleRoot, idleRoot)
			if err != nil {
				return err
			}
			return started.RecordRetention(time.Hour)
		},
		"refusal": func() error {
			failure := StartupFailure{Error: "refusal", Retention: 2 * time.Hour}
			return WriteStartupFailure(home, idleRoot, failure)
		},
		"retention": func() error { return idle.RecordRetention(2 * time.Hour) },
		"run": func() error {
			handle, err := idle.Begin(Meta{TaskID: "just:test"})
			if err != nil {
				return err
			}
			return handle.Finish(StatusOK, 0, "", false, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range 100 {
				idleForTwoHours(t, idle)
				cleaned := make(chan error, 1)
				go func() { cleaned <- cleaner.Cleanup(time.Hour) }()
				if err := restore(); err != nil {
					t.Fatalf("the idle tree did not come back: %v", err)
				}
				if err := <-cleaned; err != nil {
					t.Fatalf("cleanup failed on a tree that came back: %v", err)
				}
				// Whoever found the idle directories in place and made nothing in them
				// may lose them all: the next run brings them back.
				_, err := os.Lstat(idle.StateRoot())
				if name != "run" && errors.Is(err, os.ErrNotExist) {
					continue
				}
				if _, err := readRetention(idle.StateRoot()); err != nil {
					t.Fatalf("the tree came back without its retention: %v", err)
				}
			}
		})
	}
}

// idleForTwoHours leaves the tree of store without runs, kept for an hour and
// untouched for two.
func idleForTwoHours(t *testing.T, store *Store) {
	t.Helper()
	if err := os.RemoveAll(store.LogRoot()); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordRetention(time.Hour); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{store.LogRoot(), store.StateRoot()} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCleanupSkipsRunningRunOwnedByAnotherLiveStore(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:active"})
	if err != nil {
		t.Fatal(err)
	}
	handle.Meta.StartedAt = time.Now().UTC().Add(-2 * time.Hour)
	if err = store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}

	otherStore, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	if err = otherStore.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(handle.dir); err != nil {
		t.Fatalf("live run was removed by another store: %v", err)
	}
	if err = handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
}

func TestReadLogValidatesPagingAndPath(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadLog("../escape", "stdout", 0, 1); err == nil {
		t.Fatal("path traversal run ID was accepted")
	}
	if _, err := store.ReadLog("missing", "combined", 0, 1); err == nil {
		t.Fatal("invalid stream was accepted")
	}
	if _, err := store.ReadLog("missing", "stdout", -1, 1); err == nil {
		t.Fatal("negative offset was accepted")
	}
	if _, err := store.ReadLog("missing", "stdout", 0, (1<<20)+1); err == nil {
		t.Fatal("oversized page was accepted")
	}
}

func TestReadLogAppliesDefaultAndMaximumPageSizes(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:paging"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = handle.Stdout().Write([]byte(strings.Repeat("x", (1<<20)+1))); err != nil {
		t.Fatal(err)
	}

	page, err := store.ReadLog(handle.Meta.RunID, "stdout", 0, 0)
	if err != nil || len(page) != 64<<10 {
		t.Fatalf("ReadLog(default limit) returned %d bytes, %v; want %d", len(page), err, 64<<10)
	}
	page, err = store.ReadLog(handle.Meta.RunID, "stdout", 0, 1<<20)
	if err != nil || len(page) != 1<<20 {
		t.Fatalf("ReadLog(maximum limit) returned %d bytes, %v; want %d", len(page), err, 1<<20)
	}
	if _, err = store.ReadLog(handle.Meta.RunID, "stdout", 0, (1<<20)+1); err == nil ||
		err.Error() != "limit exceeds 1048576 bytes" {
		t.Fatalf("ReadLog(oversized limit) error = %v, want exact limit error", err)
	}
	if err = handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
}

func TestReadLogTailAndLogState(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:tail"})
	if err != nil {
		t.Fatal(err)
	}
	if _, writeErr := handle.Stdout().Write([]byte("abcdef😀Z")); writeErr != nil {
		t.Fatal(writeErr)
	}
	tail, err := store.ReadLogTail(handle.Meta.RunID, "stdout", 3)
	if err != nil || string(tail) != "Z" {
		t.Fatalf("ReadLogTail = %q, %v", tail, err)
	}
	state, err := store.LogState(handle.Meta.RunID)
	if err != nil || state.StdoutBytes == 0 || state.NoOutputYet || state.LastOutputAt.IsZero() {
		t.Fatalf("LogState = %#v, %v", state, err)
	}
	if _, err := store.ReadLogTail(handle.Meta.RunID, "stdout", -1); err == nil {
		t.Fatal("negative tail size was accepted")
	}
	if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
}

func TestListRecentSkipsInvalidNewerEntries(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := store.Begin(Meta{TaskID: "just:valid"})
	if err != nil {
		t.Fatal(err)
	}
	if finishErr := valid.Finish(StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}
	for range 2 {
		id := uuid.Must(uuid.NewV7()).String()
		if id <= valid.Meta.RunID {
			t.Fatal("new UUIDv7 is not newer than the valid run")
		}
		if mkdirErr := os.Mkdir(filepath.Join(store.logRoot, id), 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
	}
	page, err := store.ListRecent(1)
	if err != nil || len(page.Runs) != 1 || page.Runs[0].Meta.RunID != valid.Meta.RunID ||
		page.Scanned != 3 || page.SkippedMetadata != 2 || page.SkippedIdentity != 0 {
		t.Fatalf("ListRecent = %#v, %v, want the older valid run", page, err)
	}
}

//nolint:gocyclo // The two pages and identity skip form one pagination scenario.
func TestListRecentPageUsesExclusiveCursor(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 3 {
		handle, beginErr := store.Begin(Meta{TaskID: "just:page"})
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
			t.Fatal(finishErr)
		}
		ids = append(ids, handle.Meta.RunID)
	}
	mutatePersistedMetadata(
		t,
		filepath.Join(store.LogRoot(), ids[1], "meta.json"),
		func(metadata map[string]any) {
			metadata["worktree_root"] = filepath.Join(root, "foreign-worktree")
		},
	)

	first, err := store.ListRecentPage(1, "")
	if err != nil || !first.More || len(first.Runs) != 1 ||
		first.Runs[0].Meta.RunID != ids[2] || first.Scanned != 1 ||
		first.SkippedIdentity != 0 {
		t.Fatalf("first page = %#v, err=%v", first, err)
	}
	second, err := store.ListRecentPage(1, first.Runs[0].Meta.RunID)
	if err != nil || second.More || len(second.Runs) != 1 ||
		second.Runs[0].Meta.RunID != ids[0] || second.Scanned != 2 ||
		second.SkippedIdentity != 1 {
		t.Fatalf("second page = %#v, err=%v", second, err)
	}
	if _, err := store.ListRecentPage(1, "not-a-run"); err == nil {
		t.Fatal("invalid cursor was accepted")
	}
}

func TestListRecentPageIncludesTrailingSkipsWithoutMore(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		handle, beginErr := store.Begin(Meta{TaskID: "just:foreign"})
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
			t.Fatal(finishErr)
		}
		mutatePersistedMetadata(
			t,
			filepath.Join(store.LogRoot(), handle.Meta.RunID, "meta.json"),
			func(metadata map[string]any) {
				metadata["worktree_root"] = filepath.Join(root, "foreign-worktree")
			},
		)
	}
	id := uuid.Must(uuid.NewV7()).String()
	if mkdirErr := os.Mkdir(filepath.Join(store.LogRoot(), id), 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	valid, err := store.Begin(Meta{TaskID: "just:valid"})
	if err != nil {
		t.Fatal(err)
	}
	if finishErr := valid.Finish(StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}

	page, err := store.ListRecentPage(1, "")
	if err != nil || len(page.Runs) != 1 || page.Runs[0].Meta.RunID != valid.Meta.RunID ||
		page.More || page.Scanned != 4 || page.SkippedMetadata != 1 ||
		page.SkippedIdentity != 2 {
		t.Fatalf("ListRecentPage = %#v, %v, want one run and three trailing skips", page, err)
	}
}

func TestCleanupSkipsActiveAndDeletesFinishedStaleRun(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:test"})
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-2 * time.Hour)
	handle.Meta.StartedAt = old
	if err := store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}
	if err := store.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(handle.dir); err != nil {
		t.Fatalf("active run was removed: %v", err)
	}

	if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	handle.Meta.EndedAt = old
	if err := store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}
	if err := store.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(handle.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("finished stale run still exists: %v", err)
	}
}

func TestCleanupDeletesStaleRunningRunAfterRestart(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	store, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:interrupted"})
	if err != nil {
		t.Fatal(err)
	}
	handle.Meta.StartedAt = time.Now().UTC().Add(-2 * time.Hour)
	identity := ProcessIdentity(os.Getpid())
	if identity == "" {
		t.Skip("process identity is unavailable on this platform")
	}
	handle.Meta.OwnerPID = os.Getpid()
	handle.Meta.OwnerIdentity = identity + ":reused"
	if err = store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}
	if err = handle.stdout.Close(); err != nil {
		t.Fatal(err)
	}
	if err = handle.stderr.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	if err = restarted.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(handle.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale interrupted run still exists: %v", err)
	}
}

//nolint:govet // This test keeps cleanup setup and assertions together.
func TestCleanupDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	handle.Meta.EndedAt = time.Now().UTC().Add(-2 * time.Hour)
	if err := store.writeMeta(handle.dir, handle.Meta); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "outside.log")
	if err := os.WriteFile(external, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdoutPath := filepath.Join(handle.dir, "stdout.log")
	if err := os.Remove(stdoutPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, stdoutPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := store.Cleanup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(handle.dir); err != nil {
		t.Fatalf("run containing symlink was removed: %v", err)
	}
	// #nosec G304 -- external path is created in this test's temporary directory.
	data, err := os.ReadFile(external)
	if err != nil || string(data) != "keep" {
		t.Fatalf("external symlink target changed: %q, %v", data, err)
	}
}

func TestCleanupReportsUnreadableMetadataWithoutDeletingRun(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{TaskID: "just:test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(handle.dir, "meta.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleanupErr := store.Cleanup(time.Hour)
	if cleanupErr == nil || !strings.Contains(cleanupErr.Error(), strconv.Quote(handle.dir)) {
		t.Fatalf("cleanup error = %v, want error naming %q", cleanupErr, handle.dir)
	}
	if _, err := os.Stat(handle.dir); err != nil {
		t.Fatalf("run with unreadable metadata was removed: %v", err)
	}
}

func TestCleanupReportsOnlyStaleRunMissingMetadataWithoutDeletingRuns(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	oldHandle, err := store.Begin(Meta{TaskID: "just:old"})
	if err != nil {
		t.Fatal(err)
	}
	if err = oldHandle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(oldHandle.dir, "meta.json")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().UTC().Add(-2 * time.Hour)
	if err = os.Chtimes(oldHandle.dir, old, old); err != nil {
		t.Fatal(err)
	}

	freshHandle, err := store.Begin(Meta{TaskID: "just:fresh"})
	if err != nil {
		t.Fatal(err)
	}
	if err = freshHandle.Finish(StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(freshHandle.dir, "meta.json")); err != nil {
		t.Fatal(err)
	}
	fresh := time.Now().UTC().Add(-30 * time.Minute)
	if err = os.Chtimes(freshHandle.dir, fresh, fresh); err != nil {
		t.Fatal(err)
	}

	cleanupErr := store.Cleanup(time.Hour)
	if cleanupErr == nil {
		t.Fatal("cleanup accepted stale run with missing metadata")
	}
	if !strings.Contains(cleanupErr.Error(), oldHandle.dir) {
		t.Fatalf("cleanup error = %v, want error naming %q", cleanupErr, oldHandle.dir)
	}
	if strings.Contains(cleanupErr.Error(), freshHandle.dir) {
		t.Fatalf("cleanup error = %v, fresh run %q must be skipped", cleanupErr, freshHandle.dir)
	}
	if _, err := os.Stat(oldHandle.dir); err != nil {
		t.Fatalf("stale run with missing metadata was removed: %v", err)
	}
	if _, err := os.Stat(freshHandle.dir); err != nil {
		t.Fatalf("fresh run with missing metadata was removed: %v", err)
	}
}

func TestHasSymlinkTreatsWalkFailureAsUnsafe(t *testing.T) {
	wantErr := errors.New("walk failed")
	callbackErr := hasSymlinkWalkFunc(new(bool))("unreadable", nil, wantErr)
	if !errors.Is(callbackErr, wantErr) {
		t.Fatalf("walk callback returned %v, want propagated walk error", callbackErr)
	}
	found, err := hasSymlink(filepath.Join(t.TempDir(), "missing"))
	if err == nil {
		t.Fatal("hasSymlink accepted a directory that could not be inspected")
	}
	if !found {
		t.Fatal("hasSymlink did not fail closed: uninspectable directory must be treated as unsafe")
	}
}

func TestReadLogRefusesSymlinkedRunDirectory(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	runID := uuid.Must(uuid.NewV7()).String()
	external := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(external, "stdout.log"),
		[]byte("outside"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(store.logRoot, runID)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := store.ReadLog(runID, "stdout", 0, 64); err == nil {
		t.Fatal("ReadLog followed a symlinked run directory")
	}
	if _, err := store.Get(runID); err == nil {
		t.Fatal("Get followed a symlinked run directory")
	}
}

func TestCleanupAppliesRetentionToPersistedWorktreeIdentityMismatch(t *testing.T) {
	for _, testCase := range []struct {
		mutate  func(map[string]any, string)
		name    string
		expired bool
	}{
		{
			name: "missing/expired",
			mutate: func(metadata map[string]any, _ string) {
				delete(metadata, "worktree_root")
			},
			expired: true,
		},
		{
			name: "missing/unexpired",
			mutate: func(metadata map[string]any, _ string) {
				delete(metadata, "worktree_root")
			},
		},
		{
			name: "foreign/expired",
			mutate: func(metadata map[string]any, root string) {
				metadata["worktree_root"] = filepath.Join(root, "other-worktree")
			},
			expired: true,
		},
		{
			name: "foreign/unexpired",
			mutate: func(metadata map[string]any, root string) {
				metadata["worktree_root"] = filepath.Join(root, "other-worktree")
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := NewForWorktree(t.TempDir(), root, root)
			if err != nil {
				t.Fatal(err)
			}
			handle, err := store.Begin(Meta{TaskID: "just:cleanup-identity"})
			if err != nil {
				t.Fatal(err)
			}
			if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
				t.Fatal(finishErr)
			}
			if testCase.expired {
				handle.Meta.EndedAt = time.Now().UTC().Add(-2 * time.Hour)
			} else {
				handle.Meta.EndedAt = time.Now().UTC().Add(-30 * time.Minute)
			}
			if writeErr := store.writeMeta(handle.dir, handle.Meta); writeErr != nil {
				t.Fatal(writeErr)
			}
			metaPath := filepath.Join(handle.dir, "meta.json")
			mutatePersistedMetadata(t, metaPath, func(metadata map[string]any) {
				testCase.mutate(metadata, root)
			})

			if cleanupErr := store.Cleanup(time.Hour); cleanupErr != nil {
				t.Fatalf("Cleanup error = %v", cleanupErr)
			}
			_, statErr := os.Stat(handle.dir)
			if testCase.expired {
				if !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("expired identity-invalid run remains: %v", statErr)
				}
			} else if statErr != nil {
				t.Fatalf("unexpired identity-invalid run was removed: %v", statErr)
			}
		})
	}
}

//nolint:gocyclo // Each public handle write path must assert the same durable identity invariant.
func TestHandleRejectsWorktreeIdentityMutation(t *testing.T) {
	t.Run("running", func(t *testing.T) {
		root := t.TempDir()
		store, err := NewForWorktree(t.TempDir(), root, root)
		if err != nil {
			t.Fatal(err)
		}
		handle, err := store.Begin(Meta{TaskID: "just:running-identity"})
		if err != nil {
			t.Fatal(err)
		}
		handle.Meta.WorktreeRoot = filepath.Join(store.Root(), "spoofed")
		persistErr := handle.PersistRunning()
		if persistErr == nil || !strings.Contains(persistErr.Error(), "does not match") {
			t.Fatalf("PersistRunning error = %v", persistErr)
		}
		persisted, err := readMeta(filepath.Join(handle.dir, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		if persisted.WorktreeRoot != store.WorktreeRoot() {
			t.Fatalf("persisted worktree root = %q", persisted.WorktreeRoot)
		}
		handle.Meta.WorktreeRoot = store.WorktreeRoot()
		if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
			t.Fatal(finishErr)
		}
	})

	t.Run("terminal-republish", func(t *testing.T) {
		root := t.TempDir()
		store, err := NewForWorktree(t.TempDir(), root, root)
		if err != nil {
			t.Fatal(err)
		}
		handle, err := store.Begin(Meta{TaskID: "just:terminal-identity"})
		if err != nil {
			t.Fatal(err)
		}
		if finishErr := handle.Finish(StatusOK, 0, "", false, false); finishErr != nil {
			t.Fatal(finishErr)
		}
		handle.Meta.WorktreeRoot = filepath.Join(store.Root(), "spoofed")
		handle.Meta.Error = "must not persist"
		persistErr := handle.PersistFinal()
		if persistErr == nil || !strings.Contains(persistErr.Error(), "does not match") {
			t.Fatalf("PersistFinal error = %v", persistErr)
		}
		persisted, err := readMeta(filepath.Join(handle.dir, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		if persisted.WorktreeRoot != store.WorktreeRoot() || persisted.Error != "" {
			t.Fatalf("persisted metadata = %#v", persisted)
		}
	})

	t.Run("finish", func(t *testing.T) {
		root := t.TempDir()
		store, err := NewForWorktree(t.TempDir(), root, root)
		if err != nil {
			t.Fatal(err)
		}
		handle, err := store.Begin(Meta{TaskID: "just:finish-identity"})
		if err != nil {
			t.Fatal(err)
		}
		handle.Meta.WorktreeRoot = filepath.Join(store.Root(), "spoofed")
		finishErr := handle.Finish(StatusOK, 0, "", false, false)
		if finishErr == nil || !errors.Is(finishErr, ErrFinalMetadataPersistence) ||
			!strings.Contains(finishErr.Error(), "does not match") {
			t.Fatalf("Finish error = %v", finishErr)
		}
		persisted, err := readMeta(filepath.Join(handle.dir, "meta.json"))
		if err != nil {
			t.Fatal(err)
		}
		if persisted.WorktreeRoot != store.WorktreeRoot() || persisted.Status != StatusRunning {
			t.Fatalf("persisted metadata = %#v", persisted)
		}
	})
}

func TestNewForWorktreeValidatesIdentityBeforeCreatingState(t *testing.T) {
	identityRoot := t.TempDir()
	fileIdentity := filepath.Join(identityRoot, "identity-file")
	if err := os.WriteFile(fileIdentity, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkIdentity := filepath.Join(identityRoot, "identity-link")
	if err := os.Symlink(identityRoot, symlinkIdentity); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, testCase := range []struct {
		name     string
		identity string
	}{
		{name: "missing", identity: filepath.Join(identityRoot, "missing")},
		{name: "regular-file", identity: fileIdentity},
		{name: "symlink", identity: symlinkIdentity},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "state")
			if _, err := NewForWorktree(home, t.TempDir(), testCase.identity); err == nil {
				t.Fatal("invalid worktree identity was accepted")
			}
			if _, err := os.Lstat(home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("state was created before identity validation: %v", err)
			}
		})
	}

	store, err := NewForWorktree(t.TempDir(), t.TempDir(), identityRoot)
	if err != nil {
		t.Fatal(err)
	}
	canonicalIdentity, err := filepath.EvalSymlinks(identityRoot)
	if err != nil {
		t.Fatal(err)
	}
	if store.WorktreeRoot() != canonicalIdentity {
		t.Fatalf("worktree root = %q, want %q", store.WorktreeRoot(), canonicalIdentity)
	}
	if _, err := os.Stat(store.LogRoot()); err != nil {
		t.Fatalf("valid identity did not create state: %v", err)
	}
}

func TestReadMetaRejectsFileAboveSizeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, int64(maxMetadataBytes)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readMeta(path); err == nil ||
		!strings.Contains(err.Error(), strconv.Quote(path)) ||
		!strings.Contains(err.Error(), "65536-byte limit") {
		t.Fatalf("readMeta error = %v, want path and %d-byte limit", err, maxMetadataBytes)
	}
}

func TestBeginRejectsMetadataAboveSizeLimitBeforePublishingRun(t *testing.T) {
	root := t.TempDir()
	store, err := NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(Meta{Args: []string{strings.Repeat("x", maxMetadataBytes)}})
	if handle != nil || err == nil ||
		!strings.Contains(err.Error(), "run metadata size ") ||
		!strings.Contains(err.Error(), "exceeds 65536-byte limit") {
		t.Fatalf("Begin = %#v, %v, want explicit metadata size error", handle, err)
	}
	entries, readErr := os.ReadDir(store.LogRoot())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("oversized Begin published run entries: %#v", entries)
	}
}

func mutatePersistedMetadata(t *testing.T, path string, mutate func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]any
	if decodeErr := json.Unmarshal(data, &metadata); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	mutate(metadata)
	data, err = json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
