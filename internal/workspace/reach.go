// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package workspace

import (
	"context"
	"path/filepath"
	"sort"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

// PlaceIn makes the registry's root a part of the workspace rooted at dir, whose
// discovery skips what excludes match. The directories inside the root keep their
// relative names; every other one of the workspace is named, and may be
// addressed, by its absolute path. A workspace that is the root itself adds
// nothing. The state of dir as a Git checkout does not matter here.
func (r *Registry) PlaceIn(dir string, excludes []Exclusion) error {
	whole, err := newRegistry(dir, r.runners, excludes)
	if err != nil {
		return err
	}
	if whole.canonicalRoot == r.canonicalRoot {
		return nil
	}
	whole.title = "the workspace"
	if relPath := whole.relPath(r.canonicalRoot); !filepath.IsAbs(relPath) {
		whole.skip = filepath.Join(whole.root, filepath.FromSlash(relPath))
	}
	r.whole = whole
	return nil
}

// skipped reports a directory that a scan of the whole workspace leaves out,
// because the registry of its root lists it.
func (r *Registry) skipped(dir string) bool {
	if r.skip == "" {
		return false
	}
	rel, err := filepath.Rel(r.skip, dir)
	return err == nil && filepath.IsLocal(rel)
}

// RestRoot is the scan path that lists the workspace beyond the root, or an
// empty string when there is nothing beyond it.
func (r *Registry) RestRoot() string {
	if r.whole == nil {
		return ""
	}
	return r.whole.root
}

// owner returns the registry that judges path: the whole workspace for an
// absolute path that only it contains, and this one for any other path.
func (r *Registry) owner(path string) *Registry {
	if r.whole == nil ||
		!filepath.IsAbs(r.relPath(path)) ||
		filepath.IsAbs(r.whole.relPath(path)) {
		return r
	}
	return r.whole
}

// RelPath names path the way the registry does: relative to the root for the
// root and everything inside it, absolute for the rest of the workspace, both
// slash-separated. It accepts either spelling of a root reached through a
// symbolic link. Any other path is returned unchanged for Find and ResolveDir
// to judge.
func (r *Registry) RelPath(path string) string {
	owner := r.owner(path)
	if owner == r {
		return r.relPath(path)
	}
	return filepath.ToSlash(filepath.Join(owner.root, filepath.FromSlash(owner.relPath(path))))
}

// CheckoutRoot returns the root of the Git checkout that holds dir, a directory
// of this workspace. Main checkouts and linked worktrees count alike: the
// nearest directory with a .git entry wins, above the root that contains dir as
// well as below it. Where there is none, it is that root.
func (r *Registry) CheckoutRoot(dir string) (string, error) {
	return r.owner(dir).checkoutRoot(dir)
}

// ResolveDir resolves a directory, relative to the root or absolute inside the
// workspace, without following symlinks below the root that contains it. An
// empty path resolves to the root.
func (r *Registry) ResolveDir(path string) (string, error) {
	return r.owner(path).resolveDir(path)
}

// Find discovers projects and looks up one project path, relative to the root or
// absolute inside the workspace.
func (r *Registry) Find(
	ctx context.Context,
	path string,
	deadline runner.Deadline,
) (Project, error) {
	owner := r.owner(path)
	project, err := owner.find(ctx, path, deadline)
	if err == nil && owner != r {
		r.rename(&project)
	}
	return project, err
}

// Discover scans a filtered workspace subtree and returns its projects sorted by
// name.
func (r *Registry) Discover(ctx context.Context, filter Filter) ([]Project, Pruned, error) {
	owner := r.owner(filter.Path)
	projects, pruned, err := owner.discover(ctx, filter)
	if err == nil && owner != r {
		for i := range projects {
			r.rename(&projects[i])
		}
		sort.Slice(projects, func(i, j int) bool { return projects[i].RelPath < projects[j].RelPath })
	}
	return projects, pruned, err
}

// rename gives a project the whole workspace found the names this registry uses.
func (r *Registry) rename(project *Project) {
	project.RelPath = r.RelPath(project.Dir)
	if project.Worktree == nil ||
		project.Worktree.MainCheckout == outsideWorkspaceMainCheckout ||
		project.Worktree.MainCheckout == bareRepositoryMainCheckout {
		return
	}
	mainCheckout := filepath.FromSlash(project.Worktree.MainCheckout)
	project.Worktree.MainCheckout = r.RelPath(filepath.Join(r.whole.root, mainCheckout))
}
