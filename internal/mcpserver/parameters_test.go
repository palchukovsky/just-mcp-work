// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

// TestUnknownParameterErrorNamesTheRightOne calls the tools the way a client
// does: a wrong name never reaches a handler, so only the wire shows the error.
func TestUnknownParameterErrorNamesTheRightOne(t *testing.T) {
	server := newCatalogTestServer(t)
	for name, test := range map[string]struct {
		arguments map[string]any
		tool      string
		want      string
	}{
		"list_tasks name_filter": {
			tool:      "list_tasks",
			arguments: map[string]any{"project_path": ".", "name_filter": "build"},
			want: `unknown parameter "name_filter", did you mean "names"?; list_tasks takes ` +
				"project_path, runner, names, name_prefix, query, visibility, detail, " +
				"include_stats, include_metadata, limit, cursor",
		},
		"run_task task": {
			tool:      "run_task",
			arguments: map[string]any{"project_path": ".", "task": "catalog:build"},
			want: `unknown parameter "task", did you mean "task_id"?; run_task takes ` +
				"project_path, task_id, arguments, env, write_scope, task_timeout_ms, " +
				"max_wait_ms, tail_bytes",
		},
		"run_task timeout_ms": {
			tool: "run_task",
			arguments: map[string]any{
				"project_path": ".",
				"task_id":      "catalog:build",
				"timeout_ms":   1000,
			},
			want: `unknown parameter "timeout_ms", did you mean "task_timeout_ms" or "max_wait_ms"?; ` +
				"run_task takes project_path, task_id, arguments, env, write_scope, task_timeout_ms, " +
				"max_wait_ms, tail_bytes",
		},
		"hint only for a parameter the tool has": {
			tool: "start_task",
			arguments: map[string]any{
				"project_path": ".",
				"task_id":      "catalog:build",
				"timeout_ms":   1000,
			},
			want: `unknown parameter "timeout_ms", did you mean "task_timeout_ms"?; start_task takes ` +
				"task_timeout_ms, env, project_path, task_id, arguments, write_scope",
		},
		"start_shell_command argv": {
			tool:      "start_shell_command",
			arguments: map[string]any{"block_id": "1", "argv": []string{"true"}},
			want: `unknown parameter "argv", did you mean "arguments"?; start_shell_command takes ` +
				"task_timeout_ms, command, block_id, arguments, working_directory, write_scope",
		},
		"several unknown names": {
			tool:      "get_run",
			arguments: map[string]any{"run": "1", "id": "2"},
			want:      `unknown parameter "id"; unknown parameter "run"; get_run takes run_id`,
		},
		"tool without parameters": {
			tool:      "version_status",
			arguments: map[string]any{"verbose": true},
			want:      `unknown parameter "verbose"; version_status takes no parameters`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := toolCallError(t, server, test.tool, test.arguments); got != test.want {
				t.Errorf("error = %q, want %q", got, test.want)
			}
		})
	}
	_, runs, err := server.listRuns(t.Context(), nil, listRunsInput{})
	if err != nil || len(runs.Runs) != 0 {
		t.Errorf("runs after refused calls = %#v, %v, want none", runs.Runs, err)
	}
}

// TestParameterHintsNameRealParameters keeps the recorded names equal to the
// advertised schemas and every hint pointing at a parameter some tool has.
func TestParameterHintsNameRealParameters(t *testing.T) {
	advertised := make(map[string]struct{})
	server := newCatalogTestServer(t)
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		schema, ok := tool.InputSchema.(map[string]any)
		if !ok {
			t.Fatalf("%s input schema is %T", tool.Name, tool.InputSchema)
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok && len(schema) != 2 {
			t.Fatalf("%s input schema has no properties: %#v", tool.Name, schema)
		}
		got := toolCallError(t, server, tool.Name, map[string]any{"no_such_parameter": 1})
		_, accepted, _ := strings.Cut(got, "; "+tool.Name+" takes ")
		if len(properties) == 0 {
			if accepted != "no parameters" {
				t.Errorf("%s error = %q, want no parameters", tool.Name, got)
			}
			continue
		}
		names := strings.Split(accepted, ", ")
		if len(names) != len(properties) {
			t.Errorf("%s error names %d parameters, schema has %d", tool.Name, len(names), len(properties))
		}
		for _, name := range names {
			if _, found := properties[name]; !found {
				t.Errorf("%s error names %q, which is not in the schema", tool.Name, name)
			}
			advertised[name] = struct{}{}
		}
	}
	for wrong, hints := range parameterHints() {
		for _, hint := range hints {
			if _, found := advertised[hint]; !found {
				t.Errorf("hint %q for %q is not a parameter of any tool", hint, wrong)
			}
		}
	}
}

