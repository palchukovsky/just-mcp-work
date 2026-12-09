// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/mcpserver"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
)

func TestServeKeepsWorkingTreesClean(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, linked := filepath.Join(base, "main"), filepath.Join(base, "linked")
	if err = os.Mkdir(main, 0o750); err != nil {
		t.Fatal(err)
	}
	testGit(t, main, "init", "--quiet")
	testGit(t, main, "commit", "--quiet", "--allow-empty", "--message", "Start")

	status := serveRefusal(t, main)
	if status.Code != mcpserver.PolicyNotFound {
		t.Fatalf("serve without a policy = %+v, want a refusal", status)
	}
	if left := testGit(t, main, "status", "--porcelain"); left != "" {
		t.Fatalf("a refused serve left files in the tree: %s", left)
	}

	writeStartupPolicy(t, main)
	document, err := os.ReadFile(policy.Path(main))
	if err != nil {
		t.Fatal(err)
	}
	enabled := strings.Replace(string(document), `"shell":"disabled"`, `"shell":"enabled"`, 1)
	// #nosec G703 -- the policy is inside this test's temporary directory.
	if err = os.WriteFile(policy.Path(main), []byte(enabled), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, main, "add", "--all")
	testGit(t, main, "commit", "--quiet", "--message", "Add policy")
	testGit(t, main, "worktree", "add", "--quiet", linked)

	ctx, session, finish := startServeMCPInDir(t, "", "", linked)
	result, callErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "run_shell_command",
		Arguments: map[string]any{
			"command":    "git rev-parse --show-toplevel && git status --porcelain",
			"tail_bytes": 4096,
		},
	})
	diagnostics, finishErr := finish()
	if callErr != nil || finishErr != nil {
		t.Fatalf("shell run = %v, %v: %s", callErr, finishErr, diagnostics)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		Status string `json:"status"`
		Stdout string `json:"stdout_tail"`
	}
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	wantRoot := filepath.ToSlash(linked)
	if receipt.Status != "ok" || strings.TrimSpace(receipt.Stdout) != wantRoot {
		t.Fatalf("git status inside a run = %s, want %s and no changes", data, wantRoot)
	}
	for _, tree := range []string{main, linked} {
		if left := testGit(t, tree, "status", "--porcelain", "--ignored"); left != "" {
			t.Errorf("serve left files in %s: %s", tree, left)
		}
	}
}

func testGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	//nolint:gosec // The arguments are this file's literals and temporary paths.
	command := exec.CommandContext(
		t.Context(),
		"git",
		append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@invalid"}, args...)...,
	)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

// TestServeFromAWorktreeListsTheWholeWorkspace starts sessions the way a
// user-level client entry does: without --root, in a linked worktree of one of
// the workspace's repositories.
func TestServeFromAWorktreeListsTheWholeWorkspace(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeStartupPolicy(t, base)
	linked := filepath.Join(base, "a", ".wt", "feature")
	for _, name := range []string{"a", "b"} {
		repository := filepath.Join(base, name)
		if err := os.Mkdir(repository, 0o750); err != nil {
			t.Fatal(err)
		}
		module := []byte("module example.invalid/" + name + "\n\ngo 1.24\n")
		if err := os.WriteFile(filepath.Join(repository, "go.mod"), module, 0o600); err != nil {
			t.Fatal(err)
		}
		testGit(t, repository, "init", "--quiet")
		testGit(t, repository, "add", "--all")
		testGit(t, repository, "commit", "--quiet", "--message", "Start")
	}
	testGit(t, filepath.Join(base, "a"), "worktree", "add", "--quiet", linked)

	own := listedProjects(t, "", linked, ".")
	if own.Root != linked || own.RestOfWorkspace != base ||
		!slices.Equal(own.paths(), []string{"."}) {
		t.Fatalf("own projects = %+v, want . under %s and the rest in %s", own, linked, base)
	}
	rest := listedProjects(t, "", linked, own.RestOfWorkspace)
	want := []string{filepath.Join(base, "a"), filepath.Join(base, "b")}
	if !slices.Equal(rest.paths(), want) {
		t.Errorf("projects of the rest = %q, want %q", rest.paths(), want)
	}
	pinned := listedProjects(t, linked, linked, ".")
	if pinned.Root != linked || pinned.RestOfWorkspace != "" {
		t.Errorf("a server with --root = %+v, want nothing beyond %s", pinned, linked)
	}
}

