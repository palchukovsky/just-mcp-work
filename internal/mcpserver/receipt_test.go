// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

// scriptRunner serves one task that runs a fixed shell command.
type scriptRunner struct {
	handlerRunner

	command string
}

func (candidate scriptRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	_ runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	// #nosec G204 -- the test runs its own fixed command.
	cmd := exec.CommandContext(
		context.WithoutCancel(ctx),
		"/bin/sh",
		"-c",
		candidate.command,
	)
	cmd.Dir = projectDir
	return cmd, nil
}

// withScriptedRuns opens a client on a server whose task fake:echo runs command.
func withScriptedRuns(
	t *testing.T,
	command string,
	test func(*Server, *mcp.ClientSession),
) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the commands are POSIX shell commands")
	}
	server := newRunnerTestServer(t, t.TempDir(), scriptRunner{command: command})
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		test(server, session)
	})
}

// followedReceipts runs command to its end with every tool that reports a
// finished run and returns the receipt of each. extra goes into every call.
func followedReceipts(
	t *testing.T,
	session *mcp.ClientSession,
	command string,
	extra map[string]any,
) map[string]map[string]any {
	t.Helper()
	call := func(tool string, args map[string]any) map[string]any {
		maps.Copy(args, extra)
		return callToolOutput(t, session, tool, args)
	}
	task := func() map[string]any {
		return map[string]any{"project_path": ".", "task_id": "fake:echo"}
	}
	receipts := map[string]map[string]any{
		"run_task":          call("run_task", task()),
		"run_shell_command": call("run_shell_command", map[string]any{"command": command}),
	}
	started := callToolOutput(t, session, "start_task", task())
	runID := map[string]any{"run_id": started["run_id"]}
	receipts["wait_run"] = call("wait_run", maps.Clone(runID))
	receipts["get_run_status"] = call("get_run_status", maps.Clone(runID))
	receipts["stop_run"] = call("stop_run", maps.Clone(runID))
	return receipts
}

func assertReceiptKeys(t *testing.T, tool string, receipt map[string]any, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(receipt))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s receipt keys = %v, want %v", tool, got, want)
	}
}

// TestReceiptKeysAreTheContract fixes what an agent pays for on every call: the
// fields of each kind of answer, on every tool that gives it. A new field is a
// decision about the budget of every agent, not a detail of one change.
func TestReceiptKeysAreTheContract(t *testing.T) {
	finished := []string{"run_id", "status", "exit_code", "duration_ms", "cwd"}
	for _, testCase := range []struct {
		name    string
		command string
		task    []string
		shell   []string
	}{
		{name: "silent success", command: "true"},
		{
			name:    "success with a little output",
			command: "printf done",
			task:    []string{"stdout_bytes"},
			shell:   []string{"stdout_tail"},
		},
		{
			name:    "success with a long output",
			command: "head -c 600 /dev/zero",
			task:    []string{"stdout_bytes"},
			shell:   []string{"stdout_bytes"},
		},
		{
			name:    "failure",
			command: "printf out; printf err >&2; exit 3",
			task:    []string{"stdout_tail", "stderr_tail"},
			shell:   []string{"stdout_tail", "stderr_tail"},
		},
		{
			name:    "failure with a long output",
			command: "head -c 5000 /dev/zero; printf err >&2; exit 3",
			task:    []string{"stdout_tail", "stdout_bytes", "stdout_path", "stderr_tail"},
			shell:   []string{"stdout_tail", "stdout_bytes", "stdout_path", "stderr_tail"},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			withScriptedRuns(t, testCase.command, func(_ *Server, session *mcp.ClientSession) {
				for tool, receipt := range followedReceipts(t, session, testCase.command, nil) {
					want := append(slices.Clone(finished), testCase.task...)
					if tool == "run_shell_command" {
						want = append(slices.Clone(finished), testCase.shell...)
					}
					if tool == "stop_run" {
						want = append(want, "already_finished")
					}
					assertReceiptKeys(t, tool, receipt, want...)
				}
			})
		})
	}
}

