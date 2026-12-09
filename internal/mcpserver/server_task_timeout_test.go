// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestRunToolsTaskTimeoutOverrides(t *testing.T) {
	cases := []struct {
		value     any
		name      string
		present   bool
		unlimited bool
		wantMS    int64
	}{
		{name: "omitted", wantMS: 5000},
		{name: "null", present: true, wantMS: 5000},
		{name: "longer", value: int64(60000), present: true, wantMS: 60000},
		{name: "disabled", value: int64(0), present: true},
		{name: "inherit unlimited", unlimited: true},
		{name: "enable limit", value: int64(60000), present: true, unlimited: true, wantMS: 60000},
		{
			name:    "largest duration",
			value:   int64((1<<63 - 1) / time.Millisecond),
			present: true,
			wantMS:  int64((1<<63 - 1) / time.Millisecond),
		},
	}
	for _, tool := range taskTimeoutTools() {
		for _, tc := range cases {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				server := newTaskTimeoutTestServer(t)
				if tc.unlimited {
					server.config.Timeout = 0
					server.config.TimeoutUnlimited = true
				}
				withMCPClientSession(t, server, func(session *mcp.ClientSession) {
					args := taskTimeoutArguments(tool)
					if tc.present {
						args["task_timeout_ms"] = tc.value
					}
					runID := taskTimeoutRunID(t, callToolOutput(t, session, tool, args))
					record := runRecordOverMCP(t, session, runID)
					assertTaskTimeout(t, record, tc.wantMS)
					meta, err := server.store.Get(runID)
					if err != nil {
						t.Fatal(err)
					}
					if tc.wantMS == 0 {
						if meta.TaskTimeoutMS != nil {
							t.Fatalf("unlimited persisted timeout = %v", *meta.TaskTimeoutMS)
						}
					} else if meta.TaskTimeoutMS == nil || *meta.TaskTimeoutMS != tc.wantMS {
						t.Fatalf("persisted timeout = %v, want %d", meta.TaskTimeoutMS, tc.wantMS)
					}
					assertDefaultTimeout(t, record, meta, tc.value == nil && tc.wantMS != 0)
				})
				wantTimeout := 5 * time.Second
				if tc.unlimited {
					wantTimeout = 0
				}
				if server.config.Timeout != wantTimeout || server.config.TimeoutUnlimited != tc.unlimited {
					t.Fatalf("operation changed the server timeout: %#v", server.config)
				}
			})
		}
	}
}

// TestLaunchToolsNameTheServersLimit keeps the limit a call inherits visible
// before the launch, where the caller can still set its own.
func TestLaunchToolsNameTheServersLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		want      string
		unlimited bool
	}{
		{name: "limited", want: "Default task_timeout_ms: 900000."},
		{name: "unlimited", want: "Default task_timeout_ms: 0, unlimited.", unlimited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTaskTimeoutTestServer(t)
			server.config.Timeout = 15 * time.Minute
			server.config.TimeoutUnlimited = tc.unlimited
			withMCPClientSession(t, server, func(session *mcp.ClientSession) {
				listed, err := session.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, tool := range listed.Tools {
					names := slices.Contains(taskTimeoutTools(), tool.Name)
					if strings.Contains(tool.Description, tc.want) != names {
						t.Errorf("%s description = %q, want the limit named: %t", tool.Name, tool.Description, names)
					}
				}
			})
		})
	}
}

