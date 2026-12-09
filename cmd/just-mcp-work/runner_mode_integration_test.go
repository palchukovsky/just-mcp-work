// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/mcpserver"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

func TestInitRunnerModesRoundTripThroughWorkspacePolicy(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(root, "go.mod"),
		[]byte("module example.com/runner-round-trip\n\ngo 1.25.0\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := initWithBetaTest(
		false,
		[]string{
			"--dir", root,
			"--instructions-target", "workspace",
			"--agents", "codex",
			"--ai", "codex",
			"--shell-permission", "ask",
			"--shell", "enabled",
			"--runner-mode", "just=all",
			"--runner-mode", "agent=safe",
			"--runner-mode", "cmake=all",
			"--runner-mode", "docker=disabled",
			"--runner-mode", "go=all",
			"--runner-mode", "make=all",
			"--exclude-mode", "none",
		},
		strings.NewReader(""),
		io.Discard,
		io.Discard,
	); err != nil {
		t.Fatal(err)
	}

	wantSelections := []runner.Selection{
		{Name: "just", Mode: runner.ModeAll},
		{Name: "agent", Mode: runner.ModeSafe},
		{Name: "cmake", Mode: runner.ModeAll},
		{Name: "docker", Mode: runner.ModeDisabled},
		{Name: "go", Mode: runner.ModeAll},
		{Name: "make", Mode: runner.ModeAll},
	}
	loaded, err := policy.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Found || !slices.Equal(loaded.Selections, wantSelections) {
		t.Fatalf("workspace policy = %+v, want selections %#v", loaded, wantSelections)
	}
	// Only codex is declared, so only the Codex configuration carries --ai.
	configs := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "mcp json",
			args: readJSONManagedServeArgs(
				t,
				filepath.Join(root, ".mcp.json"),
			),
			want: []string{"serve", "--root", root},
		},
		{
			name: "codex toml",
			args: readCodexManagedServeArgs(
				t,
				filepath.Join(root, ".codex", "config.toml"),
			),
			want: []string{"serve", "--root", root, "--ai", "codex"},
		},
	}
	for _, config := range configs {
		t.Run(config.name, func(t *testing.T) {
			if !slices.Equal(config.args, config.want) {
				t.Fatalf("managed serve args = %#v, want %#v", config.args, config.want)
			}
		})
	}
	registry, _, _, err := loadAndResolveWorkspacePolicy(root)
	if err != nil {
		t.Fatalf("resolve workspace runner policy: %v", err)
	}
	if _, found := registry.Get("docker"); found {
		t.Fatal("persisted disabled Docker runner was constructed")
	}
	goRunner, found := registry.Get("go")
	if !found {
		t.Fatal("persisted all-mode Go runner is absent")
	}
	tasks, err := goRunner.ListTasks(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	gotIDs := make([]string, 0, len(tasks))
	for _, task := range tasks {
		gotIDs = append(gotIDs, task.ID)
	}
	wantIDs := []string{
		"go:build",
		"go:test",
		"go:vet",
		"go:mod:download",
		"go:fmt",
		"go:mod:tidy",
		"go:any",
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("persisted all-mode Go tasks = %#v, want %#v", gotIDs, wantIDs)
	}
}