// TestParsedStdoutLeavesTheTextToItsLog covers stdout_format: json, which sends
// the value in place of the text. A failed run names the log of a text it does
// not send, however short the text is.
func TestParsedStdoutLeavesTheTextToItsLog(t *testing.T) {
	for _, testCase := range []struct {
		name string
		text string
		exit string
		path bool
	}{
		{name: "success", text: `{"a": 1}`, exit: "0"},
		{name: "failure", text: `{"a": 1}`, exit: "3", path: true},
		{
			name: "failure with a long output",
			text: `{"a": "` + strings.Repeat("x", 5000) + `"}`,
			exit: "3",
			path: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			withScriptedRuns(t, "true", func(_ *Server, session *mcp.ClientSession) {
				receipt := callToolOutput(t, session, "run_shell_command", map[string]any{
					"command":       "printf '" + testCase.text + "'; exit " + testCase.exit,
					"stdout_format": "json",
				})
				want := []string{"run_id", "status", "exit_code", "duration_ms", "cwd", "stdout_json"}
				if testCase.path {
					want = append(want, "stdout_path")
				}
				assertReceiptKeys(t, "run_shell_command", receipt, want...)
				if !testCase.path {
					return
				}
				path, named := receipt["stdout_path"].(string)
				if !named {
					t.Fatalf("stdout_path = %#v, want a path", receipt["stdout_path"])
				}
				if text, err := os.ReadFile(path); err != nil || string(text) != testCase.text {
					t.Errorf("the named log holds %q, %v, want the whole text", text, err)
				}
			})
		})
	}
}

// TestRunningReceiptSaysOnlyThatTheRunGoesOn covers the answer agents receive
// most often. It names the next step, because nothing else reports completion.
func TestRunningReceiptSaysOnlyThatTheRunGoesOn(t *testing.T) {
	const command = "printf started; sleep 30"
	withScriptedRuns(t, command, func(server *Server, session *mcp.ClientSession) {
		task := map[string]any{"project_path": ".", "task_id": "fake:echo"}
		started := callToolOutput(t, session, "start_task", task)
		shell := callToolOutput(
			t,
			session,
			"start_shell_command",
			map[string]any{"command": command},
		)
		for tool, receipt := range map[string]map[string]any{
			"start_task":          started,
			"start_shell_command": shell,
		} {
			assertReceiptKeys(t, tool, receipt, "run_id", "status", "message")
		}
		running := map[string]map[string]any{}
		task["max_wait_ms"] = 0
		running["run_task"] = callToolOutput(t, session, "run_task", task)
		running["run_shell_command"] = callToolOutput(
			t,
			session,
			"run_shell_command",
			map[string]any{"command": command, "max_wait_ms": 0},
		)
		running["wait_run"] = callToolOutput(
			t,
			session,
			"wait_run",
			map[string]any{"run_id": started["run_id"], "max_wait_ms": 0},
		)
		running["get_run_status"] = callToolOutput(
			t,
			session,
			"get_run_status",
			map[string]any{"run_id": started["run_id"]},
		)
		for tool, receipt := range running {
			assertReceiptKeys(
				t,
				tool,
				receipt,
				"run_id",
				"status",
				"duration_ms",
				"last_output_age_ms",
				"message",
			)
			if receipt["status"] != string(runstore.StatusRunning) ||
				receipt["message"] != runningMessage {
				t.Errorf("%s = %#v, want the next step of a running run", tool, receipt)
			}
		}
		for _, receipt := range []map[string]any{
			started, shell, running["run_task"], running["run_shell_command"],
		} {
			stopRunOrFail(t, server, taskTimeoutRunID(t, receipt))
		}
	})
}

