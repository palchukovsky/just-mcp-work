// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/executor"
	"github.com/palchukovsky/just-mcp-work/internal/mcptest"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	agentrunner "github.com/palchukovsky/just-mcp-work/internal/runner/agent"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/updatecheck"
	"github.com/palchukovsky/just-mcp-work/internal/version"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
	"github.com/palchukovsky/just-mcp-work/internal/writescope"
)

func TestIsClientCloseError(t *testing.T) {
	closingError := fmt.Errorf(
		"%w: EOF",
		&jsonrpc.Error{
			Code:    -32004,
			Message: "server is closing",
		},
	)
	for _, tc := range []struct {
		err  error
		name string
		eof  bool
		want bool
	}{
		{name: "EOF and closing error", eof: true, err: closingError, want: true},
		{name: "EOF and transport failure", eof: true, err: errors.New("write failed")},
		{name: "EOF and another code", eof: true, err: &jsonrpc.Error{Code: -32603}},
		{name: "closing error without EOF", err: closingError},
		{name: "EOF and unexpected EOF", eof: true, err: io.ErrUnexpectedEOF},
		{name: "EOF without error", eof: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isClientCloseError(tc.eof, tc.err); got != tc.want {
				t.Fatalf("isClientCloseError(%t, %v) = %t, want %t", tc.eof, tc.err, got, tc.want)
			}
		})
	}
}

func TestRunWaitsForShutdownOnServerCreationError(t *testing.T) {
	for _, resolve := range []bool{true, false} {
		t.Run(fmt.Sprintf("resolve=%t", resolve), func(t *testing.T) {
			server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
			server.config.Shell = "invalid"
			server.config.Grace = time.Millisecond
			cancelled := make(chan struct{})
			const runID = "pending-launch"
			if err := server.manager.Reserve(runID, func(error) { close(cancelled) }); err != nil {
				t.Fatal(err)
			}
			defer server.manager.Release(runID)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			returned := make(chan error, 1)
			go func() { returned <- server.Run(ctx) }()
			select {
			case <-cancelled:
			case <-ctx.Done():
				t.Fatal("Run did not begin shutdown on server creation error")
			}
			select {
			case err := <-returned:
				t.Fatalf("Run returned before shutdown completed: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			if resolve {
				server.manager.Release(runID)
			}
			select {
			case err := <-returned:
				if err == nil || !strings.Contains(err.Error(), "generate server instructions") {
					t.Fatalf("Run error = %v, want server creation error", err)
				}
			case <-ctx.Done():
				t.Fatal("Run did not return after shutdown completed or its budget expired")
			}
		})
	}
}

// TestRunShellCommandDescriptionNamesItsAlternatives keeps the tool description
// pointing at the cheaper and the fuller option, so the agent can tell when this
// escape hatch is not the right tool.
func TestRunShellCommandDescriptionNamesItsAlternatives(t *testing.T) {
	for name, description := range map[string]string{
		"run_shell_command":   runShellCommandDescription(),
		"start_shell_command": startShellCommandDescription(),
	} {
		for _, expected := range []string{
			"long or noisy ad-hoc command",
			"withheld",
			"runner mode",
			"another shell path",
			"in a normal shell",
			"exactly one of command and block_id from define_shell_block",
			"A block_id takes no working_directory",
			"arguments as its full argv, the block's own argv first",
		} {
			if !strings.Contains(description, expected) {
				t.Errorf("%s description does not mention %q", name, expected)
			}
		}
	}
	for _, expected := range []string{
		"run_task",
		"start_task",
		"promoted: true",
		"do not retry",
		"stdout_format=json",
		"stdout_json",
		"stdout_json_error",
	} {
		if !strings.Contains(runShellCommandDescription(), expected) {
			t.Errorf("run_shell_command description does not mention %q", expected)
		}
	}
}

// TestStructuredStdoutFieldsReachOnlyRunShellCommand keeps stdout_json and
// stdout_json_error out of the three receipts that can never carry them. Every
// tools/list ships each output schema, so an unreachable pair of fields is a
// context cost paid by every client on every session.
func TestStructuredStdoutFieldsReachOnlyRunShellCommand(t *testing.T) {
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		wantStructuredStdout, sharesTheReceipt := map[string]bool{
			"run_shell_command":   true,
			"start_shell_command": false,
			"run_task":            false,
			"start_task":          false,
		}[tool.Name]
		if !sharesTheReceipt {
			continue
		}
		encoded, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatalf("marshal %s output schema: %v", tool.Name, err)
		}
		schema := string(encoded)
		for _, field := range []string{"stdout_json", "stdout_json_error"} {
			if strings.Contains(schema, field) != wantStructuredStdout {
				t.Errorf(
					"%s output schema mentions %q = %v, want %v",
					tool.Name,
					field,
					!wantStructuredStdout,
					wantStructuredStdout,
				)
			}
		}
		// The shared receipt must still inline through the embedded type.
		for _, field := range []string{`"run_id"`, `"status"`, `"stdout_truncated"`} {
			if !strings.Contains(schema, field) {
				t.Errorf("%s output schema lost %s: %s", tool.Name, field, schema)
			}
		}
	}
}

// TestAdvertisedPropertySchemasAreObjects pins the catalog shape Cursor IDE
// accepts: it rejects the whole tools/list when a property schema is a boolean,
// which an untagged interface field infers to (the empty schema marshals as true).
func TestAdvertisedPropertySchemasAreObjects(t *testing.T) {
	var stdoutJSON any
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		for _, side := range []struct {
			schema any
			name   string
		}{
			{schema: tool.InputSchema, name: "input"},
			{schema: tool.OutputSchema, name: "output"},
		} {
			decoded := decodeToolSchema(t, tool.Name, side.name, side.schema)
			for _, violation := range nonObjectPropertySchemas(decoded, "$") {
				t.Errorf(
					"%s %s schema: property %s, want a JSON object schema",
					tool.Name,
					side.name,
					violation,
				)
			}
			if tool.Name == "run_shell_command" && side.name == "output" {
				stdoutJSON = schemaProperty(decoded, "stdout_json")
			}
		}
	}
	// stdout_json carries any JSON value: a description and nothing that narrows it.
	pinned, isObject := stdoutJSON.(map[string]any)
	if !isObject {
		t.Fatalf(
			"run_shell_command output property stdout_json is %v, want a JSON object schema",
			stdoutJSON,
		)
	}
	description, isString := pinned["description"].(string)
	if !isString || description == "" {
		t.Errorf("run_shell_command stdout_json schema has no description: %v", pinned)
	}
	for key := range pinned {
		if key != "description" {
			t.Errorf(
				"run_shell_command stdout_json schema narrows by %q, want any JSON value: %v",
				key,
				pinned,
			)
		}
	}
}

func decodeToolSchema(t *testing.T, toolName, side string, schema any) any {
	t.Helper()
	encoded, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal %s %s schema: %v", toolName, side, err)
	}
	var decoded any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("decode %s %s schema: %v", toolName, side, err)
	}
	return decoded
}

// nonObjectPropertySchemas walks a decoded JSON schema and returns every value
// of a properties map, at any depth, that is not a JSON object. Booleans outside
// a properties map, such as additionalProperties: false, are legitimate. The
// values of the data keywords default, const, enum and examples are instance
// data rather than schema, so the walk does not descend into them. The values
// of properties, $defs, definitions, patternProperties, dependentSchemas and
// dependencies are keyed by name; only under properties must they be objects.
func nonObjectPropertySchemas(node any, path string) []string {
	var found []string
	switch value := node.(type) {
	case map[string]any:
		for key, child := range value {
			if slices.Contains([]string{"default", "const", "enum", "examples"}, key) {
				continue
			}
			childPath := path + "." + key
			schemas, isMap := child.(map[string]any)
			if !isMap || !slices.Contains(
				[]string{
					"properties", "$defs", "definitions", "patternProperties",
					"dependentSchemas", "dependencies",
				},
				key,
			) {
				found = append(found, nonObjectPropertySchemas(child, childPath)...)
				continue
			}
			// A name-keyed map: its keys are names, never keywords.
			for name, schema := range schemas {
				schemaPath := childPath + "." + name
				if _, isObject := schema.(map[string]any); isObject {
					found = append(found, nonObjectPropertySchemas(schema, schemaPath)...)
				} else if key == "properties" {
					found = append(found, fmt.Sprintf("%s is %v", schemaPath, schema))
				}
			}
		}
	case []any:
		for i, child := range value {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			found = append(found, nonObjectPropertySchemas(child, childPath)...)
		}
	}
	return found
}

