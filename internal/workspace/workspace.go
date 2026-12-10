// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package workspace discovers runner-backed projects below one root directory.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

// Project is a discovered directory with one or more task runners.
//
//nolint:govet // Field order follows the stable MCP project response shape.
type Project struct {
	RelPath string            `json:"rel_path"`
	Runners []string          `json:"runners"`
	Status  string            `json:"status"`
	Errors  map[string]string `json:"errors,omitempty"`
	// Warnings reports runners that could not be used without the project
	// itself being broken, such as a build tool that is missing on this host.
	// They keep the project status "ready".
	Warnings map[string]string `json:"warnings,omitempty"`
	Worktree *Worktree         `json:"worktree,omitempty"`
	Tasks    map[string][]runner.Task
	Dir      string
}

// MaxDepthUnlimited disables the depth bound of a Filter. Note that the zero
// value of Filter.MaxDepth means "scan the base directory only", so a caller
// that wants the whole workspace must set this explicitly.
const MaxDepthUnlimited = -1

const worktreeIssue = "worktree"

// Filter limits a project scan without narrowing the runners reported by a project.
//
//nolint:govet // Field order follows the public filter request shape.
type Filter struct {
	// CallDeadline bounds each runner subprocess call independently.
	CallDeadline runner.Deadline
	// Path is the workspace-relative scan base and defaults to the root.
	Path string
	// MaxDepth counts directory levels below Path, where Path itself is zero.
	// Use MaxDepthUnlimited to scan without a bound.
	MaxDepth      int
	Runners       []string
	IncludeHidden bool
	// pathOnly inspects Path and nothing else, not even the linked worktrees
	// registered there, which any other scan of Path adds.
	pathOnly bool
}

// Pruned records directories or projects omitted while applying a Filter.
type Pruned struct {
	Depth          int `json:"depth"`
	Hidden         int `json:"hidden"`
	Excluded       int `json:"excluded"`
	RunnerMismatch int `json:"runner_mismatch"`
}

// Registry scans a workspace on demand. It does not retain stale project data.
type Registry struct {
	detection map[string]runner.FileProbe[bool]
	runners   *runner.Registry
	// whole covers the workspace that root is a part of. It is nil when root is
	// all the caller may address.
	whole *Registry
	// title says what root is to a caller; it opens the root's name in messages.
	title         string
	root          string
	canonicalRoot string
	// worktreeRoot is the checkout identity of a served root. It is empty in the
	// registry of the whole workspace.
	worktreeRoot string
	// skip is the directory a scan leaves to the registry this one is the whole
	// of, or an empty string.
	skip     string
	excludes []exclusion
}

// Exclusion is one directory pattern discovery skips. A pattern equal to a
// directory's name skips that directory wherever it is; any pattern is also
// matched, as a slash-separated glob, against the path from Base, the
// directory it was written for, which must contain the registry root.
// Exactly one of Base and Prefix must be set. Prefix is an already validated
// slash-separated relative path, including ".", for a main-checkout mapping.
type Exclusion struct {
	Base    string
	Prefix  string
	Pattern string
}

// exclusion is an Exclusion with its base resolved: prefix is the root's path
// from the base, "." when they are the same directory.
type exclusion struct {
	pattern string
	prefix  string
}

// NewRegistry creates a workspace registry rooted at root. Discovery skips
// .git, .just-mcp-work, and every directory an exclusion matches. It refuses
// an exclusion whose base does not contain root.
func NewRegistry(root string, runners *runner.Registry, excludes []Exclusion) (*Registry, error) {
	registry, err := newRegistry(root, runners, excludes)
	if err != nil {
		return nil, err
	}
	worktreeRoot, linked, err := ActiveWorktreeRoot(registry.root)
	if err != nil {
		return nil, fmt.Errorf("resolve active worktree: %w", err)
	}
	if !linked {
		worktreeRoot = registry.canonicalRoot
	}
	registry.worktreeRoot = worktreeRoot
	return registry, nil
}