// TestReceiptOutputFollowsTailBytes covers how much output each answer carries:
// a task keeps silent on success, a shell command returns a small output whole,
// a failure brings its tails, and tail_bytes overrides all three.
func TestReceiptOutputFollowsTailBytes(t *testing.T) {
	const small = "the branch is main and the tree is clean now"
	for _, testCase := range []struct {
		tailBytes any
		name      string
		command   string
		task      string
		shell     string
		bytes     float64
	}{
		{name: "44 bytes", command: "printf '" + small + "'", shell: small, bytes: 44},
		{
			name:    "the largest small output",
			command: "head -c 512 /dev/zero | tr '\\0' x",
			shell:   strings.Repeat("x", 512),
			bytes:   512,
		},
		{
			name:    "one byte more",
			command: "head -c 513 /dev/zero | tr '\\0' x",
			bytes:   513,
		},
		{
			name:      "zero on success",
			command:   "printf '" + small + "'",
			tailBytes: 0,
			bytes:     44,
		},
		{
			name:      "zero on failure",
			command:   "printf '" + small + "'; exit 1",
			tailBytes: 0,
			bytes:     44,
		},
		{
			name:      "a requested tail",
			command:   "printf '" + small + "'",
			tailBytes: 9,
			task:      "clean now",
			shell:     "clean now",
			bytes:     44,
		},
		{
			name:    "a failure",
			command: "head -c 5000 /dev/zero | tr '\\0' x; exit 1",
			task:    strings.Repeat("x", 4096),
			shell:   strings.Repeat("x", 4096),
			bytes:   5000,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			extra := map[string]any{}
			if testCase.tailBytes != nil {
				extra["tail_bytes"] = testCase.tailBytes
			}
			withScriptedRuns(t, testCase.command, func(_ *Server, session *mcp.ClientSession) {
				for tool, receipt := range followedReceipts(t, session, testCase.command, extra) {
					want := testCase.task
					if tool == "run_shell_command" {
						want = testCase.shell
					}
					got, present := receipt["stdout_tail"]
					if present != (want != "") || present && got != want {
						t.Errorf("%s stdout_tail = %#v, want %q", tool, got, want)
					}
					size, named := receipt["stdout_bytes"]
					whole := float64(len(want)) == testCase.bytes
					if named == whole || named && size != testCase.bytes {
						t.Errorf("%s stdout_bytes = %#v, want %v withheld", tool, size, testCase.bytes)
					}
				}
			})
		})
	}
}

// TestRunTaskPastItsWaitHonoursTailBytes covers the receipt of a run that is
// still going on when the wait ends: it obeys tail_bytes like any other, and
// the task starts once.
func TestRunTaskPastItsWaitHonoursTailBytes(t *testing.T) {
	t.Parallel()
	const command = "printf 0123456789; sleep 30"
	for _, testCase := range []struct {
		tailBytes any
		want      any
		name      string
	}{
		{name: "default"},
		{name: "zero", tailBytes: 0},
		{name: "bounded", tailBytes: 4, want: "6789"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			withScriptedRuns(t, command, func(server *Server, session *mcp.ClientSession) {
				args := map[string]any{
					"project_path": ".", "task_id": "fake:echo", "max_wait_ms": 1500,
				}
				if testCase.tailBytes != nil {
					args["tail_bytes"] = testCase.tailBytes
				}
				receipt := callToolOutput(t, session, "run_task", args)
				if receipt["status"] != string(runstore.StatusRunning) ||
					receipt["stdout_tail"] != testCase.want {
					t.Errorf("run past its wait = %#v, want tail %v", receipt, testCase.want)
				}
				page, err := server.store.ListRecent(10)
				if err != nil || len(page.Runs) != 1 ||
					page.Runs[0].Meta.RunID != receipt["run_id"] {
					t.Errorf("runs = %#v, %v, want the one the receipt names", page.Runs, err)
				}
				stopRunOrFail(t, server, taskTimeoutRunID(t, receipt))
			})
		})
	}
}