func TestNonObjectPropertySchemas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		want   []string
	}{
		{
			name: "data keyword value is not schema",
			schema: `{"type":"object","properties":{"payload":{"type":"object",` +
				`"default":{"properties":{"enabled":true}}}}}`,
		},
		{
			name:   "nested boolean property",
			schema: `{"properties":{"a":{"properties":{"b":true}}}}`,
			want:   []string{"$.properties.a.properties.b is true"},
		},
		{
			name:   "boolean outside properties",
			schema: `{"additionalProperties":false}`,
		},
		{
			name:   "definition named like a keyword",
			schema: `{"$defs":{"properties":{"type":"string"}}}`,
		},
		{
			name:   "boolean property inside a definition named like a data keyword",
			schema: `{"$defs":{"default":{"properties":{"x":true}}}}`,
			want:   []string{"$.$defs.default.properties.x is true"},
		},
		{
			name:   "boolean property inside a dependency named like a data keyword",
			schema: `{"dependencies":{"default":{"properties":{"x":true}},"y":["z"]}}`,
			want:   []string{"$.dependencies.default.properties.x is true"},
		},
		{
			name:   "boolean schema in a name-keyed map other than properties",
			schema: `{"$defs":{"a":true},"patternProperties":{"^x":false}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var decoded any
			if err := json.Unmarshal([]byte(tc.schema), &decoded); err != nil {
				t.Fatal(err)
			}
			if got := nonObjectPropertySchemas(decoded, "$"); !slices.Equal(got, tc.want) {
				t.Errorf("nonObjectPropertySchemas = %q, want %q", got, tc.want)
			}
		})
	}
}

func schemaProperty(schema any, name string) any {
	object, isObject := schema.(map[string]any)
	if !isObject {
		return nil
	}
	properties, hasProperties := object["properties"].(map[string]any)
	if !hasProperties {
		return nil
	}
	return properties[name]
}

func TestShellToolInputSchemasDescribeArgvFields(t *testing.T) {
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		expected := map[string][]string{
			"define_shell_block": {
				`"argv"`,
				"exact argv; no shell",
			},
			"run_shell_command": {
				`"arguments"`,
				"full argv; starts with block argv",
				`"stdout_format"`,
				"json or omitted",
			},
			"start_shell_command": {
				`"arguments"`,
				"full argv; starts with block argv",
			},
		}[tool.Name]
		if expected == nil {
			continue
		}
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range expected {
			if !strings.Contains(string(encoded), part) {
				t.Errorf("%s input schema does not mention %q: %s", tool.Name, part, encoded)
			}
		}
	}
}

// TestListTasksRequiresProjectPath keeps project_path mandatory: the tool's
// input schema lists it as required and a call without it fails validation
// instead of listing the workspace root.
func TestListTasksRequiresProjectPath(t *testing.T) {
	var found bool
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		if tool.Name != "list_tasks" {
			continue
		}
		found = true
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Required []string `json:"required"`
		}
		if err = json.Unmarshal(encoded, &schema); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(schema.Required, "project_path") {
			t.Errorf("list_tasks input schema required = %q, want project_path: %s",
				schema.Required, encoded)
		}
	}
	if !found {
		t.Fatal("list_tasks is not registered")
	}
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		// The SDK reports input validation as an error result, not a protocol error.
		result, callErr := session.CallTool(
			context.Background(),
			&mcp.CallToolParams{Name: "list_tasks", Arguments: map[string]any{}},
		)
		if callErr != nil || result == nil || !result.IsError {
			t.Fatalf("list_tasks without project_path = %#v, %v, want a validation error result",
				result, callErr)
		}
		message, marshalErr := json.Marshal(result.Content)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if !strings.Contains(string(message), "project_path") {
			t.Errorf("list_tasks error = %s, want it to name project_path", message)
		}
	})
}

//nolint:gocyclo // One session keeps the define, run, and exact-log assertions together.
func TestArgvShellBlockRunsThroughMCPClient(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		defined, err := session.CallTool(
			context.Background(),
			&mcp.CallToolParams{
				Name: "define_shell_block",
				Arguments: map[string]any{
					"argv": shellArgvHelperBase("stdout"),
				},
			},
		)
		if err != nil {
			t.Fatalf("define argv shell block through MCP: %v", err)
		}
		if defined.IsError {
			if len(defined.Content) > 0 {
				if content, ok := defined.Content[0].(*mcp.TextContent); ok {
					t.Fatalf("define argv shell block through MCP: %s", content.Text)
				}
			}
			t.Fatalf("define argv shell block through MCP = %#v", defined)
		}
		definedOutput := requireToolOutput(t, "define_shell_block", defined, err)
		blockID, ok := definedOutput["block_id"].(string)
		if !ok || blockID == "" {
			t.Fatalf("define argv shell block output = %#v", definedOutput)
		}

		callRun := func(payload string) map[string]any {
			t.Helper()
			run, callErr := session.CallTool(
				context.Background(),
				&mcp.CallToolParams{
					Name: "run_shell_command",
					Arguments: map[string]any{
						"block_id":      blockID,
						"arguments":     append(shellArgvHelperBase("stdout"), payload),
						"stdout_format": "json",
					},
				},
			)
			output := requireToolOutput(t, "run_shell_command", run, callErr)
			if output["status"] != string(runstore.StatusOK) {
				t.Fatalf("run argv shell block structured content = %#v", run.StructuredContent)
			}
			if len(run.Content) == 0 {
				t.Fatal("run argv shell block returned no text content")
			}
			return output
		}

		// A document the float64 round trip keeps exactly reaches the client as it was printed.
		exactOutput := callRun(`{"id":42}`)
		encodedExact, err := json.Marshal(exactOutput["stdout_json"])
		if err != nil || string(encodedExact) != `{"id":42}` {
			t.Fatalf("client StructuredContent stdout_json = %s, %v", encodedExact, err)
		}

		// A token the round trip would round is refused in band instead of arriving rounded.
		const stdout = `{"id":9007199254740993}`
		runOutput := callRun(stdout)
		if value, present := runOutput["stdout_json"]; present {
			t.Fatalf("client StructuredContent stdout_json = %#v, want it withheld", value)
		}
		jsonError, ok := runOutput["stdout_json_error"].(string)
		if !ok || !strings.Contains(jsonError, "$.id") || !strings.Contains(jsonError, "get_run_logs") {
			t.Fatalf("client StructuredContent stdout_json_error = %#v", runOutput["stdout_json_error"])
		}

		runID, ok := runOutput["run_id"].(string)
		if !ok || runID == "" {
			t.Fatalf("run argv shell block output = %#v", runOutput)
		}
		logs, err := session.CallTool(
			context.Background(),
			&mcp.CallToolParams{
				Name: "get_run_logs",
				Arguments: map[string]any{
					"run_id": runID,
					"stream": "stdout",
				},
			},
		)
		logsOutput := requireToolOutput(t, "get_run_logs", logs, err)
		if logsOutput["data"] != stdout {
			t.Fatalf("argv shell block log content = %#v", logs.StructuredContent)
		}
	})
}

func TestTaskDescriptionsRetainTheirSafetyContract(t *testing.T) {
	descriptions := registeredToolDescriptions(t)
	for name, expectedTerms := range map[string][]string{
		"list_tasks": {
			"tasks you need", "not the catalog", "names", "name_prefix", "query", "detail: compact",
		},
		"run_task": {"positional", "name=value", "running receipt", "run_id", "promoted: true"},
		"start_task": {
			"positional",
			"name=value",
			"Nothing reports completion of the run_id it returns: call wait_run",
			"do not start the task again",
		},
		"start_shell_command": {
			"Nothing reports completion of the run_id it returns: call wait_run",
		},
	} {
		for _, expected := range expectedTerms {
			description := descriptions[name]
			if !strings.Contains(description, expected) {
				t.Errorf("%s description does not mention %q", name, expected)
			}
		}
	}
	if strings.Contains(descriptions["start_task"], "promoted: true") {
		t.Error("start_task description promises promoted: true")
	}
	if !strings.Contains(descriptions["start_task"], "check/verify") {
		t.Error("start_task description does not prefer check/verify gates")
	}
}

func TestRegisteredToolContextBudget(t *testing.T) {
	tools := registeredTools(t, policy.ShellEnabled)
	if len(tools) != 15 {
		t.Fatalf("registered tools = %d, want 15", len(tools))
	}
	descriptionBytes := 0
	schemaBytes := 0
	for _, tool := range tools {
		descriptionBytes += len(tool.Description)
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal %s input schema: %v", tool.Name, err)
		}
		schemaBytes += len(encoded)
	}
	// Set both budgets from the measured total by rounding up to the next multiple
	// of 250, taking one more step when that leaves less than 100 bytes of
	// headroom. Moving either decides what every agent pays in every session:
	// measure the new total and argue the budget; do not round up to whatever just failed.
	// Tool descriptions measure 2480 bytes; rounding up to 2500 leaves 20 bytes,
	// so the required extra step sets the budget at 2750.
	if descriptionBytes > 2750 {
		t.Errorf("tool descriptions = %d bytes, want at most 2750", descriptionBytes)
	}
	// The four optional per-run timeout inputs bring encoded schemas to 6311
	// bytes. Rounding up to 6500 leaves 189 bytes, so no extra step is required.
	if schemaBytes > 6500 {
		t.Errorf("tool input schemas = %d bytes, want at most 6500", schemaBytes)
	}
}

// wantShellTools names the tools a disabled shell must neither list nor run,
// spelled out here so the tests do not take the set from the code under test.
func wantShellTools() []string {
	return []string{"define_shell_block", "run_shell_command", "start_shell_command"}
}

func TestNewRequiresAKnownShellMode(t *testing.T) {
	root := t.TempDir()
	runners, err := runnertest.NewRegistry()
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
	for _, shell := range []policy.Shell{"", "sometimes"} {
		_, err := New(workspaceRegistry, runners, store, Config{Shell: shell})
		if err == nil || !strings.Contains(err.Error(), "Config.Shell") {
			t.Errorf("New with shell %q error = %v, want a refusal naming Config.Shell", shell, err)
		}
	}
}

// TestDisabledShellListsEveryOtherToolUnchanged compares the disabled listing
// with the enabled one, so every tool but the shell tools stays as offered.
func TestDisabledShellListsEveryOtherToolUnchanged(t *testing.T) {
	shellTools := wantShellTools()
	enabled := registeredTools(t, policy.ShellEnabled)
	var want []*mcp.Tool
	for _, tool := range enabled {
		if !slices.Contains(shellTools, tool.Name) {
			want = append(want, tool)
		}
	}
	if removed := len(enabled) - len(want); removed != len(shellTools) {
		t.Fatalf("enabled listing has %d of the shell tools %q, want all", removed, shellTools)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	gotJSON, err := json.Marshal(registeredTools(t, policy.ShellDisabled))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf(
			"disabled listing:\n%s\nwant the enabled listing without the shell tools:\n%s",
			gotJSON,
			wantJSON,
		)
	}
}

func TestDisabledShellRefusesOnlyTheShellTools(t *testing.T) {
	ctx := context.Background()
	server := newShellTestServer(t, t.TempDir(), policy.ShellDisabled)
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		callError := func(name string) *jsonrpc.Error {
			t.Helper()
			_, err := session.CallTool(
				ctx,
				&mcp.CallToolParams{Name: name, Arguments: map[string]any{}},
			)
			var rpcErr *jsonrpc.Error
			if !errors.As(err, &rpcErr) {
				t.Fatalf("%s call error = %v (%T), want a JSON-RPC error", name, err, err)
			}
			return rpcErr
		}
		for _, name := range wantShellTools() {
			want := fmt.Sprintf(
				`%s is unavailable: the workspace policy sets "shell": "disabled"`,
				name,
			)
			if rpcErr := callError(name); rpcErr.Code != jsonrpc.CodeInvalidParams ||
				rpcErr.Message != want {
				t.Errorf(
					"%s call error = %d %q, want %d %q",
					name,
					rpcErr.Code,
					rpcErr.Message,
					jsonrpc.CodeInvalidParams,
					want,
				)
			}
		}
		const unknown = "no_such_tool"
		wantUnknown := fmt.Sprintf("unknown tool %q", unknown)
		if rpcErr := callError(unknown); rpcErr.Code != jsonrpc.CodeInvalidParams ||
			rpcErr.Message != wantUnknown {
			t.Errorf(
				"%s call error = %d %q, want the SDK's %d %q",
				unknown,
				rpcErr.Code,
				rpcErr.Message,
				jsonrpc.CodeInvalidParams,
				wantUnknown,
			)
		}
		result, err := session.CallTool(
			ctx,
			&mcp.CallToolParams{Name: "list_projects", Arguments: map[string]any{}},
		)
		if err != nil || result.IsError {
			t.Fatalf("list_projects with a disabled shell = %+v, %v, want a result", result, err)
		}
	})
}

func TestRunToolSchemasExposeWriteScope(t *testing.T) {
	want := map[string]bool{
		"run_task":            false,
		"start_task":          false,
		"run_shell_command":   false,
		"start_shell_command": false,
	}
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		if _, ok := want[tool.Name]; !ok {
			continue
		}
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal %s input schema: %v", tool.Name, err)
		}
		for _, property := range []string{"write_scope", "task_timeout_ms"} {
			if !strings.Contains(string(encoded), `"`+property+`"`) {
				t.Errorf("%s input schema has no %s: %s", tool.Name, property, encoded)
			}
		}
		want[tool.Name] = true
	}
	for name, found := range want {
		if !found {
			t.Errorf("registered tool %s was not checked", name)
		}
	}
}

// TestProjectPathSchemaStatesItsFormat keeps the path contract in the schema of
// every tool that resolves a project, so a rejected path is not the first way an
// agent learns which forms the parameter takes.
func TestProjectPathSchemaStatesItsFormat(t *testing.T) {
	descriptions := projectPathSchemaDescriptions(t)
	for _, name := range []string{"list_tasks", "run_task", "start_task"} {
		description, ok := descriptions[name]
		if !ok {
			t.Fatalf("%s input schema has no project_path property", name)
		}
		for _, expected := range []string{"workspace-relative", `"."`, "rel_path", "list_projects"} {
			if !strings.Contains(description, expected) {
				t.Errorf(
					"%s project_path description = %q, want it to mention %q",
					name,
					description,
					expected,
				)
			}
		}
	}
}

// projectPathSchemaDescriptions reads the project_path help out of the encoded
// input schemas, which is the form the client actually receives.
func projectPathSchemaDescriptions(t *testing.T) map[string]string {
	t.Helper()
	descriptions := make(map[string]string)
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		encoded, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("marshal %s input schema: %v", tool.Name, err)
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatalf("decode %s input schema: %v", tool.Name, err)
		}
		property, ok := schema.Properties["project_path"]
		if !ok {
			continue
		}
		descriptions[tool.Name] = property.Description
	}
	return descriptions
}

func registeredToolDescriptions(t *testing.T) map[string]string {
	t.Helper()
	descriptions := make(map[string]string)
	for _, tool := range registeredTools(t, policy.ShellEnabled) {
		descriptions[tool.Name] = tool.Description
	}
	return descriptions
}

func registeredTools(t *testing.T, shell policy.Shell) []*mcp.Tool {
	t.Helper()
	var tools []*mcp.Tool
	server := newShellTestServer(t, t.TempDir(), shell)
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		listed, err := session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		tools = listed.Tools
	})
	return tools
}

func withMCPClientSession(t *testing.T, server *Server, test func(*mcp.ClientSession)) {
	t.Helper()
	ctx := context.Background()
	mcpServer, err := server.newMCPServer()
	if err != nil {
		t.Fatal(err)
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := mcpServer.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := serverSession.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := clientSession.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}()
	test(clientSession)
}

func callToolOutput(
	t *testing.T,
	session *mcp.ClientSession,
	name string,
	args map[string]any,
) map[string]any {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: name, Arguments: args,
	})
	return requireToolOutput(t, name, result, err)
}

func requireToolOutput(
	t *testing.T,
	name string,
	result *mcp.CallToolResult,
	err error,
) map[string]any {
	t.Helper()
	if err != nil || result.IsError {
		t.Fatalf("%s = %#v, %v", name, result, err)
	}
	return decodeToolOutput(t, name, result)
}

func decodeToolOutput(t *testing.T, name string, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	output, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("%s structured content = %#v", name, result.StructuredContent)
	}
	return output
}

// TestListTasksExplainsAnEmptyRunner keeps the reason for a taskless runner in
// the answer the agent already asked for, instead of making it call
// list_projects to find out why the listing is empty.
func TestListTasksExplainsAnEmptyRunner(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(testRegistration(unavailableToolRunner{}))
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
		Shell:  policy.ShellEnabled,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	_, output, err := server.listTasks(context.Background(), nil, listTasksInput{ProjectPath: "."})
	if err != nil {
		t.Fatalf("list_tasks: %v", err)
	}
	if len(output.Tasks) != 0 {
		t.Fatalf("tasks = %#v, want none", output.Tasks)
	}
	if !strings.Contains(output.Warnings["fake"], "runner tool is unavailable") {
		t.Fatalf("warnings = %#v", output.Warnings)
	}

	server = newRunnerTestServer(t, t.TempDir(), unavailableToolRunner{}, catalogRunner{})
	_, filtered, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Runner:      "catalog",
	})
	if err != nil || filtered.Error != nil {
		t.Fatalf("filtered list_tasks: %#v, %v", filtered.Error, err)
	}
	if len(filtered.Warnings) != 0 {
		t.Fatalf("filtered warnings = %#v, want only the requested runner", filtered.Warnings)
	}
}

//nolint:gocyclo // This direct tool-flow test intentionally covers all MCP outcomes together.
func TestDirectHandlerFlow(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(testRegistration(handlerRunner{}))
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

	_, projects, err := server.listProjects(context.Background(), nil, listProjectsInput{})
	if err != nil || len(projects.Projects) != 1 {
		t.Fatalf("listProjects = %#v, %v", projects, err)
	}
	projectPath := projects.Projects[0].RelPath
	tailBytes := int64(4096)
	_, tasks, err := server.listTasks(
		context.Background(),
		nil,
		listTasksInput{ProjectPath: projectPath},
	)
	if err != nil || len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != "fake:echo" {
		t.Fatalf("listTasks = %#v, %v", tasks, err)
	}

	_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
		ProjectPath: projectPath,
		TaskID:      "fake:echo",
		Arguments:   []string{"one", "two"},
		TailBytes:   &tailBytes,
	})
	if err != nil || !receipt.OK || receipt.RunID == "" || receipt.Status != runstore.StatusOK {
		t.Fatalf("runTask = %#v, %v", receipt, err)
	}
	if receipt.StdoutTail != "helper stdout" || receipt.StderrTail != "helper stderr" {
		t.Fatalf("runTask tails = %q/%q, want helper output", receipt.StdoutTail, receipt.StderrTail)
	}
	_, run, err := server.getRun(context.Background(), nil, getRunInput{RunID: receipt.RunID})
	if err != nil {
		t.Fatal(err)
	}
	if run.Run.ProjectPath != projectPath ||
		run.Run.Runner != "fake" ||
		run.Run.TaskID != "fake:echo" ||
		run.Run.Status != runstore.StatusOK {
		t.Fatalf("getRun metadata = %#v", run.Run)
	}
	_, stdout, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{RunID: receipt.RunID, Stream: "stdout"},
	)
	if err != nil ||
		stdout.Data != "helper stdout" ||
		stdout.NextOffset != int64(len("helper stdout")) {
		t.Fatalf("stdout logs = %#v, %v", stdout, err)
	}
	_, stderr, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{
			RunID:    receipt.RunID,
			Stream:   "stderr",
			Encoding: "base64",
		},
	)
	if err != nil || stderr.Data != base64.StdEncoding.EncodeToString([]byte("helper stderr")) {
		t.Fatalf("stderr logs = %#v, %v", stderr, err)
	}

	_, rejected, err := server.runTask(
		context.Background(),
		nil,
		runTaskInput{ProjectPath: projectPath, TaskID: "fake:missing"},
	)
	if err != nil ||
		rejected.OK ||
		rejected.RunID == "" ||
		rejected.Status != runstore.StatusSpawnError {
		t.Fatalf("rejected runTask = %#v, %v", rejected, err)
	}
	_, rejectedRun, err := server.getRun(context.Background(), nil, getRunInput{RunID: rejected.RunID})
	if err != nil || rejectedRun.Run.Status != runstore.StatusSpawnError {
		t.Fatalf("rejected getRun = %#v, %v", rejectedRun, err)
	}

	result, missing, err := server.getRun(
		context.Background(),
		nil,
		getRunInput{RunID: "not-a-run"},
	)
	if err != nil ||
		result == nil ||
		!result.IsError ||
		missing.Error == nil ||
		missing.Error.Message == "" {
		t.Fatalf("structured missing getRun error = %#v, %#v, %v", result, missing, err)
	}
}

//nolint:gocyclo // This direct handler test deliberately pins the filtering contract end to end.
func TestListProjectsFilterDefaultsDoNotLimitTaskLookup(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{
		"justfile",
		"top/justfile",
		"top/deeper/justfile",
		".hidden/justfile",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runners, err := runnertest.NewRegistry(testRegistration(handlerRunner{}))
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
	_, listed, err := server.listProjects(context.Background(), nil, listProjectsInput{})
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(listed.Projects))
	for _, project := range listed.Projects {
		paths = append(paths, project.RelPath)
	}
	if want := []string{".", "top"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("default projects = %#v, want %#v", paths, want)
	}
	if got, want := listed.AppliedFilter, (appliedFilterOutput{
		Path:            ".",
		MaxDepth:        1,
		Runners:         []string{},
		IncludeHidden:   false,
		DefaultsApplied: []string{"path", "max_depth", "runners", "include_hidden"},
		Pruned:          workspace.Pruned{Depth: 1, Hidden: 1},
	}); !reflect.DeepEqual(got, want) {
		t.Fatalf("applied filter = %#v, want %#v", got, want)
	}
	_, tasks, err := server.listTasks(
		context.Background(),
		nil,
		listTasksInput{ProjectPath: "top/deeper"},
	)
	if err != nil || len(tasks.Tasks) != 1 {
		t.Fatalf("listTasks below default depth = %#v, %v", tasks, err)
	}
	_, receipt, err := server.runTask(
		context.Background(),
		nil,
		runTaskInput{ProjectPath: "top/deeper", TaskID: "fake:echo"},
	)
	if err != nil || !receipt.OK {
		t.Fatalf("runTask below default depth = %#v, %v", receipt, err)
	}
}

//nolint:gocyclo // The cases assert one byte-paging sequence and its invalid boundaries.
func TestGetRunLogsPreservesUTF8ByteOffsets(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "test:utf8-log"})
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("a€b")
	if _, err = handle.Stdout().Write(content); err != nil {
		t.Fatal(err)
	}
	if err = handle.Finish(runstore.StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}

	_, first, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{RunID: handle.Meta.RunID, Stream: "stdout", Limit: 2},
	)
	if err != nil || first.Data != "a" || first.Offset != 0 || first.NextOffset != 1 {
		t.Fatalf("first UTF-8 page = %#v, %v", first, err)
	}
	_, second, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{
			RunID:  handle.Meta.RunID,
			Stream: "stdout",
			Offset: first.NextOffset,
			Limit:  4,
		},
	)
	if err != nil || second.Data != "€b" || second.Offset != 1 || second.NextOffset != 5 {
		t.Fatalf("second UTF-8 page = %#v, %v", second, err)
	}

	result, invalid, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{RunID: handle.Meta.RunID, Stream: "stdout", Offset: 2, Limit: 2},
	)
	if err != nil || result == nil || !result.IsError || invalid.Error == nil {
		t.Fatalf("mid-rune UTF-8 page = %#v, %#v, %v", result, invalid, err)
	}
	result, incomplete, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{RunID: handle.Meta.RunID, Stream: "stdout", Offset: 1, Limit: 1},
	)
	if err != nil || result == nil || !result.IsError || incomplete.Error == nil {
		t.Fatalf("incomplete UTF-8 page = %#v, %#v, %v", result, incomplete, err)
	}

	_, exact, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{
			RunID:    handle.Meta.RunID,
			Stream:   "stdout",
			Offset:   1,
			Limit:    1,
			Encoding: "base64",
		},
	)
	if err != nil ||
		exact.Data != base64.StdEncoding.EncodeToString(content[1:2]) ||
		exact.NextOffset != 2 {
		t.Fatalf("base64 byte page = %#v, %v", exact, err)
	}
}

func TestMCPServerHelperProcess(_ *testing.T) {
	switch os.Getenv("JMW_TEST_HELPER_PROCESS") {
	case "1":
		//nolint:errcheck // The helper exits immediately when test output is unavailable.
		_, _ = os.Stdout.WriteString("helper stdout")
		//nolint:errcheck // The helper exits immediately when test output is unavailable.
		_, _ = os.Stderr.WriteString("helper stderr")
		os.Exit(0)
	case "sleep":
		for {
			time.Sleep(time.Hour)
		}
	case "mcp":
		root := os.Getenv("JMW_TEST_MCP_ROOT")
		if root == "" {
			fmt.Fprintln(os.Stderr, "JMW_TEST_MCP_ROOT is not set")
			os.Exit(1)
		}
		runners, err := runnertest.NewRegistry()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		workspaceRegistry, err := workspace.NewRegistry(root, runners, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		// os.Exit below skips test cleanup, so the parent's directory holds the state.
		store, err := runstore.NewForWorktree(filepath.Join(root, "state-home"), root, root)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		server, err := New(workspaceRegistry, runners, store, Config{
			Shell:          policy.ShellEnabled,
			BetaTest:       os.Getenv("JMW_TEST_BETA") == "true",
			AgentGuidePath: os.Getenv("JMW_TEST_AGENT_GUIDE_PATH"),
			Grace:          20 * time.Millisecond,
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := server.Run(context.Background()); err != nil &&
			!strings.Contains(err.Error(), "broken pipe") {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		// Exit here so the testing framework never prints PASS or coverage
		// output onto the MCP channel (stdout).
		os.Exit(0)
	}
}

func runMCPInstructionsHelper(t *testing.T, env []string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	//nolint:gosec // The test intentionally reexecutes the current test binary.
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMCPServerHelperProcess$")
	command.Env = env
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	command.Stderr = &stderr
	if startErr := command.Start(); startErr != nil {
		t.Fatal(startErr)
	}
	defer func() {
		if command.ProcessState == nil {
			cancel()
			if waitErr := command.Wait(); waitErr != nil {
				t.Logf("MCP helper stopped during cleanup: %v", waitErr)
			}
		}
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v1"}, nil)
	var recorded mcptest.StdoutRecorder
	reader := recorded.Reader(stdout)
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: reader, Writer: stdin}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	helperErr := recorded.Wait(t, session, command)
	if helperErr != nil {
		t.Fatalf("MCP helper failed: %v: %s", helperErr, stderr.String())
	}
	return session.InitializeResult().Instructions
}

func TestMCPServerInstructionsFollowBetaTestMode(t *testing.T) {
	const betaClause = "JMW bug, friction, missing capability, or improvement"
	for _, testCase := range []struct {
		name       string
		betaTest   bool
		agentGuide bool
		wantCount  int
	}{
		{name: "full beta", betaTest: true, wantCount: 1},
		{name: "short beta", betaTest: true, agentGuide: true, wantCount: 1},
		{name: "full", wantCount: 0},
		{name: "short", agentGuide: true, wantCount: 0},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			guidePath := ""
			if testCase.agentGuide {
				guidePath = filepath.Join(t.TempDir(), ".just-mcp-work", "guide.txt")
			}
			env := append(
				os.Environ(),
				"JMW_TEST_HELPER_PROCESS=mcp",
				"JMW_TEST_MCP_ROOT="+t.TempDir(),
			)
			if testCase.betaTest {
				env = append(env, "JMW_TEST_BETA=true")
			}
			if testCase.agentGuide {
				env = append(env, "JMW_TEST_AGENT_GUIDE_PATH="+guidePath)
			}
			instructions := strings.Join(strings.Fields(runMCPInstructionsHelper(t, env)), " ")
			if count := strings.Count(instructions, betaClause); count != testCase.wantCount {
				t.Fatalf("beta clause count = %d, want %d: %s", count, testCase.wantCount, instructions)
			}
			gotGuide := guidePath != "" && strings.Contains(instructions, guidePath)
			if gotGuide != testCase.agentGuide {
				t.Fatalf(
					"served instructions mention guide = %t, want %t: %s",
					gotGuide,
					testCase.agentGuide,
					instructions,
				)
			}
		})
	}
}

// TestMCPServerInstructionsFollowTheShellMode keeps the initialize instructions
// on the workspace's shell mode: a disabled server names none of the shell
// tools it withholds, and an enabled one serves the same text as before.
func TestMCPServerInstructionsFollowTheShellMode(t *testing.T) {
	for _, shell := range []policy.Shell{policy.ShellEnabled, policy.ShellDisabled} {
		for _, guidePath := range []string{
			"",
			filepath.Join(t.TempDir(), ".just-mcp-work", "guide.txt"),
		} {
			t.Run(fmt.Sprintf("%s/short=%t", shell, guidePath != ""), func(t *testing.T) {
				server := newShellTestServer(t, t.TempDir(), shell)
				server.config.AgentGuidePath = guidePath
				want, err := agentinit.Prompt(aiprofile.Profile{}, false, guidePath, shell)
				if err != nil {
					t.Fatal(err)
				}
				withMCPClientSession(t, server, func(session *mcp.ClientSession) {
					instructions := session.InitializeResult().Instructions
					if instructions != want {
						t.Fatalf("instructions = %q, want %q", instructions, want)
					}
					// The short guide text and the full text word the clause differently.
					clause := "use list_tasks with a project_path from list_projects"
					if guidePath == "" {
						clause = "Use the returned rel_path, or an absolute path inside the server root, " +
							"as project_path for task tools."
					}
					if folded := strings.Join(strings.Fields(instructions), " "); !strings.Contains(
						folded,
						clause,
					) {
						t.Fatalf("instructions omit the project_path clause %q: %s", clause, instructions)
					}
					if shell == policy.ShellEnabled {
						if !strings.Contains(instructions, "run_shell_command") {
							t.Fatalf("enabled instructions omit the shell tools: %s", instructions)
						}
						return
					}
					for _, tool := range wantShellTools() {
						if strings.Contains(instructions, tool) {
							t.Fatalf("disabled instructions name %s: %s", tool, instructions)
						}
					}
				})
			})
		}
	}
}

func TestRunShellCommandFromNonProjectDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	server := newShellTestServer(t, root, policy.ShellEnabled)
	command := shellOutputCommand()
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: command, WorkingDirectory: "nested"},
	)
	if err != nil || !receipt.OK || receipt.Status != runstore.StatusOK {
		t.Fatalf("runShellCommand = %#v, %v", receipt, err)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil || strings.Contains(string(encoded), "completed") ||
		strings.Contains(string(encoded), "promoted") {
		t.Fatalf("fast receipt changed = %s, %v", encoded, err)
	}
	assertShellRun(t, server, receipt.RunID, root)
	_, rejected, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: command, WorkingDirectory: "../outside"},
	)
	if err != nil || rejected.OK || rejected.Status != runstore.StatusSpawnError {
		t.Fatalf("rejected shell command = %#v, %v", rejected, err)
	}
}

//nolint:gocyclo // The integration flow keeps enforcement and published-root assertions together.
func TestRunShellCommandWriteScopeEnforcesBoundaryAndPublishesRoots(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("write scope enforcement is available only on darwin")
	}
	fixtureRoot := t.TempDir()
	root := filepath.Join(fixtureRoot, "worktree")
	temporaryRoot := filepath.Join(fixtureRoot, "tmp")
	for _, path := range []string{filepath.Join(root, ".git"), temporaryRoot} {
		if err := os.MkdirAll(path, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", temporaryRoot)
	allowed := filepath.Join(root, "allowed")
	if err := os.Mkdir(allowed, 0o750); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(allowed, "inside")
	outside := filepath.Join(root, "outside")
	command := "printf inside > " + strconv.Quote(inside) +
		"; printf outside > " + strconv.Quote(outside)
	server := newShellTestServer(t, root, policy.ShellEnabled)

	result, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: command, WriteScope: []string{"allowed"}},
	)
	if err != nil || result != nil || receipt.OK || receipt.Status != runstore.StatusNonzero {
		t.Fatalf("scoped shell command = %#v, %#v, %v; want nonzero receipt", result, receipt, err)
	}
	if content, readErr := os.ReadFile(inside); readErr != nil || string(content) != "inside" {
		t.Fatalf("inside write = %q, %v; want inside", content, readErr)
	}
	if _, statErr := os.Lstat(outside); !os.IsNotExist(statErr) {
		t.Fatalf("outside path exists after rejected write: %v", statErr)
	}
	scope, err := writescope.Resolve(root, []string{"allowed"}, []string{os.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	want := scope.Roots()
	if !slices.Equal(receipt.WriteScope, want) {
		t.Fatalf("receipt write_scope = %q, want enforced roots %q", receipt.WriteScope, want)
	}
	metaPath := filepath.Join(server.store.LogRoot(), receipt.RunID, "meta.json")
	encodedMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	var meta runstore.Meta
	if err = json.Unmarshal(encodedMeta, &meta); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(meta.WriteScope, want) {
		t.Fatalf("meta.json write_scope = %q, want enforced roots %q", meta.WriteScope, want)
	}
}

func TestScopedShellCommandWritesHereDocumentInsideTempRoot(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("write scope enforcement is available only on darwin")
	}
	for _, shell := range []string{"/bin/zsh", "/bin/bash", "/bin/sh"} {
		t.Run(filepath.Base(shell), func(t *testing.T) {
			fixtureRoot := t.TempDir()
			root := filepath.Join(fixtureRoot, "worktree")
			temporaryRoot := filepath.Join(fixtureRoot, "tmp")
			for _, path := range []string{filepath.Join(root, "allowed"), temporaryRoot} {
				if err := os.MkdirAll(path, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("SHELL", shell)
			t.Setenv("TMPDIR", temporaryRoot)
			server := newShellTestServer(t, root, policy.ShellEnabled)
			_, receipt, err := server.runShellCommand(
				context.Background(),
				nil,
				runShellCommandInput{
					Command:    "cat <<'EOF' > allowed/out\nbody\nEOF",
					WriteScope: []string{"allowed"},
				},
			)
			if err != nil || !receipt.OK {
				t.Fatalf("scoped here-document = %#v, %v, want ok", receipt, err)
			}
			content, err := os.ReadFile(filepath.Join(root, "allowed", "out"))
			if err != nil || string(content) != "body\n" {
				t.Fatalf("here-document output = %q, %v", content, err)
			}
		})
	}
}

func TestRunWithoutWriteScopeKeepsReceiptAndMetadataSilent(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand()},
	)
	if err != nil || !receipt.OK {
		t.Fatalf("unrestricted shell command = %#v, %v", receipt, err)
	}
	encodedReceipt, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.WriteScope != nil || strings.Contains(string(encodedReceipt), `"write_scope"`) {
		t.Fatalf("unrestricted receipt publishes write_scope: %s", encodedReceipt)
	}
	encodedMeta, err := os.ReadFile(
		filepath.Join(server.store.LogRoot(), receipt.RunID, "meta.json"),
	)
	if err != nil {
		t.Fatal(err)
	}
	var meta runstore.Meta
	if err = json.Unmarshal(encodedMeta, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.WriteScope != nil || strings.Contains(string(encodedMeta), `"write_scope"`) {
		t.Fatalf("unrestricted meta.json publishes write_scope: %s", encodedMeta)
	}
}

//nolint:gocyclo // One table proves the same JSON distinction across all four run tools.
func TestExplicitEmptyWriteScopeRejectsBeforeRunStart(t *testing.T) {
	tests := []struct {
		call    func(*Server, string) (*mcp.CallToolResult, runTaskOutput, error)
		name    string
		payload string
	}{
		{
			name:    "run task",
			payload: `{"project_path":".","task_id":"missing:task","write_scope":[]}`,
			call: func(server *Server, payload string) (*mcp.CallToolResult, runTaskOutput, error) {
				var input runTaskInput
				if err := json.Unmarshal([]byte(payload), &input); err != nil {
					return nil, runTaskOutput{}, fmt.Errorf("decode run_task input: %w", err)
				}
				if input.WriteScope == nil {
					return nil, runTaskOutput{}, errors.New("decoded explicit empty write_scope is nil")
				}
				return server.runTask(context.Background(), nil, input)
			},
		},
		{
			name:    "start task",
			payload: `{"project_path":".","task_id":"missing:task","write_scope":[]}`,
			call: func(server *Server, payload string) (*mcp.CallToolResult, runTaskOutput, error) {
				var input startTaskInput
				if err := json.Unmarshal([]byte(payload), &input); err != nil {
					return nil, runTaskOutput{}, fmt.Errorf("decode start_task input: %w", err)
				}
				if input.WriteScope == nil {
					return nil, runTaskOutput{}, errors.New("decoded explicit empty write_scope is nil")
				}
				return server.startTask(context.Background(), nil, input)
			},
		},
		{
			name:    "run shell command",
			payload: `{"command":"touch started","write_scope":[]}`,
			call: func(server *Server, payload string) (*mcp.CallToolResult, runTaskOutput, error) {
				var input runShellCommandInput
				if err := json.Unmarshal([]byte(payload), &input); err != nil {
					return nil, runTaskOutput{}, fmt.Errorf("decode run_shell_command input: %w", err)
				}
				if input.WriteScope == nil {
					return nil, runTaskOutput{}, errors.New("decoded explicit empty write_scope is nil")
				}
				result, output, err := server.runShellCommand(context.Background(), nil, input)
				return result, output.runTaskOutput, err
			},
		},
		{
			name:    "start shell command",
			payload: `{"command":"touch started","write_scope":[]}`,
			call: func(server *Server, payload string) (*mcp.CallToolResult, runTaskOutput, error) {
				var input startShellCommandInput
				if err := json.Unmarshal([]byte(payload), &input); err != nil {
					return nil, runTaskOutput{}, fmt.Errorf("decode start_shell_command input: %w", err)
				}
				if input.WriteScope == nil {
					return nil, runTaskOutput{}, errors.New("decoded explicit empty write_scope is nil")
				}
				return server.startShellCommand(context.Background(), nil, input)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			server := newShellTestServer(t, root, policy.ShellEnabled)
			result, receipt, err := test.call(server, test.payload)
			if err != nil || result == nil || !result.IsError || receipt.Error == nil ||
				!strings.Contains(receipt.Error.Message, "list must not be empty") {
				t.Fatalf(
					"explicit empty write_scope = %#v, %#v, %v; want MCP empty-list error",
					result,
					receipt,
					err,
				)
			}
			if receipt.RunID != "" {
				t.Fatalf("explicit empty write_scope created run %q", receipt.RunID)
			}
			if _, statErr := os.Lstat(filepath.Join(root, "started")); !os.IsNotExist(statErr) {
				t.Fatalf("explicit empty write_scope started a process: %v", statErr)
			}
			runs, listErr := server.store.ListRecent(1)
			if listErr != nil || len(runs.Runs) != 0 {
				t.Fatalf("explicit empty write_scope created ledger entries = %#v, %v", runs.Runs, listErr)
			}
		})
	}
}

func TestEscapingWriteScopeRejectsBeforeRunStart(t *testing.T) {
	tests := []struct {
		call func(*Server, string) (*mcp.CallToolResult, runTaskOutput, error)
		name string
	}{
		{
			name: "run task",
			call: func(server *Server, _ string) (*mcp.CallToolResult, runTaskOutput, error) {
				return server.runTask(context.Background(), nil, runTaskInput{
					ProjectPath: ".",
					TaskID:      "missing:task",
					WriteScope:  []string{"../outside"},
				})
			},
		},
		{
			name: "start task",
			call: func(server *Server, _ string) (*mcp.CallToolResult, runTaskOutput, error) {
				return server.startTask(context.Background(), nil, startTaskInput{
					ProjectPath: ".",
					TaskID:      "missing:task",
					WriteScope:  []string{"../outside"},
				})
			},
		},
		{
			name: "run shell command",
			call: func(server *Server, marker string) (*mcp.CallToolResult, runTaskOutput, error) {
				result, output, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
					Command:    shellBlockMarkerCommand(marker),
					WriteScope: []string{"../outside"},
				})
				return result, output.runTaskOutput, err
			},
		},
		{
			name: "start shell command",
			call: func(server *Server, marker string) (*mcp.CallToolResult, runTaskOutput, error) {
				return server.startShellCommand(context.Background(), nil, startShellCommandInput{
					Command:    shellBlockMarkerCommand(marker),
					WriteScope: []string{"../outside"},
				})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			marker := filepath.Join(root, "started")
			server := newShellTestServer(t, root, policy.ShellEnabled)
			result, receipt, err := test.call(server, marker)
			if err != nil || result == nil || !result.IsError || receipt.Error == nil ||
				!strings.Contains(receipt.Error.Message, "escapes the worktree root") {
				t.Fatalf("escaping write_scope = %#v, %#v, %v; want MCP error", result, receipt, err)
			}
			if receipt.RunID != "" {
				t.Fatalf("escaping write_scope created run %q", receipt.RunID)
			}
			if _, statErr := os.Lstat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("escaping write_scope started a process: %v", statErr)
			}
			runs, listErr := server.store.ListRecent(1)
			if listErr != nil || len(runs.Runs) != 0 {
				t.Fatalf("escaping write_scope created ledger entries = %#v, %v", runs.Runs, listErr)
			}
		})
	}
}

func TestScopedRunRejectsSymlinkedTempRoot(t *testing.T) {
	fixtureRoot := t.TempDir()
	root := filepath.Join(fixtureRoot, "worktree")
	allowed := filepath.Join(root, "allowed")
	temporaryTarget := filepath.Join(fixtureRoot, "real-tmp")
	if err := os.MkdirAll(allowed, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(temporaryTarget, 0o750); err != nil {
		t.Fatal(err)
	}
	temporaryLink := filepath.Join(fixtureRoot, "tmp-link")
	if err := os.Symlink(temporaryTarget, temporaryLink); err != nil {
		t.Skipf("create temporary-directory symlink: %v", err)
	}
	setTestTempDir(t, temporaryLink)
	server := newShellTestServer(t, root, policy.ShellEnabled)
	marker := filepath.Join(allowed, "started")
	wantLink := strconv.Quote(temporaryLink)

	result, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: "touch allowed/started", WriteScope: []string{"allowed"}},
	)
	if err != nil || result != nil || receipt.Status != runstore.StatusSpawnError ||
		!strings.Contains(receipt.Message, wantLink) ||
		!strings.Contains(receipt.Message, "is a symbolic link; declare its target instead") {
		t.Fatalf(
			"scoped run with symlinked TMPDIR = %#v, %#v, %v; want named spawn_error",
			result,
			receipt,
			err,
		)
	}
	if _, statErr := os.Lstat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("scoped run with symlinked TMPDIR started a process: %v", statErr)
	}
}

func TestScopedRunRejectsTempRootContainingDeclaredPath(t *testing.T) {
	fixtureRoot := t.TempDir()
	temporaryRoot := filepath.Join(fixtureRoot, "tmp")
	root := filepath.Join(temporaryRoot, "wt")
	allowed := filepath.Join(root, "allowed")
	if err := os.MkdirAll(allowed, 0o750); err != nil {
		t.Fatal(err)
	}
	setTestTempDir(t, temporaryRoot)
	server := newShellTestServer(t, root, policy.ShellEnabled)
	marker := filepath.Join(allowed, "started")
	resolvedTemporaryRoot, err := filepath.EvalSymlinks(temporaryRoot)
	if err != nil {
		t.Fatal(err)
	}
	resolvedDeclaredRoot, err := filepath.EvalSymlinks(allowed)
	if err != nil {
		t.Fatal(err)
	}
	wantTemporaryRoot := strconv.Quote(resolvedTemporaryRoot)
	wantDeclaredRoot := strconv.Quote(resolvedDeclaredRoot)

	result, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: "touch allowed/started", WriteScope: []string{"allowed"}},
	)
	if err != nil || result != nil || receipt.Status != runstore.StatusSpawnError ||
		!strings.Contains(receipt.Message, wantTemporaryRoot) ||
		!strings.Contains(receipt.Message, wantDeclaredRoot) ||
		!strings.Contains(receipt.Message, "contains or equals") {
		t.Fatalf(
			"scoped run below TMPDIR = %#v, %#v, %v; want named containment spawn_error",
			result,
			receipt,
			err,
		)
	}
	if _, statErr := os.Lstat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("scoped run below TMPDIR started a process: %v", statErr)
	}
}

//nolint:gocyclo // One integration flow proves the runner-owned path reaches the receipt.
func TestAgentWriteScopeComesFromRunner(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("write scope enforcement is available only on darwin")
	}
	fixtureRoot := t.TempDir()
	root := filepath.Join(fixtureRoot, "worktree")
	temporaryRoot := filepath.Join(fixtureRoot, "tmp")
	agentStateRoot := filepath.Join(fixtureRoot, "codex-home")
	for _, path := range []string{filepath.Join(root, ".git"), temporaryRoot, agentStateRoot} {
		if err := os.MkdirAll(path, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", temporaryRoot)
	t.Setenv("CODEX_HOME", agentStateRoot)
	if err := os.Mkdir(filepath.Join(root, "allowed"), 0o750); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(agentrunner.Registration(
		"/usr/bin/false",
		"/usr/bin/false",
		"/usr/bin/false",
		"/usr/bin/false",
		"/usr/bin/false",
	))
	if err != nil {
		t.Fatal(err)
	}
	candidate, ok := runners.Get("agent")
	if !ok {
		t.Fatal("agent runner is absent")
	}
	tasks, err := candidate.ListTasks(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	var task runner.Task
	for _, listed := range tasks {
		if listed.ID == "agent:codex" {
			task = listed
			break
		}
	}
	provider, ok := candidate.(runner.WriteScopeProvider)
	if !ok || task.ID == "" {
		t.Fatalf("agent runner/task does not expose write scope: %T, %#v", candidate, task)
	}
	required, err := provider.TaskWriteScope(task)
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
	result, receipt, err := server.startTask(
		context.Background(),
		nil,
		startTaskInput{
			ProjectPath: ".",
			TaskID:      task.ID,
			Arguments:   []string{"prompt"},
			WriteScope:  []string{"allowed"},
		},
	)
	if err != nil || result != nil || receipt.RunID == "" {
		t.Fatalf("startTask with runner write scope = %#v, %#v, %v", result, receipt, err)
	}
	scope, err := writescope.Resolve(
		root,
		[]string{"allowed"},
		append([]string{os.TempDir()}, required...),
	)
	if err != nil {
		t.Fatal(err)
	}
	if want := scope.Roots(); !slices.Equal(receipt.WriteScope, want) {
		t.Fatalf(
			"agent receipt write_scope = %q, want runner-provided roots %q",
			receipt.WriteScope,
			want,
		)
	}
	_, waited, err := server.waitRun(context.Background(), nil, waitRunInput{RunID: receipt.RunID})
	if err != nil || waited.Status != runstore.StatusNonzero {
		t.Fatalf("waitRun for agent fixture = %#v, %v", waited, err)
	}
}

func TestTaskRunBuildsScopedCommandOnlyForWriteScope(t *testing.T) {
	root := t.TempDir()
	candidate := &scopedCommandTrackingRunner{}
	server := newRunnerTestServer(t, root, candidate)

	_, _, err := server.runTask(context.Background(), nil, runTaskInput{
		ProjectPath: ".",
		TaskID:      "fake:echo",
		WriteScope:  []string{"."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.scopedBuildCalls != 1 || candidate.buildCalls != 0 {
		t.Fatalf(
			"scoped launch build calls = scoped %d, unscoped %d; want 1, 0",
			candidate.scopedBuildCalls,
			candidate.buildCalls,
		)
	}

	_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
		ProjectPath: ".",
		TaskID:      "fake:echo",
	})
	if err != nil || !receipt.OK {
		t.Fatalf("unscoped runTask = %#v, %v", receipt, err)
	}
	if candidate.scopedBuildCalls != 1 || candidate.buildCalls != 1 {
		t.Fatalf(
			"calls after unscoped launch = scoped %d, unscoped %d; want 1, 1",
			candidate.scopedBuildCalls,
			candidate.buildCalls,
		)
	}
}

func TestScopedTaskRunRejectsCommandThatCannotBeWrapped(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec wrap refusal is available only on darwin")
	}
	fixtureRoot := t.TempDir()
	root := filepath.Join(fixtureRoot, "worktree")
	temporaryRoot := filepath.Join(fixtureRoot, "tmp")
	for _, path := range []string{root, temporaryRoot} {
		if err := os.Mkdir(path, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TMPDIR", temporaryRoot)
	marker := filepath.Join(root, "started")
	candidate := &scopedCommandTrackingRunner{marker: marker}
	server := newRunnerTestServer(t, root, candidate)

	result, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
		ProjectPath: ".",
		TaskID:      "fake:echo",
		WriteScope:  []string{"."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result != nil || receipt.OK || receipt.Status != runstore.StatusSpawnError ||
		!strings.Contains(receipt.Message, "already wrapped") {
		t.Errorf("unwrappable scoped command receipt = %#v, %#v; want spawn_error", result, receipt)
	}
	if _, statErr := os.Lstat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("unwrappable scoped command started process; marker error: %v", statErr)
	}
}

func TestRunShellCommandDefaultsToWorkspaceRoot(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand()},
	)
	if err != nil || !receipt.OK || receipt.Status != runstore.StatusOK {
		t.Fatalf("runShellCommand = %#v, %v", receipt, err)
	}
	_, run, err := server.getRun(context.Background(), nil, getRunInput{RunID: receipt.RunID})
	if err != nil || run.Run.ProjectPath != "." || run.Run.CWD != root {
		t.Fatalf("root shell run metadata = %#v, %v", run.Run, err)
	}
}

//nolint:gocyclo // This test keeps receipt, ledger, get, and list identity assertions together.
func TestRunPersistsCanonicalLinkedWorktreeIdentity(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(base, "main")
	worktreeDir := filepath.Join(base, "linked")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "feature")
	for path, contents := range map[string]string{
		filepath.Join(entryDir, "gitdir"):  filepath.Join(worktreeDir, ".git") + "\n",
		filepath.Join(worktreeDir, ".git"): "gitdir: " + entryDir + "\n",
	} {
		if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		if writeErr := os.WriteFile(path, []byte(contents), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	server := newShellTestServer(t, worktreeDir, policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand()},
	)
	if err != nil || !receipt.OK {
		t.Fatalf("worktree run receipt = %#v, %v", receipt, err)
	}
	if receipt.WorktreeRoot != worktreeDir {
		t.Fatalf("completed receipt worktree root = %q, want %q", receipt.WorktreeRoot, worktreeDir)
	}
	meta, err := server.store.Get(receipt.RunID)
	if err != nil || meta.WorktreeRoot != worktreeDir || meta.CWD != worktreeDir {
		t.Fatalf("persisted worktree metadata = %#v, %v", meta, err)
	}
	_, fetched, err := server.getRun(
		context.Background(),
		nil,
		getRunInput{RunID: receipt.RunID},
	)
	if err != nil || fetched.Run.WorktreeRoot != worktreeDir {
		t.Fatalf("fetched worktree metadata = %#v, %v", fetched.Run, err)
	}
	_, listed, err := server.listRuns(context.Background(), nil, listRunsInput{})
	if err != nil || len(listed.Runs) != 1 || listed.Runs[0].WorktreeRoot != worktreeDir {
		t.Fatalf("listed worktree runs = %#v, %v", listed.Runs, err)
	}
}

//nolint:gocyclo // The table checks three public read surfaces for each identity state.
func TestPersistedRunAPIsRequireMatchingWorktreeIdentity(t *testing.T) {
	for _, testCase := range []struct {
		mutate    func(map[string]any, string)
		name      string
		wantError bool
	}{
		{
			name: "missing",
			mutate: func(metadata map[string]any, _ string) {
				delete(metadata, "worktree_root")
			},
			wantError: true,
		},
		{
			name: "mismatched",
			mutate: func(metadata map[string]any, root string) {
				metadata["worktree_root"] = filepath.Join(root, "other-worktree")
			},
			wantError: true,
		},
		{
			name:   "matching",
			mutate: func(map[string]any, string) {},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			server := newShellTestServer(t, root, policy.ShellEnabled)
			handle, err := server.store.Begin(runstore.Meta{TaskID: "just:identity"})
			if err != nil {
				t.Fatal(err)
			}
			if _, writeErr := handle.Stdout().Write([]byte("identity-log")); writeErr != nil {
				t.Fatal(writeErr)
			}
			if finishErr := handle.Finish(
				runstore.StatusOK,
				0,
				"",
				false,
				false,
			); finishErr != nil {
				t.Fatal(finishErr)
			}
			metaPath := filepath.Join(server.store.LogRoot(), handle.Meta.RunID, "meta.json")
			data, err := os.ReadFile(metaPath)
			if err != nil {
				t.Fatal(err)
			}
			var metadata map[string]any
			if decodeErr := json.Unmarshal(data, &metadata); decodeErr != nil {
				t.Fatal(decodeErr)
			}
			testCase.mutate(metadata, root)
			data, err = json.Marshal(metadata)
			if err != nil {
				t.Fatal(err)
			}
			if writeErr := os.WriteFile(metaPath, data, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}

			getResult, getOutput, err := server.getRun(
				context.Background(),
				nil,
				getRunInput{RunID: handle.Meta.RunID},
			)
			if err != nil {
				t.Fatal(err)
			}
			listResult, listOutput, err := server.listRuns(
				context.Background(),
				nil,
				listRunsInput{},
			)
			if err != nil {
				t.Fatal(err)
			}
			statusResult, statusOutput, err := server.getRunStatus(
				context.Background(),
				nil,
				getRunStatusInput{RunID: handle.Meta.RunID},
			)
			if err != nil {
				t.Fatal(err)
			}
			logsResult, logsOutput, err := server.getRunLogs(
				context.Background(),
				nil,
				getRunLogsInput{
					RunID:  handle.Meta.RunID,
					Stream: "stdout",
					Limit:  64,
				},
			)
			if err != nil {
				t.Fatal(err)
			}
			if testCase.wantError {
				for name, result := range map[string]*mcp.CallToolResult{
					"get_run":        getResult,
					"get_run_logs":   logsResult,
					"get_run_status": statusResult,
				} {
					if result == nil || !result.IsError {
						t.Errorf("%s result = %#v, want MCP error", name, result)
					}
				}
				if getOutput.Error == nil || logsOutput.Error == nil ||
					statusOutput.Error == nil {
					t.Fatalf(
						"identity errors = %#v, %#v, %#v",
						getOutput.Error,
						logsOutput.Error,
						statusOutput.Error,
					)
				}
				if listResult != nil || listOutput.Error != nil ||
					len(listOutput.Runs) != 0 || listOutput.Scanned != 1 ||
					listOutput.SkippedIdentity != 1 {
					t.Fatalf("identity list output = %#v, %#v", listResult, listOutput)
				}
				return
			}
			if getResult != nil || logsResult != nil || listResult != nil || statusResult != nil ||
				getOutput.Run.WorktreeRoot != server.workspace.WorktreeRoot() ||
				logsOutput.Data != "identity-log" ||
				len(listOutput.Runs) != 1 ||
				listOutput.Runs[0].WorktreeRoot != server.workspace.WorktreeRoot() ||
				statusOutput.WorktreeRoot != server.workspace.WorktreeRoot() {
				t.Fatalf(
					"matching outputs = %#v, %#v, %#v, %#v",
					getOutput,
					logsOutput,
					listOutput,
					statusOutput,
				)
			}
		})
	}
}

//nolint:gocyclo // The mixed ledger setup and output assertions form one scenario.
func TestListRunsSkipsMissingAndForeignWorktreeIdentities(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	valid, err := server.store.Begin(runstore.Meta{TaskID: "just:valid"})
	if err != nil {
		t.Fatal(err)
	}
	if finishErr := valid.Finish(runstore.StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}
	for _, testCase := range []struct {
		mutate func(map[string]any)
		name   string
	}{
		{
			name: "missing",
			mutate: func(metadata map[string]any) {
				delete(metadata, "worktree_root")
			},
		},
		{
			name: "foreign",
			mutate: func(metadata map[string]any) {
				metadata["worktree_root"] = filepath.Join(root, "foreign-worktree")
			},
		},
	} {
		handle, beginErr := server.store.Begin(runstore.Meta{TaskID: "just:" + testCase.name})
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		if finishErr := handle.Finish(
			runstore.StatusOK,
			0,
			"",
			false,
			false,
		); finishErr != nil {
			t.Fatal(finishErr)
		}
		metaPath := filepath.Join(server.store.LogRoot(), handle.Meta.RunID, "meta.json")
		data, readErr := os.ReadFile(metaPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var metadata map[string]any
		if decodeErr := json.Unmarshal(data, &metadata); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		testCase.mutate(metadata)
		data, marshalErr := json.Marshal(metadata)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := os.WriteFile(metaPath, data, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}

	result, output, err := server.listRuns(context.Background(), nil, listRunsInput{})
	if err != nil || result != nil || output.Error != nil ||
		len(output.Runs) != 1 || output.Runs[0].RunID != valid.Meta.RunID ||
		output.Scanned != 3 || output.SkippedIdentity != 2 {
		t.Fatalf("list_runs = %#v, %#v, %v", result, output, err)
	}
}

func TestListRunsReportsUnreadableMetadataSkips(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	valid, err := server.store.Begin(runstore.Meta{TaskID: "just:valid"})
	if err != nil {
		t.Fatal(err)
	}
	if finishErr := valid.Finish(runstore.StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}
	id := uuid.Must(uuid.NewV7()).String()
	if id <= valid.Meta.RunID {
		t.Fatal("new UUIDv7 is not newer than the valid run")
	}
	if mkdirErr := os.Mkdir(filepath.Join(server.store.LogRoot(), id), 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}

	result, output, err := server.listRuns(context.Background(), nil, listRunsInput{})
	if err != nil || result != nil || output.Error != nil ||
		len(output.Runs) != 1 || output.Runs[0].RunID != valid.Meta.RunID ||
		output.Scanned != 2 || output.SkippedMetadata != 1 ||
		output.SkippedIdentity != 0 {
		t.Fatalf("list_runs = %#v, %#v, %v", result, output, err)
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"skipped_metadata":1`) {
		t.Fatalf("list_runs JSON = %s, want skipped_metadata", encoded)
	}
}