func TestRunToolsTaskTimeoutExecution(t *testing.T) {
	cases := []struct {
		name      string
		want      runstore.Status
		serverMS  int64
		value     int64
		present   bool
		unlimited bool
	}{
		{name: "inherit", serverMS: 1, want: runstore.StatusTimeout},
		{name: "shorten", serverMS: 5000, value: 1, present: true, want: runstore.StatusTimeout},
		{name: "extend", serverMS: 1, value: 5000, present: true, want: runstore.StatusRunning},
		{name: "disable", serverMS: 1, present: true, want: runstore.StatusRunning},
		{name: "enable", value: 1, present: true, unlimited: true, want: runstore.StatusTimeout},
	}
	for _, tool := range taskTimeoutTools() {
		for _, tc := range cases {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				want := tc.want
				diagnostic := "task_timeout_ms"
				var server *Server
				if (tool == "run_task" || tool == "start_task") && want == runstore.StatusTimeout {
					server = newLaunchDiscoveryTimeoutTestServer(t)
					want = runstore.StatusSpawnError
					diagnostic = "exceeded its task timeout of 1ms"
				} else {
					server = newTaskTimeoutTestServer(t)
				}
				server.config.Timeout = time.Duration(tc.serverMS) * time.Millisecond
				server.config.TimeoutUnlimited = tc.unlimited
				withMCPClientSession(t, server, func(session *mcp.ClientSession) {
					args := taskTimeoutArguments(tool)
					if tc.present {
						args["task_timeout_ms"] = tc.value
					}
					receipt := callToolOutput(t, session, tool, args)
					runID := taskTimeoutRunID(t, receipt)
					if tc.want == runstore.StatusRunning {
						// The inherited 1ms limit must not terminate an overridden run.
						time.Sleep(20 * time.Millisecond)
						receipt = callToolOutput(t, session, "get_run_status", map[string]any{
							"run_id": runID,
						})
					} else {
						receipt = callToolOutput(t, session, "wait_run", map[string]any{
							"run_id":      runID,
							"max_wait_ms": 5000,
						})
					}
					if receipt["status"] != string(want) {
						t.Fatalf("run after timeout = %#v, want %s", receipt, want)
					}
					if tc.want == runstore.StatusTimeout {
						message, ok := receipt["message"].(string)
						if !ok || !strings.Contains(message, diagnostic) {
							t.Fatalf("timeout diagnostic = %#v", receipt["message"])
						}
					}
				})
			})
		}
	}
}

func TestTaskTimeoutRunPhase(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"run_task", "start_task"} {
		for _, tc := range []struct {
			override  *int64
			name      string
			serverMS  int64
			unlimited bool
			sync      bool
		}{
			{name: "inherit", serverMS: 2000},
			{name: "shorten", serverMS: 10000, override: new(int64(2000))},
			{name: "enable", unlimited: true, override: new(int64(2000))},
			{name: "synchronous", serverMS: 10000, override: new(int64(2000)), sync: true},
		} {
			if tc.sync && tool != "run_task" {
				continue
			}
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				marker := filepath.Join(t.TempDir(), "started")
				server := newTaskTimeoutTestServer(t, taskTimeoutRunner{marker: marker})
				server.config.Timeout = time.Duration(tc.serverMS) * time.Millisecond
				server.config.TimeoutUnlimited = tc.unlimited
				withMCPClientSession(t, server, func(session *mcp.ClientSession) {
					ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
					defer cancel()
					args := taskTimeoutArguments(tool)
					if tc.override != nil {
						args["task_timeout_ms"] = *tc.override
					}
					if tc.sync {
						args["max_wait_ms"] = -1
					}
					finished := make(chan taskTimeoutResponse, 1)
					go func() {
						result, err := session.CallTool(ctx, &mcp.CallToolParams{
							Name: tool, Arguments: args,
						})
						finished <- taskTimeoutResponse{result: result, err: err}
					}()
					receipt := waitForTaskTimeoutStart(ctx, t, tool, marker, finished)
					if !tc.sync {
						receipt = callToolOutput(t, session, "wait_run", map[string]any{
							"run_id":      taskTimeoutRunID(t, receipt),
							"max_wait_ms": 5000,
						})
					}
					if receipt["status"] != string(runstore.StatusTimeout) {
						t.Fatalf("started task status = %v, want timeout", receipt["status"])
					}
					if message, ok := receipt["message"].(string); !ok ||
						!strings.Contains(message, "task_timeout_ms") {
						t.Fatalf("run-phase timeout diagnostic = %v", receipt["message"])
					}
				})
			})
		}
	}
}

