// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package agentinit

import (
	"fmt"
	"path/filepath"

	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

// ScopeTrace records policy discovery, including the inspected prefix on error.
// MainCheckoutReason explains an empty MainCheckoutRoot. A leg-1 match leaves
// that checkout uninspected, so an unreadable git config cannot invalidate it.
type ScopeTrace struct {
	StartDir           string
	WorktreeRoot       string
	MainCheckoutRoot   string
	MainCheckoutReason string
	PolicyDir          string
	InspectedDirs      []string
	FromMainCheckout   bool
}

// ResolveScope searches for the nearest regular policy marker. In a linked
// worktree it stops at its root, then searches the main checkout and its parents.
// Outside a linked worktree it preserves the absolute start's lexical spelling.
func ResolveScope(dir string) (ScopeTrace, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return ScopeTrace{}, fmt.Errorf("resolve workspace directory: %w", err)
	}
	trace := ScopeTrace{StartDir: dir, MainCheckoutReason: "not linked"}
	worktree, linked, err := workspace.ResolveActiveWorktree(dir)
	if err != nil {
		return trace, fmt.Errorf("resolve agent configuration worktree: %w", err)
	}
	if linked {
		trace.WorktreeRoot = worktree.Root
		trace.MainCheckoutReason = "not inspected: leg 1 did not complete"
		trace.StartDir, err = resolveWorkspaceScope(dir)
		if err != nil {
			return trace, err
		}
	}
	if searchErr := trace.search(trace.StartDir, worktree.Root); searchErr != nil {
		return trace, searchErr
	}
	if trace.PolicyDir != "" || !linked {
		if linked {
			trace.MainCheckoutReason = "not inspected: policy found on leg 1"
		}
		return trace, nil
	}
	trace.MainCheckoutReason = "main checkout resolution failed"
	trace.MainCheckoutRoot, err = worktree.MainRoot()
	if err != nil {
		return trace, fmt.Errorf("resolve main checkout: %w", err)
	}
	if trace.MainCheckoutRoot == "" {
		trace.MainCheckoutReason = "bare repository: no main checkout"
		return trace, nil
	}
	trace.MainCheckoutReason = ""
	if err := trace.search(trace.MainCheckoutRoot, ""); err != nil {
		return trace, err
	}
	trace.FromMainCheckout = trace.PolicyDir != ""
	return trace, nil
}

func (trace *ScopeTrace) search(start, stop string) error {
	for current := start; ; current = filepath.Dir(current) {
		trace.InspectedDirs = append(trace.InspectedDirs, current)
		found, err := policy.HasFile(current)
		if err != nil {
			return fmt.Errorf("search workspace policy: %w", err)
		}
		if found {
			trace.PolicyDir = current
			return nil
		}
		// Inspect the marker before stopping, including at a volume or UNC root.
		if current == stop || filepath.Dir(current) == current {
			return nil
		}
	}
}

// ResolveInitScope selects the same policy destination as Apply, including the
// implicit worktree root and the explicit request to create a new scope there.
func ResolveInitScope(dir string, newScope bool) (string, error) {
	_, scope, err := resolveInitScope(dir, newScope)
	return scope, err
}

func resolveInitScope(dir string, newScope bool) (ScopeTrace, string, error) {
	start, err := workspace.ResolveImplicitRoot(dir)
	if err != nil {
		return ScopeTrace{}, "", fmt.Errorf("resolve init start: %w", err)
	}
	trace, err := ResolveScope(start)
	if err != nil {
		return trace, "", err
	}
	if newScope {
		return trace, trace.StartDir, nil
	}
	if trace.PolicyDir != "" {
		return trace, trace.PolicyDir, nil
	}
	if trace.MainCheckoutRoot != "" {
		return trace, trace.MainCheckoutRoot, nil
	}
	if trace.WorktreeRoot != "" {
		return trace, "", fmt.Errorf(
			"no workspace policy found for %s; bare repository: use --new-scope",
			trace.StartDir,
		)
	}
	return trace, trace.StartDir, nil
}

type scopePaths struct {
	scope          string
	canonicalDir   string
	canonicalScope string
	notes          []string
}

func resolveScope(dir string, newScope bool) (scopePaths, error) {
	trace, scope, err := resolveInitScope(dir, newScope)
	if err != nil {
		return scopePaths{}, err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return scopePaths{}, fmt.Errorf("resolve workspace directory: %w", err)
	}
	paths := scopePaths{scope: scope}
	paths.canonicalDir, err = resolveWorkspaceScope(dir)
	if err != nil {
		return scopePaths{}, fmt.Errorf("resolve canonical --dir %s: %w", dir, err)
	}
	paths.canonicalScope, err = resolveWorkspaceScope(scope)
	if err != nil {
		return scopePaths{}, fmt.Errorf("resolve canonical scope %s: %w", scope, err)
	}
	if newScope && trace.PolicyDir != "" && trace.PolicyDir != scope {
		paths.notes = append(paths.notes, fmt.Sprintf(
			"New policy %s shadows workspace policy %s.",
			policy.Path(scope),
			policy.Path(trace.PolicyDir),
		))
	}
	return paths, nil
}