// TestFailedReceiptNamesTheLogItCuts covers the way from a failed receipt to
// the rest of its output without another JMW call.
func TestFailedReceiptNamesTheLogItCuts(t *testing.T) {
	command := `i=0; while [ $i -lt 900 ]; do echo "line $i"; echo "error $i" >&2; ` +
		`i=$((i+1)); done; exit 1`
	withScriptedRuns(t, command, func(server *Server, session *mcp.ClientSession) {
		for tool, receipt := range followedReceipts(t, session, command, nil) {
			for _, stream := range []string{"stdout", "stderr"} {
				path, ok := receipt[stream+"_path"].(string)
				if !ok {
					t.Fatalf("%s has no %s_path: %#v", tool, stream, receipt)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				_, log, err := server.getRunLogs(t.Context(), nil, getRunLogsInput{
					RunID: taskTimeoutRunID(t, receipt), Stream: stream,
				})
				if err != nil || string(data) != log.Data {
					t.Errorf("%s %s_path holds %d bytes, get_run_logs returns %d, %v",
						tool, stream, len(data), len(log.Data), err)
				}
			}
		}
	})
}

// TestLongArgumentsStayInTheRunRecord covers a command line of several
// kilobytes: its caller already has it, so only get_run repeats it.
func TestLongArgumentsStayInTheRunRecord(t *testing.T) {
	long := "marker-" + strings.Repeat("prompt ", 600)
	withScriptedRuns(t, "sleep 30", func(_ *Server, session *mcp.ClientSession) {
		started := callToolOutput(t, session, "start_task", map[string]any{
			"project_path": ".", "task_id": "fake:echo", "arguments": []string{long},
		})
		runID := map[string]any{"run_id": started["run_id"]}
		answers := map[string]map[string]any{
			"start_task":     started,
			"get_run_status": callToolOutput(t, session, "get_run_status", maps.Clone(runID)),
			"wait_run": callToolOutput(t, session, "wait_run", map[string]any{
				"run_id": started["run_id"], "max_wait_ms": 0,
			}),
			"list_runs": callToolOutput(t, session, "list_runs", nil),
			"stop_run":  callToolOutput(t, session, "stop_run", maps.Clone(runID)),
		}
		for tool, answer := range answers {
			if text := fmt.Sprint(answer); len(text) > 1000 {
				t.Errorf("%s returned %d characters, want no long argument", tool, len(text))
			}
		}
		record := runRecordOverMCP(t, session, taskTimeoutRunID(t, started))
		if args, ok := record["args"].([]any); !ok || len(args) != 1 || args[0] != long {
			t.Errorf("get_run args = %#v, want the argument unchanged", record["args"])
		}
	})
}

// TestListedArgumentsAreBounded covers a command line of many short arguments:
// a listing shows its beginning and says how much it left out.
func TestListedArgumentsAreBounded(t *testing.T) {
	server := newRunnerTestServer(t, t.TempDir(), scriptRunner{})
	for _, testCase := range []struct {
		omitted any
		count   int
	}{
		{count: 8},
		{count: 300, omitted: float64(292)},
	} {
		args := make([]any, 0, testCase.count)
		meta := runstore.Meta{TaskID: "fake:echo"}
		for index := range testCase.count {
			meta.Args = append(meta.Args, fmt.Sprintf("file-%d", index))
			args = append(args, meta.Args[index])
		}
		handle, err := server.store.Begin(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err = handle.Finish(runstore.StatusOK, 0, "", false, false); err != nil {
			t.Fatal(err)
		}
		withMCPClientSession(t, server, func(session *mcp.ClientSession) {
			run := lastListedRun(t, session)
			if !reflect.DeepEqual(run["args"], args[:8]) {
				t.Errorf("args of %d = %#v, want the first 8", testCase.count, run["args"])
			}
			if run["args_omitted"] != testCase.omitted {
				t.Errorf("args_omitted = %#v, want %v", run["args_omitted"], testCase.omitted)
			}
			record := runRecordOverMCP(t, session, handle.Meta.RunID)
			if !reflect.DeepEqual(record["args"], args) {
				t.Errorf("get_run args = %#v, want all %d", record["args"], testCase.count)
			}
		})
	}
}

func lastListedRun(t *testing.T, session *mcp.ClientSession) map[string]any {
	t.Helper()
	listed := callToolOutput(t, session, "list_runs", map[string]any{"limit": 1})
	runs, ok := listed["runs"].([]any)
	if !ok || len(runs) != 1 {
		t.Fatalf("list_runs = %#v, want the last run", listed)
	}
	run, ok := runs[0].(map[string]any)
	if !ok {
		t.Fatalf("listed run = %#v, want an object", runs[0])
	}
	return run
}

// TestReceiptDurationIsItsOwn covers a run after others of the same task: the
// receipt says how long this one took, which get_run confirms.
func TestReceiptDurationIsItsOwn(t *testing.T) {
	const slowOnce = "if [ -e done-once ]; then exit 0; fi; touch done-once; sleep 1; exit 1"
	withScriptedRuns(t, slowOnce, func(_ *Server, session *mcp.ClientSession) {
		var durations []float64
		for _, want := range []runstore.Status{runstore.StatusNonzero, runstore.StatusOK} {
			receipt := callToolOutput(t, session, "run_task", map[string]any{
				"project_path": ".", "task_id": "fake:echo",
			})
			if receipt["status"] != string(want) {
				t.Fatalf("run = %#v, want %s", receipt, want)
			}
			record := runRecordOverMCP(t, session, taskTimeoutRunID(t, receipt))
			duration, ok := receipt["duration_ms"].(float64)
			if !ok || record["duration_ms"] != duration {
				t.Fatalf("duration_ms = %#v, get_run says %#v", duration, record["duration_ms"])
			}
			durations = append(durations, duration)
		}
		if durations[0] < 1000 || durations[1] >= durations[0] {
			t.Errorf("durations = %v, want a second of the first run only in it", durations)
		}
	})
}

// TestRunRecordIsComplete pins the fields other programs verify a finished gate
// by, and the state of a process that only a run in progress has.
func TestRunRecordIsComplete(t *testing.T) {
	const command = "printf started; sleep 30"
	withScriptedRuns(t, command, func(server *Server, session *mcp.ClientSession) {
		started := callToolOutput(t, session, "start_task", map[string]any{
			"project_path": ".", "task_id": "fake:echo", "arguments": []string{"value"},
		})
		runID := taskTimeoutRunID(t, started)
		running := runRecordOverMCP(t, session, runID)
		if !hasLiveProcess(running) || running["completed"] != false || running["ok"] != false {
			t.Errorf("record of a run in progress = %#v", running)
		}
		stopRunOrFail(t, server, runID)
	})
	withScriptedRuns(t, "printf done", func(server *Server, session *mcp.ClientSession) {
		receipt := callToolOutput(t, session, "run_task", map[string]any{
			"project_path": ".", "task_id": "fake:echo", "arguments": []string{"value"},
		})
		record := runRecordOverMCP(t, session, taskTimeoutRunID(t, receipt))
		for key, want := range map[string]any{
			"run_id":        receipt["run_id"],
			"status":        "ok",
			"ok":            true,
			"completed":     true,
			"exit_code":     float64(0),
			"task_id":       "fake:echo",
			"project_path":  ".",
			"cwd":           receipt["cwd"],
			"worktree_root": server.store.WorktreeRoot(),
			"stdout_bytes":  float64(4),
		} {
			if record[key] != want {
				t.Errorf("record %s = %#v, want %#v", key, record[key], want)
			}
		}
		if args, ok := record["args"].([]any); !ok || len(args) != 1 || args[0] != "value" {
			t.Errorf("record args = %#v", record["args"])
		}
		for _, key := range []string{"started_at", "ended_at", "stdout_path", "stderr_path"} {
			if text, ok := record[key].(string); !ok || text == "" {
				t.Errorf("record %s = %#v, want a value", key, record[key])
			}
		}
		if _, present := record["live"]; present {
			t.Errorf("a finished run has live state: %#v", record["live"])
		}
	})
}