//nolint:gocyclo // The mixed ledger setup and output assertions form one scenario.
func TestListRunsReportsTrailingSkipsWhenLimitIsFilled(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	for range 2 {
		handle, err := server.store.Begin(runstore.Meta{TaskID: "just:foreign"})
		if err != nil {
			t.Fatal(err)
		}
		if finishErr := handle.Finish(runstore.StatusOK, 0, "", false, false); finishErr != nil {
			t.Fatal(finishErr)
		}
		metaPath := filepath.Join(server.store.LogRoot(), handle.Meta.RunID, "meta.json")
		data, readErr := os.ReadFile(metaPath)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var metadata map[string]any
		if decodeErr := json.Unmarshal(data, &metadata); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		metadata["worktree_root"] = filepath.Join(root, "foreign-worktree")
		data, marshalErr := json.Marshal(metadata)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if writeErr := os.WriteFile(metaPath, data, 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	id := uuid.Must(uuid.NewV7()).String()
	if mkdirErr := os.Mkdir(filepath.Join(server.store.LogRoot(), id), 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	valid, err := server.store.Begin(runstore.Meta{TaskID: "just:valid"})
	if err != nil {
		t.Fatal(err)
	}
	if finishErr := valid.Finish(runstore.StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}

	limit := 1
	result, output, err := server.listRuns(
		context.Background(),
		nil,
		listRunsInput{Limit: &limit},
	)
	if err != nil || result != nil || output.Error != nil || len(output.Runs) != 1 ||
		output.Runs[0].RunID != valid.Meta.RunID || output.Scanned != 4 ||
		output.SkippedMetadata != 1 ||
		output.SkippedIdentity != 2 || output.Truncated || output.NextCursor != "" {
		t.Fatalf("list_runs = %#v, %#v, %v", result, output, err)
	}
}

func TestReceiptForHandleUsesImmutableWorktreeIdentity(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "just:receipt-identity"})
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := handle.WorktreeRoot()
	handle.Meta.WorktreeRoot = filepath.Join(server.workspace.Root(), "spoofed")
	receipt := receiptForHandle(handle, executor.Result{RunID: handle.Meta.RunID})
	if receipt.WorktreeRoot != wantRoot {
		t.Fatalf("receipt worktree root = %q, want %q", receipt.WorktreeRoot, wantRoot)
	}
	if persistErr := handle.PersistRunning(); persistErr == nil {
		t.Fatal("mutated handle identity was persisted")
	}
	handle.Meta.WorktreeRoot = wantRoot
	if finishErr := handle.Finish(runstore.StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}
}

func TestRejectedReceiptForHandleUsesMutableAIProfile(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	originalProfile := aiprofile.Profile{}
	handle, err := server.store.Begin(runstore.Meta{
		TaskID:    "just:receipt-profile",
		AIProfile: originalProfile,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := server.reject(handle, errors.New("profile rejection"))
	wantReceiptProfile := mustTestAIProfile(t, "codex")
	handle.Meta.AIProfile = wantReceiptProfile
	receipt := receiptForHandle(handle, result)
	if receipt.Status != runstore.StatusSpawnError || receipt.ExitCode == nil ||
		*receipt.ExitCode != -1 || receipt.AIProfile != wantReceiptProfile {
		t.Fatalf(
			"rejected receipt = %#v, want mutable handle profile %#v",
			receipt,
			wantReceiptProfile,
		)
	}
	persisted, err := server.store.Get(handle.Meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.AIProfile != originalProfile {
		t.Fatalf(
			"persisted AI profile = %#v, want original profile %#v",
			persisted.AIProfile,
			originalProfile,
		)
	}
}

func TestAIProfileJSONShapeInReceiptAndPersistedMetadata(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	profile := mustTestAIProfile(t, "codex")
	handle, err := server.store.Begin(runstore.Meta{
		TaskID:    "just:profile-json",
		AIProfile: profile,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if finishErr := handle.Finish(
			runstore.StatusOK,
			0,
			"",
			false,
			false,
		); finishErr != nil {
			t.Errorf("finish profile JSON fixture: %v", finishErr)
		}
	}()

	receiptJSON, err := json.Marshal(
		receiptForHandle(handle, executor.Result{RunID: handle.Meta.RunID}),
	)
	if err != nil {
		t.Fatal(err)
	}
	metadataJSON, err := os.ReadFile(
		filepath.Join(server.store.LogRoot(), handle.Meta.RunID, "meta.json"),
	)
	if err != nil {
		t.Fatal(err)
	}
	wantProfile := map[string]string{
		"family":          "codex",
		"profile_id":      "jmw/codex",
		"profile_version": "1",
		"transport":       "mcp-stdio",
	}
	for _, testCase := range []struct {
		name    string
		encoded []byte
	}{
		{name: "MCP receipt", encoded: receiptJSON},
		{name: "persisted meta.json", encoded: metadataJSON},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(testCase.encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			profileJSON, ok := envelope["ai_profile"]
			if !ok {
				t.Fatalf("outer JSON keys = %#v, want exact key ai_profile", envelope)
			}
			var gotProfile map[string]string
			if err := json.Unmarshal(profileJSON, &gotProfile); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotProfile, wantProfile) {
				t.Fatalf("ai_profile = %#v, want exactly %#v", gotProfile, wantProfile)
			}
		})
	}
}

// TestUndeclaredAIProfileIsAbsentFromReceiptAndPersistedMetadata pins that a
// server started without --ai presents no profile at all: neither the MCP
// receipt nor meta.json carries an ai_profile key.
func TestUndeclaredAIProfileIsAbsentFromReceiptAndPersistedMetadata(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "just:undeclared-profile-json"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if finishErr := handle.Finish(
			runstore.StatusOK,
			0,
			"",
			false,
			false,
		); finishErr != nil {
			t.Errorf("finish undeclared profile fixture: %v", finishErr)
		}
	}()

	receiptJSON, err := json.Marshal(
		receiptForHandle(handle, executor.Result{RunID: handle.Meta.RunID}),
	)
	if err != nil {
		t.Fatal(err)
	}
	metadataJSON, err := os.ReadFile(
		filepath.Join(server.store.LogRoot(), handle.Meta.RunID, "meta.json"),
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		name    string
		encoded []byte
	}{
		{name: "MCP receipt", encoded: receiptJSON},
		{name: "persisted meta.json", encoded: metadataJSON},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(testCase.encoded, &envelope); err != nil {
				t.Fatal(err)
			}
			if profileJSON, found := envelope["ai_profile"]; found {
				t.Fatalf("ai_profile = %s, want no key for an undeclared profile", profileJSON)
			}
		})
	}
}