func TestBareTaskIDErrorNamesTheFullOne(t *testing.T) {
	server := newCatalogTestServer(t)
	_, refused, err := server.startTask(
		t.Context(),
		nil,
		startTaskInput{ProjectPath: ".", TaskID: "build"},
	)
	if err != nil {
		t.Fatal(err)
	}
	const want = `task_id "build" must be namespaced as <runner>:<task>; did you mean "catalog:build"?`
	if refused.Status != runstore.StatusSpawnError || refused.Message != want {
		t.Fatalf("bare task ID receipt = %#v, want %q", refused, want)
	}

	_, unknown, err := server.startTask(
		t.Context(),
		nil,
		startTaskInput{ProjectPath: ".", TaskID: "absent"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if unknown.Message != `task_id "absent" must be namespaced as <runner>:<task>` {
		t.Fatalf("unknown bare task ID receipt = %#v", unknown)
	}

	_, started, err := server.startTask(
		t.Context(),
		nil,
		startTaskInput{ProjectPath: ".", TaskID: "catalog:build"},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("full task ID receipt = %#v, %v", started, err)
	}
	if _, _, err = server.waitRun(t.Context(), nil, waitRunInput{RunID: started.RunID}); err != nil {
		t.Fatal(err)
	}
}

func TestStartShellCommandNamesBothConflictingParameters(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	result, receipt, err := server.startShellCommand(
		t.Context(),
		nil,
		startShellCommandInput{BlockID: "block", WorkingDirectory: "."},
	)
	if err != nil || result == nil || !result.IsError || receipt.Error == nil {
		t.Fatalf("start_shell_command = %#v, %#v, %v", result, receipt, err)
	}
	if want := "working_directory must not be combined with block_id; " +
		"the block already carries its working directory"; receipt.Error.Message != want {
		t.Errorf("error = %q, want %q", receipt.Error.Message, want)
	}
}

// TestUnavailableRunnerNameIsRefusedAlike sends a runner name no tool can use to
// every tool that takes one: a typo and a runner the operator disabled must not
// look like an empty project, nor like each other.
func TestUnavailableRunnerNameIsRefusedAlike(t *testing.T) {
	server := newDisabledRunnerTestServer(t)
	for runnerName, want := range map[string]string{
		"gooo": `unknown runner "gooo"`,
		"fake": `runner "fake" is disabled by the workspace policy`,
	} {
		t.Run(runnerName, func(t *testing.T) {
			for tool, arguments := range map[string]map[string]any{
				"list_tasks":    {"project_path": ".", "runner": runnerName},
				"list_projects": {"runners": []string{runnerName}},
			} {
				if got := toolCallError(t, server, tool, arguments); got != want {
					t.Errorf("%s error = %q, want %q", tool, got, want)
				}
			}
			_, refused, err := server.startTask(
				t.Context(),
				nil,
				startTaskInput{ProjectPath: ".", TaskID: runnerName + ":echo"},
			)
			if err != nil || refused.Message != want {
				t.Errorf("start_task receipt = %#v, %v, want %q", refused, err, want)
			}
		})
	}
	_, listed, err := server.listTasks(
		t.Context(),
		nil,
		listTasksInput{ProjectPath: ".", Runner: "catalog"},
	)
	if err != nil || listed.Error != nil || len(listed.Tasks) == 0 {
		t.Errorf("list_tasks of the enabled runner = %#v, %v", listed, err)
	}
}

func newDisabledRunnerTestServer(t *testing.T) *Server {
	t.Helper()
	enabled := newCatalogTestServer(t)
	root := enabled.workspace.Root()
	runners, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "fake", Mode: runner.ModeDisabled}},
		testRegistration(catalogRunner{}),
		testRegistration(handlerRunner{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	workspaceRegistry, err := workspace.NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := runstore.NewForWorktree(t.TempDir(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(workspaceRegistry, runners, store, Config{
		Shell:     policy.ShellEnabled,
		Timeout:   5 * time.Second,
		Retention: time.Hour,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

// toolCallError returns the text of the tool error a client gets for a call.
func toolCallError(t *testing.T, server *Server, tool string, arguments map[string]any) string {
	t.Helper()
	text := ""
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		result, err := session.CallTool(
			context.Background(),
			&mcp.CallToolParams{Name: tool, Arguments: arguments},
		)
		if err != nil {
			t.Fatal(err)
		}
		if !result.IsError || len(result.Content) != 1 {
			t.Fatalf("%s result = %#v, want one error text", tool, result)
		}
		content, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("%s error content is %T", tool, result.Content[0])
		}
		text = content.Text
	})
	return text
}
