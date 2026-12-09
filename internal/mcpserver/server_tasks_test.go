// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	agentrunner "github.com/palchukovsky/just-mcp-work/internal/runner/agent"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

// catalogRunner stands for a project with more tasks than any single answer
// should carry, including a private helper and a documented parameterized task.
type catalogRunner struct {
	runRecorder             *catalogRunRecorder
	extraTasks              int
	argumentValidationTasks bool
}

type catalogRunRecorder struct {
	validatedArguments []string
	builtArguments     []string
	validationCalls    int
	buildCalls         int
}

type catalogInputValidatingRunner struct {
	catalogRunner
}

func (catalogRunner) Name() string { return "catalog" }

func (catalogRunner) Detect(projectDir string) (bool, error) {
	_, err := os.Stat(filepath.Join(projectDir, "justfile"))
	return err == nil, nil
}

const longTaskDescription = "Run the release gate: formatting, dependency metadata, strict lint, " +
	"vet, race-enabled tests, and the smoke flow, then report a single verdict for the whole tree.\n" +
	"The second line documents the exit codes."

// maxListTasksResponseBytes is the 25,000-token client budget expressed
// as four ASCII bytes per token. The fixture contains only ASCII payloads.
const maxListTasksResponseBytes = 100_000

func (catalog catalogRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	tasks := []runner.Task{
		{Name: "build", Description: "Build every package in the module."},
		{Name: "check-debug", Description: "Run the debug gate."},
		{
			Name:        "check-debug-dev",
			Description: "Run the debug gate against the dev profile.",
			Params: []runner.Param{
				{Name: "target", Kind: runner.ParamSingular, Doc: "profile name"},
			},
		},
		{Name: "check-release", Description: longTaskDescription},
		{Name: "_helper", Description: "Internal helper.", Private: true},
		{Name: "_helper-debug", Description: "Internal DEBUG helper.", Private: true},
	}
	if catalog.argumentValidationTasks {
		tasks = append(tasks,
			runner.Task{
				Name:        "check-debug-matrix",
				Description: "Run the debug gate against an argument matrix.",
				Params: []runner.Param{
					{Name: "target", Kind: runner.ParamSingular, Doc: "profile name"},
					{Name: "profile", Kind: runner.ParamSingular, Doc: "profile name"},
				},
			},
			runner.Task{
				Name:        "check-debug-options",
				Description: "Run the debug gate with required options.",
				Params: []runner.Param{
					{Name: "options", Kind: runner.ParamPlus, Doc: "required options"},
				},
			},
			runner.Task{
				Name:        "check-debug-labels",
				Description: "Run the debug gate with optional labels.",
				Params: []runner.Param{
					{Name: "labels", Kind: runner.ParamStar, Doc: "optional labels"},
				},
			},
			runner.Task{
				Name:        "usage",
				Description: "Report usage of the listed runs.",
				Params: []runner.Param{
					{Name: "period", Kind: runner.ParamSingular, Doc: "reported period"},
					{Name: "runs", Kind: runner.ParamStar, Doc: "KEY=tree items"},
				},
			},
			runner.Task{
				Name:        "check-empty-parameter",
				Description: "Run the debug gate with an unnamed test parameter.",
				Params: []runner.Param{
					{Name: "", Kind: runner.ParamSingular, Doc: "unnamed test parameter"},
				},
			},
		)
	}
	for index := range catalog.extraTasks {
		tasks = append(tasks, runner.Task{
			Name:        fmt.Sprintf("extra-%03d", index),
			Description: longTaskDescription,
			Params: []runner.Param{
				{Name: "target", Kind: runner.ParamSingular, Doc: "profile name"},
			},
		})
	}
	for index := range tasks {
		tasks[index].Runner = "catalog"
		tasks[index].ID = "catalog:" + tasks[index].Name
		tasks[index].Meta = map[string]any{
			"aliases": nil,
			"group":   "",
			// A real runner reports its whole module dump here, which is the
			// bulk a compact listing exists to drop.
			"modules": map[string]any{"nested": "a large runner-specific payload"},
		}
	}
	return tasks, nil
}

func (catalog catalogInputValidatingRunner) ValidateTaskInput(
	_ runner.Task,
	arguments []string,
) error {
	if catalog.runRecorder != nil {
		catalog.runRecorder.validationCalls++
		catalog.runRecorder.validatedArguments = slices.Clone(arguments)
	}
	return nil
}