func mustTestAIProfile(t *testing.T, family string) aiprofile.Profile {
	t.Helper()
	profile, err := aiprofile.Parse(family)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func TestRunShellCommandCanonicalizesWorkingDirectoryBeforeRecordingHistory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	server := newShellTestServer(t, root, policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand(), WorkingDirectory: "nested/.."},
	)
	if err != nil || !receipt.OK {
		t.Fatalf("runShellCommand = %#v, %v", receipt, err)
	}
	_, stored, err := server.getRun(context.Background(), nil, getRunInput{RunID: receipt.RunID})
	if err != nil || stored.Run.ProjectPath != "." || stored.Run.CWD != root {
		t.Fatalf("canonical shell metadata = %#v, %v", stored.Run, err)
	}
}

func TestStartShellCommandReportsLedgerCreationFailureAsMCPError(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	if err := os.RemoveAll(server.store.LogRoot()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(server.store.LogRoot(), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, output, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: shellOutputCommand()},
	)
	if err != nil || result == nil || !result.IsError || output.Error == nil {
		t.Fatalf("start without a ledger = %#v, %#v, %v", result, output, err)
	}
}

// TestSynchronousRunSurvivesAnAbandonedCall covers a client that gives up on a
// long call: Codex cancels it after 300 seconds. The run goes on, the ledger
// lists it, and wait_run gets its result.
func TestSynchronousRunSurvivesAnAbandonedCall(t *testing.T) {
	for _, tool := range []string{"run_task", "run_shell_command"} {
		t.Run(tool, func(t *testing.T) {
			server := newTaskTimeoutTestServer(t)
			withMCPClientSession(t, server, func(session *mcp.ClientSession) {
				args := taskTimeoutArguments(tool)
				args["max_wait_ms"] = -1
				ctx, abandon := context.WithCancel(t.Context())
				defer abandon()
				returned := make(chan error, 1)
				go func() {
					_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
					returned <- err
				}()
				runID := startedRunID(t, session)
				abandon()
				if err := <-returned; !errors.Is(err, context.Canceled) {
					t.Fatalf("abandoned %s = %v, want a cancelled call", tool, err)
				}
				// The cancellation is a notification: give the server time to act on it.
				time.Sleep(100 * time.Millisecond)
				status := callToolOutput(t, session, "wait_run", map[string]any{
					"run_id": runID, "max_wait_ms": 0,
				})
				if status["status"] != string(runstore.StatusRunning) || status["process_alive"] != true {
					t.Fatalf("run after its call was abandoned = %#v, want it running", status)
				}
				stopped := callToolOutput(t, session, "stop_run", map[string]any{"run_id": runID})
				if stopped["status"] != string(runstore.StatusCancelled) {
					t.Fatalf("stop_run = %#v, want cancelled", stopped)
				}
			})
		})
	}
}