// newRegistry creates a registry without a checkout identity: only the served
// root has one, and only its .git entry has to be sound.
func newRegistry(root string, runners *runner.Registry, excludes []Exclusion) (*Registry, error) {
	if runners == nil {
		return nil, fmt.Errorf("runner registry must not be nil")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	absRoot = filepath.Clean(absRoot)
	canonicalRoot, err := canonicalPathWithMissing(absRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve canonical workspace root: %w", err)
	}
	resolved, err := resolveExclusions(absRoot, canonicalRoot, excludes)
	if err != nil {
		return nil, err
	}
	detection := make(map[string]runner.FileProbe[bool])
	for _, candidate := range runners.All() {
		detection[candidate.Name()] = runner.NewFileProbe[bool]()
	}
	return &Registry{
		detection:     detection,
		title:         "the server root",
		root:          absRoot,
		canonicalRoot: canonicalRoot,
		runners:       runners,
		excludes:      resolved,
	}, nil
}

// resolveExclusions finds root's path from each exclusion's base. Both sides
// are compared canonically, so a base reached through a symbolic link still
// matches the root it contains.
func resolveExclusions(root, canonicalRoot string, excludes []Exclusion) ([]exclusion, error) {
	resolved := make([]exclusion, 0, len(excludes))
	for _, exclude := range excludes {
		if (exclude.Base == "") == (exclude.Prefix == "") {
			return nil, fmt.Errorf("exclusion %q requires exactly one of Base and Prefix", exclude.Pattern)
		}
		prefix := exclude.Prefix
		if prefix != "" {
			if !filepath.IsLocal(filepath.FromSlash(prefix)) || pathpkg.Clean(prefix) != prefix {
				return nil, fmt.Errorf("exclusion %q has invalid prefix %q", exclude.Pattern, prefix)
			}
		} else {
			base, err := filepath.Abs(exclude.Base)
			if err != nil {
				return nil, fmt.Errorf("resolve base of exclusion %q: %w", exclude.Pattern, err)
			}
			canonicalBase, err := canonicalPathWithMissing(base)
			if err != nil {
				return nil, fmt.Errorf("resolve base of exclusion %q: %w", exclude.Pattern, err)
			}
			prefix, err = filepath.Rel(canonicalBase, canonicalRoot)
			if err != nil || prefix == ".." || strings.HasPrefix(prefix, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf(
					"exclusion %q is written for %s, which does not contain the workspace root %s",
					exclude.Pattern,
					exclude.Base,
					root,
				)
			}
		}
		resolved = append(resolved, exclusion{
			pattern: exclude.Pattern,
			prefix:  filepath.ToSlash(prefix),
		})
	}
	return resolved, nil
}

// Root returns the resolved workspace root.
func (r *Registry) Root() string { return r.root }

// WorktreeRoot returns the canonical checkout identity used by this registry.
// For a root inside a linked worktree, this is the worktree root rather than a
// project subdirectory. Outside a linked worktree, it is the canonical root.
func (r *Registry) WorktreeRoot() string { return r.worktreeRoot }

// relPath names path below the root: an absolute path to the root or into it
// becomes relative and slash-separated, whether the caller spells the root as
// configured or with its symbolic links resolved. Any other path is returned
// unchanged.
func (r *Registry) relPath(path string) string {
	if !filepath.IsAbs(path) {
		return path
	}
	for _, root := range []string{r.root, r.canonicalRoot} {
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return path
}

func (r *Registry) checkoutRoot(dir string) (string, error) {
	rel, err := filepath.Rel(r.root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("directory %q is outside %s %s", dir, r.title, r.root)
	}
	checkout, _, err := nearestCheckout(filepath.Join(r.canonicalRoot, rel))
	if err != nil {
		return "", fmt.Errorf("find the git checkout of %q: %w", dir, err)
	}
	if checkout == "" {
		return r.canonicalRoot, nil
	}
	return checkout, nil
}

//nolint:gocyclo // Each independent scan-pruning rule must remain explicit.
func (r *Registry) discover(ctx context.Context, filter Filter) ([]Project, Pruned, error) {
	if filter.CallDeadline.Timeout <= 0 {
		return nil, Pruned{}, fmt.Errorf("CallDeadline.Timeout must be positive")
	}
	if filter.Path == "" {
		filter.Path = "."
	}
	if filter.MaxDepth < -1 {
		return nil, Pruned{}, fmt.Errorf("max_depth must be -1 or greater")
	}
	base, err := r.resolveDir(filter.Path)
	if err != nil {
		return nil, Pruned{}, err
	}
	if r.scanBaseExcluded(base) {
		return nil, Pruned{}, fmt.Errorf("scan path %q is excluded", filter.Path)
	}
	wantedRunners := make(map[string]struct{}, len(filter.Runners))
	for _, name := range filter.Runners {
		if _, lookupErr := r.runners.Lookup(name); lookupErr != nil {
			return nil, Pruned{}, lookupErr //nolint:wrapcheck // The error already names the runner.
		}
		wantedRunners[name] = struct{}{}
	}

	projects := make([]Project, 0)
	inspected := make(map[string]struct{})
	resolver := newPathResolver(ctx)
	inspectProject := func(dir string) error {
		dir = filepath.Clean(dir)
		if _, found := inspected[dir]; found || r.skipped(dir) {
			return nil
		}
		inspected[dir] = struct{}{}
		project, found, inspectErr := r.inspect(ctx, dir, resolver, filter.CallDeadline)
		if inspectErr != nil {
			return inspectErr
		}
		if found {
			projects = append(projects, project)
		}
		return nil
	}
	pruned := Pruned{}
	err = filepath.WalkDir(base, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !entry.IsDir() {
			return nil
		}
		if path != base && entry.Type()&fs.ModeSymlink != 0 {
			return filepath.SkipDir
		}
		if filepath.Base(path) == ".just-mcp-work" || (path != base && r.excluded(path)) {
			pruned.Excluded++
			return filepath.SkipDir
		}
		if path != base && !filter.IncludeHidden && strings.HasPrefix(entry.Name(), ".") {
			pruned.Hidden++
			return filepath.SkipDir
		}
		depth, depthErr := relativeDepth(base, path)
		if depthErr != nil {
			return depthErr
		}
		if filter.MaxDepth >= 0 && depth > filter.MaxDepth {
			pruned.Depth++
			return filepath.SkipDir
		}

		if inspectErr := inspectProject(path); inspectErr != nil {
			return inspectErr
		}
		if filter.pathOnly {
			return filepath.SkipAll
		}
		worktreeDirs, worktreeErr := r.registeredWorktreeDirs(ctx, path, base, resolver)
		if worktreeErr != nil {
			return worktreeErr
		}
		for _, worktreeDir := range worktreeDirs {
			if inspectErr := inspectProject(worktreeDir); inspectErr != nil {
				return inspectErr
			}
		}
		if r.skipped(path) {
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, Pruned{}, fmt.Errorf("scan workspace: %w", err)
	}
	filtered := projects[:0]
	for _, project := range projects {
		if len(wantedRunners) > 0 && !projectHasRunner(project, wantedRunners) {
			pruned.RunnerMismatch++
			continue
		}
		filtered = append(filtered, project)
	}
	projects = filtered
	included := make(map[includedProject]struct{})
	for i := range projects {
		if err := r.markIncluded(ctx, &projects[i], included, filter.CallDeadline); err != nil {
			return nil, Pruned{}, err
		}
	}
	filtered = projects[:0]
	for _, project := range projects {
		if suppressIncluded(&project, included) {
			filtered = append(filtered, project)
		}
	}
	projects = filtered
	sort.Slice(projects, func(i, j int) bool { return projects[i].RelPath < projects[j].RelPath })
	return projects, pruned, nil
}

type includedProject struct {
	dir    string
	runner string
}

func (r *Registry) markIncluded(
	ctx context.Context,
	project *Project,
	included map[includedProject]struct{},
	deadline runner.Deadline,
) error {
	for _, name := range project.Runners {
		if _, failed := project.Errors[name]; failed {
			continue
		}
		if _, unavailable := project.Warnings[name]; unavailable {
			continue
		}
		candidate, ok := r.runners.Get(name)
		if !ok {
			continue
		}
		provider, ok := candidate.(runner.IncludedProjectProvider)
		if !ok {
			continue
		}
		callCtx, cancelCall := runner.CallContext(
			ctx,
			fmt.Sprintf("%s included-project discovery for %s", name, project.RelPath),
			deadline,
		)
		dirs, err := provider.IncludedProjectDirs(callCtx, project.Dir)
		expired, err := runner.AttachCause(callCtx, err)
		if ctx.Err() != nil {
			cancelCall()
			return fmt.Errorf("find included projects for %s: %w", project.RelPath, ctx.Err())
		}
		cancelCall()
		if err != nil {
			if expired {
				delete(project.Tasks, name)
			} else {
				err = fmt.Errorf("%s included-project discovery for %s: %w", name, project.RelPath, err)
			}
			project.addIssue(name, err)
			continue
		}
		for _, dir := range dirs {
			clean := filepath.Clean(dir)
			rel, relErr := filepath.Rel(r.root, clean)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			if clean != project.Dir {
				included[includedProject{dir: clean, runner: name}] = struct{}{}
			}
		}
	}
	return nil
}

func suppressIncluded(project *Project, included map[includedProject]struct{}) bool {
	runners := project.Runners[:0]
	for _, name := range project.Runners {
		key := includedProject{dir: filepath.Clean(project.Dir), runner: name}
		if _, ok := included[key]; ok {
			delete(project.Tasks, name)
			delete(project.Errors, name)
			delete(project.Warnings, name)
			continue
		}
		runners = append(runners, name)
	}
	project.Runners = runners
	for key := range included {
		if key.dir == filepath.Clean(project.Dir) {
			delete(project.Errors, key.runner)
			delete(project.Warnings, key.runner)
		}
	}
	if project.empty() {
		return false
	}
	project.Status = "ready"
	if len(project.Errors) > 0 {
		project.Status = "error"
	}
	return true
}

func (r *Registry) find(
	ctx context.Context,
	path string,
	deadline runner.Deadline,
) (Project, error) {
	relPath := r.relPath(path)
	// The rejection carries the whole contract: a caller that sent a path of
	// another tree learns the expected form here instead of looking it up in the
	// guide.
	if issue := r.relPathIssue(relPath); issue != "" {
		return Project{}, fmt.Errorf(
			"invalid project path %q: %s; project_path is a rel_path from list_projects, "+
				"\".\" for the server root, or an absolute path inside it",
			path,
			issue,
		)
	}
	// The root is named because the same worktree has another relative path under
	// every root: a path written for one server is unknown to another.
	unknown := fmt.Errorf("unknown project_path %q under %s %s", path, r.title, r.root)
	if r.whole != nil {
		unknown = fmt.Errorf(
			"%w; the rest of the workspace %s takes absolute paths",
			unknown,
			r.whole.root,
		)
	}
	if _, err := r.resolveDir(relPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Project{}, unknown
		}
		return Project{}, err
	}
	// Use exact scoped discovery. An including parent outside that scan
	// base may leave more runners visible than a full-workspace scan does, and a
	// project exposed by that scoped list must keep the same task surface here.
	projects, _, err := r.discover(
		ctx,
		Filter{Path: relPath, IncludeHidden: true, CallDeadline: deadline, pathOnly: true},
	)
	if err != nil {
		return Project{}, err
	}
	for _, project := range projects {
		if project.RelPath == relPath {
			return project, nil
		}
	}
	return Project{}, unknown
}

func relativeDepth(base, path string) (int, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return 0, fmt.Errorf("resolve scan depth: %w", err)
	}
	if rel == "." {
		return 0, nil
	}
	return len(strings.Split(rel, string(filepath.Separator))), nil
}

func projectHasRunner(project Project, wanted map[string]struct{}) bool {
	for _, name := range project.Runners {
		if _, found := wanted[name]; found {
			return true
		}
	}
	return false
}

func (r *Registry) scanBaseExcluded(path string) bool {
	for path != r.root {
		if r.excluded(path) {
			return true
		}
		path = filepath.Dir(path)
	}
	return false
}

func (r *Registry) resolveDir(path string) (string, error) {
	relPath := r.relPath(path)
	if relPath == "" {
		relPath = "."
	}
	if issue := r.relPathIssue(relPath); issue != "" {
		return "", fmt.Errorf(
			"invalid working directory %q: %s; pass a path relative to the server root "+
				"or an absolute path inside it",
			path,
			issue,
		)
	}
	dir := r.root
	if relPath == "." {
		return dir, nil
	}
	relPath = filepath.Clean(filepath.FromSlash(relPath))
	for component := range strings.SplitSeq(relPath, string(filepath.Separator)) {
		dir = filepath.Join(dir, component)
		info, err := os.Lstat(dir)
		if err != nil {
			if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
				err = pathErr.Err
			}
			return "", fmt.Errorf(
				"inspect working directory %q under %s %s: %w",
				path,
				r.title,
				r.root,
				err,
			)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("working directory %q contains a symlink", path)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("working directory %q is not a directory", path)
		}
	}
	return dir, nil
}

