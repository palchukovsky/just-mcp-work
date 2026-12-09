// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/mcpserver"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/version"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

func writeStartupPolicy(t *testing.T, root string) {
	t.Helper()
	const document = `{"version":1,"runners":[` +
		`{"name":"just","mode":"disabled"},{"name":"agent","mode":"disabled"},` +
		`{"name":"cmake","mode":"disabled"},{"name":"docker","mode":"disabled"},` +
		`{"name":"go","mode":"safe"},{"name":"make","mode":"disabled"}],"shell":"disabled"}`
	if err := os.WriteFile(policy.Path(root), []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorExitAndReport(t *testing.T) {
	for _, layout := range []string{"good", "no-policy", "no-shell", "external-worktree"} {
		t.Run(layout, func(t *testing.T) {
			root := t.TempDir()
			wantCode := "policy_not_found"
			wantExit := 1
			switch layout {
			case "good":
				writeStartupPolicy(t, root)
				wantCode, wantExit = "", 0
			case "no-shell":
				if err := os.WriteFile(
					policy.Path(root),
					[]byte(`{"version":1,"runners":[]}`),
					0o600,
				); err != nil {
					t.Fatal(err)
				}
				wantCode = "policy_shell_missing"
			case "external-worktree":
				_, root = externalWorktreeWithoutPolicy(t)
			}
			output, stderr, exit := runDoctorProcess(t, []string{"--dir", root})
			if exit != wantExit {
				t.Fatalf("doctor exit = %d, want %d: %s\n%s", exit, wantExit, output, stderr)
			}
			if wantCode == "" {
				if !strings.Contains(output, "Verdict: pre-start checks passed\n") ||
					!strings.Contains(output, "Not checked: run store creation, MCP server construction") {
					t.Fatalf("doctor success omitted checked boundary: %s", output)
				}
			} else {
				assertDoctorRefusalHeader(t, output)
				if !strings.Contains(output, "Reason ("+wantCode+"):") ||
					!strings.HasSuffix(output, "Verdict: refused\n") {
					t.Fatalf("doctor refusal omitted reason or verdict: %s", output)
				}
				trace, err := agentinit.ResolveScope(root)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(output, mcpserver.ScopeDescription(root, trace)) {
					t.Fatalf("doctor omitted scope trace: %s", output)
				}
			}
			assertDoctorNamesStateOnly(t, root, output)
		})
	}
}

// assertDoctorNamesStateOnly requires the state directory of root to be named
// and nothing to be created there or in root.
func assertDoctorNamesStateOnly(t *testing.T, root, output string) {
	t.Helper()
	stateDir := filepath.Dir(startupFailurePath(t, root))
	if !strings.Contains(output, "\nState directory: "+stateDir+"\n") {
		t.Fatalf("doctor omitted the state directory %s: %s", stateDir, output)
	}
	for _, path := range []string{stateDir, filepath.Join(root, ".just-mcp-work")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("doctor created runtime state %s: %v", path, err)
		}
	}
}

func runDoctorProcess(t *testing.T, args []string) (string, string, int) {
	t.Helper()
	data, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	//nolint:gosec // The test intentionally reexecutes the current test binary.
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServeMCPHelperProcess$")
	command.Env = append(
		os.Environ(),
		"JMW_TEST_HELPER_PROCESS=main-doctor",
		"JMW_TEST_DOCTOR_ARGS="+string(data),
		"JMW_ROOT="+filepath.Join(t.TempDir(), "ignored-root"),
	)
	var output, diagnostics strings.Builder
	command.Stdout, command.Stderr = &output, &diagnostics
	err = command.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return output.String(), diagnostics.String(), exitErr.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return output.String(), diagnostics.String(), 0
}

func TestDoctorModelsImplicitWorktreeRoot(t *testing.T) {
	_, linked := externalWorktreeWithoutPolicy(t)
	writeStartupPolicy(t, linked)
	nested := filepath.Join(linked, "app")
	if err := os.Mkdir(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if err := doctorWithIO([]string{"--dir", nested}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), fmt.Sprintf("Served root: %q\n", linked)) {
		t.Fatalf("doctor did not anchor implicit root to linked worktree: %s", output.String())
	}
}

func TestDoctorUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"--bogus"}, {"positional"}, {"--root", "somewhere"}} {
		var output strings.Builder
		if err := doctorWithIO(args, &output, io.Discard); err == nil {
			t.Fatalf("doctor accepted usage error %q", args)
		}
		if output.Len() != 0 {
			t.Fatalf("doctor usage error entered preparation: %s", output.String())
		}
	}
}

