// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