func (catalog catalogRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	_ runner.Task,
	arguments []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	if catalog.runRecorder != nil {
		catalog.runRecorder.buildCalls++
		catalog.runRecorder.builtArguments = slices.Clone(arguments)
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

func newCatalogTestServer(t *testing.T) *Server {
	t.Helper()
	return newCatalogTestServerWithExtraTasks(t, 0)
}

func newCatalogTestServerWithExtraTasks(t *testing.T, extraTasks int) *Server {
	return newCatalogTestServerWithRunner(t, catalogRunner{extraTasks: extraTasks})
}

func newCatalogTestServerWithRunner(t *testing.T, candidate runner.Runner) *Server {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(testRegistration(candidate))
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

func TestTaskArgumentsRejectAssignmentFormsBeforeRunnerValidation(t *testing.T) {
	testCases := []struct {
		name        string
		taskID      string
		wantMessage string
		arguments   []string
		startAsync  bool
	}{
		{
			name:      "matching name",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"target=dev"},
			wantMessage: "argument \"target=dev\" must be a positional value for " +
				"declared parameter \"target\"; omit the \"target=\" prefix",
		},
		{
			name:      "matching name with an empty value",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"target="},
			wantMessage: "argument \"target=\" must be a positional value for " +
				"declared parameter \"target\"; omit the \"target=\" prefix",
			startAsync: true,
		},
		{
			name:      "misspelled name",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"pit_chekout=../pit"},
			wantMessage: "argument \"pit_chekout=../pit\" must be a positional value; " +
				"declared parameter \"target\" does not take the name=value form",
		},
		{
			name:      "wrong name",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"checkout=../pit"},
			wantMessage: "argument \"checkout=../pit\" must be a positional value; " +
				"declared parameter \"target\" does not take the name=value form",
		},
		{
			name:      "matching name after a positional value",
			taskID:    "catalog:check-debug-matrix",
			arguments: []string{"dev", "target=x"},
			wantMessage: "argument \"target=x\" must be a positional value for " +
				"declared parameter \"target\"; omit the \"target=\" prefix",
		},
		{
			name:      "matching second parameter name",
			taskID:    "catalog:check-debug-matrix",
			arguments: []string{"dev", "profile=x"},
			wantMessage: "argument \"profile=x\" must be a positional value for " +
				"declared parameter \"profile\"; omit the \"profile=\" prefix",
		},
		{
			name:      "plus parameter name",
			taskID:    "catalog:check-debug-options",
			arguments: []string{"options=lint"},
			wantMessage: "argument \"options=lint\" must be a positional value for " +
				"declared parameter \"options\"; omit the \"options=\" prefix",
		},
		{
			name:      "star parameter name",
			taskID:    "catalog:check-debug-labels",
			arguments: []string{"labels=fast"},
			wantMessage: "argument \"labels=fast\" must be a positional value for " +
				"declared parameter \"labels\"; omit the \"labels=\" prefix",
		},
		{
			name:      "singular parameter name among variadic items",
			taskID:    "catalog:usage",
			arguments: []string{"week", "JMW=tree", "period=week"},
			wantMessage: "argument \"period=week\" must be a positional value for " +
				"declared parameter \"period\"; omit the \"period=\" prefix",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := &catalogRunRecorder{}
			server := newCatalogTestServerWithRunner(t, catalogInputValidatingRunner{
				catalogRunner: catalogRunner{
					runRecorder:             recorder,
					argumentValidationTasks: true,
				},
			})
			input := runTaskInput{
				ProjectPath: ".",
				TaskID:      testCase.taskID,
				Arguments:   testCase.arguments,
			}
			var receipt runReceipt
			var err error
			if testCase.startAsync {
				_, receipt, err = server.startTask(context.Background(), nil, startTaskInput{
					ProjectPath: input.ProjectPath,
					TaskID:      input.TaskID,
					Arguments:   input.Arguments,
				})
			} else {
				_, receipt, err = server.runTask(context.Background(), nil, input)
			}
			if err != nil || receipt.Status != runstore.StatusSpawnError || receipt.RunID == "" {
				t.Fatalf("rejected task = %#v, %v", receipt, err)
			}
			if receipt.Message != testCase.wantMessage {
				t.Fatalf("rejection = %q, want %q", receipt.Message, testCase.wantMessage)
			}
			if recorder.validationCalls != 0 || recorder.buildCalls != 0 {
				t.Fatalf(
					"runner validation/build calls = %d/%d, want 0/0",
					recorder.validationCalls,
					recorder.buildCalls,
				)
			}
			meta, metaErr := server.store.Get(receipt.RunID)
			if metaErr != nil {
				t.Fatal(metaErr)
			}
			if meta.Status != runstore.StatusSpawnError || meta.PID != 0 {
				t.Fatalf("rejected task ledger entry = %#v", meta)
			}
		})
	}
}

func TestAgentModelRefusalBeforeProcessStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX shell")
	}
	fixtureRoot := t.TempDir()
	binary := filepath.Join(fixtureRoot, "fixture-agent")
	// #nosec G306 -- this executable is an isolated test fixture, never an agent CLI.
	if err := os.WriteFile(binary, []byte(
		"#!/bin/sh\nprintf started > \"$JMW_MODEL_TEST_MARKER\"\n",
	), 0o700); err != nil {
		t.Fatal(err)
	}
	runners, err := runnertest.NewRegistry(agentrunner.Registration(
		binary,
		binary,
		binary,
		binary,
		binary,
	))
	if err != nil {
		t.Fatal(err)
	}
	candidate, ok := runners.Get("agent")
	if !ok {
		t.Fatal("agent runner is absent")
	}
	for _, async := range []bool{false, true} {
		for _, scoped := range []bool{false, true} {
			t.Run(fmt.Sprintf("async=%t/scoped=%t", async, scoped), func(t *testing.T) {
				caseRoot := t.TempDir()
				root := filepath.Join(caseRoot, "worktree")
				temporaryRoot := filepath.Join(caseRoot, "tmp")
				stateRoot := filepath.Join(caseRoot, "agent-state")
				for _, path := range []string{filepath.Join(root, ".git"), temporaryRoot, stateRoot} {
					if err := os.MkdirAll(path, 0o750); err != nil {
						t.Fatal(err)
					}
				}
				marker := filepath.Join(root, "process-started")
				t.Setenv("JMW_MODEL_TEST_MARKER", marker)
				t.Setenv("TMPDIR", temporaryRoot)
				t.Setenv("CLAUDE_CONFIG_DIR", stateRoot)
				server := newRunnerTestServer(t, root, candidate)
				input := runTaskInput{
					ProjectPath: ".",
					TaskID:      "agent:claude",
					Arguments:   []string{"update", "cc://x"},
				}
				if scoped {
					input.WriteScope = []string{"."}
				}
				var receipt runReceipt
				var runErr error
				if async {
					_, receipt, runErr = server.startTask(context.Background(), nil, startTaskInput{
						ProjectPath: input.ProjectPath,
						TaskID:      input.TaskID,
						Arguments:   input.Arguments,
						WriteScope:  input.WriteScope,
					})
				} else {
					_, receipt, runErr = server.runTask(context.Background(), nil, input)
				}
				assertAgentModelRefusal(t, server, receipt, runErr, marker)
			})
		}
	}
}

