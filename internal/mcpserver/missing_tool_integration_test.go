// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	agentrunner "github.com/palchukovsky/just-mcp-work/internal/runner/agent"
	"github.com/palchukovsky/just-mcp-work/internal/runner/builtin"
	gorunner "github.com/palchukovsky/just-mcp-work/internal/runner/go"
	makerunner "github.com/palchukovsky/just-mcp-work/internal/runner/make"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestMissingBuiltinToolsAtMCPBoundary(t *testing.T) {
	root := missingToolProject(t)
	const image = "fixture:latest"
	empty := ""
	// Literals must pass each runner's pre-lookup validation.
	// Fields checked only after lookup are illustrative.
	tests := map[string]struct {
		task     runner.Task
		args     []string
		binaries []string
	}{
		"agent": {
			task: runner.Task{
				ID:          "agent:codex",
				Runner:      "agent",
				Name:        "codex",
				Description: "Run Codex with a prompt in this checkout.",
				Params: []runner.Param{
					{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
					{
						Name:    "model",
						Kind:    runner.ParamSingular,
						Default: &empty,
						Doc: "optional model: ASCII letter or digit first; " +
							"then ASCII letters, digits, or ._-@[]",
					},
					{
						Name:    "effort",
						Kind:    runner.ParamSingular,
						Default: &empty,
						Doc:     "optional model reasoning effort",
					},
				},
				Meta: map[string]any{
					"command": "exec [-m <model>] [-c model_reasoning_effort=<effort>] -- <prompt>",
				},
			},
			args:     []string{"fixture prompt"},
			binaries: []string{"codex", "claude", "agy", "cursor-agent", "grok"},
		},
		"cmake": {
			task: runner.Task{
				ID:     "cmake:configure:debug",
				Runner: "cmake",
				Name:   "debug",
				Meta:   map[string]any{"kind": "configure", "preset": "debug"},
			},
			binaries: []string{"cmake"},
		},
		"docker": {
			task: runner.Task{
				ID:          "docker:build",
				Runner:      "docker",
				Name:        "build",
				Description: "Build the project Dockerfile as " + image + ".",
				Meta:        map[string]any{"kind": "build", "image": image},
			},
			binaries: []string{"docker"},
		},
		"go": {
			task: runner.Task{
				ID:          "go:build",
				Runner:      "go",
				Name:        "build",
				Description: "Build every package in the Go module.",
				Meta:        map[string]any{"command": "build ./..."},
			},
			binaries: []string{"go"},
		},
		"just": {
			task: runner.Task{
				ID:     "just:hello",
				Runner: "just",
				Name:   "hello",
				Params: []runner.Param{},
				Meta: map[string]any{
					"aliases":  []string(nil),
					"confirm":  false,
					"group":    "",
					"modules":  map[string]any{},
					"namepath": "hello",
				},
			},
			binaries: []string{"just"},
		},
		"make": {
			task: runner.Task{
				ID:     "make:hello",
				Runner: "make",
				Name:   "hello",
				Meta:   map[string]any{"target": "hello"},
			},
			binaries: []string{"make"},
		},
	}
	registrations := builtin.Registrations()
	catalog, err := runner.NewCatalog(registrations...)
	if err != nil {
		t.Fatal(err)
	}
	registered := make(map[string]bool)
	var selections []runner.Selection
	for _, request := range catalog.PermissionRequests() {
		if _, found := tests[request.Name]; !found {
			t.Errorf("registered runner %q has no missing-tool test case", request.Name)
		}
		registered[request.Name] = true
		selections = append(selections, runner.Selection{Name: request.Name, Mode: runner.ModeSafe})
	}
	for name := range tests {
		if !registered[name] {
			t.Errorf("missing-tool test case %q has no registered runner", name)
		}
	}
	if t.Failed() {
		return
	}
	registry, err := runnertest.ResolveRegistry(selections, registrations...)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", t.TempDir())
	server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			candidate, ok := registry.Get(name)
			if !ok {
				t.Fatalf("resolved registry has no %q runner", name)
			}
			assertMissingRunnerLaunchRefused(t, candidate, root, test.task, test.args, test.binaries[0])

			_, listed, err := server.listTasks(t.Context(), nil, listTasksInput{
				ProjectPath: ".", Runner: name,
			})
			if err != nil || listed.Errors[name] != "" {
				t.Fatalf("list_tasks errors = %v, call error = %v", listed.Errors, err)
			}
			if len(listed.Tasks) != 0 {
				t.Fatalf(
					"list_tasks returned %v for a missing tool, want no tasks",
					listedTaskIDs(listed.Tasks),
				)
			}
			warning := listed.Warnings[name]
			for _, binary := range test.binaries {
				want := "find the " + binary + " binary: " + runner.ErrToolUnavailable.Error() + ": "
				if !strings.Contains("\n"+warning, "\n"+want) {
					t.Fatalf("list_tasks warning = %q, want %q", warning, want)
				}
			}
			// An agent launch names only its own binary, the first one listed.
			ownWarning, _, _ := strings.Cut(warning, "\n")
			assertMissingTaskLaunchRefused(t, server, store, name, test.task.ID, ownWarning)
		})
	}
}