// startedRunID waits until the only run of the ledger has a process.
func startedRunID(t *testing.T, session *mcp.ClientSession) string {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		listed := callToolOutput(t, session, "list_runs", nil)
		if runs, ok := listed["runs"].([]any); ok && len(runs) == 1 {
			runID := listedLaunchingRunID(t, listed)
			status := callToolOutput(t, session, "get_run_status", map[string]any{"run_id": runID})
			if status["process_alive"] == true {
				return runID
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no run with a process appeared in the ledger")
	return ""
}

func TestShellCommandRunsWithTheServersPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the command is a POSIX shell command")
	}
	t.Setenv("SHELL", "/bin/sh")
	want := t.TempDir() + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", want)
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: `printf %s "$PATH"`, TailBytes: new(int64(65536))},
	)
	if err != nil || !receipt.OK || receipt.StdoutTail != want {
		t.Fatalf("PATH of a shell command = %#v, %v, want %q", receipt, err, want)
	}
}

//nolint:gocyclo // This test deliberately verifies the whole recovery sequence.
func TestRunShellCommandPromotionCanBeRecoveredAndStopped(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	maxWait := int64(10)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellLongOutputCommand(), MaxWaitMS: &maxWait},
	)
	if err != nil ||
		receipt.RunID == "" ||
		receipt.Status != runstore.StatusRunning ||
		!receipt.Promoted ||
		receipt.Completed == nil ||
		*receipt.Completed {
		t.Fatalf("promoted shell command = %#v, %v", receipt, err)
	}
	requireExitCodeAbsent(t, "promoted receipt", receipt)
	_, persisted, err := server.getRun(context.Background(), nil, getRunInput{RunID: receipt.RunID})
	if err != nil ||
		persisted.Run.ProjectPath != "." ||
		persisted.Run.TaskID != "shell:command" ||
		persisted.Run.CWD != root ||
		persisted.Run.PID == 0 {
		t.Fatalf("running metadata = %#v, %v", persisted, err)
	}
	_, listed, err := server.listRuns(
		context.Background(),
		nil,
		listRunsInput{Status: []string{"running"}, ProjectPath: ".", TaskID: "shell:command"},
	)
	if err != nil || len(listed.Runs) == 0 || listed.Runs[0].RunID != receipt.RunID {
		t.Fatalf("running runs = %#v, %v", listed, err)
	}
	wait := int64(1)
	_, waiting, err := server.waitRun(
		context.Background(),
		nil,
		waitRunInput{RunID: receipt.RunID, MaxWaitMS: &wait},
	)
	if err != nil ||
		waiting.Completed == nil ||
		*waiting.Completed ||
		waiting.Status != runstore.StatusRunning {
		t.Fatalf("wait timeout = %#v, %v", waiting, err)
	}
	requireExitCodeAbsent(t, "wait_run timeout receipt", waiting)
	_, stopped, err := server.stopRun(
		context.Background(),
		nil,
		stopRunInput{RunID: receipt.RunID},
	)
	if err != nil ||
		stopped.Completed == nil ||
		!*stopped.Completed ||
		stopped.Status != runstore.StatusCancelled ||
		stopped.ExitCode == nil {
		t.Fatalf("stopped run = %#v, %v", stopped, err)
	}
}