func assertAgentModelRefusal(
	t *testing.T,
	server *Server,
	receipt runReceipt,
	runErr error,
	marker string,
) {
	t.Helper()
	if runErr != nil || receipt.RunID == "" {
		t.Fatalf("task receipt = %#v, %v", receipt, runErr)
	}
	if receipt.Status == runstore.StatusRunning {
		_, _, waitErr := server.waitRun(context.Background(), nil, waitRunInput{
			RunID: receipt.RunID,
		})
		if waitErr != nil {
			t.Fatal(waitErr)
		}
	}
	want := `task "agent:claude" parameter "model" must start with an ASCII letter ` +
		`or digit and contain only ASCII letters, digits, or ._-@[]`
	if receipt.Status != runstore.StatusSpawnError || receipt.Message != want {
		t.Errorf("task receipt = %#v, want spawn_error: %s", receipt, want)
	}
	meta, metaErr := server.store.Get(receipt.RunID)
	if metaErr != nil {
		t.Fatal(metaErr)
	}
	if meta.Status != runstore.StatusSpawnError || meta.PID != 0 {
		t.Errorf("rejected task ledger entry = %#v", meta)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Errorf("process marker stat = %v, want file absent", statErr)
	}
}

func TestTaskArgumentsPreserveAllowedPositionalValues(t *testing.T) {
	testCases := []struct {
		name      string
		taskID    string
		arguments []string
	}{
		{
			name:      "declared positional value",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"dev"},
		},
		{
			name:      "leading dash equals value with declared parameters",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"--target=dev"},
		},
		{
			name:      "path equals value with declared parameters",
			taskID:    "catalog:check-debug-dev",
			arguments: []string{"path/to=x"},
		},
		{
			name:      "KEY=value items of a plus parameter",
			taskID:    "catalog:check-debug-options",
			arguments: []string{"JMW=tree", "PIT=tree"},
		},
		{
			name:      "KEY=value items of a star parameter after a singular one",
			taskID:    "catalog:usage",
			arguments: []string{"week", "JMW=tree", "PIT=tree"},
		},
		{
			name:      "name=value shape without declared parameters",
			taskID:    "catalog:build",
			arguments: []string{"target=dev"},
		},
		{
			name:      "empty parameter name permits an equals positional value",
			taskID:    "catalog:check-empty-parameter",
			arguments: []string{"=value"},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := &catalogRunRecorder{}
			server := newCatalogTestServerWithRunner(t, catalogInputValidatingRunner{
				catalogRunner: catalogRunner{
					runRecorder:             recorder,
					argumentValidationTasks: true,
				},
			})
			_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: ".",
				TaskID:      testCase.taskID,
				Arguments:   testCase.arguments,
			})
			if err != nil || receipt.Status != runstore.StatusOK {
				t.Fatalf("allowed task = %#v, %v", receipt, err)
			}
			if recorder.validationCalls != 1 || recorder.buildCalls != 1 {
				t.Fatalf(
					"runner validation/build calls = %d/%d, want 1/1",
					recorder.validationCalls,
					recorder.buildCalls,
				)
			}
			if !reflect.DeepEqual(recorder.validatedArguments, testCase.arguments) ||
				!reflect.DeepEqual(recorder.builtArguments, testCase.arguments) {
				t.Fatalf(
					"runner arguments = validation %#v, build %#v, want %#v",
					recorder.validatedArguments,
					recorder.builtArguments,
					testCase.arguments,
				)
			}
		})
	}
}

func listedTaskIDs(tasks []taskOutput) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

func TestListTasksPaginationDefaultsToFifty(t *testing.T) {
	server := newCatalogTestServerWithExtraTasks(t, 195)
	result, output, err := server.listTasks(
		context.Background(),
		nil,
		listTasksInput{ProjectPath: "."},
	)
	if err != nil || result != nil || output.Error != nil {
		t.Fatalf("list_tasks default page = %#v, %#v, %v", result, output, err)
	}
	if len(output.Tasks) != 50 {
		t.Fatalf("default page size = %d, want 50", len(output.Tasks))
	}
	if !output.Truncated || output.NextCursor != output.Tasks[49].ID {
		t.Fatalf("default continuation = %#v", output)
	}
	if output.AppliedFilter.Returned != 50 || output.AppliedFilter.Discovered != 201 {
		t.Fatalf("default page counters = %#v", output.AppliedFilter)
	}
}

func TestListTasksPaginationTerminalPageIsShorterThanLimit(t *testing.T) {
	server := newCatalogTestServer(t)
	limit := 4
	_, first, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Limit:       &limit,
	})
	if err != nil || first.Error != nil || !first.Truncated || first.NextCursor == "" {
		t.Fatalf("first page = %#v, %v", first, err)
	}
	_, terminal, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Limit:       &limit,
		Cursor:      first.NextCursor,
	})
	if err != nil || terminal.Error != nil {
		t.Fatalf("terminal page = %#v, %v", terminal, err)
	}
	if len(terminal.Tasks) != 2 {
		t.Fatalf("terminal page size = %d, want 2", len(terminal.Tasks))
	}
	if terminal.Truncated || terminal.NextCursor != "" {
		t.Fatalf("terminal continuation = %#v", terminal)
	}
	if terminal.AppliedFilter.Returned != 2 || terminal.AppliedFilter.Discovered != 6 {
		t.Fatalf("terminal page counters = %#v", terminal.AppliedFilter)
	}
}

