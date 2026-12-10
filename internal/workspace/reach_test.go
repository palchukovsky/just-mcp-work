// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package workspace

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// twoRepositories is a workspace of the repositories a and b, each with a linked
// worktree, seen by a server whose root is the worktree of a.
type twoRepositories struct {
	whole    *Registry
	placed   *Registry
	root     string
	mainA    string
	worktree string
	mainB    string
	otherB   string
}

func newTwoRepositories(t *testing.T, excludes ...Exclusion) twoRepositories {
	t.Helper()
	root := canonicalTempDir(t)
	fixture := twoRepositories{
		root:     root,
		mainA:    filepath.Join(root, "a"),
		worktree: filepath.Join(root, "a", ".wt", "feature"),
		mainB:    filepath.Join(root, "b"),
		otherB:   filepath.Join(root, "b", ".wt", "other"),
	}
	for _, dir := range []string{
		root,
		fixture.mainA,
		fixture.worktree,
		filepath.Join(fixture.worktree, "nested"),
		fixture.mainB,
		fixture.otherB,
		filepath.Join(fixture.mainB, "generated"),
	} {
		writeFile(t, filepath.Join(dir, "justfile"), "fixture")
	}
	writeWorktreeMarkers(t, fixture.mainA, fixture.worktree, "feature")
	writeWorktreeMarkers(t, fixture.mainB, fixture.otherB, "other")
	var err error
	if fixture.whole, err = NewRegistry(root, mustRunnerRegistry(t), excludes); err != nil {
		t.Fatal(err)
	}
	if fixture.placed, err = NewRegistry(fixture.worktree, mustRunnerRegistry(t), nil); err != nil {
		t.Fatal(err)
	}
	if err = fixture.placed.PlaceIn(root, excludes); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// slashed spells native paths the way a registry names what lies beyond its root.
func slashed(paths ...string) []string {
	for i, path := range paths {
		paths[i] = filepath.ToSlash(path)
	}
	return paths
}

func discoveredPaths(t *testing.T, registry *Registry, path string) []string {
	t.Helper()
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: path, MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	return projectPaths(projects)
}

func TestDiscoverReachesTheWorkspaceFromAWorktree(t *testing.T) {
	fixture := newTwoRepositories(t)
	fromRoot := []string{".", "a", "a/.wt/feature", "b", "b/.wt/other"}
	if got := discoveredPaths(t, fixture.whole, "."); !reflect.DeepEqual(got, fromRoot) {
		t.Fatalf("projects under the workspace root = %q, want %q", got, fromRoot)
	}
	own := []string{".", "nested"}
	if got := discoveredPaths(t, fixture.placed, "."); !reflect.DeepEqual(got, own) {
		t.Errorf("projects of the worktree = %q, want %q", got, own)
	}
	if got := fixture.placed.RestRoot(); got != fixture.root {
		t.Fatalf("RestRoot = %q, want %q", got, fixture.root)
	}
	rest := slashed(fixture.root, fixture.mainA, fixture.mainB, fixture.otherB)
	if got := discoveredPaths(t, fixture.placed, fixture.placed.RestRoot()); !reflect.DeepEqual(
		got,
		rest,
	) {
		t.Errorf("projects of the rest = %q, want %q", got, rest)
	}
	repositoryB := slashed(fixture.mainB, fixture.otherB, filepath.Join(fixture.mainB, "generated"))
	if got := discoveredPaths(t, fixture.placed, fixture.mainB); !reflect.DeepEqual(
		got,
		repositoryB,
	) {
		t.Errorf("projects of the other repository = %q, want %q", got, repositoryB)
	}
	if got := discoveredPaths(t, fixture.whole, "."); !reflect.DeepEqual(got, fromRoot) {
		t.Errorf("projects under the workspace root changed to %q, want %q", got, fromRoot)
	}
}

func TestPlacedRegistryAddressesTheWorkspaceByAbsolutePath(t *testing.T) {
	fixture := newTwoRepositories(t)
	for _, testCase := range []struct{ path, name, dir, checkout string }{
		{path: ".", name: ".", dir: fixture.worktree, checkout: fixture.worktree},
		{path: fixture.worktree, name: ".", dir: fixture.worktree, checkout: fixture.worktree},
		{path: fixture.root, name: fixture.root, dir: fixture.root, checkout: fixture.root},
		{path: fixture.mainA, name: fixture.mainA, dir: fixture.mainA, checkout: fixture.mainA},
		{path: fixture.otherB, name: fixture.otherB, dir: fixture.otherB, checkout: fixture.otherB},
	} {
		name := filepath.ToSlash(testCase.name)
		project, err := fixture.placed.Find(context.Background(), testCase.path, testCallDeadline())
		if err != nil || project.RelPath != name || project.Dir != testCase.dir {
			t.Errorf(
				"Find(%q) = %q in %q, %v, want %q in %q",
				testCase.path, project.RelPath, project.Dir, err, name, testCase.dir,
			)
		}
		if got := fixture.placed.RelPath(testCase.path); got != name {
			t.Errorf("RelPath(%q) = %q, want %q", testCase.path, got, name)
		}
		dir, err := fixture.placed.ResolveDir(testCase.path)
		if err != nil || dir != testCase.dir {
			t.Errorf("ResolveDir(%q) = %q, %v, want %q", testCase.path, dir, err, testCase.dir)
		}
		checkout, err := fixture.placed.CheckoutRoot(testCase.dir)
		if err != nil || checkout != testCase.checkout {
			t.Errorf(
				"CheckoutRoot(%q) = %q, %v, want %q",
				testCase.dir, checkout, err, testCase.checkout,
			)
		}
	}
	other, err := fixture.placed.Find(context.Background(), fixture.otherB, testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	mainB := filepath.ToSlash(fixture.mainB)
	if other.Worktree == nil || other.Worktree.MainCheckout != mainB {
		t.Errorf("worktree of the other repository = %#v, want main %q", other.Worktree, mainB)
	}
}

func TestPlacedRegistryRefusesWhatTheWorkspaceDoesNotHold(t *testing.T) {
	fixture := newTwoRepositories(t, Exclusion{Prefix: ".", Pattern: "generated"})
	outside := canonicalTempDir(t)
	for _, testCase := range []struct {
		path string
		want []string
	}{
		{
			path: outside,
			want: []string{
				"outside the server root " + fixture.worktree,
				"and the workspace " + fixture.root,
			},
		},
		{
			path: "b",
			want: []string{
				"under the server root " + fixture.worktree,
				"the rest of the workspace " + fixture.root + " takes absolute paths",
			},
		},
		{
			path: filepath.Join(fixture.root, "missing"),
			want: []string{"under the workspace " + fixture.root},
		},
		{path: filepath.Join(fixture.mainB, "generated"), want: []string{"is excluded"}},
	} {
		_, err := fixture.placed.Find(context.Background(), testCase.path, testCallDeadline())
		if err == nil {
			t.Errorf("Find(%q) was accepted", testCase.path)
			continue
		}
		for _, want := range testCase.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("Find(%q) error = %v, want it to mention %q", testCase.path, err, want)
			}
		}
	}
}