// TestServeIgnoresTheGitEntryBesideThePolicy starts a session in a sound
// repository below a policy directory whose own .git no worktree check accepts.
func TestServeIgnoresTheGitEntryBesideThePolicy(t *testing.T) {
	for _, testCase := range []struct {
		spoil func(marker string) error
		name  string
	}{
		{
			name: "symlink",
			spoil: func(marker string) error {
				target := filepath.Join(filepath.Dir(marker), "metadata")
				return errors.Join(os.Mkdir(target, 0o750), os.Symlink(target, marker))
			},
		},
		{
			name:  "damaged file",
			spoil: func(marker string) error { return os.WriteFile(marker, []byte("damaged\n"), 0o600) },
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			writeStartupPolicy(t, base)
			if err := testCase.spoil(filepath.Join(base, ".git")); err != nil {
				t.Skipf("the entry cannot be made here: %v", err)
			}
			repository := filepath.Join(base, "repo")
			if err := os.Mkdir(repository, 0o750); err != nil {
				t.Fatal(err)
			}
			module := []byte("module example.invalid/repo\n\ngo 1.24\n")
			if err := os.WriteFile(filepath.Join(repository, "go.mod"), module, 0o600); err != nil {
				t.Fatal(err)
			}
			testGit(t, repository, "init", "--quiet")

			own := listedProjects(t, "", repository, ".")
			if own.Root != repository || own.RestOfWorkspace != base ||
				!slices.Equal(own.paths(), []string{"."}) {
				t.Errorf("own projects = %+v, want . under %s and the rest in %s", own, repository, base)
			}
		})
	}
}

// TestServeRecordsItsRetention starts servers that record no run: the servers of
// other trees clean what a start leaves by the retention it was given.
func TestServeRecordsItsRetention(t *testing.T) {
	t.Setenv("JMW_TEST_SERVE_EXTRA_ARGS", `["--retention","720h"]`)
	for _, testCase := range []struct {
		name string
		init func(t *testing.T, root string)
		want mcpserver.RefusalCode
	}{
		{name: "started", init: writeStartupPolicy},
		{
			name: "refused",
			init: func(*testing.T, string) {},
			want: mcpserver.PolicyNotFound,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			testCase.init(t, root)
			if testCase.want == "" {
				listedProjects(t, root, "", ".")
			} else if status := serveRefusal(t, root); status.Code != testCase.want {
				t.Fatalf("startup code = %s, want %s", status.Code, testCase.want)
			}
			record := filepath.Join(filepath.Dir(startupFailurePath(t, root)), "retention")
			if got, err := os.ReadFile(record); err != nil || string(got) != "720h0m0s\n" {
				t.Errorf("recorded retention = %q, %v, want 720h0m0s", got, err)
			}
		})
	}
}

type projectListing struct {
	Root            string `json:"root"`
	RestOfWorkspace string `json:"rest_of_workspace"`
	Projects        []struct {
		RelPath string `json:"rel_path"`
	} `json:"projects"`
}

func (l projectListing) paths() []string {
	paths := make([]string, 0, len(l.Projects))
	for _, project := range l.Projects {
		paths = append(paths, filepath.FromSlash(project.RelPath))
	}
	return paths
}

func listedProjects(t *testing.T, root, dir, path string) projectListing {
	t.Helper()
	ctx, session, finish := startServeMCPInDir(t, root, "", dir)
	result, callErr := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "list_projects",
		Arguments: map[string]any{"path": path},
	})
	diagnostics, finishErr := finish()
	if callErr != nil || finishErr != nil || result.IsError {
		t.Fatalf("list_projects at %s = %+v, %v, %v: %s", path, result, callErr, finishErr, diagnostics)
	}
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var listing projectListing
	if err := json.Unmarshal(data, &listing); err != nil {
		t.Fatal(err)
	}
	return listing
}