func TestListTasksPaginationAcceptsMaximumLimit(t *testing.T) {
	server := newCatalogTestServerWithExtraTasks(t, 195)
	limit := 200
	result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Limit:       &limit,
	})
	if err != nil || result != nil || output.Error != nil {
		t.Fatalf("list_tasks limit 200 = %#v, %#v, %v", result, output, err)
	}
	if len(output.Tasks) != 200 {
		t.Fatalf("page size = %d, want 200", len(output.Tasks))
	}
	if !output.Truncated || output.NextCursor != output.Tasks[199].ID {
		t.Fatalf("limit 200 continuation = %#v", output)
	}
	if output.AppliedFilter.Returned != 200 || output.AppliedFilter.Discovered != 201 {
		t.Fatalf("limit 200 counters = %#v", output.AppliedFilter)
	}
}

func TestListTasksPaginationResponseStaysWithinBudget(t *testing.T) {
	server := newCatalogTestServerWithExtraTasks(t, maxListLimit)
	maximum := maxListLimit
	for _, testCase := range []struct {
		limit *int
		name  string
	}{
		{name: "default"},
		{name: "maximum", limit: &maximum},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
				ProjectPath: ".",
				Limit:       testCase.limit,
			})
			if err != nil || result != nil || output.Error != nil {
				t.Fatalf("list_tasks = %#v, %#v, %v", result, output, err)
			}
			encoded, err := json.Marshal(output)
			if err != nil {
				t.Fatal(err)
			}
			if len(encoded) > maxListTasksResponseBytes {
				t.Fatalf(
					"response size = %d bytes, budget = %d bytes",
					len(encoded),
					maxListTasksResponseBytes,
				)
			}
		})
	}
}

func TestListTasksPaginationTraversesTheCatalog(t *testing.T) {
	server := newCatalogTestServer(t)
	limit := 2
	want := []string{
		"catalog:build",
		"catalog:check-debug",
		"catalog:check-debug-dev",
		"catalog:check-release",
		"catalog:_helper",
		"catalog:_helper-debug",
	}
	var got []string
	cursor := ""
	for {
		result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
			ProjectPath: ".",
			Limit:       &limit,
			Cursor:      cursor,
		})
		if err != nil || result != nil || output.Error != nil {
			t.Fatalf("list_tasks page = %#v, %#v, %v", result, output, err)
		}
		if len(output.Tasks) != limit {
			t.Fatalf("page size = %d, want %d", len(output.Tasks), limit)
		}
		if output.AppliedFilter.Discovered != len(want) {
			t.Errorf("discovered = %d, want %d", output.AppliedFilter.Discovered, len(want))
		}
		if output.AppliedFilter.Returned != len(output.Tasks) {
			t.Errorf(
				"returned = %d, want page size %d",
				output.AppliedFilter.Returned,
				len(output.Tasks),
			)
		}
		got = append(got, listedTaskIDs(output.Tasks)...)
		if !output.Truncated {
			if output.NextCursor != "" {
				t.Fatalf("terminal next cursor = %q, want empty", output.NextCursor)
			}
			break
		}
		if output.NextCursor != output.Tasks[len(output.Tasks)-1].ID {
			t.Fatalf(
				"next cursor = %q, want last task ID %q",
				output.NextCursor,
				output.Tasks[len(output.Tasks)-1].ID,
			)
		}
		cursor = output.NextCursor
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("traversed task IDs = %#v, want %#v", got, want)
	}
}

func TestListTasksPaginationFollowsTheFilter(t *testing.T) {
	server := newCatalogTestServer(t)
	limit := 1
	want := []string{
		"catalog:check-debug",
		"catalog:check-debug-dev",
		"catalog:check-release",
	}
	var got []string
	cursor := ""
	for {
		result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
			ProjectPath: ".",
			NamePrefix:  "check-",
			Limit:       &limit,
			Cursor:      cursor,
		})
		if err != nil || result != nil || output.Error != nil {
			t.Fatalf("filtered list_tasks page = %#v, %#v, %v", result, output, err)
		}
		if len(output.Tasks) > limit {
			t.Fatalf("filtered page size = %d, limit %d", len(output.Tasks), limit)
		}
		if output.AppliedFilter.Discovered != 6 || output.AppliedFilter.Pruned.Name != 3 {
			t.Errorf("filtered counters = %#v", output.AppliedFilter)
		}
		if output.AppliedFilter.Returned != len(output.Tasks) {
			t.Errorf(
				"returned = %d, want page size %d",
				output.AppliedFilter.Returned,
				len(output.Tasks),
			)
		}
		got = append(got, listedTaskIDs(output.Tasks)...)
		if !output.Truncated {
			if output.NextCursor != "" {
				t.Fatalf("terminal next cursor = %q, want empty", output.NextCursor)
			}
			break
		}
		if output.NextCursor != output.Tasks[len(output.Tasks)-1].ID {
			t.Fatalf(
				"next cursor = %q, want last filtered task ID %q",
				output.NextCursor,
				output.Tasks[len(output.Tasks)-1].ID,
			)
		}
		cursor = output.NextCursor
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("filtered task IDs = %#v, want %#v", got, want)
	}
}

func TestListTasksPaginationKeepsFullCatalogFilterCounters(t *testing.T) {
	server := newCatalogTestServer(t)
	limit := 1
	_, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Names:       []string{"check-debug", "check-debug-dev", "absent"},
		Limit:       &limit,
	})
	if err != nil || output.Error != nil {
		t.Fatalf("exact-name page = %#v, %v", output, err)
	}
	if output.AppliedFilter.Discovered != 6 ||
		output.AppliedFilter.Pruned.Name != 4 ||
		!reflect.DeepEqual(output.AppliedFilter.UnknownNames, []string{"absent"}) {
		t.Fatalf("full-catalog counters = %#v", output.AppliedFilter)
	}
	if output.AppliedFilter.Returned != 1 {
		t.Fatalf("returned = %d, want 1", output.AppliedFilter.Returned)
	}
}

