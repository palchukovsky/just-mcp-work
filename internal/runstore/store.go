// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package runstore persists compact run metadata and append-only process logs.
package runstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
)

const maxMetadataBytes = 64 * 1024

// Status describes the terminal state of a task process.
type Status string

const (
	StatusRunning    Status = "running"
	StatusOK         Status = "ok"
	StatusNonzero    Status = "nonzero"
	StatusTimeout    Status = "timeout"
	StatusCancelled  Status = "cancelled"
	StatusSpawnError Status = "spawn_error"
)

// ErrFinalMetadataPersistence marks a terminal metadata write failure. Other
// finalization errors, such as closing a log, do not require ledger repair.
var ErrFinalMetadataPersistence = errors.New("final run metadata persistence failed")

// Meta is persisted as <run>/meta.json. AIProfile records the profile the run
// was started under; a record whose profile this release does not recognize,
// such as the retired unknown family of an earlier one, reads back as no
// declared profile rather than as the family it names. TaskTimeoutDefault marks
// a TaskTimeoutMS the call did not set: it is the server's own limit. EnvNames
// lists the variables the call set; their values may be secrets and are never
// recorded.
//
//nolint:govet // Field order follows the stable on-disk metadata schema.
type Meta struct {
	RunID              string            `json:"run_id"`
	WorktreeRoot       string            `json:"worktree_root"`
	ProjectPath        string            `json:"project_path,omitempty"`
	Runner             string            `json:"runner,omitempty"`
	TaskID             string            `json:"task_id,omitempty"`
	Args               []string          `json:"args,omitempty"`
	EnvNames           []string          `json:"env_names,omitempty"`
	CWD                string            `json:"cwd,omitempty"`
	WriteScope         []string          `json:"write_scope,omitempty"`
	AIProfile          aiprofile.Profile `json:"ai_profile,omitzero"`
	StartedAt          time.Time         `json:"started_at"`
	EndedAt            time.Time         `json:"ended_at"`
	DurationMS         int64             `json:"duration_ms,omitempty"`
	TaskTimeoutMS      *int64            `json:"task_timeout_ms,omitempty"`
	TaskTimeoutDefault bool              `json:"task_timeout_default,omitempty"`
	ExitCode           int               `json:"exit_code"`
	Status             Status            `json:"status"`
	RunnerVersion      string            `json:"runner_version,omitempty"`
	OwnerPID           int               `json:"owner_pid,omitempty"`
	OwnerIdentity      string            `json:"owner_identity,omitempty"`
	PID                int               `json:"pid,omitempty"`
	ProcessIdentity    string            `json:"process_identity,omitempty"`
	StdoutBytes        int64             `json:"stdout_bytes"`
	StderrBytes        int64             `json:"stderr_bytes"`
	StdoutTruncated    bool              `json:"stdout_truncated,omitempty"`
	StderrTruncated    bool              `json:"stderr_truncated,omitempty"`
	Error              string            `json:"error,omitempty"`
}

// LogState is a filesystem-derived snapshot of a run's two log files.
//
//nolint:govet // Field order follows the status response shape.
type LogState struct {
	StdoutBytes  int64
	StderrBytes  int64
	LastOutputAt time.Time
	NoOutputYet  bool
}

// Store owns the run ledger of one served tree. It also reads runs, by their ID,
// and removes expired ones in the ledgers of the other trees below the same home.
//
//nolint:govet // Field order keeps synchronization state next to the active-run map.
type Store struct {
	home         string
	root         string
	worktreeRoot string
	stateRoot    string
	logRoot      string
	mu           sync.Mutex
	active       map[string]struct{}
	// retention is zero until RecordRetention.
	retention time.Duration
}

// RecentRun is a valid ledger entry with cumulative scan accounting through it.
// Callers issuing a cursor for Meta must report the scan and skip counters from
// this entry so work after the cursor remains attributable to a later page.
type RecentRun struct {
	Meta            Meta
	Scanned         int
	SkippedMetadata int
	SkippedIdentity int
}

// RecentPage contains valid ledger entries and page-local scan accounting.
// Callers that issue no continuation cursor must report the page-level Scanned
// and skip totals, including trailing invalid entries after the last valid run;
// callers cursoring at a RecentRun use that entry's totals.
type RecentPage struct {
	Runs            []RecentRun
	Scanned         int
	SkippedMetadata int
	SkippedIdentity int
	More            bool
}