func TestListingWarnsOnlyAboutWhatTheRequestAskedFor(t *testing.T) {
	root := missingToolProject(t)
	registrations := []runner.Registration{
		agentrunner.Registration("", "", "", "", ""),
		gorunner.Registration(""),
		makerunner.Registration(""),
	}
	registry, err := runnertest.ResolveRegistry([]runner.Selection{
		{Name: "agent", Mode: runner.ModeSafe},
		{Name: "go", Mode: runner.ModeSafe},
		{Name: "make", Mode: runner.ModeSafe},
	}, registrations...)
	if err != nil {
		t.Fatal(err)
	}
	binaries := t.TempDir()
	for _, binary := range []string{"codex", "go"} {
		if runtime.GOOS == "windows" {
			binary += ".exe"
		}
		// #nosec G306 -- these files must be executable to pass lookup.
		if err = os.WriteFile(filepath.Join(binaries, binary), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binaries)
	server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})

	for name, test := range map[string]struct {
		want  map[string][]string
		input listTasksInput
	}{
		"whole catalog": {
			want: map[string][]string{"make": {"make"}},
		},
		"found by name": {
			input: listTasksInput{Names: []string{"go:test", "build"}},
		},
		"found by query": {
			input: listTasksInput{Query: "analyzer"},
		},
		"unavailable agent by name": {
			input: listTasksInput{Names: []string{"grok"}},
			want:  map[string][]string{"agent": {"grok"}, "make": {"make"}},
		},
		"unavailable agent by prefix": {
			input: listTasksInput{NamePrefix: "c"},
			want:  map[string][]string{"agent": {"claude", "cursor-agent"}},
		},
		"nothing found by query": {
			input: listTasksInput{Query: "review"},
			want:  map[string][]string{"make": {"make"}},
		},
		"one name is unknown": {
			input: listTasksInput{Names: []string{"go:test", "deploy"}},
			want:  map[string][]string{"make": {"make"}},
		},
		"agent runner": {
			input: listTasksInput{Runner: "agent"},
			want:  map[string][]string{"agent": {"claude", "agy", "cursor-agent", "grok"}},
		},
		"other runner": {
			input: listTasksInput{Runner: "go"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			test.input.ProjectPath = "."
			_, listed, listErr := server.listTasks(t.Context(), nil, test.input)
			if listErr != nil || listed.Error != nil {
				t.Fatalf("list_tasks = %#v, %v", listed.Error, listErr)
			}
			assertMissingBinaries(t, listed.Warnings, test.want)
			if slices.Contains(listedTaskIDs(listed.Tasks), "agent:grok") {
				t.Fatal("list_tasks offers an agent that is not installed")
			}
		})
	}

	_, projects, err := server.listProjects(t.Context(), nil, listProjectsInput{})
	if err != nil || len(projects.Projects) != 1 {
		t.Fatalf("list_projects = %#v, %v", projects, err)
	}
	assertMissingBinaries(t, projects.Projects[0].Warnings, map[string][]string{"make": {"make"}})

	_, refused, err := server.runTask(t.Context(), nil, runTaskInput{
		ProjectPath: ".", TaskID: "agent:grok", Arguments: []string{"fixture prompt"},
	})
	assertTaskLaunchRejected(
		t,
		store,
		refused,
		err,
		`unknown task_id "agent:grok" for project "."; agent discovery warning: find the grok binary: `,
	)
	if strings.Contains(refused.Message, "claude") {
		t.Fatalf("refusal names other agents: %q", refused.Message)
	}
}