func TestListTasksRejectsInvalidPagination(t *testing.T) {
	server := newCatalogTestServer(t)
	for _, limit := range []int{-1, 0, maxListLimit + 1} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
				ProjectPath: ".",
				Limit:       &limit,
			})
			if err != nil {
				t.Fatalf("list_tasks returned a transport error: %v", err)
			}
			if result == nil || !result.IsError || output.Error == nil {
				t.Fatalf("invalid limit = %#v, %#v", result, output)
			}
			if output.Error.Message != fmt.Sprintf("limit must be between 1 and %d", maxListLimit) {
				t.Fatalf("error = %q", output.Error.Message)
			}
			if len(output.Tasks) != 0 {
				t.Fatalf("invalid limit returned tasks: %#v", output.Tasks)
			}
		})
	}

	result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Cursor:      "catalog:missing",
	})
	if err != nil {
		t.Fatalf("list_tasks returned a transport error: %v", err)
	}
	if result == nil || !result.IsError || output.Error == nil {
		t.Fatalf("unknown cursor = %#v, %#v", result, output)
	}
	if output.Error.Message != `unknown task cursor "catalog:missing"` {
		t.Fatalf("error = %q", output.Error.Message)
	}
	if len(output.Tasks) != 0 || output.AppliedFilter.Returned != 0 {
		t.Fatalf("unknown cursor returned tasks: %#v", output)
	}
}

func TestListLimitUsesCallersDefault(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		fallback int
	}{
		{name: "runs", fallback: runListDefaultLimit},
		{name: "tasks", fallback: taskListDefaultLimit},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			limit, err := listLimit(nil, testCase.fallback)
			if err != nil || limit != testCase.fallback {
				t.Fatalf("listLimit(nil, %d) = %d, %v", testCase.fallback, limit, err)
			}
		})
	}
}

// TestListTasksSelectorsSelectServerSide pins the matching semantics of every
// task selector, so an agent can trust one call instead of fetching the whole
// catalog and filtering it again on its own side.
func TestListTasksSelectorsSelectServerSide(t *testing.T) {
	server := newRunnerTestServer(t, t.TempDir(), catalogRunner{}, unavailableToolRunner{})
	for name, testCase := range map[string]struct {
		input        listTasksInput
		wantIDs      []string
		wantUnknown  []string
		wantPruned   taskPruned
		wantReturned int
	}{
		"legacy request returns the whole catalog": {
			input: listTasksInput{ProjectPath: "."},
			wantIDs: []string{
				"catalog:build",
				"catalog:check-debug",
				"catalog:check-debug-dev",
				"catalog:check-release",
				"catalog:_helper",
				"catalog:_helper-debug",
			},
			wantReturned: 6,
		},
		"one exact name": {
			input:        listTasksInput{ProjectPath: ".", Names: []string{"check-debug-dev"}},
			wantIDs:      []string{"catalog:check-debug-dev"},
			wantPruned:   taskPruned{Name: 5},
			wantReturned: 1,
		},
		"exact task ID": {
			input:        listTasksInput{ProjectPath: ".", Names: []string{"catalog:check-debug"}},
			wantIDs:      []string{"catalog:check-debug"},
			wantPruned:   taskPruned{Name: 5},
			wantReturned: 1,
		},
		"same task requested by name and ID": {
			input: listTasksInput{
				ProjectPath: ".",
				Names:       []string{"check-debug", "catalog:check-debug"},
			},
			wantIDs:      []string{"catalog:check-debug"},
			wantPruned:   taskPruned{Name: 5},
			wantReturned: 1,
		},
		"several exact names": {
			input: listTasksInput{
				ProjectPath: ".",
				Names:       []string{" check-debug ", "check-debug-dev", "check-debug"},
			},
			wantIDs:      []string{"catalog:check-debug", "catalog:check-debug-dev"},
			wantPruned:   taskPruned{Name: 4},
			wantReturned: 2,
		},
		"unknown exact name is reported next to the matches": {
			input: listTasksInput{
				ProjectPath: ".",
				Names:       []string{"check-debug", "check-nothing"},
			},
			wantIDs:      []string{"catalog:check-debug"},
			wantUnknown:  []string{"check-nothing"},
			wantPruned:   taskPruned{Name: 5},
			wantReturned: 1,
		},
		"no exact name matches": {
			input:       listTasksInput{ProjectPath: ".", Names: []string{"absent"}},
			wantIDs:     []string{},
			wantUnknown: []string{"absent"},
			wantPruned:  taskPruned{Name: 6},
		},
		"name prefix": {
			input: listTasksInput{ProjectPath: ".", NamePrefix: "check-"},
			wantIDs: []string{
				"catalog:check-debug",
				"catalog:check-debug-dev",
				"catalog:check-release",
			},
			wantPruned:   taskPruned{Name: 3},
			wantReturned: 3,
		},
		"name prefix is case sensitive": {
			input:      listTasksInput{ProjectPath: ".", NamePrefix: "Check-"},
			wantIDs:    []string{},
			wantPruned: taskPruned{Name: 6},
		},
		"query matches the name or the description without case": {
			input: listTasksInput{ProjectPath: ".", Query: "debug"},
			wantIDs: []string{
				"catalog:check-debug",
				"catalog:check-debug-dev",
				"catalog:_helper-debug",
			},
			wantPruned:   taskPruned{Name: 3},
			wantReturned: 3,
		},
		"public visibility drops the private helpers": {
			input: listTasksInput{ProjectPath: ".", Visibility: taskVisibilityPublic},
			wantIDs: []string{
				"catalog:build",
				"catalog:check-debug",
				"catalog:check-debug-dev",
				"catalog:check-release",
			},
			wantPruned:   taskPruned{Visibility: 2},
			wantReturned: 4,
		},
		"private visibility keeps only the private helpers": {
			input:        listTasksInput{ProjectPath: ".", Visibility: taskVisibilityPrivate},
			wantIDs:      []string{"catalog:_helper", "catalog:_helper-debug"},
			wantPruned:   taskPruned{Visibility: 4},
			wantReturned: 2,
		},
		"visibility and a selector narrow together": {
			input: listTasksInput{
				ProjectPath: ".",
				Query:       "debug",
				Visibility:  taskVisibilityPublic,
			},
			wantIDs:      []string{"catalog:check-debug", "catalog:check-debug-dev"},
			wantPruned:   taskPruned{Visibility: 2, Name: 2},
			wantReturned: 2,
		},
		"visibility does not make an exact name unknown": {
			input: listTasksInput{
				ProjectPath: ".",
				Names:       []string{"_helper"},
				Visibility:  taskVisibilityPublic,
			},
			wantIDs:    []string{},
			wantPruned: taskPruned{Visibility: 2, Name: 4},
		},
		"runner filter does not make an exact name unknown": {
			input:      listTasksInput{ProjectPath: ".", Runner: "fake", Names: []string{"build"}},
			wantIDs:    []string{},
			wantPruned: taskPruned{Runner: 6},
		},
	} {
		t.Run(name, func(t *testing.T) {
			result, output, err := server.listTasks(context.Background(), nil, testCase.input)
			if err != nil || result != nil || output.Error != nil {
				t.Fatalf("list_tasks = %#v, %#v, %v", result, output, err)
			}
			if got := listedTaskIDs(output.Tasks); !reflect.DeepEqual(got, testCase.wantIDs) {
				t.Fatalf("task IDs = %#v, want %#v", got, testCase.wantIDs)
			}
			if !reflect.DeepEqual(output.AppliedFilter.UnknownNames, testCase.wantUnknown) {
				t.Errorf(
					"unknown names = %#v, want %#v",
					output.AppliedFilter.UnknownNames,
					testCase.wantUnknown,
				)
			}
			if output.AppliedFilter.Pruned != testCase.wantPruned {
				t.Errorf("pruned = %#v, want %#v", output.AppliedFilter.Pruned, testCase.wantPruned)
			}
			if output.AppliedFilter.Returned != testCase.wantReturned {
				t.Errorf(
					"returned = %d, want %d",
					output.AppliedFilter.Returned,
					testCase.wantReturned,
				)
			}
			if output.AppliedFilter.Discovered != 6 {
				t.Errorf("discovered = %d, want 6", output.AppliedFilter.Discovered)
			}
		})
	}
}