// TestResultForMetaCarriesExitCodeOnlyOnceFinished covers the receipt built from
// persisted metadata: a run another server owns, or one read back from the ledger.
func TestResultForMetaCarriesExitCodeOnlyOnceFinished(t *testing.T) {
	requireExitCodeAbsent(
		t,
		"running receipt from metadata",
		resultForMeta(runstore.Meta{RunID: "running", Status: runstore.StatusRunning}),
	)
	for _, meta := range []runstore.Meta{
		{RunID: "ok", Status: runstore.StatusOK, ExitCode: 0},
		{RunID: "nonzero", Status: runstore.StatusNonzero, ExitCode: 7},
	} {
		encoded, err := json.Marshal(resultForMeta(meta))
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf(`"exit_code":%d`, meta.ExitCode); !strings.Contains(
			string(encoded),
			want,
		) {
			t.Fatalf("%s receipt from metadata = %s, want %s", meta.Status, encoded, want)
		}
	}
}

// requireExitCodeAbsent fails when the receipt of an unfinished run serializes an
// exit_code, which a reader would take for the status of a process that has exited.
func requireExitCodeAbsent(t *testing.T, name string, receipt any) {
	t.Helper()
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), `"exit_code"`) {
		t.Fatalf("%s = %s, want no exit_code before the run finishes", name, encoded)
	}
}