func (r *Registry) inspect(
	ctx context.Context,
	dir string,
	resolver *pathResolver,
	deadline runner.Deadline,
) (Project, bool, error) {
	rel, err := filepath.Rel(r.root, dir)
	if err != nil {
		return Project{}, false, fmt.Errorf("resolve project path: %w", err)
	}
	project := Project{
		RelPath: filepath.ToSlash(rel),
		Status:  "ready",
		Tasks:   make(map[string][]runner.Task),
	}
	for _, candidate := range r.runners.All() {
		step := fmt.Sprintf("%s project detection for %s", candidate.Name(), project.RelPath)
		detectCtx, cancelDetect := runner.CallContext(ctx, step, deadline)
		detected, detectErr := r.detection[candidate.Name()].Do(detectCtx, func() (bool, error) {
			return candidate.Detect(dir)
		})
		cancelDetect()
		if cause := context.Cause(ctx); cause != nil {
			return Project{}, false, fmt.Errorf("%s: %w", step, cause)
		}
		if detectErr != nil {
			project.addIssue(candidate.Name(), detectErr)
			continue
		}
		if !detected {
			continue
		}
		project.Runners = append(project.Runners, candidate.Name())
		// A runner may report the tasks it did discover together with the
		// failure of the rest, so the usable part of a project survives one
		// unusable task file.
		callCtx, cancelCall := runner.CallContext(
			ctx,
			fmt.Sprintf("%s task discovery for %s", candidate.Name(), project.RelPath),
			deadline,
		)
		tasks, listErr := candidate.ListTasks(callCtx, dir)
		expired, listErr := runner.AttachCause(callCtx, listErr)
		if cause := context.Cause(ctx); cause != nil {
			cancelCall()
			return Project{}, false, fmt.Errorf(
				"%s task discovery for %s: %w",
				candidate.Name(),
				project.RelPath,
				cause,
			)
		}
		if expired {
			tasks = nil
		}
		cancelCall()
		if listErr != nil {
			project.addIssue(candidate.Name(), listErr)
		}
		if listErr == nil || len(tasks) > 0 {
			project.Tasks[candidate.Name()] = tasks
		}
	}
	if project.empty() {
		return Project{}, false, nil
	}
	worktree, linked, worktreeErr := r.linkedWorktree(dir, resolver)
	if worktreeErr != nil {
		project.Errors = addError(project.Errors, worktreeIssue, worktreeErr)
	} else if linked {
		project.Worktree = &worktree
	}
	if len(project.Errors) > 0 {
		project.Status = "error"
	}
	project.Dir = dir
	return project, true, nil
}