// TestListTasksAppliedFilterReportsTheDefaults keeps the diagnostics of an
// unfiltered request explicit, the way list_projects reports its own defaults.
func TestListTasksAppliedFilterReportsTheDefaults(t *testing.T) {
	server := newCatalogTestServer(t)
	_, output, err := server.listTasks(context.Background(), nil, listTasksInput{ProjectPath: "."})
	if err != nil {
		t.Fatal(err)
	}
	want := appliedTaskFilterOutput{
		ProjectPath: ".",
		Names:       []string{},
		Visibility:  taskVisibilityAll,
		Detail:      taskDetailCompact,
		DefaultsApplied: []string{
			"runner",
			"names",
			"name_prefix",
			"query",
			"visibility",
			"detail",
			"include_stats",
			"include_metadata",
		},
		Discovered: 6,
		Returned:   6,
	}
	if !reflect.DeepEqual(output.AppliedFilter, want) {
		t.Fatalf("applied filter = %#v, want %#v", output.AppliedFilter, want)
	}
}

// seedTaskRun gives a task the run history a full listing reports, so the two
// detail modes can be compared on a task that actually has statistics.
func seedTaskRun(t *testing.T, server *Server, taskID string) {
	t.Helper()
	_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
		ProjectPath: ".",
		TaskID:      taskID,
	})
	if err != nil || receipt.Status != runstore.StatusOK {
		t.Fatalf("seed run = %#v, %v", receipt, err)
	}
}

// TestListTasksFullDetailKeepsItsShape holds the full listing on the answer it
// gave while it was the default.
func TestListTasksFullDetailKeepsItsShape(t *testing.T) {
	server := newCatalogTestServer(t)
	seedTaskRun(t, server, "catalog:check-debug-dev")
	_, full, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Names:       []string{"check-debug-dev"},
		Detail:      taskDetailFull,
	})
	if err != nil || len(full.Tasks) != 1 {
		t.Fatalf("full list_tasks = %#v, %v", full, err)
	}
	if full.Tasks[0].Meta == nil || full.Tasks[0].Stats == nil {
		t.Fatalf("full task = %#v, want metadata and statistics", full.Tasks[0])
	}
	if full.Tasks[0].Description != "Run the debug gate against the dev profile." {
		t.Errorf("full description = %q", full.Tasks[0].Description)
	}
}