//nolint:gocyclo // This test keeps pagination and input-contract assertions together.
func TestListRunsPaginatesAndExplainsStatusValues(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	for range 3 {
		handle, err := server.store.Begin(runstore.Meta{ProjectPath: ".", TaskID: "just:page"})
		if err != nil {
			t.Fatal(err)
		}
		if err := handle.Finish(runstore.StatusOK, 0, "", false, false); err != nil {
			t.Fatal(err)
		}
	}
	limit := 2
	_, first, err := server.listRuns(context.Background(), nil, listRunsInput{Limit: &limit})
	if err != nil || len(first.Runs) != 2 || !first.Truncated || first.NextCursor == "" {
		t.Fatalf("first list page = %#v, %v", first, err)
	}
	_, second, err := server.listRuns(
		context.Background(),
		nil,
		listRunsInput{Limit: &limit, Cursor: first.NextCursor},
	)
	if err != nil || len(second.Runs) != 1 || second.Truncated {
		t.Fatalf("second list page = %#v, %v", second, err)
	}
	if second.Runs[0].RunID == first.Runs[0].RunID || second.Runs[0].RunID == first.Runs[1].RunID {
		t.Fatalf("list cursor repeated a run: first=%#v second=%#v", first.Runs, second.Runs)
	}
	result, invalid, err := server.listRuns(
		context.Background(),
		nil,
		listRunsInput{Status: []string{"bad"}},
	)
	if err != nil || result == nil || !result.IsError || invalid.Error == nil ||
		!strings.Contains(invalid.Error.Message, "spawn_error") {
		t.Fatalf("invalid status = %#v, %#v, %v", result, invalid, err)
	}
}

func TestRunShellCommandPreCancelledDoesNotStartProcess(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, receipt, err := server.runShellCommand(
		ctx,
		nil,
		runShellCommandInput{Command: "echo started > marker"},
	)
	if err != nil || receipt.Status != runstore.StatusCancelled {
		t.Fatalf("pre-cancelled shell command = %#v, %v", receipt, err)
	}
	if receipt.WorktreeRoot != server.workspace.WorktreeRoot() {
		t.Fatalf(
			"cancelled receipt worktree root = %q, want %q",
			receipt.WorktreeRoot,
			server.workspace.WorktreeRoot(),
		)
	}
	if _, statErr := os.Stat(filepath.Join(root, "marker")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("marker stat error = %v, want not exist", statErr)
	}
}

func TestRunShellCommandRejectionReportsWorktreeRoot(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{
			Command:          shellOutputCommand(),
			WorkingDirectory: "../outside",
		},
	)
	if err != nil || receipt.Status != runstore.StatusSpawnError {
		t.Fatalf("rejected shell command = %#v, %v", receipt, err)
	}
	if receipt.WorktreeRoot != server.workspace.WorktreeRoot() {
		t.Fatalf(
			"rejected receipt worktree root = %q, want %q",
			receipt.WorktreeRoot,
			server.workspace.WorktreeRoot(),
		)
	}
}

// The SDK validates the structured output of an error result against the
// published schema, which requires worktree_root; in-process handler calls skip
// that check, so only a client session proves the rejection reaches the caller.
func TestEarlyRejectionsReachMCPClientWithWorktreeRoot(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	cases := []struct {
		tool    string
		args    map[string]any
		message string
	}{
		{
			"run_task",
			map[string]any{"project_path": ".", "task_id": "just:x", "tail_bytes": 65537},
			"tail_bytes",
		},
		{
			"run_task",
			map[string]any{"project_path": ".", "task_id": "just:x", "max_wait_ms": -2},
			"max_wait_ms",
		},
		{
			"start_task",
			map[string]any{"project_path": ".", "task_id": "just:x", "write_scope": []string{}},
			"write_scope",
		},
		{
			"run_shell_command",
			map[string]any{"command": "true", "write_scope": []string{}},
			"write_scope",
		},
		{
			"start_shell_command",
			map[string]any{"command": "true", "write_scope": []string{}},
			"write_scope",
		},
		{"get_run_status", map[string]any{"run_id": "missing"}, "invalid run_id"},
		{"wait_run", map[string]any{"run_id": "missing"}, "invalid run_id"},
		{"stop_run", map[string]any{"run_id": "missing"}, "invalid run_id"},
	}
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		for _, tc := range cases {
			result, err := session.CallTool(
				context.Background(),
				&mcp.CallToolParams{Name: tc.tool, Arguments: tc.args},
			)
			if err != nil || !result.IsError {
				t.Errorf("%s %v = %#v, %v; want a tool error result", tc.tool, tc.args, result, err)
				continue
			}
			output := decodeToolOutput(t, tc.tool, result)
			if output["worktree_root"] != server.workspace.WorktreeRoot() {
				t.Errorf("%s %v structured content = %#v", tc.tool, tc.args, result.StructuredContent)
				continue
			}
			toolErr, ok := output["error"].(map[string]any)
			if !ok {
				t.Errorf("%s %v structured content has no error: %#v", tc.tool, tc.args, output)
				continue
			}
			message, ok := toolErr["message"].(string)
			if !ok || !strings.Contains(message, tc.message) {
				t.Errorf(
					"%s %v error = %#v, want it to mention %q",
					tc.tool,
					tc.args,
					output["error"],
					tc.message,
				)
			}
		}
	})
}

func TestNewRejectsSubMillisecondTaskTimeout(t *testing.T) {
	root := t.TempDir()
	runners, err := runnertest.NewRegistry()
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
	config := Config{Shell: policy.ShellEnabled, Timeout: 500 * time.Microsecond}
	if _, err = New(workspaceRegistry, runners, store, config); err == nil {
		t.Fatal("sub-millisecond task timeout must be rejected")
	}
}