// assertMissingBinaries requires one warning line per missing binary and no
// warning about anything else.
func assertMissingBinaries(t *testing.T, got map[string]string, want map[string][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("warnings = %#v, want binaries %v", got, want)
	}
	for runnerName, binaries := range want {
		lines := strings.Split(got[runnerName], "\n")
		if len(lines) != len(binaries) {
			t.Fatalf("%s warning = %q, want binaries %v", runnerName, got[runnerName], binaries)
		}
		for index, binary := range binaries {
			if !strings.HasPrefix(lines[index], "find the "+binary+" binary: ") {
				t.Errorf("%s warning line = %q, want binary %q", runnerName, lines[index], binary)
			}
		}
	}
}

func assertMissingRunnerLaunchRefused(
	t *testing.T,
	candidate runner.Runner,
	root string,
	task runner.Task,
	args []string,
	binary string,
) {
	t.Helper()
	wantPrefix := "find the " + binary + " binary: "
	assertMissingCommand := func(method string, cmd *exec.Cmd, err error) {
		t.Helper()
		// Validation precedes lookup, so a lookup error proves the task was accepted.
		if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) ||
			!strings.HasPrefix(err.Error(), wantPrefix) {
			t.Errorf(
				"%s = %v, %v, want nil command and ErrToolUnavailable with prefix %q",
				method,
				cmd,
				err,
				wantPrefix,
			)
		}
	}
	cmd, err := candidate.BuildCommand(t.Context(), root, task, args)
	assertMissingCommand("BuildCommand", cmd, err)
	if provider, ok := candidate.(runner.WriteScopeProvider); ok {
		cmd, err := provider.BuildScopedCommand(t.Context(), root, task, args)
		assertMissingCommand("BuildScopedCommand", cmd, err)
	}
}

func missingToolProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	const presets = `{"version":2,"configurePresets":[` +
		`{"name":"debug","generator":"Ninja","binaryDir":"build"}]}`
	for name, content := range map[string]string{
		"CMakeLists.txt":    "cmake_minimum_required(VERSION 3.19)\nproject(fixture NONE)\n",
		"CMakePresets.json": presets,
		"Dockerfile":        "FROM scratch\n",
		"go.mod":            "module example.com/fixture\n",
		"justfile":          "hello:\n    @echo hello\n",
		"Makefile":          "hello:\n\t@echo hello\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func assertMissingTaskLaunchRefused(
	t *testing.T,
	server *Server,
	store *runstore.Store,
	runnerName string,
	taskID string,
	warning string,
) {
	t.Helper()
	want := fmt.Sprintf(
		"unknown task_id %q for project \".\"; %s discovery warning: %s",
		taskID,
		runnerName,
		warning,
	)
	t.Run("run_task", func(t *testing.T) {
		wait := int64(-1)
		_, result, err := server.runTask(t.Context(), nil, runTaskInput{
			ProjectPath: ".", TaskID: taskID, MaxWaitMS: &wait,
		})
		assertTaskLaunchRejected(t, store, result, err, want)
	})
	t.Run("start_task", func(t *testing.T) {
		_, result, err := server.startTask(t.Context(), nil, startTaskInput{
			ProjectPath: ".", TaskID: taskID,
		})
		assertTaskLaunchRejected(t, store, result, err, want)
	})
}
