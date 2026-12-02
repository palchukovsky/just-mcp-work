// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package agentinit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/policy"
)

func scopeWorktree(t *testing.T, inside bool) (string, string, string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(base, "repo")
	linked := filepath.Join(base, "linked")
	if inside {
		linked = filepath.Join(main, ".wt", "linked")
	}
	writeAgentInitWorktreeMarkers(t, main, linked, "linked")
	return base, main, linked
}

func TestResolveScopeSearchesMainCheckoutLeg(t *testing.T) {
	for _, inside := range []bool{false, true} {
		for _, workspacePolicy := range []bool{false, true} {
			t.Run(fmt.Sprintf("inside=%t/workspace=%t", inside, workspacePolicy), func(t *testing.T) {
				base, main, linked := scopeWorktree(t, inside)
				start := filepath.Join(linked, "nested")
				if err := os.Mkdir(start, 0o750); err != nil {
					t.Fatal(err)
				}
				want := main
				if workspacePolicy {
					want = base
				}
				writeTestFile(t, policy.Path(want), []byte("{}"))
				trace, err := ResolveScope(start)
				if err != nil {
					t.Fatal(err)
				}
				if trace.PolicyDir != want || !trace.FromMainCheckout {
					t.Fatalf(
						"leg 2 policy = %q, from main = %t, want %q, true",
						trace.PolicyDir,
						trace.FromMainCheckout,
						want,
					)
				}
				inspected := []string{start, linked, main}
				if workspacePolicy {
					inspected = append(inspected, base)
				}
				if trace.StartDir != start || trace.WorktreeRoot != linked ||
					trace.MainCheckoutRoot != main || trace.MainCheckoutReason != "" ||
					!slices.Equal(trace.InspectedDirs, inspected) {
					t.Fatalf("trace = %+v, want inspected %q", trace, inspected)
				}
			})
		}
	}
}

func TestResolveScopeIgnoresMCPConfigs(t *testing.T) {
	base, main, linked := scopeWorktree(t, false)
	start := filepath.Join(linked, "nested")
	writeTestFile(t, filepath.Join(start, ".mcp.json"), []byte("{}"))
	writeTestFile(t, filepath.Join(linked, ".mcp.json"), []byte("{}"))
	writeTestFile(t, filepath.Join(main, ".mcp.json"), []byte("{}"))
	writeTestFile(t, filepath.Join(base, ".mcp.json"), []byte("{}"))
	writeTestFile(t, policy.Path(base), []byte("{}"))
	for _, dir := range []string{start, main} {
		trace, err := ResolveScope(dir)
		if err != nil || trace.PolicyDir != base {
			t.Fatalf("MCP configs changed policy scope: %+v, %v, want %q", trace, err, base)
		}
	}
}