func TestDoctorStopsBeforeRuntimeConstruction(t *testing.T) {
	root := t.TempDir()
	writeStartupPolicy(t, root)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	state, refusal := prepareStartup(
		serveOptions{Root: root},
		logger,
		true,
		func(
			*workspace.Registry,
			*runner.Registry,
			*runstore.Store,
			mcpserver.Config,
		) (*mcpserver.Server, error) {
			t.Fatal("doctor constructed a server")
			return nil, errors.New("unexpected server construction")
		},
	)
	if refusal != nil || state.store != nil || state.server != nil {
		t.Fatalf("doctor preparation = %+v, %v", state, refusal)
	}

}

func TestPolicyNotFoundFixMatchesInitDestination(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("linked=%t", linked), func(t *testing.T) {
			root := t.TempDir()
			if linked {
				_, root = externalWorktreeWithoutPolicy(t)
			}
			trace, err := agentinit.ResolveScope(root)
			if err != nil {
				t.Fatal(err)
			}
			target := root
			if trace.MainCheckoutRoot != "" {
				target = trace.MainCheckoutRoot
			}
			destination, err := agentinit.ResolveInitScope(target, false)
			if err != nil || destination != target {
				t.Fatalf("init fix destination = %q, %v, want %q", destination, err, target)
			}
			refusal := mcpserver.NewRefusal(mcpserver.PolicyNotFound, root, trace, errors.New("missing"))
			if refusal.Status().Fix != "just-mcp-work init --dir "+expectedFixPath(destination) {
				t.Fatalf("refusal fix disagrees with init: %+v", refusal.Status())
			}
		})
	}
}

func TestPolicyUnreadableFixRewritesMalformedPolicy(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(policy.Path(root), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	recorded, err := readRecordedPolicy(root)
	if err != nil || recorded.parseErr == nil {
		t.Fatalf("init did not retain a recoverable parse error: %+v, %v", recorded, err)
	}
	status := serveRefusal(t, root)
	if status.Code != mcpserver.PolicyUnreadable ||
		status.Fix != "just-mcp-work init --dir "+expectedFixPath(root) {
		t.Fatalf("malformed policy fix = %+v", status)
	}
	if err := initWithBetaTest(
		false,
		initArgsWithRunnerModes(root),
		strings.NewReader(""),
		io.Discard,
		io.Discard,
	); err != nil {
		t.Fatalf("init could not rewrite the malformed policy: %v", err)
	}
	if loaded, err := policy.Load(root); err != nil || !loaded.Found {
		t.Fatalf("rewritten policy = %+v, %v", loaded, err)
	}
}

func TestDoctorImplicitRefusalUsesAbsoluteRoot(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	output, stderr, exit := runDoctorProcess(t, nil)
	wantFix := "just-mcp-work init --dir " + expectedFixPath(root)
	if exit != 1 || !strings.Contains(output, fmt.Sprintf("Served root: %q\n", root)) ||
		!strings.Contains(output, "Fix: "+wantFix+"\n") {
		t.Fatalf("implicit doctor exit = %d, output = %s, stderr = %s", exit, output, stderr)
	}
}

func assertDoctorRefusalHeader(t *testing.T, output string) {
	t.Helper()
	wantHeader := "just-mcp-work " + version.Current().Display() +
		" pre-start checks refused.\n"
	if !strings.HasPrefix(output, wantHeader) ||
		strings.Contains(output, "runs in refusal mode") ||
		strings.Contains(output, "restart the MCP session") {
		t.Fatalf("doctor reported an MCP session: %s", output)
	}
}

func TestStartupRefusalBeforeResolutionUsesAbsoluteRoot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	if writeErr := os.WriteFile(".git", []byte("malformed"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	state, refusal := prepareStartup(serveOptions{Root: "."}, logger, true, newServeServer)
	if refusal == nil || refusal.Status().Code != mcpserver.ScopeSearchFailed ||
		state.root != root || refusal.Status().ServedRoot != root {
		t.Fatalf("early refusal = %+v, %v, want absolute root %q", state, refusal, root)
	}
}
