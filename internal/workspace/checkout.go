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
