// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runstore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	productDirName = "just-mcp-work"
	logDirName     = "log"
	// treeNameBytes keeps log paths short: agents receive them in receipts.
	treeNameBytes = 32
)

// UserHome returns the directory that holds the state of every tree the current
// user serves: ~/.local/state/just-mcp-work, or just-mcp-work below the local
// application data directory on Windows. It creates nothing. A relative directory
// is refused: the state would land in whatever directory the server started in.
func UserHome() (string, error) {
	find, name, below := os.UserHomeDir, "user home", filepath.Join(".local", "state")
	if runtime.GOOS == "windows" {
		find, name, below = os.UserCacheDir, "local application data", ""
	}
	base, err := find()
	if err != nil {
		return "", fmt.Errorf("find the %s directory: %w", name, err)
	}
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("the %s directory %q is not an absolute path", name, base)
	}
	return filepath.Join(base, below, productDirName), nil
}

// UserHomePatterns spells UserHome the way a client's permission rule does, with
// slashes and "~" for the home directory: first for macOS and Linux, then for
// Windows. A shared settings file with both fits every user on every platform;
// only a Windows user who moved the local application data directory is left out.
func UserHomePatterns() []string {
	return []string{
		"~/.local/state/" + productDirName,
		"~/AppData/Local/" + productDirName,
	}
}

// makeTreeDir creates the state directory of the tree rooted at root below home
// and returns it.
func makeTreeDir(home, root string) (string, error) {
	tree, err := TreeStateDir(home, root)
	if err != nil {
		return "", err
	}
	if err := makeStateDirs(home, tree); err != nil {
		return "", fmt.Errorf("create the state directory of %s: %w", root, err)
	}
	return tree, nil
}

// makeStateDirs creates tree, a state directory below home, and what is missing
// above it.
func makeStateDirs(home, tree string) error {
	if err := os.MkdirAll(filepath.Dir(home), 0o700); err != nil {
		return fmt.Errorf("create the parent of the state home: %w", err)
	}
	for _, dir := range []string{home, tree} {
		if err := makeSafeDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// TreeStateDir returns the state directory, below home, of the tree rooted at
// root, and creates nothing. Its name is the tree's own directory name, for a
// reader, and a digest of the canonical path, which tells trees of the same name
// apart. A root that does not exist has no symbolic links to resolve, and a
// refused start still has to be recorded for it.
func TreeStateDir(home, root string) (string, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve tree root: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if errors.Is(err, os.ErrNotExist) {
		canonical = absolute
	} else if err != nil {
		return "", fmt.Errorf("resolve canonical tree root: %w", err)
	}
	name := strings.Trim(filepath.Base(canonical), string(filepath.Separator))
	if len(name) > treeNameBytes {
		end := treeNameBytes
		for end > 0 && !utf8.RuneStart(name[end]) {
			end--
		}
		name = name[:end]
	}
	digest := sha256.Sum256([]byte(canonical))
	return filepath.Join(home, name+"-"+hex.EncodeToString(digest[:8])), nil
}

// treeDirs lists the state directories of every tree below the state home.
func (s *Store) treeDirs() ([]string, error) {
	entries, err := os.ReadDir(s.home)
	if err != nil {
		return nil, fmt.Errorf("list the state home: %w", err)
	}
	trees := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			trees = append(trees, filepath.Join(s.home, entry.Name()))
		}
	}
	return trees, nil
}

// inTree runs create, which makes directories of a tree and something inside
// them, until it succeeds. The cleanup of another tree's server removes an idle
// tree and may have judged this one just before create touched it. It then takes a
// directory away twice at most, the log directory and the tree, so an error that
// outlives a few attempts has another cause and is returned. Systems name a
// directory removed under a call differently, macOS as an invalid argument, so no
// error is told apart.
func inTree(create func() error) error {
	const attempts = 10
	var err error
	for range attempts {
		if err = create(); err == nil {
			return nil
		}
	}
	return err
}

