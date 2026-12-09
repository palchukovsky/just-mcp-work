// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// nearestCheckout finds the nearest directory at or above dir, a canonical path,
// that has a .git entry, and describes that entry without following it. An empty
// directory means that no checkout holds dir.
func nearestCheckout(dir string) (string, fs.FileInfo, error) {
	// The terminal condition must stay in the advance path below. Hoisting it
	// to the top of the body would return before the marker of a volume or UNC
	// root is ever inspected, silently reporting a linked worktree there as
	// unlinked. No unprivileged test can write to such a root, so this comment
	// is the only guard the invariant has.
	for current := dir; ; {
		marker := filepath.Join(current, ".git")
		info, err := os.Lstat(marker)
		if err == nil {
			return current, info, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", nil, fmt.Errorf("inspect active git marker %q: %w", marker, err)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", nil, nil
		}
		current = parent
	}
}

// MayLieInMainCheckout reports whether path may lie in the main checkout of the
// repository whose linked worktree holds dir. It is for a directory where
// ResolveActiveWorktree or MainRoot fails or finds no linked worktree: it
// validates nothing and takes one side's word, so a worktree that names the
// repository of a checkout around path is enough, and so is a repository that
// names the worktree. A checkout with a .git directory is a main one itself.
func MayLieInMainCheckout(path, dir string) (bool, error) {
	dir, err := canonicalPathWithMissing(dir)
	if err != nil {
		return false, err
	}
	worktree, marker, err := nearestCheckout(dir)
	if err != nil || worktree == "" || marker.IsDir() {
		return false, err
	}
	path, err = canonicalPathWithMissing(path)
	if err != nil || canonicalPathWithin(worktree, path) {
		return false, err
	}
	repository, _, err := namedRepository(worktree)
	if err != nil {
		return false, err
	}
	for {
		checkout, _, err := nearestCheckout(path)
		if err != nil || checkout == "" {
			return false, err
		}
		related, err := mayBeMainCheckoutOf(checkout, repository, worktree)
		if err != nil || related {
			return related, err
		}
		path = filepath.Dir(checkout)
		if path == checkout {
			return false, nil
		}
	}
}

// mayBeMainCheckoutOf reports whether checkout is a main one and either has the
// common Git directory repository, which worktree names, or lists worktree.
func mayBeMainCheckoutOf(checkout, repository, worktree string) (bool, error) {
	candidate, linked, err := namedRepository(checkout)
	if err != nil || candidate == "" || linked {
		return false, err
	}
	if pathNamesEqual(candidate, repository) {
		return true, nil
	}
	return registersWorktree(candidate, worktree)
}

// namedRepository returns the common Git directory that the .git entry of
// checkout names, whether or not that directory exists, and whether the entry is
// that of a linked worktree. An entry that names none gives an empty string.
func namedRepository(checkout string) (string, bool, error) {
	marker := filepath.Join(checkout, ".git")
	gitDir, err := filepath.EvalSymlinks(marker)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("resolve git marker %q: %w", marker, err)
	}
	directory, err := isPlainDir(gitDir)
	if err != nil {
		return "", false, err
	}
	if !directory {
		text, _, err := readMarker(gitDir)
		if err != nil {
			return "", false, err
		}
		line, _ := markerLine(text)
		named, found := strings.CutPrefix(line, "gitdir: ")
		if !found || named == "" {
			return "", false, nil
		}
		gitDir, err = canonicalPathWithMissing(resolveMarkerPath(marker, named))
		if err != nil {
			return "", false, err
		}
	}
	if commonDir, linked := commonGitDir(gitDir); linked {
		return commonDir, true, nil
	}
	return gitDir, false, nil
}

// registersWorktree reports whether the repository with the common Git directory
// repository lists worktree, a canonical path, among its linked worktrees.
func registersWorktree(repository, worktree string) (bool, error) {
	registry := filepath.Join(repository, "worktrees")
	entries, err := os.ReadDir(registry)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read git worktree registry %q: %w", registry, err)
	}
	for _, entry := range entries {
		marker, listed, err := registeredWorktreeCandidate(filepath.Join(registry, entry.Name()))
		if err != nil {
			return false, err
		}
		if !listed {
			continue
		}
		registered, err := canonicalPathWithMissing(filepath.Dir(marker))
		if err != nil {
			return false, err
		}
		if pathNamesEqual(registered, worktree) {
			return true, nil
		}
	}
	return false, nil
}