type taskTimeoutResponse struct {
	result *mcp.CallToolResult
	err    error
}

func waitForTaskTimeoutStart(
	ctx context.Context,
	t *testing.T,
	tool string,
	marker string,
	finished <-chan taskTimeoutResponse,
) map[string]any {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	var receipt map[string]any
	started := false
	for {
		data, err := os.ReadFile(marker)
		if err == nil && strings.TrimSpace(string(data)) == "started" {
			started = true
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if receipt != nil {
			if started {
				return receipt
			}
			if receipt["status"] != string(runstore.StatusRunning) {
				t.Fatalf("launch finished before its start marker: %#v", receipt)
			}
		}
		select {
		case response := <-finished:
			receipt = requireToolOutput(t, tool, response.result, response.err)
			finished = nil
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("child did not print its start marker")
		}
	}
}

func TestRunToolsTaskTimeoutRejectsBeforeRunStart(t *testing.T) {
	for _, tool := range taskTimeoutTools() {
		for _, value := range []int64{-1, int64((1<<63-1)/time.Millisecond) + 1, 1 << 53} {
			t.Run(tool+"/"+strconv.FormatInt(value, 10), func(t *testing.T) {
				server := newTaskTimeoutTestServer(t)
				withMCPClientSession(t, server, func(session *mcp.ClientSession) {
					args := taskTimeoutArguments(tool)
					args["task_timeout_ms"] = value
					result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
						Name: tool, Arguments: args,
					})
					if err != nil || !result.IsError {
						t.Fatalf("invalid timeout = %#v, %v", result, err)
					}
					output := decodeToolOutput(t, tool, result)
					toolErr, ok := output["error"].(map[string]any)
					if !ok {
						t.Fatalf("invalid timeout error = %#v", output["error"])
					}
					message, ok := toolErr["message"].(string)
					if !ok || !strings.Contains(message, "task_timeout_ms") {
						t.Fatalf("invalid timeout error = %#v", output["error"])
					}
				})
				page, err := server.store.ListRecent(1)
				if err != nil || len(page.Runs) != 0 {
					t.Fatalf("runs after invalid timeout = %#v, %v", page, err)
				}
			})
		}
	}
}

func TestTaskTimeoutOverrideIsIsolatedFromConcurrentRuns(t *testing.T) {
	server := newTaskTimeoutTestServer(t)
	server.config.Timeout = 20 * time.Millisecond
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		args := taskTimeoutArguments("start_task")
		args["task_timeout_ms"] = 0
		unlimited := callToolOutput(t, session, "start_task", args)
		inherited := callToolOutput(t, session, "start_shell_command",
			taskTimeoutArguments("start_shell_command"))
		finished := callToolOutput(t, session, "wait_run", map[string]any{
			"run_id": inherited["run_id"], "max_wait_ms": 5000,
		})
		if finished["status"] != string(runstore.StatusTimeout) {
			t.Fatalf("inherited timeout = %#v", finished)
		}
		stillRunning := runRecordOverMCP(t, session, taskTimeoutRunID(t, unlimited))
		if stillRunning["status"] != string(runstore.StatusRunning) {
			t.Fatalf("concurrent unlimited run = %#v", stillRunning)
		}
		assertTaskTimeout(t, stillRunning, 0)
	})
}

func TestSynchronousTaskTimeoutIsIndependentFromWait(t *testing.T) {
	for _, tool := range []string{"run_task", "run_shell_command"} {
		t.Run(tool, func(t *testing.T) {
			want := runstore.StatusTimeout
			var server *Server
			if tool == "run_task" {
				server = newLaunchDiscoveryTimeoutTestServer(t)
				want = runstore.StatusSpawnError
			} else {
				server = newTaskTimeoutTestServer(t)
			}
			withMCPClientSession(t, server, func(session *mcp.ClientSession) {
				args := taskTimeoutArguments(tool)
				args["task_timeout_ms"] = 1
				args["max_wait_ms"] = -1
				finished := callToolOutput(t, session, tool, args)
				if finished["status"] != string(want) {
					t.Fatalf("synchronous overridden timeout = %#v", finished)
				}
				if tool == "run_task" {
					message, ok := finished["message"].(string)
					if !ok || !strings.Contains(message, "exceeded its task timeout of 1ms") {
						t.Fatalf("launch timeout diagnostic = %#v", finished["message"])
					}
				}
			})
		})
	}
}