func TestResolveScopeStopsAtNearestPolicyWithoutReadingGitConfig(t *testing.T) {
	_, main, linked := scopeWorktree(t, false)
	start := filepath.Join(linked, "nested")
	writeTestFile(t, policy.Path(start), []byte("{}"))
	writeTestFile(t, policy.Path(linked), []byte("{}"))
	if err := os.Remove(filepath.Join(main, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	trace, err := ResolveScope(start)
	if err != nil || trace.PolicyDir != start || trace.FromMainCheckout ||
		!slices.Equal(trace.InspectedDirs, []string{start}) {
		t.Fatalf("nearest policy trace = %+v, %v", trace, err)
	}
	trace, err = ResolveScope(linked)
	if err != nil || trace.PolicyDir != linked || trace.MainCheckoutRoot != "" {
		t.Fatalf("local worktree policy required git config: %+v, %v", trace, err)
	}
}

func TestResolveScopeMissingPolicyTracesBothLegsToRoot(t *testing.T) {
	_, main, linked := scopeWorktree(t, false)
	start := filepath.Join(linked, "nested")
	if err := os.Mkdir(start, 0o750); err != nil {
		t.Fatal(err)
	}
	want := []string{start, linked}
	for current := main; ; current = filepath.Dir(current) {
		want = append(want, current)
		if filepath.Dir(current) == current {
			break
		}
	}
	trace, err := ResolveScope(start)
	if err != nil || trace.PolicyDir != "" || trace.FromMainCheckout ||
		!slices.Equal(trace.InspectedDirs, want) {
		t.Fatalf("missing policy trace = %+v, %v, want inspected %q", trace, err, want)
	}
}

func TestResolveScopeRejectsNonRegularMarkersOnEitherLeg(t *testing.T) {
	for _, location := range []string{"start", "linked", "main"} {
		for _, kind := range []string{"directory", "symlink"} {
			t.Run(location+"/"+kind, func(t *testing.T) {
				if kind == "symlink" && runtime.GOOS == "windows" {
					t.Skip("creating symlinks requires privileges on Windows")
				}
				base, main, linked := scopeWorktree(t, false)
				start := filepath.Join(linked, "nested")
				if err := os.Mkdir(start, 0o750); err != nil {
					t.Fatal(err)
				}
				dir := map[string]string{"start": start, "linked": linked, "main": main}[location]
				marker := policy.Path(dir)
				writeTestFile(t, policy.Path(base), []byte("{}"))
				var err error
				if kind == "symlink" {
					err = os.Symlink(policy.Path(base), marker)
				} else {
					err = os.Mkdir(marker, 0o750)
				}
				if err != nil {
					t.Fatal(err)
				}
				trace, err := ResolveScope(start)
				if err == nil || !strings.Contains(err.Error(), marker) ||
					!strings.Contains(err.Error(), "not a regular file") {
					t.Fatalf("non-regular marker %s was not refused: %+v, %v", marker, trace, err)
				}
				if trace.PolicyDir != "" || trace.InspectedDirs[len(trace.InspectedDirs)-1] != dir {
					t.Fatalf("search continued past broken marker: %+v", trace)
				}
			})
		}
	}
}

func TestResolveScopeRejectsMalformedGitAndUnsafeMainCheckout(t *testing.T) {
	for _, kind := range []string{
		"marker",
		"back-reference",
		"missing",
		"symlink",
		"ancestor-symlink",
	} {
		t.Run(kind, func(t *testing.T) {
			if strings.Contains(kind, "symlink") && runtime.GOOS == "windows" {
				t.Skip("creating symlinks requires privileges on Windows")
			}
			base, main, linked := scopeWorktree(t, false)
			writeTestFile(t, policy.Path(base), []byte("{}"))
			switch kind {
			case "marker":
				writeTestFile(t, filepath.Join(linked, ".git"), []byte("malformed"))
			case "back-reference":
				writeTestFile(
					t,
					filepath.Join(main, ".git", "worktrees", "linked", "gitdir"),
					[]byte(filepath.Join(base, ".git")),
				)
			default:
				destination := filepath.Join(base, "missing")
				if kind == "symlink" || kind == "ancestor-symlink" {
					destination = filepath.Join(base, "alias")
					if err := os.Symlink(main, destination); err != nil {
						t.Fatal(err)
					}
					if kind == "ancestor-symlink" {
						writeTestFile(t, filepath.Join(main, "child", "file"), nil)
						destination = filepath.Join(destination, "child")
					}
				}
				writeTestFile(
					t,
					filepath.Join(main, ".git", "config"),
					[]byte("[core]\n bare = false\n worktree = "+filepath.ToSlash(destination)+"\n"),
				)
			}
			if trace, err := ResolveScope(linked); err == nil {
				t.Fatalf("unsafe %s accepted: %+v", kind, trace)
			}
		})
	}
}

func TestBareWorktreeScopeRequiresExplicitCreation(t *testing.T) {
	_, main, linked := scopeWorktree(t, false)
	writeTestFile(t, filepath.Join(main, ".git", "config"), []byte("[core]\n bare = true\n"))
	writeTestFile(t, policy.Path(main), []byte("{}"))
	trace, err := ResolveScope(linked)
	if err != nil || trace.PolicyDir != "" || trace.MainCheckoutRoot != "" ||
		trace.MainCheckoutReason != "bare repository: no main checkout" ||
		!slices.Equal(trace.InspectedDirs, []string{linked}) {
		t.Fatalf("bare trace = %+v, %v", trace, err)
	}
	options := instructionTargetTestOptions(t, linked, InstructionsTargetWorkspace, []string{"codex"})
	if _, applyErr := Apply(options); applyErr == nil ||
		!strings.Contains(applyErr.Error(), "--new-scope") {
		t.Fatalf("bare init = %v, want --new-scope refusal", applyErr)
	}
	options.NewScope = true
	result, err := Apply(options)
	if err != nil || result.Scope != linked {
		t.Fatalf("explicit bare init = %+v, %v", result, err)
	}
	if _, err := os.Stat(policy.Path(linked)); err != nil {
		t.Fatal(err)
	}
}

func TestInitWorktreePolicyDestinationAndDryRun(t *testing.T) {
	for _, newScope := range []bool{false, true} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("new=%t/dry=%t", newScope, dryRun), func(t *testing.T) {
				_, main, linked := scopeWorktree(t, false)
				nested := filepath.Join(linked, "nested")
				if err := os.Mkdir(nested, 0o750); err != nil {
					t.Fatal(err)
				}
				options := instructionTargetTestOptions(
					t,
					nested,
					InstructionsTargetWorkspace,
					[]string{"codex"},
				)
				options.NewScope = newScope
				options.DryRun = dryRun
				want := main
				if newScope {
					want = linked
				}
				resolved, err := ResolveInitScope(nested, newScope)
				if err != nil || resolved != want {
					t.Fatalf("init destination = %q, %v, want %q", resolved, err, want)
				}
				result, err := Apply(options)
				if err != nil || result.Scope != want || !result.ScopeAboveDir ||
					!containsPath(result.OutsideDir, policy.Path(want)) {
					t.Fatalf("init result = %+v, %v, want scope %q", result, err, want)
				}
				_, statErr := os.Stat(policy.Path(want))
				if dryRun && !os.IsNotExist(statErr) || !dryRun && statErr != nil {
					t.Fatalf("dry-run=%t policy stat = %v", dryRun, statErr)
				}
			})
		}
	}
}

func TestInitNewScopeNamesShadowedPolicyAndDeletesMCPOnlyFile(t *testing.T) {
	_, main, linked := scopeWorktree(t, false)
	options := instructionTargetTestOptions(t, main, InstructionsTargetWorkspace, []string{"codex"})
	options.WriteMCPConfig = true
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	options.Dir = linked
	options.NewScope = true
	result, err := Apply(options)
	if err != nil || result.Scope != linked || len(result.Notes) != 1 ||
		!strings.Contains(result.Notes[0], policy.Path(main)) {
		t.Fatalf("new-scope shadow report = %+v, %v", result, err)
	}
	options.NewScope = false
	options.WriteMCPConfig = false
	result, err = Apply(options)
	if err != nil || result.Scope != linked || len(result.Notes) != 0 {
		t.Fatalf("local cleanup result = %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(linked, ".mcp.json")); !os.IsNotExist(err) {
		t.Fatalf("JMW-only MCP file was preserved: %v", err)
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
}
