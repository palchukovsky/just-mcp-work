// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

// readRunThroughTools reads one run with every tool that takes a run_id and
// returns the errors and the stdout each of them reported.
func readRunThroughTools(
	t *testing.T,
	server *Server,
	runID string,
) (toolErrors map[string]*toolError, stdout map[string]string) {
	t.Helper()
	ctx, wait, tail := context.Background(), int64(5000), int64(64)
	_, status, statusErr := server.getRunStatus(
		ctx,
		nil,
		getRunStatusInput{RunID: runID, TailBytes: &tail},
	)
	_, waited, waitErr := server.waitRun(
		ctx,
		nil,
		waitRunInput{RunID: runID, MaxWaitMS: &wait, TailBytes: &tail},
	)
	_, log, logErr := server.getRunLogs(ctx, nil, getRunLogsInput{RunID: runID, Stream: "stdout"})
	query := "output"
	_, found, searchErr := server.searchRunLogs(
		ctx,
		nil,
		searchRunLogsInput{RunID: runID, Query: &query, Stream: "stdout"},
	)
	_, record, recordErr := server.getRun(ctx, nil, getRunInput{RunID: runID})
	for tool, err := range map[string]error{
		"get_run_status":  statusErr,
		"wait_run":        waitErr,
		"get_run_logs":    logErr,
		"search_run_logs": searchErr,
		"get_run":         recordErr,
	} {
		if err != nil {
			t.Fatalf("%s failed: %v", tool, err)
		}
	}
	toolErrors = map[string]*toolError{
		"get_run_status":  status.Error,
		"wait_run":        waited.Error,
		"get_run_logs":    log.Error,
		"search_run_logs": found.Error,
		"get_run":         record.Error,
	}
	stdout = map[string]string{
		"get_run_status": status.StdoutTail,
		"wait_run":       waited.StdoutTail,
		"get_run_logs":   log.Data,
	}
	for _, stream := range found.Streams {
		for _, match := range stream.Matches {
			stdout["search_run_logs"] += match.Text
		}
	}
	if record.Run != nil {
		data, err := os.ReadFile(record.Run.StdoutPath)
		if err != nil {
			t.Fatalf("read the log path of get_run: %v", err)
		}
		stdout["get_run"] = string(data)
	}
	return toolErrors, stdout
}

func TestRunOfAnotherTreeIsReadableByID(t *testing.T) {
	home := t.TempDir()
	recording := newShellTestServerAt(t, home, t.TempDir(), policy.ShellEnabled)
	reading := newShellTestServerAt(t, home, t.TempDir(), policy.ShellEnabled)
	_, receipt, err := recording.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand()},
	)
	if err != nil || receipt.Status != runstore.StatusOK {
		t.Fatalf("shell run = %#v, %v", receipt, err)
	}
	for name, server := range map[string]*Server{"recording": recording, "reading": reading} {
		toolErrors, stdout := readRunThroughTools(t, server, receipt.RunID)
		for tool, toolErr := range toolErrors {
			if toolErr != nil {
				t.Errorf("%s server: %s = %q", name, tool, toolErr.Message)
			} else if strings.TrimSpace(stdout[tool]) != "shell-output" {
				t.Errorf("%s server: %s read %q", name, tool, stdout[tool])
			}
		}
	}
	_, listed, err := reading.listRuns(context.Background(), nil, listRunsInput{})
	if err != nil || len(listed.Runs) != 0 {
		t.Fatalf("list_runs of another tree = %#v, %v, want its own runs alone", listed.Runs, err)
	}
}

func TestUnknownRunIDNamesTheSearchedJournals(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	runID := uuid.Must(uuid.NewV7()).String()
	toolErrors, _ := readRunThroughTools(t, server, runID)
	for tool, toolErr := range toolErrors {
		if toolErr == nil {
			t.Errorf("%s found an unknown run", tool)
			continue
		}
		for _, want := range []string{runID, server.store.LogRoot(), server.store.Home()} {
			if !strings.Contains(toolErr.Message, want) {
				t.Errorf("%s error = %q, want it to name %q", tool, toolErr.Message, want)
			}
		}
	}
}

func TestRunsLeaveTheTreeUntouched(t *testing.T) {
	root := t.TempDir()
	server := newRunnerTestServer(t, root, handlerRunner{})
	_, task, err := server.runTask(
		context.Background(),
		nil,
		runTaskInput{ProjectPath: ".", TaskID: "fake:echo"},
	)
	if err != nil || task.Status != runstore.StatusOK {
		t.Fatalf("task run = %#v, %v", task, err)
	}
	_, shell, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand()},
	)
	if err != nil || shell.Status != runstore.StatusOK {
		t.Fatalf("shell run = %#v, %v", shell, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "justfile" {
		t.Fatalf("tree entries after runs = %v, %v, want the justfile alone", entries, err)
	}
}