// TestListTasksCompactDetailStaysRunnable keeps the compact listing, which is
// the default, on the fields an agent needs to pick a task and to invoke it
// with its parameters.
func TestListTasksCompactDetailStaysRunnable(t *testing.T) {
	server := newCatalogTestServer(t)
	seedTaskRun(t, server, "catalog:check-debug-dev")
	_, compact, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Names:       []string{"check-debug-dev"},
	})
	if err != nil || len(compact.Tasks) != 1 {
		t.Fatalf("compact list_tasks = %#v, %v", compact, err)
	}
	task := compact.Tasks[0]
	if task.Meta != nil || task.Stats != nil {
		t.Fatalf("compact task = %#v, want no metadata and no statistics", task)
	}
	if task.ID != "catalog:check-debug-dev" ||
		task.Runner != "catalog" ||
		task.Name != "check-debug-dev" ||
		task.Private {
		t.Fatalf("compact task identity = %#v", task)
	}
	if len(task.Params) != 1 || task.Params[0].Name != "target" {
		t.Fatalf("compact parameters = %#v, want the parameters needed to invoke the task", task.Params)
	}
	_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
		ProjectPath: ".",
		TaskID:      task.ID,
		Arguments:   []string{"dev"},
	})
	if err != nil || receipt.Status != runstore.StatusOK {
		t.Fatalf("run the compactly listed task = %#v, %v", receipt, err)
	}
}

// TestListTasksCompactExtrasAreOptIn keeps the bulky parts of a listing
// available without giving up the compact default.
func TestListTasksCompactExtrasAreOptIn(t *testing.T) {
	server := newCatalogTestServer(t)
	enabled := true
	_, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath:     ".",
		Names:           []string{"check-debug"},
		Detail:          taskDetailCompact,
		IncludeMetadata: &enabled,
	})
	if err != nil || len(output.Tasks) != 1 {
		t.Fatalf("compact list_tasks = %#v, %v", output, err)
	}
	if output.Tasks[0].Meta == nil {
		t.Fatalf("opted-in metadata = %#v", output.Tasks[0])
	}
	if !output.AppliedFilter.IncludeMetadata || output.AppliedFilter.IncludeStats {
		t.Fatalf("applied filter = %#v", output.AppliedFilter)
	}
	if slices.Contains(output.AppliedFilter.DefaultsApplied, "include_metadata") {
		t.Errorf("defaults applied = %#v", output.AppliedFilter.DefaultsApplied)
	}

	disabled := false
	_, plain, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath:     ".",
		Names:           []string{"check-debug"},
		Detail:          taskDetailFull,
		IncludeMetadata: &disabled,
		IncludeStats:    &disabled,
	})
	if err != nil || len(plain.Tasks) != 1 {
		t.Fatalf("full list_tasks without extras = %#v, %v", plain, err)
	}
	if plain.Tasks[0].Meta != nil || plain.Tasks[0].Stats != nil {
		t.Fatalf("opted-out extras = %#v", plain.Tasks[0])
	}
}

// TestListTasksCompactShortensADescription keeps a long task doc from spending
// the context a compact listing was asked to save.
func TestListTasksCompactShortensADescription(t *testing.T) {
	server := newCatalogTestServer(t)
	_, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Names:       []string{"check-release"},
		Detail:      taskDetailCompact,
	})
	if err != nil || len(output.Tasks) != 1 {
		t.Fatalf("compact list_tasks = %#v, %v", output, err)
	}
	description := output.Tasks[0].Description
	if strings.Contains(description, "\n") || strings.Contains(description, "exit codes") {
		t.Fatalf("compact description keeps more than its first line: %q", description)
	}
	if !strings.HasSuffix(description, "...") ||
		len([]rune(description)) > listedTextRunes+len("...") {
		t.Fatalf("compact description = %q", description)
	}
}

func TestShortTaskDescription(t *testing.T) {
	for name, testCase := range map[string]struct {
		description string
		want        string
	}{
		"empty":              {description: "", want: ""},
		"single line":        {description: "Build the module.", want: "Build the module."},
		"first line only":    {description: "Build the module.\nAnd more.", want: "Build the module."},
		"carriage return":    {description: "Build the module.\r\nAnd more.", want: "Build the module."},
		"multi-byte is kept": {description: strings.Repeat("ä", 10), want: strings.Repeat("ä", 10)},
		"truncated": {
			description: strings.Repeat("a", listedTextRunes+10),
			want:        strings.Repeat("a", listedTextRunes) + "...",
		},
		"trailing whitespace is trimmed before the ellipsis": {
			description: strings.Repeat("a", listedTextRunes-1) + "\t" + strings.Repeat("b", 10),
			want:        strings.Repeat("a", listedTextRunes-1) + "...",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := shortTaskDescription(testCase.description); got != testCase.want {
				t.Fatalf("shortTaskDescription = %q, want %q", got, testCase.want)
			}
		})
	}
}