func TestNewValidatesServeDurations(t *testing.T) {
	root := t.TempDir()
	runners, err := runnertest.NewRegistry()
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
	defaults := map[string]time.Duration{
		"Timeout":      15 * time.Minute,
		"SyncDeadline": time.Minute,
		"Retention":    72 * time.Hour,
		"Grace":        2 * time.Second,
	}
	for _, configField := range reflect.VisibleFields(reflect.TypeFor[Config]()) {
		if configField.Type != reflect.TypeFor[time.Duration]() {
			continue
		}
		field := configField.Name
		for _, value := range []time.Duration{-time.Second, 0, 3 * time.Second} {
			t.Run(field+"/"+value.String(), func(t *testing.T) {
				config := Config{Shell: policy.ShellEnabled}
				reflect.ValueOf(&config).Elem().FieldByName(field).SetInt(int64(value))
				server, err := New(workspaceRegistry, runners, store, config)
				if value < 0 {
					want := fmt.Sprintf("Config.%s must not be negative, got %s", field, value)
					if field == "Timeout" {
						want = "task timeout must not be negative"
					}
					if err == nil || err.Error() != want {
						t.Fatalf("negative %s: error = %v, want %s", field, err, want)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				got := time.Duration(reflect.ValueOf(server.config).FieldByName(field).Int())
				want := value
				if value == 0 {
					var ok bool
					want, ok = defaults[field]
					if !ok {
						t.Fatalf("default for Config.%s is not covered", field)
					}
				}
				if got != want {
					t.Fatalf("%s = %s, want %s", field, got, want)
				}
			})
		}
	}
}

// setTestTempDir points os.TempDir at a fixture on every platform. Windows
// reads TMP and TEMP and never TMPDIR, so a POSIX-only override leaves the real
// user temp in place and the fixture silently decides nothing.
func setTestTempDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
}

func newShellTestServer(t testing.TB, root string, shell policy.Shell) *Server {
	t.Helper()
	return newShellTestServerAt(t, t.TempDir(), root, shell)
}

func newShellTestServerAt(t testing.TB, home, root string, shell policy.Shell) *Server {
	t.Helper()
	runners, err := runnertest.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	workspaceRegistry, err := workspace.NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := runstore.NewForWorktree(home, root, root)
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(workspaceRegistry, runners, store, Config{
		Shell:     shell,
		Timeout:   5 * time.Second,
		Retention: time.Hour,
		// Grace keeps its default: it bounds how long a finished run's output
		// is drained, and shell tests assert that output.
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func newRunnerTestServer(t *testing.T, root string, candidates ...runner.Runner) *Server {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	registrations := make([]runner.Registration, 0, len(candidates))
	for _, candidate := range candidates {
		registrations = append(registrations, testRegistration(candidate))
	}
	runners, err := runnertest.NewRegistry(registrations...)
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

func TestNewRejectsRunStoreFromAnotherRoot(t *testing.T) {
	registryRoot := t.TempDir()
	storeRoot := t.TempDir()
	runners, err := runnertest.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	workspaceRegistry, err := workspace.NewRegistry(registryRoot, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := runstore.NewForWorktree(t.TempDir(), storeRoot, storeRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(
		workspaceRegistry,
		runners,
		store,
		Config{Shell: policy.ShellEnabled},
	); err == nil ||
		!strings.Contains(err.Error(), "does not match run store root") {
		t.Fatalf("New error = %v, want root mismatch", err)
	}
}

func TestNewRejectsRunStoreFromAnotherWorktree(t *testing.T) {
	root := t.TempDir()
	runners, err := runnertest.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	workspaceRegistry, err := workspace.NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	store, err := runstore.NewForWorktree(t.TempDir(), root, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(
		workspaceRegistry,
		runners,
		store,
		Config{Shell: policy.ShellEnabled},
	); err == nil ||
		!strings.Contains(err.Error(), "does not match run store worktree root") {
		t.Fatalf("New error = %v, want worktree-root mismatch", err)
	}
}

func shellOutputCommand() string {
	command := "printf shell-output"
	if runtime.GOOS == "windows" {
		command = "echo shell-output"
	}
	return command
}

func shellSleepCommand() string {
	if runtime.GOOS == "windows" {
		return "ping -n 30 127.0.0.1 >NUL"
	}
	return "sleep 30"
}

func shellLongOutputCommand() string {
	if runtime.GOOS == "windows" {
		return "echo started & ping -n 30 127.0.0.1 >NUL"
	}
	return "printf started; sleep 30"
}

func assertShellRun(t *testing.T, server *Server, runID, root string) {
	t.Helper()
	_, run, err := server.getRun(context.Background(), nil, getRunInput{RunID: runID})
	if err != nil ||
		run.Run.Runner != "shell" ||
		run.Run.ProjectPath != "nested" ||
		run.Run.CWD != filepath.Join(root, "nested") {
		t.Fatalf("shell run metadata = %#v, %v", run.Run, err)
	}
	_, stdout, err := server.getRunLogs(
		context.Background(),
		nil,
		getRunLogsInput{RunID: runID, Stream: "stdout"},
	)
	if err != nil || !strings.Contains(stdout.Data, "shell-output") {
		t.Fatalf("shell stdout = %#v, %v", stdout, err)
	}
}

//nolint:gocyclo // This test keeps the normal-result and status-tool contracts together.
func TestUpdateNoticeKeepsPrimaryToolResultAndStatusIsFresh(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(testRegistration(handlerRunner{}))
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
	client := &versionTagClient{responses: [][]string{{"v0.2.0"}, {"v0.1.1"}, {"v0.1.1"}}}
	updates := updatecheck.New(updatecheck.Config{
		StatePath:      filepath.Join(store.StateRoot(), "version.json"),
		Endpoint:       "https://example.invalid/tags",
		CurrentVersion: version.Detect("v0.1.0", "(devel)"),
		Client:         client,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	updates.CheckNow(context.Background())
	server, err := New(workspaceRegistry, runners, store, Config{
		Shell:     policy.ShellEnabled,
		Timeout:   time.Second,
		Retention: time.Hour,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Updates:   updates,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, output, err := withUpdateNotification(server, server.listProjects)(
		context.Background(),
		nil,
		listProjectsInput{},
	)
	if err != nil || result == nil || len(result.Content) != 2 || len(output.Projects) != 1 {
		t.Fatalf("regular response = %#v, %#v, %v", result, output, err)
	}
	primary, ok := result.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(primary.Text, "projects") {
		t.Fatalf("primary response content = %#v", result.Content[0])
	}
	notice, ok := result.Content[1].(*mcp.TextContent)
	if !ok || !strings.Contains(notice.Text, "IMPORTANT FOR THE AGENT") {
		t.Fatalf("update notice content = %#v", result.Content[1])
	}

	_, firstStatus, err := server.versionStatus(context.Background(), nil, versionStatusInput{})
	if err != nil || firstStatus.UpdateType != "patch" {
		t.Fatalf("first version_status = %#v, %v", firstStatus, err)
	}
	_, secondStatus, err := server.versionStatus(context.Background(), nil, versionStatusInput{})
	if err != nil || secondStatus.UpdateType != "patch" || client.Calls() != 3 {
		t.Fatalf("second version_status = %#v, calls %d, %v", secondStatus, client.Calls(), err)
	}
}

func TestGitHubFailureDoesNotBreakRegularTool(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(testRegistration(handlerRunner{}))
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
	updates := updatecheck.New(updatecheck.Config{
		StatePath:      filepath.Join(store.StateRoot(), "version.json"),
		Endpoint:       "https://example.invalid/tags",
		CurrentVersion: version.Detect("v0.1.0", "(devel)"),
		Client:         errorHTTPClient{},
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	updates.CheckNow(context.Background())
	server, err := New(
		workspaceRegistry,
		runners,
		store,
		Config{Shell: policy.ShellEnabled, Updates: updates},
	)
	if err != nil {
		t.Fatal(err)
	}
	result, output, err := withUpdateNotification(server, server.listProjects)(
		context.Background(),
		nil,
		listProjectsInput{},
	)
	if err != nil || result != nil || len(output.Projects) != 1 {
		t.Fatalf("regular tool after GitHub failure = %#v, %#v, %v", result, output, err)
	}
}

type versionTagClient struct {
	responses [][]string
	mu        sync.Mutex
	calls     int
}

func (c *versionTagClient) Do(*http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	index := c.calls
	c.calls++
	if index >= len(c.responses) {
		index = len(c.responses) - 1
	}
	tags := make([]map[string]string, 0, len(c.responses[index]))
	for _, tag := range c.responses[index] {
		tags = append(tags, map[string]string{"name": tag})
	}
	payload, err := json.Marshal(tags)
	if err != nil {
		return nil, fmt.Errorf("encode test tags: %w", err)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(string(payload))),
	}, nil
}

func (c *versionTagClient) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type errorHTTPClient struct{}

func (errorHTTPClient) Do(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline")
}

func TestListTasksRunnerFilterKeepsNonRunnerIssues(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(root, "main")
	worktreeDir := filepath.Join(root, "linked")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "feature")
	for path, content := range map[string]string{
		filepath.Join(mainDir, ".git", "config"): "[core]\n\tbare = invalid\n",
		filepath.Join(worktreeDir, "justfile"):   "linked",
		filepath.Join(entryDir, "gitdir"):        filepath.Join(worktreeDir, ".git") + "\n",
		filepath.Join(worktreeDir, ".git"):       "gitdir: " + entryDir + "\n",
	} {
		if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		if writeErr := os.WriteFile(path, []byte(content), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	runners, err := runnertest.NewRegistry(
		testRegistration(issueRunner{name: "alpha"}),
		testRegistration(issueRunner{name: "beta"}),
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
		Shell:  policy.ShellEnabled,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, testCase := range []struct {
		selected string
		excluded string
	}{
		{selected: "alpha", excluded: "beta"},
		{selected: "beta", excluded: "alpha"},
	} {
		t.Run(testCase.selected, func(t *testing.T) {
			_, output, listErr := server.listTasks(
				context.Background(),
				nil,
				listTasksInput{ProjectPath: "linked", Runner: testCase.selected},
			)
			if listErr != nil {
				t.Fatal(listErr)
			}
			if issue := output.Errors["worktree"]; !strings.Contains(issue, "unsupported boolean value") {
				t.Fatalf("worktree issue = %q, want classification error", issue)
			}
			if issue := output.Errors[testCase.selected]; issue != testCase.selected+" runner failed" {
				t.Fatalf("selected runner issue = %q", issue)
			}
			if _, found := output.Errors[testCase.excluded]; found {
				t.Fatalf("excluded runner issue survived: %#v", output.Errors)
			}
			if len(output.Errors) != 2 {
				t.Fatalf("filtered issues = %#v, want selected runner and worktree", output.Errors)
			}
		})
	}
}

// unavailableToolRunner stands for a runner whose build tool is missing on this
// host, so it contributes a warning instead of tasks.
type unavailableToolRunner struct{ handlerRunner }

type issueRunner struct {
	handlerRunner
	name string
}

func (candidate issueRunner) Name() string { return candidate.name }

func (candidate issueRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%s runner failed", candidate.name)
}

func (unavailableToolRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("find the fake binary: %w", runner.ErrToolUnavailable)
}

type handlerRunner struct{}

func (handlerRunner) Name() string { return "fake" }

func (handlerRunner) Detect(projectDir string) (bool, error) {
	_, err := os.Stat(filepath.Join(projectDir, "justfile"))
	return err == nil, nil
}

func (candidate handlerRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return candidate.listTasks()
}

func (handlerRunner) listTasks() ([]runner.Task, error) {
	return []runner.Task{{ID: "fake:echo", Runner: "fake", Name: "echo"}}, nil
}

func (candidate handlerRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return candidate.buildCommand(ctx, projectDir, task, args)
}

func (handlerRunner) buildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	if task.ID != "fake:echo" {
		return nil, errors.New("unknown helper task")
	}
	// #nosec G204,G702 -- the test re-executes its own fixed helper process.
	cmd := exec.CommandContext(
		context.WithoutCancel(ctx),
		os.Args[0],
		"-test.run=TestMCPServerHelperProcess",
	)
	cmd.Dir = projectDir
	cmd.Env = append(os.Environ(), "JMW_TEST_HELPER_PROCESS=1")
	return cmd, nil
}

type scopedCommandTrackingRunner struct {
	handlerRunner

	marker           string
	buildCalls       int
	scopedBuildCalls int
}

func (*scopedCommandTrackingRunner) TaskWriteScope(runner.Task) ([]string, error) {
	return nil, nil
}

func (candidate *scopedCommandTrackingRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	candidate.buildCalls++
	return candidate.buildCommand(ctx, projectDir, task, args)
}

func (candidate *scopedCommandTrackingRunner) BuildScopedCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	candidate.scopedBuildCalls++
	if candidate.marker == "" {
		return candidate.buildCommand(ctx, projectDir, task, args)
	}
	// #nosec G204 -- the executable and arguments are fixed; marker is an isolated test-owned path.
	cmd := exec.CommandContext(
		context.WithoutCancel(ctx),
		"/usr/bin/sandbox-exec",
		"-p",
		"(version 1)(allow default)",
		"/usr/bin/touch",
		candidate.marker,
	)
	cmd.Dir = projectDir
	return cmd, nil
}

//nolint:gocyclo // The three project kinds share one discovery setup.
func TestListProjectsAnnotatesLinkedWorktreeOnly(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "feature")
	bareWorktreeDir := filepath.Join(root, "bare-feature")
	bareEntryDir := filepath.Join(root, "repository.git", "worktrees", "feature")
	for path, content := range map[string]string{
		filepath.Join(mainDir, "justfile"):              "main",
		filepath.Join(mainDir, ".git", "config"):        "[core]\n\tbare = false\n",
		filepath.Join(worktreeDir, "justfile"):          "worktree",
		filepath.Join(entryDir, "gitdir"):               filepath.Join(worktreeDir, ".git") + "\n",
		filepath.Join(worktreeDir, ".git"):              "gitdir: " + entryDir + "\n",
		filepath.Join(bareWorktreeDir, "justfile"):      "bare worktree",
		filepath.Join(root, "repository.git", "config"): "[core]\n\tbare = true\n",
		filepath.Join(bareEntryDir, "gitdir"):           filepath.Join(bareWorktreeDir, ".git") + "\n",
		filepath.Join(bareWorktreeDir, ".git"):          "gitdir: " + bareEntryDir + "\n",
	} {
		if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		if writeErr := os.WriteFile(path, []byte(content), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	runners, err := runnertest.NewRegistry(testRegistration(handlerRunner{}))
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

	_, output, err := server.listProjects(context.Background(), nil, listProjectsInput{})
	if err != nil {
		t.Fatal(err)
	}
	projects := make(map[string]projectOutput, len(output.Projects))
	for _, project := range output.Projects {
		projects[project.RelPath] = project
	}
	plain := projects["project"]
	if plain.Worktree != nil {
		t.Fatalf("plain project worktree annotation = %#v", plain.Worktree)
	}
	encodedPlain, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encodedPlain), "worktree") {
		t.Fatalf("plain project JSON gained a worktree field: %s", encodedPlain)
	}
	linked := projects["project/.wt/feature"]
	if linked.Worktree == nil || linked.Worktree.MainCheckout != "project" {
		t.Fatalf("linked worktree annotation = %#v", linked.Worktree)
	}
	bare := projects["bare-feature"]
	if bare.Worktree == nil || bare.Worktree.MainCheckout != "<bare-repository>" {
		t.Fatalf("bare worktree annotation = %#v", bare.Worktree)
	}
}

func testRegistration(candidate runner.Runner) runner.Registration {
	return runnertest.StaticRegistration(
		candidate,
		runner.UnreviewedPermissions("Test", "Runs test tasks."),
	)
}

// TestClaudePermissionsCoverEveryRegisteredTool guards the managed Claude
// permission lists against a tool added to the server but not to the lists, and
// against a rule for a tool the server does not register: in each shell mode
// the rules cover exactly the tools a live server of that mode registers.
func TestClaudePermissionsCoverEveryRegisteredTool(t *testing.T) {
	for _, testCase := range []struct {
		shell      policy.Shell
		permission agentinit.ShellPermission
	}{
		{shell: policy.ShellEnabled, permission: agentinit.ShellPermissionAsk},
		{shell: policy.ShellEnabled, permission: agentinit.ShellPermissionAllow},
		{shell: policy.ShellDisabled},
	} {
		subtest := string(testCase.shell)
		if testCase.permission != "" {
			subtest += "/" + string(testCase.permission)
		}
		t.Run(subtest, func(t *testing.T) {
			var registered []string
			for _, tool := range registeredTools(t, testCase.shell) {
				registered = append(registered, tool.Name)
			}
			if len(registered) == 0 {
				t.Fatal("the server registered no tools")
			}
			permissions, err := agentinit.ClaudeManagedTools(testCase.shell, testCase.permission)
			if err != nil {
				t.Fatal(err)
			}
			managed := map[string]int{}
			for _, rule := range slices.Concat(permissions.Allow, permissions.Ask) {
				managed[strings.TrimPrefix(rule, agentinit.ClaudeToolPrefix)]++
			}
			for _, name := range registered {
				if count := managed[name]; count != 1 {
					t.Errorf(
						"tool %q has %d managed Claude permission entries, want 1",
						name,
						count,
					)
				}
				delete(managed, name)
			}
			for tool := range managed {
				t.Errorf("managed Claude permission entry %q has no registered tool", tool)
			}
		})
	}
}