// publishFile atomically replaces the file at path, readable by its owner alone.
func publishFile(path string, data []byte) error {
	name := filepath.Base(path)
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+name+"-*")
	if err != nil {
		return fmt.Errorf("create temporary %s: %w", name, err)
	}
	temporaryName := temporary.Name()
	defer func() {
		//nolint:errcheck // Best-effort cleanup after a failed publish.
		// nosemgrep: discarded-error
		_ = os.Remove(temporaryName)
	}()
	if err := temporary.Chmod(0o600); err != nil {
		//nolint:errcheck // The chmod failure remains the actionable error.
		_ = temporary.Close()
		return fmt.Errorf("set temporary %s mode: %w", name, err)
	}
	if _, err := temporary.Write(data); err != nil {
		//nolint:errcheck // The write failure remains the actionable error.
		_ = temporary.Close()
		return fmt.Errorf("write temporary %s: %w", name, err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary %s: %w", name, err)
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return fmt.Errorf("publish %s: %w", name, err)
	}
	return nil
}

// removeIdleTree removes the state directory of a tree that holds no run and in
// which nothing has changed for its retention: a directory's time moves with every
// entry it gains or loses, so that of the tree also covers a server that has not
// made the log directory yet. A server still serving the tree restores it with
// its next run, and a removal that finds something new in the tree stops there.
func removeIdleTree(tree string, retention time.Duration) error {
	deadline := time.Now().Add(-retention)
	logRoot := filepath.Join(tree, logDirName)
	entries, err := os.ReadDir(logRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("list run logs: %w", err)
	}
	if len(entries) > 0 {
		return nil
	}
	// The time of the tree is read last, right before the removal: a refused start
	// may be recording its reason there.
	for _, path := range []string{logRoot, tree} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect idle tree state: %w", err)
		}
		if !info.ModTime().Before(deadline) {
			return nil
		}
	}
	for _, path := range []string{
		logRoot,
		filepath.Join(tree, startupFailureName),
		filepath.Join(tree, retentionName),
		tree,
	} {
		err := os.Remove(path)
		if errors.Is(err, os.ErrExist) {
			// The directory is not empty. The tree must not stay without the
			// retention removed a moment ago.
			if _, err = readRetention(tree); errors.Is(err, os.ErrNotExist) {
				return recordRetention(tree, retention)
			}
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove idle tree state: %w", err)
		}
	}
	return nil
}

// findLogRoot returns the log root that holds runID: this tree's, or that of
// another tree, whose server recorded a run this one is asked about.
// A journal that cannot be read is named only when no other one has the run.
func (s *Store) findLogRoot(runID string) (string, error) {
	if _, err := runDir(s.logRoot, runID); err != nil {
		return "", fmt.Errorf("validate run ID: %w", err)
	}
	trees, err := s.treeDirs()
	if err != nil {
		return "", err
	}
	var unread strings.Builder
	for _, tree := range append([]string{s.stateRoot}, trees...) {
		logRoot := filepath.Join(tree, logDirName)
		found, err := holdsRun(logRoot, runID)
		if err != nil {
			fmt.Fprintf(&unread, "; the journal %s could not be read: %v", logRoot, err)
		}
		if found {
			return logRoot, nil
		}
	}
	return "", fmt.Errorf(
		"unknown run_id %q: it is not in the journal of this tree, %s, nor of any other tree under %s%s",
		runID,
		s.logRoot,
		s.home,
		unread.String(),
	)
}

// holdsRun reports whether logRoot, which another tree may have lost or never
// had, is a plain directory with an entry for runID, a valid run ID.
func holdsRun(logRoot, runID string) (bool, error) {
	dir := filepath.Join(logRoot, runID)
	info, err := os.Lstat(logRoot)
	if err == nil && !info.IsDir() {
		return false, nil
	}
	if err == nil {
		_, err = os.Lstat(dir)
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect run directory: %w", err)
	}
	return true, nil
}