// TestListTasksRejectsContradictorySelectors keeps an ambiguous request an
// explicit error instead of a silently guessed listing.
func TestListTasksRejectsContradictorySelectors(t *testing.T) {
	server := newCatalogTestServer(t)
	for name, testCase := range map[string]struct {
		input   listTasksInput
		message string
	}{
		"names and prefix": {
			input: listTasksInput{
				ProjectPath: ".",
				Names:       []string{"check-debug"},
				NamePrefix:  "check-",
			},
			message: "names and name_prefix must not be combined; use one task selector per request",
		},
		"names and query": {
			input:   listTasksInput{ProjectPath: ".", Names: []string{"check-debug"}, Query: "check"},
			message: "names and query must not be combined; use one task selector per request",
		},
		"prefix and query": {
			input:   listTasksInput{ProjectPath: ".", NamePrefix: "check-", Query: "check"},
			message: "name_prefix and query must not be combined; use one task selector per request",
		},
		"every selector": {
			input: listTasksInput{
				ProjectPath: ".",
				Names:       []string{"check-debug"},
				NamePrefix:  "check-",
				Query:       "check",
			},
			message: "names and name_prefix and query must not be combined; " +
				"use one task selector per request",
		},
		"empty names": {
			input:   listTasksInput{ProjectPath: ".", Names: []string{}},
			message: "names must not be empty",
		},
		"blank name": {
			input:   listTasksInput{ProjectPath: ".", Names: []string{"check-debug", "  "}},
			message: "names must not contain a blank entry",
		},
		"blank prefix": {
			input:   listTasksInput{ProjectPath: ".", NamePrefix: "  "},
			message: "name_prefix must not be blank",
		},
		"blank query": {
			input:   listTasksInput{ProjectPath: ".", Query: " "},
			message: "query must not be blank",
		},
		"unknown visibility": {
			input:   listTasksInput{ProjectPath: ".", Visibility: "hidden"},
			message: "visibility must be public, private, or all",
		},
		"unknown detail": {
			input:   listTasksInput{ProjectPath: ".", Detail: "short"},
			message: "detail must be compact or full",
		},
	} {
		t.Run(name, func(t *testing.T) {
			result, output, err := server.listTasks(context.Background(), nil, testCase.input)
			if err != nil {
				t.Fatalf("list_tasks returned a transport error: %v", err)
			}
			if result == nil || !result.IsError || output.Error == nil {
				t.Fatalf("invalid request = %#v, %#v", result, output)
			}
			if output.Error.Message != testCase.message {
				t.Fatalf("error = %q, want %q", output.Error.Message, testCase.message)
			}
			if len(output.Tasks) != 0 {
				t.Fatalf("invalid request returned tasks: %#v", output.Tasks)
			}
			if output.AppliedFilter.ProjectPath != testCase.input.ProjectPath ||
				output.AppliedFilter.Visibility != taskVisibilityAll ||
				output.AppliedFilter.Detail != taskDetailCompact {
				t.Fatalf("invalid request lost its applied filter: %#v", output.AppliedFilter)
			}
		})
	}
}

// TestListTasksRunnerFilterStillNarrowsTheIssues keeps the runner filter and
// the new task selectors independent.
func TestListTasksRunnerFilterStillNarrowsTheIssues(t *testing.T) {
	server := newCatalogTestServer(t)
	_, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: ".",
		Runner:      "catalog",
		NamePrefix:  "check-debug",
		Detail:      taskDetailCompact,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"catalog:check-debug", "catalog:check-debug-dev"}
	if got := listedTaskIDs(output.Tasks); !reflect.DeepEqual(got, want) {
		t.Fatalf("task IDs = %#v, want %#v", got, want)
	}
	if output.AppliedFilter.Runner != "catalog" ||
		slices.Contains(output.AppliedFilter.DefaultsApplied, "runner") {
		t.Fatalf("applied filter = %#v", output.AppliedFilter)
	}
	if output.AppliedFilter.Discovered != 6 || output.AppliedFilter.Returned != 2 {
		t.Fatalf("applied filter counters = %#v", output.AppliedFilter)
	}
}

// TestListTasksReportsTheFilterOfAFailedLookup keeps the diagnostics readable
// when the project itself cannot be resolved.
func TestListTasksReportsTheFilterOfAFailedLookup(t *testing.T) {
	server := newCatalogTestServer(t)
	result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: "../outside",
		Names:       []string{"check-debug"},
	})
	if err != nil || result == nil || !result.IsError || output.Error == nil {
		t.Fatalf("list_tasks outside the workspace = %#v, %#v, %v", result, output, err)
	}
	if !reflect.DeepEqual(output.AppliedFilter.Names, []string{"check-debug"}) {
		t.Fatalf("applied filter = %#v", output.AppliedFilter)
	}
}

// TestListTasksExplainsAProjectPathOfAnotherTree keeps the rejection of an
// absolute project_path outside the root self-contained: the answer names the
// server root and the expected forms, so the agent does not go looking for the
// rule in the guide.
func TestListTasksExplainsAProjectPathOfAnotherTree(t *testing.T) {
	server := newCatalogTestServer(t)
	result, output, err := server.listTasks(context.Background(), nil, listTasksInput{
		ProjectPath: t.TempDir(),
	})
	if err != nil || result == nil || !result.IsError || output.Error == nil {
		t.Fatalf("list_tasks with a foreign project_path = %#v, %#v, %v", result, output, err)
	}
	for _, expected := range []string{
		"invalid project path",
		"the path is outside the server root " + server.workspace.Root(),
		"project_path is a rel_path from list_projects",
		"an absolute path inside it",
	} {
		if !strings.Contains(output.Error.Message, expected) {
			t.Errorf("error %q does not mention %q", output.Error.Message, expected)
		}
	}
}

// TestListTasksAcceptsEveryProjectPathForm keeps the forms the rejection points
// at working: "." for the root, a rel_path as list_projects returns it, and the
// absolute path of either.
func TestListTasksAcceptsEveryProjectPathForm(t *testing.T) {
	server := newCatalogTestServer(t)
	nested := filepath.Join(server.workspace.Root(), "nested")
	if err := os.MkdirAll(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "justfile"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, projects, err := server.listProjects(context.Background(), nil, listProjectsInput{})
	if err != nil {
		t.Fatalf("list_projects = %#v, %v", projects, err)
	}
	relPath := ""
	for _, project := range projects.Projects {
		if project.RelPath != "." {
			relPath = project.RelPath
		}
	}
	if relPath == "" {
		t.Fatalf("list_projects returned no nested project: %#v", projects.Projects)
	}
	for _, path := range []string{".", relPath, server.workspace.Root(), nested} {
		result, output, listErr := server.listTasks(context.Background(), nil, listTasksInput{
			ProjectPath: path,
		})
		if listErr != nil || result != nil || output.Error != nil || len(output.Tasks) == 0 {
			t.Fatalf("list_tasks(%q) = %#v, %#v, %v", path, result, output, listErr)
		}
	}
}