// initWorkspaceBelowScope writes a workspace whose policy marker anchors the scope
// one level above the project init is pointed at, and runs init there. That
// layout separates the directory init writes its state to from the --root a
// hand-written serve invocation is given, which no init-generated configuration
// produces on its own.
func initWorkspaceBelowScope(t *testing.T) (scope string, project string) {
	t.Helper()
	scope, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project = filepath.Join(scope, "project")
	if mkdirErr := os.MkdirAll(project, 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	for path, contents := range map[string]string{
		policy.Path(scope): "{}\n",
		filepath.Join(project, "go.mod"): "module example.com/root-below-scope\n" +
			"\ngo 1.25.0\n",
	} {
		if writeErr := os.WriteFile(path, []byte(contents), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	if initErr := initWithBetaTest(
		false,
		[]string{
			"--dir", project,
			"--instructions-target", "workspace",
			"--agents", "codex",
			"--ai", "codex",
			"--shell-permission", "ask",
			"--shell", "enabled",
			"--runner-mode", "just=all",
			"--runner-mode", "agent=safe",
			"--runner-mode", "cmake=all",
			"--runner-mode", "docker=disabled",
			"--runner-mode", "go=all",
			"--runner-mode", "make=all",
			"--exclude-mode", "none",
		},
		strings.NewReader(""),
		io.Discard,
		io.Discard,
	); initErr != nil {
		t.Fatal(initErr)
	}
	return scope, project
}

// The two tests below exercise resolveWorkspaceState directly, so they pin the
// resolution rather than serve's use of it. The two that follow drive serve and
// are what would fail if the wiring were reverted.
func TestResolveWorkspaceStateFindsPolicyAndManifestInitWroteAboveRoot(t *testing.T) {
	scope, project := initWorkspaceBelowScope(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stateRoot, loaded, surfaces, refusal := resolveWorkspaceState(project, logger)
	if refusal != nil {
		t.Fatal(refusal)
	}
	if stateRoot.PolicyDir != scope {
		t.Fatalf("state root for --root %q = %q, want init scope %q", project, stateRoot.PolicyDir, scope)
	}
	if surfaces.AgentGuidePath == "" {
		t.Fatal("managed manifest at the state root recorded no agent guide")
	}
	if !loaded.Found || loaded.Shell != policy.ShellEnabled {
		t.Fatalf("runner policy %s read as %#v", policy.Path(stateRoot.PolicyDir), loaded)
	}
	// Neither file exists below the scope, and the manifest's absence is silently
	// accepted, so reading them at the served root would restore the defect.
	if _, statErr := os.Stat(policy.Path(project)); !os.IsNotExist(statErr) {
		t.Fatalf("stat %s = %v, want no policy below the scope", policy.Path(project), statErr)
	}
	below, err := agentinit.VerifyManagedSurfaces(project, policy.ShellEnabled)
	if err != nil || below != (agentinit.ManagedSurfaces{}) {
		t.Fatalf("managed surfaces below the scope = %+v, %v, want an empty result", below, err)
	}
}

func TestResolvedStateRootKeepsRunnersEnabledBelowWorkspaceScope(t *testing.T) {
	_, project := initWorkspaceBelowScope(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stateRoot, loaded, _, refusal := resolveWorkspaceState(project, logger)
	if refusal != nil {
		t.Fatal(refusal)
	}
	registry, _, err := resolveWorkspacePolicy(stateRoot.PolicyDir, loaded)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := registry.Get("go"); !found {
		t.Fatal("Go runner enabled by the workspace policy is absent")
	}
	if _, found := registry.Get("docker"); found {
		t.Fatal("Docker runner disabled by the workspace policy was constructed")
	}
	// The policy read must stay a strict read of the one root it is given: an upward
	// search inside it would be an unrequested fallback rather than this fix. No
	// policy lies below the scope, so a strict read refuses it as absent.
	_, _, err = loadWorkspacePolicy(project)
	if err == nil || !strings.Contains(err.Error(), policy.Path(project)+" is absent") {
		t.Fatalf(
			"loadWorkspacePolicy(%q) error = %v, want the absent policy below the scope",
			project,
			err,
		)
	}
}

func TestServeReadsWorkspaceStateAtTheScopeInitWroteIt(t *testing.T) {
	scope, project := initWorkspaceBelowScope(t)

	// Reaching an unparsable policy at the scope proves serve reads its state
	// there. The policy is read before the manifest is verified, so this refusal
	// says nothing about where verification runs; resolveWorkspaceState's own test
	// above pins that.
	if err := os.WriteFile(policy.Path(scope), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := errors.New(serveRefusal(t, project).Detail)
	if err == nil ||
		!strings.Contains(err.Error(), "load runner policy") ||
		!strings.Contains(err.Error(), policy.Path(scope)) ||
		strings.Contains(err.Error(), policy.Path(project)) {
		t.Fatalf("serve error = %v, want the runner policy read at scope %s", err, scope)
	}
}

// TestServerGetsTheRecordedShellPermission runs init, then a start. The answer
// has to reach the server even when init writes no client file that carries it.
func TestServerGetsTheRecordedShellPermission(t *testing.T) {
	for _, testCase := range []struct {
		name string
		want agentinit.ShellPermission
		args []string
	}{
		{
			name: "allow", want: "allow",
			args: []string{"--write-mcp-config", "--shell-permission", "allow"},
		},
		{
			name: "ask", want: "ask",
			args: []string{"--write-mcp-config", "--shell-permission", "ask"},
		},
		{
			name: "allow without a client file", want: "allow",
			args: []string{"--shell-permission", "allow"},
		},
		{name: "no answer", want: ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			args := append(initArgsWithoutQuestions(root), testCase.args...)
			if err := initWithBetaTest(
				false, args, strings.NewReader(""), io.Discard, io.Discard,
			); err != nil {
				t.Fatal(err)
			}
			var got mcpserver.Config
			_, refusal := prepareStartup(
				serveOptions{Root: root, RootExplicit: true, Retention: time.Hour},
				slog.New(slog.NewTextHandler(io.Discard, nil)),
				false,
				func(
					_ *workspace.Registry,
					_ *runner.Registry,
					_ *runstore.Store,
					config mcpserver.Config,
				) (*mcpserver.Server, error) {
					got = config
					return nil, errors.New("stop before the server")
				},
			)
			if refusal == nil || refusal.Status().Code != mcpserver.ServerSetupFailed {
				t.Fatalf("start = %v, want it to reach the server", refusal)
			}
			if got.ShellPermission != testCase.want {
				t.Errorf("server got the shell permission %q, want %q", got.ShellPermission, testCase.want)
			}
		})
	}
}

func TestServeRetiredRunnerModeRefusesBeforeScopeResolution(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := serve([]string{"--root", root, "--runner-mode", "go=all"})
	if err == nil || !strings.Contains(err.Error(), "parse serve flags") ||
		!strings.Contains(err.Error(), "just-mcp-work doctor to find it") {
		t.Fatalf("serve error = %v, want parse-time runner-mode refusal", err)
	}
}

func TestInitCursorNativeConfigStaysAtWorkspaceScope(t *testing.T) {
	for _, target := range []string{"workspace", "project"} {
		t.Run(target, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			project := filepath.Join(root, "project")
			if err = os.Mkdir(project, 0o750); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(policy.Path(root), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append(initArgsWithRunnerModesWithoutAI(project),
				"--agents", "cursor", "--ai", "cursor", "--shell-permission", "ask",
				"--write-mcp-config=true", "--instructions-target", target)
			if err = initWithBetaTest(false, args, strings.NewReader(""),
				io.Discard, io.Discard); err != nil {
				t.Fatal(err)
			}
			want := []string{"serve", "--root", root, "--ai", "cursor"}
			got := readJSONManagedServeArgs(t, filepath.Join(root, ".cursor", "mcp.json"))
			if !slices.Equal(got, want) {
				t.Fatalf("Cursor managed args = %q, want %q", got, want)
			}
			instructionRoot := root
			if target == "project" {
				instructionRoot = project
			}
			path := filepath.Join(instructionRoot, ".cursor", "rules", "just-mcp-work.mdc")
			data, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(data), "\nalwaysApply: true\n") {
				t.Fatalf("Cursor rule = %q, %v", data, err)
			}
			if _, err = os.Stat(filepath.Join(project, ".cursor", "mcp.json")); !os.IsNotExist(err) {
				t.Fatalf("Cursor native config escaped workspace scope: %v", err)
			}
		})
	}
}

func readJSONManagedServeArgs(t *testing.T, path string) []string {
	t.Helper()
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]struct {
			Args []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	return config.MCPServers["just-mcp-work"].Args
}

func readCodexManagedServeArgs(t *testing.T, path string) []string {
	t.Helper()
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]struct {
			Args []string
		} `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(data), &config); err != nil {
		t.Fatal(err)
	}
	return config.MCPServers["just-mcp-work"].Args
}
