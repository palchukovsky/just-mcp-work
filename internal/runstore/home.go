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
// application data directory on Windows. It creates nothing.
func UserHome() (string, error) {
	if runtime.GOOS == "windows" {
		local, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("find the local application data directory: %w", err)
		}
		return filepath.Join(local, productDirName), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find the user home directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", productDirName), nil
}

// UserHomePattern spells UserHome the way a client's permission rule does: with
// slashes and "~" for the home directory, so a shared settings file fits every
// user of the platform.
func UserHomePattern() string {
	if runtime.GOOS == "windows" {
		return "~/AppData/Local/" + productDirName
	}
	return "~/.local/state/" + productDirName
}

// makeTreeDir creates the state directory of the tree rooted at root below home
// and returns it.
func makeTreeDir(home, root string) (string, error) {
	tree, err := TreeStateDir(home, root)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(home), 0o700); err != nil {
		return "", fmt.Errorf("create the parent of the state home: %w", err)
	}
	for _, dir := range []string{home, tree} {
		if err := makeSafeDir(dir); err != nil {
			return "", fmt.Errorf("create the state directory of %s: %w", root, err)
		}
	}
	return tree, nil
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

// removeIdleTree removes the state directory of a tree that holds no run and has
// recorded nothing since deadline. A server still serving that tree restores it
// with its next run.
func removeIdleTree(tree string, deadline time.Time) error {
	logRoot := filepath.Join(tree, logDirName)
	for _, path := range []string{logRoot, filepath.Join(tree, startupFailureName)} {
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
	entries, err := os.ReadDir(logRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("list run logs: %w", err)
	}
	if len(entries) > 0 {
		return nil
	}
	for _, path := range []string{logRoot, filepath.Join(tree, startupFailureName), tree} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove idle tree state: %w", err)
		}
	}
	return nil
}

// findLogRoot returns the log root that holds runID: this tree's, or that of
// another tree, whose server recorded a run this one is asked about.
func (s *Store) findLogRoot(runID string) (string, error) {
	trees, err := s.treeDirs()
	if err != nil {
		return "", err
	}
	for _, tree := range append([]string{s.stateRoot}, trees...) {
		logRoot := filepath.Join(tree, logDirName)
		found, err := holdsRun(logRoot, runID)
		if err != nil {
			return "", err
		}
		if found {
			return logRoot, nil
		}
	}
	return "", fmt.Errorf(
		"unknown run_id %q: it is not in the journal of this tree, %s, nor of any other tree under %s",
		runID,
		s.logRoot,
		s.home,
	)
}

// holdsRun reports whether logRoot, which another tree may have lost or never
// had, is a plain directory with an entry for runID.
func holdsRun(logRoot, runID string) (bool, error) {
	dir, err := runDir(logRoot, runID)
	if err != nil {
		return false, fmt.Errorf("validate run ID: %w", err)
	}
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