// NewForWorktree creates the state and log directories of the tree rooted at
// root below home, the state home of the user, and binds their identity. It
// writes nothing into the tree. The worktree root must already exist as a
// non-symlink directory; a missing root is not created.
func NewForWorktree(home, root, worktreeRoot string) (*Store, error) {
	if worktreeRoot == "" {
		return nil, fmt.Errorf("worktree root is required")
	}
	absHome, err := filepath.Abs(home)
	if err != nil {
		return nil, fmt.Errorf("resolve the state home: %w", err)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve run-store root: %w", err)
	}
	absWorktreeRoot, err := filepath.Abs(worktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve run-store worktree root: %w", err)
	}
	worktreeInfo, err := os.Lstat(absWorktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("inspect run-store worktree root: %w", err)
	}
	if worktreeInfo.Mode()&os.ModeSymlink != 0 || !worktreeInfo.IsDir() {
		return nil,
			fmt.Errorf("run-store worktree root %q is not a non-symlink directory", absWorktreeRoot)
	}
	canonicalWorktreeRoot, err := filepath.EvalSymlinks(absWorktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical run-store worktree root: %w", err)
	}
	canonicalInfo, err := os.Lstat(canonicalWorktreeRoot)
	if err != nil {
		return nil, fmt.Errorf("inspect canonical run-store worktree root: %w", err)
	}
	if canonicalInfo.Mode()&os.ModeSymlink != 0 || !canonicalInfo.IsDir() {
		return nil, fmt.Errorf(
			"canonical run-store worktree root %q is not a non-symlink directory",
			canonicalWorktreeRoot,
		)
	}
	var stateRoot, logRoot string
	err = inTree(func() error {
		var makeErr error
		if stateRoot, makeErr = makeTreeDir(absHome, absRoot); makeErr != nil {
			return makeErr
		}
		logRoot = filepath.Join(stateRoot, logDirName)
		if makeErr = makeSafeDir(logRoot); makeErr != nil {
			return fmt.Errorf("create log root: %w", makeErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Store{
		home:         absHome,
		root:         filepath.Clean(absRoot),
		worktreeRoot: filepath.Clean(canonicalWorktreeRoot),
		stateRoot:    stateRoot,
		logRoot:      logRoot,
		active:       make(map[string]struct{}),
	}, nil
}

// Home returns the directory containing the state of every tree of the user.
func (s *Store) Home() string { return s.home }

// StateRoot returns the directory containing the durable state of this tree.
func (s *Store) StateRoot() string { return s.stateRoot }

// LogRoot returns the directory containing all run directories.
func (s *Store) LogRoot() string { return s.logRoot }

// Root returns the workspace root that owns this store.
func (s *Store) Root() string { return s.root }

// WorktreeRoot returns the canonical worktree identity bound to this store.
func (s *Store) WorktreeRoot() string { return s.worktreeRoot }

// Handle is an active run with open log files.
type Handle struct {
	store        *Store
	dir          string
	stdout       *os.File
	stderr       *os.File
	worktreeRoot string
	Meta         Meta
}

// Begin allocates a UUIDv7 run ID and makes a running ledger entry.
//
//nolint:govet // Local error scopes keep each filesystem operation explicit.
func (s *Store) Begin(meta Meta) (*Handle, error) {
	profile, err := aiprofile.Canonical(meta.AIProfile)
	if err != nil {
		return nil, fmt.Errorf("validate run AI profile: %w", err)
	}
	meta.AIProfile = profile
	id, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("generate run id: %w", err)
	}
	meta.RunID = id.String()
	meta.WorktreeRoot = s.worktreeRoot
	meta.Status = StatusRunning
	meta.StartedAt = time.Now().UTC()
	meta.OwnerPID = os.Getpid()
	meta.OwnerIdentity = ProcessIdentity(meta.OwnerPID)
	meta.Args = append([]string(nil), meta.Args...)
	meta.EnvNames = append([]string(nil), meta.EnvNames...)
	meta.WriteScope = append([]string(nil), meta.WriteScope...)
	if _, err := s.encodeMeta(meta); err != nil {
		return nil, fmt.Errorf("validate initial run metadata: %w", err)
	}

	dir, err := runDir(s.logRoot, meta.RunID)
	if err != nil {
		return nil, fmt.Errorf("resolve run directory: %w", err)
	}
	if err := inTree(func() error {
		if err := s.restoreTree(); err != nil {
			return err
		}
		if err := s.createActiveRunDir(meta.RunID, dir); err != nil {
			return fmt.Errorf("create run directory: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// #nosec G304 -- dir is derived from a validated UUIDv7 below the store root.
	stdout, err := os.OpenFile(
		filepath.Join(dir, "stdout.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND,
		0o600,
	)
	if err != nil {
		s.markActive(meta.RunID, false)
		return nil, fmt.Errorf("create stdout log: %w", err)
	}
	// #nosec G304 -- dir is derived from a validated UUIDv7 below the store root.
	stderr, err := os.OpenFile(
		filepath.Join(dir, "stderr.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND,
		0o600,
	)
	if err != nil {
		s.markActive(meta.RunID, false)
		//nolint:errcheck // The original open failure remains the actionable error.
		_ = stdout.Close()
		return nil, fmt.Errorf("create stderr log: %w", err)
	}
	handle := &Handle{
		store:        s,
		dir:          dir,
		stdout:       stdout,
		stderr:       stderr,
		worktreeRoot: s.worktreeRoot,
		Meta:         meta,
	}
	if err := s.writeMeta(dir, meta); err != nil {
		s.markActive(meta.RunID, false)
		//nolint:errcheck // Metadata write failure remains the actionable error.
		_ = stdout.Close()
		//nolint:errcheck // Metadata write failure remains the actionable error.
		_ = stderr.Close()
		return nil, fmt.Errorf("write initial run metadata: %w", err)
	}
	return handle, nil
}

// Stdout returns the append-only stdout destination.
func (h *Handle) Stdout() io.Writer { return h.stdout }

// Stderr returns the append-only stderr destination.
func (h *Handle) Stderr() io.Writer { return h.stderr }

// WorktreeRoot returns the immutable worktree identity captured by Begin.
func (h *Handle) WorktreeRoot() string { return h.worktreeRoot }

// PersistRunning atomically publishes fields filled after Begin, such as the
// selected runner, working directory, runner version, and child PID.
func (h *Handle) PersistRunning() error {
	if h.Meta.Status != StatusRunning {
		return fmt.Errorf("cannot update terminal run %q", h.Meta.RunID)
	}
	return h.store.writeMeta(h.dir, h.Meta)
}

// PersistFinal retries publication of terminal metadata after a prior Finish
// write failed. Log files are already closed by Finish and are not touched.
func (h *Handle) PersistFinal() error {
	if h.Meta.Status == StatusRunning {
		return fmt.Errorf("cannot republish running run %q as terminal", h.Meta.RunID)
	}
	return h.store.writeMeta(h.dir, h.Meta)
}

// Finish finalizes a run atomically after both stream files have been closed.
func (h *Handle) Finish(
	status Status,
	exitCode int,
	errText string,
	stdoutTruncated bool,
	stderrTruncated bool,
) error {
	closeErr := errors.Join(h.stdout.Close(), h.stderr.Close())
	h.Meta.Status = status
	h.Meta.ExitCode = exitCode
	h.Meta.EndedAt = time.Now().UTC()
	h.Meta.DurationMS = h.Meta.EndedAt.Sub(h.Meta.StartedAt).Milliseconds()
	h.Meta.Error = errText
	h.Meta.StdoutTruncated = stdoutTruncated
	h.Meta.StderrTruncated = stderrTruncated
	if info, err := os.Stat(filepath.Join(h.dir, "stdout.log")); err == nil {
		h.Meta.StdoutBytes = info.Size()
	}
	if info, err := os.Stat(filepath.Join(h.dir, "stderr.log")); err == nil {
		h.Meta.StderrBytes = info.Size()
	}
	writeErr := h.store.writeMeta(h.dir, h.Meta)
	if writeErr != nil {
		writeErr = errors.Join(ErrFinalMetadataPersistence, writeErr)
	}
	h.store.markActive(h.Meta.RunID, false)
	return errors.Join(closeErr, writeErr)
}

// Get reads immutable or in-progress metadata for a run ID.
func (s *Store) Get(runID string) (Meta, error) {
	_, meta, err := s.existingRun(runID)
	return meta, err
}

// ReadLog reads a byte range without following log-file symlinks.
func (s *Store) ReadLog(runID, stream string, offset, limit int64) ([]byte, error) {
	if offset < 0 {
		return nil, fmt.Errorf("offset must not be negative")
	}
	if limit <= 0 {
		limit = 64 << 10
	}
	if limit > 1<<20 {
		return nil, fmt.Errorf("limit exceeds 1048576 bytes")
	}
	if stream != "stdout" && stream != "stderr" {
		return nil, fmt.Errorf("stream must be stdout or stderr")
	}
	dir, _, err := s.existingRun(runID)
	if err != nil {
		return nil, fmt.Errorf("resolve run directory: %w", err)
	}
	path := filepath.Join(dir, stream+".log")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect log file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular log file")
	}
	// #nosec G304 -- path is constructed from a validated run ID and fixed stream name.
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	defer func() {
		//nolint:errcheck // Read errors take precedence and Close cannot be returned here.
		_ = file.Close()
	}()
	if _, seekErr := file.Seek(offset, io.SeekStart); seekErr != nil {
		return nil, fmt.Errorf("seek log file: %w", seekErr)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil, fmt.Errorf("read log file: %w", err)
	}
	return data, nil
}

// ReadLogTail reads up to maxBytes from the end of a log without splitting a UTF-8 rune.
func (s *Store) ReadLogTail(runID, stream string, maxBytes int64) ([]byte, error) {
	if maxBytes < 0 {
		return nil, fmt.Errorf("max bytes must not be negative")
	}
	if maxBytes == 0 {
		return nil, nil
	}
	if stream != "stdout" && stream != "stderr" {
		return nil, fmt.Errorf("stream must be stdout or stderr")
	}
	dir, _, err := s.existingRun(runID)
	if err != nil {
		return nil, fmt.Errorf("resolve run directory: %w", err)
	}
	path := filepath.Join(dir, stream+".log")
	info, err := safeRegularFile(path)
	if err != nil {
		return nil, err
	}
	start := max(info.Size()-maxBytes, 0)
	// #nosec G304 -- path is constructed from a validated run ID and fixed stream name.
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	defer func() {
		//nolint:errcheck // Read errors take precedence and Close cannot be returned here.
		_ = file.Close()
	}()
	if _, seekErr := file.Seek(start, io.SeekStart); seekErr != nil {
		return nil, fmt.Errorf("seek log tail: %w", seekErr)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes))
	if err != nil {
		return nil, fmt.Errorf("read log tail: %w", err)
	}
	if start > 0 {
		for len(data) > 0 && !utf8.RuneStart(data[0]) {
			data = data[1:]
		}
	}
	return data, nil
}

// LogState returns byte counts and the newest non-empty log-file modification time.
func (s *Store) LogState(runID string) (LogState, error) {
	dir, _, err := s.existingRun(runID)
	if err != nil {
		return LogState{}, fmt.Errorf("resolve run directory: %w", err)
	}
	stdout, err := safeRegularFile(filepath.Join(dir, "stdout.log"))
	if err != nil {
		return LogState{}, err
	}
	stderr, err := safeRegularFile(filepath.Join(dir, "stderr.log"))
	if err != nil {
		return LogState{}, err
	}
	state := LogState{StdoutBytes: stdout.Size(), StderrBytes: stderr.Size()}
	if stdout.Size() > 0 {
		state.LastOutputAt = stdout.ModTime().UTC()
	}
	if stderr.Size() > 0 && stderr.ModTime().After(state.LastOutputAt) {
		state.LastOutputAt = stderr.ModTime().UTC()
	}
	state.NoOutputYet = state.LastOutputAt.IsZero()
	return state, nil
}

// ListRecent returns up to limit persisted runs in reverse UUIDv7 order.
func (s *Store) ListRecent(limit int) (RecentPage, error) {
	return s.ListRecentPage(limit, "")
}

// ListRecentPage returns a page of persisted runs in reverse UUIDv7 order.
//
// Cursor is an exclusive UUIDv7 boundary returned by a previous page. More
// reports whether a later page may contain additional valid ledger entries.
//
//nolint:gocyclo // Each filesystem validation branch protects the ledger boundary.
func (s *Store) ListRecentPage(limit int, cursor string) (RecentPage, error) {
	page := RecentPage{Runs: []RecentRun{}}
	if limit <= 0 {
		return page, nil
	}
	if cursor != "" {
		parsed, err := uuid.Parse(cursor)
		if err != nil || parsed.Version() != 7 || parsed.String() != cursor {
			return RecentPage{}, fmt.Errorf("invalid run cursor %q", cursor)
		}
	}
	entries, err := os.ReadDir(s.logRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return RecentPage{}, fmt.Errorf("list run logs: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		parsed, parseErr := uuid.Parse(entry.Name())
		if parseErr != nil || parsed.Version() != 7 || parsed.String() != entry.Name() {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	page.Runs = make([]RecentRun, 0, min(limit, len(names)))
	trailingScanned := 0
	trailingSkippedMetadata := 0
	trailingSkippedIdentity := 0
	for _, name := range names {
		if cursor != "" && name >= cursor {
			continue
		}
		pageFull := len(page.Runs) == limit
		if pageFull {
			trailingScanned++
		} else {
			page.Scanned++
		}
		dir, dirErr := existingRunDir(s.logRoot, name)
		if dirErr != nil {
			continue
		}
		meta, metaErr := readMeta(filepath.Join(dir, "meta.json"))
		if metaErr != nil {
			if pageFull {
				trailingSkippedMetadata++
			} else {
				page.SkippedMetadata++
			}
			continue
		}
		if identityErr := s.validateWorktreeIdentity(meta); identityErr != nil {
			if pageFull {
				trailingSkippedIdentity++
			} else {
				page.SkippedIdentity++
			}
			continue
		}
		if pageFull {
			page.More = true
			return page, nil
		}
		page.Runs = append(
			page.Runs,
			RecentRun{
				Meta:            meta,
				Scanned:         page.Scanned,
				SkippedMetadata: page.SkippedMetadata,
				SkippedIdentity: page.SkippedIdentity,
			},
		)
	}
	// Look-ahead entries belong to this page only when no later valid page exists.
	page.Scanned += trailingScanned
	page.SkippedMetadata += trailingSkippedMetadata
	page.SkippedIdentity += trailingSkippedIdentity
	return page, nil
}

func (s *Store) validateWorktreeIdentity(meta Meta) error {
	if meta.WorktreeRoot == "" {
		return fmt.Errorf("run metadata is missing required worktree_root")
	}
	if meta.WorktreeRoot != s.worktreeRoot {
		return fmt.Errorf(
			"run metadata worktree_root %q does not match store worktree root %q",
			meta.WorktreeRoot,
			s.worktreeRoot,
		)
	}
	return nil
}

func safeRegularFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect log file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing non-regular log file")
	}
	return info, nil
}

// Cleanup deletes safely-contained, terminal runs that have expired in the ledger
// of every tree below the state home: a removed worktree leaves no server of its
// own to do it. This tree keeps its runs for retention and any other one for the
// time recorded there; a tree without a record is reported and left alone.
// Servers clean the same ledgers at the same time, so what disappears on the way
// is not an error.
func (s *Store) Cleanup(retention time.Duration) error {
	if retention <= 0 {
		return nil
	}
	trees, err := s.treeDirs()
	if err != nil {
		return err
	}
	var result error
	for _, tree := range trees {
		if tree == s.stateRoot {
			result = errors.Join(result, s.cleanupTree(tree, retention))
			continue
		}
		recorded, err := readRetention(tree)
		if err == nil {
			err = s.cleanupTree(tree, recorded)
		}
		if _, statErr := os.Lstat(tree); !errors.Is(statErr, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *Store) cleanupTree(tree string, retention time.Duration) error {
	deadline := time.Now().UTC().Add(-retention)
	logRoot := filepath.Join(tree, logDirName)
	if info, err := os.Lstat(logRoot); err == nil && !info.IsDir() {
		// The runs behind a link belong to another tree, with a retention of its own.
		return nil
	}
	entries, err := os.ReadDir(logRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("list run logs: %w", err)
	}
	var result error
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || s.isActive(entry.Name()) {
			continue
		}
		runErr := cleanupRun(logRoot, entry, deadline)
		_, statErr := os.Lstat(filepath.Join(logRoot, entry.Name()))
		if runErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			result = errors.Join(result, runErr)
		}
	}
	if tree != s.stateRoot {
		result = errors.Join(result, removeIdleTree(tree, retention))
	}
	return result
}

// cleanupRun deletes the run of entry when it has expired by deadline.
func cleanupRun(logRoot string, entry os.DirEntry, deadline time.Time) error {
	dir, err := existingRunDir(logRoot, entry.Name())
	if err != nil {
		return err
	}
	hasLink, err := hasSymlink(dir)
	if err != nil {
		return fmt.Errorf("inspect run directory %q for symlinks: %w", dir, err)
	}
	if hasLink {
		return nil
	}
	meta, err := readMeta(filepath.Join(dir, "meta.json"))
	if err != nil {
		return cleanupMetadataError(entry, dir, deadline, err)
	}
	if !expiredForCleanup(meta, deadline) {
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove expired run: %w", err)
	}
	return nil
}

func cleanupMetadataError(
	entry os.DirEntry,
	dir string,
	deadline time.Time,
	metaErr error,
) error {
	if !errors.Is(metaErr, os.ErrNotExist) {
		return fmt.Errorf("read run metadata in %q: %w", dir, metaErr)
	}
	info, err := entry.Info()
	if err != nil {
		return fmt.Errorf("read run directory info for %q: %w", dir, err)
	}
	if info.ModTime().Before(deadline) {
		return fmt.Errorf("read run metadata in %q: %w", dir, metaErr)
	}
	return nil
}

func expiredForCleanup(meta Meta, deadline time.Time) bool {
	retentionTime := meta.EndedAt
	if meta.Status == StatusRunning {
		if processMatches(meta.OwnerPID, meta.OwnerIdentity) ||
			processMatches(meta.PID, meta.ProcessIdentity) {
			return false
		}
		retentionTime = meta.StartedAt
	}
	return !retentionTime.IsZero() && retentionTime.Before(deadline)
}

func runDir(logRoot, runID string) (string, error) {
	parsed, err := uuid.Parse(runID)
	if err != nil || parsed.Version() != 7 || parsed.String() != runID {
		return "", fmt.Errorf("invalid run_id")
	}
	path := filepath.Join(logRoot, runID)
	rel, err := filepath.Rel(logRoot, path)
	if err != nil || rel == "." || stringsHasParent(rel) {
		return "", fmt.Errorf("run_id escapes log root")
	}
	return path, nil
}

func existingRunDir(logRoot, runID string) (string, error) {
	dir, err := runDir(logRoot, runID)
	if err != nil {
		return "", fmt.Errorf("validate run ID: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("inspect run directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("refusing non-directory or symlink run path")
	}
	return dir, nil
}

// existingRun finds runID in the ledger of this tree or, because an agent moves
// between trees and a run ID is unique, of any other one. The identity check
// binds a record to this store, so it covers only this tree's ledger.
func (s *Store) existingRun(runID string) (string, Meta, error) {
	logRoot, err := s.findLogRoot(runID)
	if err != nil {
		return "", Meta{}, err
	}
	dir, err := existingRunDir(logRoot, runID)
	if err != nil {
		return "", Meta{}, err
	}
	meta, err := readMeta(filepath.Join(dir, "meta.json"))
	if err != nil {
		return "", Meta{}, err
	}
	if logRoot != s.logRoot {
		return dir, meta, nil
	}
	if err := s.validateWorktreeIdentity(meta); err != nil {
		return "", Meta{}, err
	}
	return dir, meta, nil
}

// LogPaths returns the absolute paths of the two log files of a run. The files
// do not change once the run is terminal, and stay until Cleanup removes it.
func (s *Store) LogPaths(runID string) (string, string, error) {
	dir, _, err := s.existingRun(runID)
	if err != nil {
		return "", "", fmt.Errorf("resolve run directory: %w", err)
	}
	return filepath.Join(dir, "stdout.log"), filepath.Join(dir, "stderr.log"), nil
}

func (s *Store) writeMeta(dir string, meta Meta) error {
	data, err := s.encodeMeta(meta)
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(dir, ".meta-*.json")
	if err != nil {
		return fmt.Errorf("create temporary metadata file: %w", err)
	}
	temporaryName := temporary.Name()
	defer func() {
		//nolint:errcheck // The temporary file is best-effort cleanup after a failed publish.
		// nosemgrep: discarded-error
		_ = os.Remove(temporaryName)
	}()
	if _, err := temporary.Write(data); err != nil {
		//nolint:errcheck // The write failure remains the actionable error.
		_ = temporary.Close()
		return fmt.Errorf("write temporary metadata: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary metadata: %w", err)
	}
	if err := os.Rename(temporaryName, filepath.Join(dir, "meta.json")); err != nil {
		return fmt.Errorf("publish run metadata: %w", err)
	}
	return nil
}

func (s *Store) encodeMeta(meta Meta) ([]byte, error) {
	if err := s.validateWorktreeIdentity(meta); err != nil {
		return nil, fmt.Errorf("validate run metadata identity: %w", err)
	}
	profile, err := aiprofile.Canonical(meta.AIProfile)
	if err != nil {
		return nil, fmt.Errorf("validate run AI profile: %w", err)
	}
	meta.AIProfile = profile
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode run metadata: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxMetadataBytes {
		return nil, fmt.Errorf(
			"run metadata size %d bytes exceeds %d-byte limit",
			len(data),
			maxMetadataBytes,
		)
	}
	return data, nil
}

func readMeta(path string) (Meta, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Meta{}, fmt.Errorf("inspect metadata file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return Meta{}, fmt.Errorf("refusing non-regular metadata file")
	}
	if info.Size() > maxMetadataBytes {
		return Meta{}, fmt.Errorf(
			"metadata file %q exceeds %d-byte limit",
			path,
			maxMetadataBytes,
		)
	}
	// #nosec G304 -- path is a fixed metadata basename below a validated run directory.
	file, err := os.Open(path)
	if err != nil {
		return Meta{}, fmt.Errorf("open metadata file: %w", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxMetadataBytes+1))
	closeErr := file.Close()
	if readErr != nil {
		return Meta{}, fmt.Errorf("read metadata file: %w", readErr)
	}
	if closeErr != nil {
		return Meta{}, fmt.Errorf("close metadata file: %w", closeErr)
	}
	if len(data) > maxMetadataBytes {
		return Meta{}, fmt.Errorf(
			"metadata file %q exceeds %d-byte limit",
			path,
			maxMetadataBytes,
		)
	}
	var meta Meta
	if err := json.Unmarshal(data, &meta); err != nil {
		return Meta{}, fmt.Errorf("decode run metadata: %w", err)
	}
	if _, canonicalErr := aiprofile.Canonical(meta.AIProfile); canonicalErr != nil {
		// A profile this release cannot present - the retired unknown family
		// recorded by an earlier one among them - reads as no declared profile,
		// so a family this binary does not know reaches no receipt.
		meta.AIProfile = aiprofile.Profile{}
	}
	return meta, nil
}

func (s *Store) markActive(id string, active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if active {
		s.active[id] = struct{}{}
		return
	}
	delete(s.active, id)
}

func (s *Store) createActiveRunDir(id, dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Mkdir(dir, 0o750); err != nil {
		return fmt.Errorf("make active run directory: %w", err)
	}
	s.active[id] = struct{}{}
	return nil
}

func (s *Store) isActive(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, active := s.active[id]
	return active
}

func hasSymlink(root string) (bool, error) {
	found := false
	if err := filepath.WalkDir(root, hasSymlinkWalkFunc(&found)); err != nil {
		// Treat an uninspectable directory as unsafe even if no symlink was observed.
		return true, fmt.Errorf("walk run directory: %w", err)
	}
	return found, nil
}

func hasSymlinkWalkFunc(found *bool) fs.WalkDirFunc {
	return func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			*found = true
			return filepath.SkipDir
		}
		return nil
	}
}

func stringsHasParent(path string) bool {
	return path == ".." || len(path) > 3 && path[:3] == ".."+string(filepath.Separator)
}

//nolint:govet // Local error scopes keep each filesystem operation explicit.
func makeSafeDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("refusing non-directory or symlink %q", path)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect directory: %w", err)
	}
	if err := os.Mkdir(path, 0o750); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create directory: %w", err)
		}
	}
	info, err = os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect created directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("refusing non-directory or symlink %q", path)
	}
	return nil
}
