// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMayLieInMainCheckout judges paths around a worktree whose .git names a
// repository that is no longer there, while the repository still lists it.
func TestMayLieInMainCheckout(t *testing.T) {
	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "main")
	worktree := filepath.Join(mainDir, ".wt", "feature")
	inside, beside := filepath.Join(mainDir, ".wt", "inside"), filepath.Join(root, "beside")
	unrelated := filepath.Join(root, "unrelated")
	submodule := filepath.Join(unrelated, "submodule")
	plain := filepath.Join(root, "plain")
	for _, dir := range []string{
		filepath.Join(worktree, "nested"),
		inside,
		beside,
		submodule,
		plain,
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for name, dir := range map[string]string{"feature": worktree, "inside": inside, "beside": beside} {
		writeWorktreeMarkers(t, mainDir, dir, name)
	}
	writeWorktreeMarkers(t, unrelated, filepath.Join(unrelated, ".wt", "own"), "own")
	writeFile(t, filepath.Join(submodule, ".git"), "gitdir: ../.git/modules/submodule\n")
	gone := filepath.Join(root, "gone", ".git", "worktrees", "feature")
	writeFile(t, filepath.Join(worktree, ".git"), "gitdir: "+gone+"\n")

	nested := filepath.Join(worktree, "nested")
	for _, testCase := range []struct {
		name string
		path string
		dir  string
		want bool
	}{
		{name: "main checkout", path: mainDir, dir: worktree, want: true},
		{name: "main checkout from below", path: mainDir, dir: nested, want: true},
		{name: "another worktree inside the main checkout", path: inside, dir: worktree, want: true},
		{name: "another worktree beside the main checkout", path: beside, dir: worktree},
		{name: "the worktree itself", path: nested, dir: worktree},
		{name: "another repository", path: unrelated, dir: worktree},
		{name: "submodule of another repository", path: submodule, dir: worktree},
		{name: "no checkout", path: plain, dir: worktree},
		{name: "a run outside any checkout", path: mainDir, dir: plain},
		{name: "a run in a main checkout", path: unrelated, dir: mainDir},
		{name: "a run in a submodule", path: unrelated, dir: submodule},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := MayLieInMainCheckout(testCase.path, testCase.dir)
			if err != nil || got != testCase.want {
				t.Errorf("MayLieInMainCheckout = %t, %v, want %t", got, err, testCase.want)
			}
		})
	}
}

// TestMayLieInMainCheckoutOfASubmodule has a main checkout whose own .git is a
// file: the worktree names the repository, and the repository lists nothing.
func TestMayLieInMainCheckoutOfASubmodule(t *testing.T) {
	root := canonicalTempDir(t)
	submodule, worktree := filepath.Join(root, "submodule"), filepath.Join(root, "worktree")
	repository := filepath.Join(root, ".git", "modules", "submodule")
	writeFile(t, filepath.Join(repository, "config"), "[core]\n\tbare = false\n")
	writeFile(t, filepath.Join(submodule, ".git"), "gitdir: ../.git/modules/submodule\n")
	writeFile(
		t,
		filepath.Join(worktree, ".git"),
		"gitdir: "+filepath.Join(repository, "worktrees", "feature")+"\n",
	)
	if got, err := MayLieInMainCheckout(submodule, worktree); err != nil || !got {
		t.Errorf("MayLieInMainCheckout = %t, %v, want true", got, err)
	}
}