// TestPlacedRegistryKeepsWorktreesBesideItsRoot covers a session in a main
// checkout whose linked worktree lies next to it: the scan of the rest leaves
// the checkout itself out and still finds the worktree through it.
func TestPlacedRegistryKeepsWorktreesBesideItsRoot(t *testing.T) {
	root := canonicalTempDir(t)
	main, beside := filepath.Join(root, "main"), filepath.Join(root, ".beside")
	writeFile(t, filepath.Join(main, "justfile"), "main")
	writeFile(t, filepath.Join(beside, "justfile"), "worktree")
	writeWorktreeMarkers(t, main, beside, "beside")
	registry, err := NewRegistry(main, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = registry.PlaceIn(root, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := discoveredPaths(t, registry, root), slashed(beside); !reflect.DeepEqual(
		got,
		want,
	) {
		t.Errorf("projects of the rest = %q, want %q", got, want)
	}
	project, err := registry.Find(context.Background(), beside, testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if project.Worktree == nil || project.Worktree.MainCheckout != "." {
		t.Errorf("worktree beside the root = %#v, want main checkout .", project.Worktree)
	}
}

// TestPlacedRegistryNamesOneCheckoutOnBothSidesOfItsRoot serves a subdirectory of
// the repository that holds the policy.
func TestPlacedRegistryNamesOneCheckoutOnBothSidesOfItsRoot(t *testing.T) {
	repository := canonicalTempDir(t)
	served, other := filepath.Join(repository, "cmd"), filepath.Join(repository, "other")
	for _, dir := range []string{filepath.Join(repository, ".git"), served, other} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	registry, err := NewRegistry(served, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.PlaceIn(repository, nil); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repository, served, other} {
		if got, err := registry.CheckoutRoot(dir); err != nil || got != repository {
			t.Errorf("CheckoutRoot(%q) = %q, %v, want %q", dir, got, err, repository)
		}
	}
	if got := registry.WorktreeRoot(); got != served {
		t.Errorf("WorktreeRoot = %q, want the served root %q", got, served)
	}
}

// TestPlaceInAcceptsAWorkspaceWithAnUnsoundGitEntry needs the workspace directory
// only as a place to scan and as the base of a write scope.
func TestPlaceInAcceptsAWorkspaceWithAnUnsoundGitEntry(t *testing.T) {
	root := canonicalTempDir(t)
	served, plain := filepath.Join(root, "repo"), filepath.Join(root, "plain")
	for _, dir := range []string{served, filepath.Join(served, ".git"), plain} {
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, ".git"), "damaged\n")
	if _, err := NewRegistry(root, mustRunnerRegistry(t), nil); err == nil {
		t.Fatal("a served root with a damaged .git was accepted")
	}
	registry, err := NewRegistry(served, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.PlaceIn(root, nil); err != nil {
		t.Fatalf("the .git of the workspace directory stopped its registry: %v", err)
	}
	for dir, want := range map[string]string{served: served, plain: root} {
		if got, err := registry.CheckoutRoot(dir); err != nil || got != want {
			t.Errorf("CheckoutRoot(%q) = %q, %v, want %q", dir, got, err, want)
		}
	}
}

func TestPlaceInTheSameDirectoryLeavesNothingBeyondIt(t *testing.T) {
	root := canonicalTempDir(t)
	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.PlaceIn(root, nil); err != nil {
		t.Fatal(err)
	}
	if got := registry.RestRoot(); got != "" {
		t.Errorf("RestRoot = %q, want none", got)
	}
}