// empty reports a directory that carries nothing worth listing. A warning is
// enough to keep the project: it names a runner that was detected here and
// explains why it contributes no task, which is exactly what the caller would
// otherwise have to guess.
func (p *Project) empty() bool {
	return len(p.Runners) == 0 && len(p.Errors) == 0 && len(p.Warnings) == 0
}

// relPathIssue names why path, as RelPath returned it, cannot address anything
// inside the workspace, or returns an empty string when it can. The reason lives
// next to the rule so a rejection can state it, instead of leaving the caller to
// guess which half of the contract the path broke.
func (r *Registry) relPathIssue(path string) string {
	if path == "" {
		return "the path is empty"
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	if !filepath.IsAbs(path) && clean != ".." && !strings.HasPrefix(clean, "../") {
		return ""
	}
	issue := "the path is outside " + r.title + " " + r.root
	if r.whole != nil {
		issue += " and " + r.whole.title + " " + r.whole.root
	}
	return issue
}

func (r *Registry) excluded(path string) bool {
	rel, err := filepath.Rel(r.root, path)
	if err != nil {
		return true
	}
	name := filepath.Base(path)
	// Only version-control and JMW's own state are skipped unconditionally;
	// build output and vendored code are whatever the workspace declares.
	builtin := []exclusion{{pattern: ".git", prefix: "."}, {pattern: ".just-mcp-work", prefix: "."}}
	for _, exclude := range append(builtin, r.excludes...) {
		if name == exclude.pattern {
			return true
		}
		matched, matchErr := pathpkg.Match(
			exclude.pattern,
			pathpkg.Join(exclude.prefix, filepath.ToSlash(rel)),
		)
		if matchErr == nil && matched {
			return true
		}
	}
	return false
}

// addIssue records a runner failure. A tool that is simply not installed on
// this host is a warning: the checkout is fine, the machine just cannot run
// that runner, and failing the whole project would bury the runners it can run.
func (p *Project) addIssue(name string, err error) {
	if err == nil {
		return
	}
	warning, failure := runner.SplitIssues(err)
	if warning != nil {
		p.Warnings = addError(p.Warnings, name, warning)
	}
	if failure != nil {
		p.Errors = addError(p.Errors, name, failure)
	}
}

func addError(errors map[string]string, name string, err error) map[string]string {
	if errors == nil {
		errors = make(map[string]string)
	}
	errors[name] = err.Error()
	return errors
}