func taskTimeoutTools() []string {
	return []string{"run_task", "start_task", "run_shell_command", "start_shell_command"}
}

func taskTimeoutArguments(tool string) map[string]any {
	args := map[string]any{}
	if strings.HasSuffix(tool, "task") {
		args["project_path"] = "."
		args["task_id"] = "fake:echo"
	} else {
		args["command"] = shellSleepCommand()
	}
	if strings.HasPrefix(tool, "run_") {
		args["max_wait_ms"] = 0
	}
	return args
}

// runRecordOverMCP is the run get_run returns to a client.
func runRecordOverMCP(
	t *testing.T,
	session *mcp.ClientSession,
	runID string,
) map[string]any {
	t.Helper()
	output := callToolOutput(t, session, "get_run", map[string]any{"run_id": runID})
	record, ok := output["run"].(map[string]any)
	if !ok {
		t.Fatalf("get_run %q has no run: %#v", runID, output)
	}
	return record
}

func assertTaskTimeout(t *testing.T, record map[string]any, wantMS int64) {
	t.Helper()
	value, present := record["task_timeout_ms"]
	if wantMS == 0 {
		if present {
			t.Fatalf("unlimited run has task_timeout_ms: %#v", record)
		}
	} else if !present || value != float64(wantMS) {
		t.Fatalf("run timeout = %#v, want %d", value, wantMS)
	}
}

// assertDefaultTimeout expects a limit to be named as the server's exactly when
// the call set none.
func assertDefaultTimeout(
	t *testing.T,
	record map[string]any,
	meta runstore.Meta,
	want bool,
) {
	t.Helper()
	inRecord := record["task_timeout_default"] == true
	if meta.TaskTimeoutDefault != want || inRecord != want {
		t.Fatalf(
			"task_timeout_default: persisted %t, in get_run %t, want %t",
			meta.TaskTimeoutDefault,
			inRecord,
			want,
		)
	}
}

func taskTimeoutRunID(t *testing.T, receipt map[string]any) string {
	t.Helper()
	runID, ok := receipt["run_id"].(string)
	if !ok || runID == "" {
		t.Fatalf("receipt has no run ID: %#v", receipt)
	}
	return runID
}

func newLaunchDiscoveryTimeoutTestServer(t *testing.T) *Server {
	t.Helper()
	return newRunnerTestServer(t, t.TempDir(), &launchBlockingRunner{
		entered:   make(chan struct{}),
		discovery: true,
	})
}

func newTaskTimeoutTestServer(t *testing.T, candidates ...runner.Runner) *Server {
	t.Helper()
	if len(candidates) == 0 {
		candidates = []runner.Runner{taskTimeoutRunner{}}
	}
	server := newRunnerTestServer(t, t.TempDir(), candidates...)
	server.config.Grace = 5 * time.Millisecond
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		server.manager.Shutdown(ctx)
		if err := ctx.Err(); err != nil {
			t.Errorf("stop timeout test runs: %v", err)
		}
	})
	return server
}

type taskTimeoutRunner struct {
	handlerRunner
	marker string
}

func (candidate taskTimeoutRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	if candidate.marker != "" {
		return shellCommand(projectDir, shellMarkerCommand(candidate.marker))
	}
	cmd, err := candidate.buildCommand(ctx, projectDir, task, args)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(cmd.Env, "JMW_TEST_HELPER_PROCESS=sleep")
	return cmd, nil
}
