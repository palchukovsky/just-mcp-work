// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package makerunner_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	makerunner "github.com/palchukovsky/just-mcp-work/internal/runner/make"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

// makeTestChildEnv marks a process started from this test binary. Tests use the
// test binary itself as the make executable (discoveryBinary), so a child that
// sees the marker must stop instead of running the whole suite again.
const makeTestChildEnv = "JMW_MAKERUNNER_TEST_CHILD"

// makeTestChildMarkerEnv names a file such a child creates before it stops, so
// a test can prove the make executable was never started.
const makeTestChildMarkerEnv = "JMW_MAKERUNNER_TEST_CHILD_MARKER"

func TestMain(m *testing.M) {
	if os.Getenv(makeTestChildEnv) != "" {
		if marker := os.Getenv(makeTestChildMarkerEnv); marker != "" {
			//nolint:gosec // The parent test passes its own t.TempDir() marker through the environment.
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				fmt.Fprintf(os.Stderr, "make tests: create %s: %v\n", marker, err)
			}
		}
		fmt.Fprintln(os.Stderr, "make tests: test binary was executed as the make executable")
		os.Exit(2)
	}
	if err := os.Setenv(makeTestChildEnv, "1"); err != nil {
		fmt.Fprintf(os.Stderr, "make tests: set %s: %v\n", makeTestChildEnv, err)
		os.Exit(2)
	}
	os.Exit(m.Run())
}

func TestCommandSurvivesCancellation(t *testing.T) {
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")
	r := makerunner.New(discoveryBinary(t))
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskID(t, tasks, "make:hello")
	runnertest.CommandSurvivesCancellation(t, func(ctx context.Context) (*exec.Cmd, error) {
		return r.BuildCommand(ctx, dir, task, nil)
	})
}

func TestDetectRecognizesSupportedMakefileNames(t *testing.T) {
	for _, name := range []string{"GNUmakefile", "Makefile", "makefile"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeMakefile(t, dir, name)
			detected, err := makerunner.New("").Detect(dir)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if !detected {
				t.Fatalf("Detect did not find %s", name)
			}
		})
	}
}

func TestListTasksParsesLiteralTargetsWithoutMake(t *testing.T) {
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")

	tasks, err := makerunner.New(discoveryBinary(t)).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if got, want := taskIDs(tasks), []string{
		"make:all",
		"make:hello",
		"make:output.txt",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("task IDs = %#v, want %#v", got, want)
	}
	hello := taskID(t, tasks, "make:hello")
	if hello.Name != "hello" || hello.Meta["target"] != "hello" {
		t.Fatalf("hello task = %#v", hello)
	}
}

func TestListTasksAcceptsMakeWhitespaceInEnvironmentDirectives(t *testing.T) {
	for _, test := range []struct {
		name      string
		directive string
	}{
		{name: "export with tab", directive: "export\tFOO\n"},
		{name: "unexport with mixed whitespace", directive: "unexport \t FOO\n"},
		{name: "undefine with tabs", directive: "undefine\t\tFOO\n"},
		{name: "vpath with mixed whitespace", directive: "vpath  \t%.c src\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			contents := test.directive + ".PHONY: hello\nhello:\n\t@echo hello\n"
			if err := os.WriteFile(
				filepath.Join(dir, "Makefile"),
				[]byte(contents),
				0o600,
			); err != nil {
				t.Fatal(err)
			}

			tasks, err := makerunner.New(discoveryBinary(t)).ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatalf("ListTasks: %v", err)
			}
			if got, want := taskIDs(tasks), []string{"make:hello"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("task IDs = %#v, want %#v", got, want)
			}
		})
	}
}

func TestListTasksAcceptsMakeWhitespaceAfterAssignmentModifiers(t *testing.T) {
	for _, test := range []struct {
		name       string
		assignment string
	}{
		{name: "export with tab", assignment: "export\tFOO := value\n"},
		{name: "override with mixed whitespace", assignment: "override \t FOO := value\n"},
		{name: "private with tabs", assignment: "private\t\tFOO := value\n"},
		{
			name:       "multiple modifiers with mixed whitespace",
			assignment: "override \t private\texport  FOO := value\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			contents := test.assignment + ".PHONY: hello\nhello:\n\t@echo hello\n"
			if err := os.WriteFile(
				filepath.Join(dir, "Makefile"),
				[]byte(contents),
				0o600,
			); err != nil {
				t.Fatal(err)
			}

			tasks, err := makerunner.New(discoveryBinary(t)).ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatalf("ListTasks: %v", err)
			}
			if got, want := taskIDs(tasks), []string{"make:hello"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("task IDs = %#v, want %#v", got, want)
			}
		})
	}
}

func TestListTasksDoesNotEvaluateMakefile(t *testing.T) {
	dir := t.TempDir()
	contents := "DISCOVERY_SIDE_EFFECT := $(shell echo side-effect > discovery-ran.txt)\n" +
		".PHONY: hello\n" +
		"hello:\n" +
		"\t@echo hello\n"
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	invoked := filepath.Join(t.TempDir(), "make-invoked")
	t.Setenv(makeTestChildMarkerEnv, invoked)
	tasks, err := makerunner.New(discoveryBinary(t)).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if got, want := taskIDs(tasks), []string{"make:hello"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("task IDs = %#v, want %#v", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "discovery-ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("Makefile evaluation created a marker: %v", err)
	}
	if _, err := os.Stat(invoked); !os.IsNotExist(err) {
		t.Fatalf("discovery invoked the make binary: %v", err)
	}
}

func TestListTasksRejectsUnsafeIntrospection(t *testing.T) {
	for _, test := range []struct {
		name     string
		contents string
		error    string
	}{
		{
			name:     "dynamic target",
			contents: "TARGET := hello\n$(TARGET):\n\t@echo hello\n",
			error:    "dynamic or escaped targets are unsupported",
		},
		{
			name:     "wildcard target",
			contents: "*.generated:\n\t@echo generated\n",
			error:    "wildcard targets are unsupported",
		},
		{
			name:     "include",
			contents: "include tasks.mk\n",
			error:    "include directives are unsupported",
		},
		{
			name:     "conditional",
			contents: "ifeq ($(OS),Windows_NT)\nhello:\nendif\n",
			error:    "ifeq directives are unsupported",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(
				filepath.Join(dir, "Makefile"),
				[]byte(test.contents),
				0o600,
			); err != nil {
				t.Fatal(err)
			}
			_, err := makerunner.New(discoveryBinary(t)).ListTasks(context.Background(), dir)
			if err == nil || !strings.Contains(err.Error(), test.error) {
				t.Fatalf("ListTasks error = %v, want %q", err, test.error)
			}
		})
	}
}

func TestBuildCommandExecutesMakeTarget(t *testing.T) {
	requireMake(t)
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")
	r := makerunner.New("")
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	cmd, err := r.BuildCommand(context.Background(), dir, taskID(t, tasks, "make:hello"), nil)
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("run Make target: %v", err)
	}
	if got, want := strings.TrimSpace(string(output)), "hello from Make"; got != want {
		t.Fatalf("target output = %q, want %q", got, want)
	}
}

func TestBuildCommandRejectsMismatchedTargetMetadata(t *testing.T) {
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")
	task := runner.Task{
		ID:     "make:hello",
		Runner: "make",
		Meta:   map[string]any{"target": "other"},
	}
	if _, err := makerunner.New("").BuildCommand(context.Background(), dir, task, nil); err == nil {
		t.Fatal("BuildCommand accepted mismatched Make target metadata")
	}
}

func writeMakefile(t *testing.T, dir string, name string) {
	t.Helper()
	contents := ".PHONY: all hello\n" +
		"all: hello\n" +
		"\n" +
		"hello:\n" +
		"\t@printf 'hello from Make\\n'\n" +
		"\n" +
		"output.txt:\n" +
		"\t@printf 'generated' > $@\n" +
		"\n" +
		"%.generated:\n" +
		"\t@printf 'pattern' > $@\n"
	if runtime.GOOS == "windows" {
		contents = ".PHONY: all hello\n" +
			"all: hello\n" +
			"\n" +
			"hello:\n" +
			"\t@echo hello from Make\n" +
			"\n" +
			"output.txt:\n" +
			"\t@echo generated> $@\n" +
			"\n" +
			"%.generated:\n" +
			"\t@echo pattern> $@\n"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireMake(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
}

func taskID(t *testing.T, tasks []runner.Task, id string) runner.Task {
	t.Helper()
	for _, task := range tasks {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %q not found in %#v", id, tasks)
	return runner.Task{}
}

func taskIDs(tasks []runner.Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

func discoveryBinary(t *testing.T) string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return binary
}

func resolvedMakeRunner(t *testing.T, mode runner.Mode) runner.Runner {
	t.Helper()
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "make", Mode: mode}},
		makerunner.Registration(discoveryBinary(t)),
	)
	if err != nil {
		t.Fatal(err)
	}
	r, found := registry.Get("make")
	if !found {
		t.Fatal("make runner is absent")
	}
	return r
}

func TestRegistrationDeclaresExactReviewedInitPrompt(t *testing.T) {
	catalog, err := runner.NewCatalog(makerunner.Registration(""))
	if err != nil {
		t.Fatal(err)
	}
	requests := catalog.PermissionRequests()
	if len(requests) != 1 {
		t.Fatalf("permission requests = %#v", requests)
	}
	request := requests[0]
	if request.Name != "make" || !request.Reviewed || request.Default != runner.ModeSafe ||
		request.Title != "GNU Make" ||
		request.Summary != "Runs the targets of the Makefiles in this workspace." {
		t.Fatalf("make permission request = %#v", request)
	}
	want := []runner.PermissionChoice{
		{
			Mode:  runner.ModeSafe,
			Label: "Reduced access (safe default)",
			Description: "Allow the literal targets that safe discovery lists. These targets " +
				"reject all caller arguments, because make reads every extra argument as " +
				"another goal or a variable assignment.",
			Warning: "Runner modes reduce exposed commands; they are not a sandbox. A target " +
				"runs its recipe, its prerequisites' recipes, the Makefile's parse-time " +
				"code (such as $(shell ...) calls and != shell assignments) and any rule " +
				"that remakes the Makefile as your user. make also reads the server's " +
				"environment: environment variables become make variables, and some, such as " +
				"MAKEFLAGS or MAKEFILES, change how make runs.",
		},
		{
			Mode:  runner.ModeAll,
			Label: "All arguments",
			Description: "Pass caller arguments to make after the target. make reads each one " +
				"as another goal or a variable assignment.",
			Warning: "Includes every safe-mode risk; caller arguments can also run any target, " +
				"including ones safe discovery does not list, and override any variable the " +
				"Makefile does not set with override. Assignments such as SHELL=, MAKEFLAGS= " +
				"or MAKEFILES= can run arbitrary commands or read another makefile.",
		},
		{
			Mode:        runner.ModeDisabled,
			Label:       "Disabled",
			Description: "Do not expose the make runner or any Make targets.",
		},
	}
	if !reflect.DeepEqual(request.Choices, want) {
		t.Fatalf("make permission choices = %#v, want %#v", request.Choices, want)
	}
}

//nolint:gocyclo // Each mode exercises the complete target and argument permission matrix.
func TestTargetPermissionMatrix(t *testing.T) {
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")
	binary := discoveryBinary(t)
	wantIDs := []string{"make:all", "make:hello", "make:output.txt"}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			r := resolvedMakeRunner(t, mode)
			tasks, err := r.ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := taskIDs(tasks); !reflect.DeepEqual(got, wantIDs) {
				t.Fatalf("listed IDs = %v, want %v", got, wantIDs)
			}
			validator, ok := r.(runner.TaskInputValidator)
			if !ok {
				t.Fatal("make runner does not implement runner.TaskInputValidator")
			}
			for _, task := range tasks {
				for _, args := range [][]string{
					nil,
					{"output.txt"},
					{"VAR=value"},
					{"SHELL=/bin/sh"},
					{"MAKEFLAGS=n"},
					{"MAKEFILES=x.mk"},
					{"-n"},
					{"--eval=extra:;echo injected"},
					{"--"},
				} {
					wantError := ""
					if mode == runner.ModeSafe && len(args) != 0 {
						wantError = fmt.Sprintf("task %q does not accept arguments", task.ID)
					}
					validationErr := validator.ValidateTaskInput(task, args)
					if wantError == "" && validationErr != nil ||
						wantError != "" && (validationErr == nil || validationErr.Error() != wantError) {
						t.Errorf(
							"ValidateTaskInput(%s, %v) = %v, want %q",
							task.ID, args, validationErr, wantError,
						)
					}
					cmd, buildErr := r.BuildCommand(context.Background(), dir, task, args)
					if wantError != "" {
						if cmd != nil || buildErr == nil || buildErr.Error() != wantError {
							t.Errorf(
								"BuildCommand(%s, %v) = %v, %v, want %q",
								task.ID, args, cmd, buildErr, wantError,
							)
						}
						continue
					}
					if buildErr != nil {
						t.Fatal(buildErr)
					}
					wantArgv := append(
						[]string{binary, "-f", filepath.Join(dir, "Makefile"), "--", task.Name},
						args...,
					)
					if !reflect.DeepEqual(cmd.Args, wantArgv) || cmd.Dir != dir {
						t.Fatalf("command = %v in %q, want %v in %q", cmd.Args, cmd.Dir, wantArgv, dir)
					}
				}
			}
		})
	}
	defaultRunner := makerunner.New(binary)
	defaultTasks, err := defaultRunner.ListTasks(context.Background(), dir)
	if err != nil || !reflect.DeepEqual(taskIDs(defaultTasks), wantIDs) {
		t.Fatalf("default tasks = %v, %v, want %v", taskIDs(defaultTasks), err, wantIDs)
	}
	task := taskID(t, defaultTasks, "make:hello")
	wantError := `task "make:hello" does not accept arguments`
	if err = defaultRunner.ValidateTaskInput(task, []string{"extra"}); err == nil ||
		err.Error() != wantError {
		t.Fatalf("default validation = %v, want %q", err, wantError)
	}
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "make", Mode: runner.ModeDisabled}},
		makerunner.Registration(binary),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := registry.Get("make"); found {
		t.Fatal("disabled mode constructed make")
	}
}

func TestBuildCommandRefusesSecondaryExecution(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "Makefile"),
		[]byte(".PHONY: hello -n --\nhello:\n-n:\n--:\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := resolvedMakeRunner(t, runner.ModeSafe)
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	wantIDs := []string{"make:--", "make:-n", "make:hello"}
	if got := taskIDs(tasks); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("task IDs = %v, want %v", got, wantIDs)
	}
	for _, task := range tasks {
		cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{discoveryBinary(t), "-f", filepath.Join(dir, "Makefile"), "--", task.Name}
		if !reflect.DeepEqual(cmd.Args, want) {
			t.Fatalf("safe command = %v, want %v", cmd.Args, want)
		}
	}
}

func TestValidateTaskInputRejectsTamperedMetadata(t *testing.T) {
	r := makerunner.New(filepath.Join(t.TempDir(), "missing-make"))
	base := runner.Task{
		ID: "make:hello", Runner: "make", Name: "hello",
		Meta: map[string]any{"target": "hello"},
	}
	for _, test := range []struct {
		name    string
		change  func(*runner.Task)
		message string
	}{
		{
			name:    "foreign runner",
			change:  func(task *runner.Task) { task.Runner = "just" },
			message: "does not belong to the make runner",
		},
		{
			name:    "wrong prefix",
			change:  func(task *runner.Task) { task.ID = "just:hello" },
			message: "does not belong to the make runner",
		},
		{
			name:    "missing target",
			change:  func(task *runner.Task) { delete(task.Meta, "target") },
			message: "has invalid Make target metadata",
		},
		{
			name:    "non-string target",
			change:  func(task *runner.Task) { task.Meta["target"] = true },
			message: "has invalid Make target metadata",
		},
		{
			name:    "mismatched target",
			change:  func(task *runner.Task) { task.Meta["target"] = "other" },
			message: `does not match Make target "other"`,
		},
		{
			name: "relative Makefile",
			change: func(task *runner.Task) {
				task.ID = "make:./Makefile"
				task.Meta["target"] = "./Makefile"
			},
			message: "has an invalid Make target",
		},
		{
			name: "cleaned Makefile",
			change: func(task *runner.Task) {
				task.ID = "make:sub/../Makefile"
				task.Meta["target"] = "sub/../Makefile"
			},
			message: "has an invalid Make target",
		},
		{
			name: "hidden target",
			change: func(task *runner.Task) {
				task.ID = "make:.hidden"
				task.Meta["target"] = ".hidden"
			},
			message: "has an invalid Make target",
		},
		{
			name: "pattern target",
			change: func(task *runner.Task) {
				task.ID = "make:%.o"
				task.Meta["target"] = "%.o"
			},
			message: "has an invalid Make target",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := base
			task.Meta = maps.Clone(base.Meta)
			test.change(&task)
			want := fmt.Sprintf("task %q %s", task.ID, test.message)
			if err := r.ValidateTaskInput(task, nil); err == nil || err.Error() != want {
				t.Fatalf("ValidateTaskInput = %v, want %q", err, want)
			}
			cmd, err := r.BuildCommand(context.Background(), t.TempDir(), task, nil)
			if cmd != nil || err == nil || err.Error() != want {
				t.Fatalf("BuildCommand = %v, %v, want %q", cmd, err, want)
			}
		})
	}
	if err := r.ValidateTaskInput(base, nil); err != nil {
		t.Fatalf("pure validation accessed missing binary: %v", err)
	}
}

func TestBuildCommandRejectsForgedDiscoveredTask(t *testing.T) {
	for _, scenario := range []string{
		"absent target", "removed target", "changed task", "unsupported Makefile",
	} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			writeMakefile(t, dir, "Makefile")
			r := resolvedMakeRunner(t, runner.ModeSafe)
			tasks, err := r.ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			task := taskID(t, tasks, "make:hello")
			want := `task "make:hello" is not a target of this Makefile`
			switch scenario {
			case "absent target":
				task.ID = "make:missing"
				task.Name = "missing"
				task.Meta["target"] = "missing"
				want = `task "make:missing" is not a target of this Makefile`
			case "removed target":
				if err = os.WriteFile(
					filepath.Join(dir, "Makefile"), []byte("other:\n"), 0o600,
				); err != nil {
					t.Fatal(err)
				}
			case "changed task":
				task.Description = "forged description"
				want = `task "make:hello" does not match its discovered Make target`
			case "unsupported Makefile":
				if err = os.WriteFile(
					filepath.Join(dir, "Makefile"), []byte("include tasks.mk\n"), 0o600,
				); err != nil {
					t.Fatal(err)
				}
				want = "safe Make discovery: line 1: include directives are unsupported"
			}
			cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
			if cmd != nil || err == nil || err.Error() != want {
				t.Fatalf("BuildCommand = %v, %v, want %q", cmd, err, want)
			}
		})
	}
}

func TestMissingMakeBinaryIsToolUnavailable(t *testing.T) {
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")
	binary := filepath.Join(dir, "missing-make")
	r := makerunner.New(binary)
	tasks, err := r.ListTasks(context.Background(), dir)
	if len(tasks) != 0 || !errors.Is(err, runner.ErrToolUnavailable) ||
		!strings.Contains(err.Error(), binary) {
		t.Fatalf("ListTasks = %v, %v, want no tasks and unavailable tool %q", tasks, err, binary)
	}
	warning, failure := runner.SplitIssues(err)
	if failure != nil || !errors.Is(warning, runner.ErrToolUnavailable) {
		t.Fatalf("SplitIssues = %v, %v, want only unavailable tool warning", warning, failure)
	}
	installedTasks, err := makerunner.New(discoveryBinary(t)).ListTasks(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskID(t, installedTasks, "make:hello")
	cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
	if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) ||
		!strings.Contains(err.Error(), binary) {
		t.Fatalf("BuildCommand = %v, %v, want no command and unavailable tool %q", cmd, err, binary)
	}
}

func TestListTasksPreservesTargetsWhenMakeIsNotExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not use executable permission bits")
	}
	dir := t.TempDir()
	writeMakefile(t, dir, "Makefile")
	binary := filepath.Join(dir, "make-not-executable")
	if err := os.WriteFile(binary, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	tasks, err := makerunner.New(binary).ListTasks(t.Context(), dir)
	warning, failure := runner.SplitIssues(err)
	if errors.Is(err, runner.ErrToolUnavailable) || warning != nil ||
		!errors.Is(failure, fs.ErrPermission) {
		t.Fatalf("ListTasks issues = %v, %v, want only a permission failure", warning, failure)
	}
	for _, id := range []string{"make:all", "make:hello", "make:output.txt"} {
		taskID(t, tasks, id)
	}
}

// TestRejectsGoalsMakeDoesNotEnterLiterally holds the class of arguments that
// GNU make, reading them after "--", does not enter as the literal goal
// (handle_non_switch_argument in 3.81 and 4.4.1). The pure validator refuses
// every form, and discovery lists none that a Makefile can declare.
func TestRejectsGoalsMakeDoesNotEnterLiterally(t *testing.T) {
	validator := makerunner.New(filepath.Join(t.TempDir(), "missing-make"))
	discovery := makerunner.New(discoveryBinary(t))
	for _, test := range []struct {
		target string
		// declarable is false when no Makefile the parser accepts can declare
		// the form as a target or a .PHONY prerequisite.
		declarable bool
	}{
		// Empty name: 3.81 stops with "empty string invalid as file name";
		// 4.4.1 skips it, so the default goal runs. Splitting a .PHONY line
		// on whitespace never yields it.
		{target: "", declarable: false},
		// Plain "-": ignored for compatibility, so the default goal runs.
		{target: "-", declarable: true},
		// Variable definitions: every operator contains "=".
		{target: "x=y", declarable: true},    // "=" recursive (3.81, 4.4.1).
		{target: "x:=y", declarable: true},   // ":=" simple (3.81, 4.4.1).
		{target: "x::=y", declarable: true},  // "::=" POSIX simple (4.4.1; no such operator in 3.81).
		{target: "x:::=y", declarable: true}, // ":::=" immediate (4.4.1; no such operator in 3.81).
		{target: "x+=y", declarable: true},   // "+=" append (3.81, 4.4.1).
		// "?=" conditional (3.81, 4.4.1); the parser refuses "?" in a target
		// as a wildcard, so no accepted Makefile declares it.
		{target: "x?=y", declarable: false},
		{target: "x!=y", declarable: true}, // "!=" shell (4.4.1; no such operator in 3.81).
		// Leading "~": tilde-expanded against HOME or the password database
		// at launch, so make enters another name.
		{target: "~", declarable: true},
		{target: "~/x", declarable: true},
		{target: "~user", declarable: true},
		// Leading "./": stripped, so make enters "x".
		{target: "./x", declarable: true},
	} {
		t.Run(fmt.Sprintf("%q", test.target), func(t *testing.T) {
			task := runner.Task{
				ID: "make:" + test.target, Runner: "make", Name: test.target,
				Meta: map[string]any{"target": test.target},
			}
			want := fmt.Sprintf("task %q has an invalid Make target", task.ID)
			if err := validator.ValidateTaskInput(task, nil); err == nil || err.Error() != want {
				t.Errorf("ValidateTaskInput = %v, want %q", err, want)
			}
			cmd, err := validator.BuildCommand(context.Background(), t.TempDir(), task, nil)
			if cmd != nil || err == nil || err.Error() != want {
				t.Errorf("BuildCommand = %v, %v, want %q", cmd, err, want)
			}
			if !test.declarable {
				return
			}
			dir := t.TempDir()
			if err = os.WriteFile(
				filepath.Join(dir, "Makefile"), []byte(".PHONY: a "+test.target+"\n"), 0o600,
			); err != nil {
				t.Fatal(err)
			}
			tasks, err := discovery.ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatalf("ListTasks: %v", err)
			}
			if got, want := taskIDs(tasks), []string{"make:a"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("task IDs = %v, want %v", got, want)
			}
		})
	}
	// A "~" later in a name is not expanded: make enters it as written.
	task := runner.Task{
		ID: "make:a~b", Runner: "make", Name: "a~b", Meta: map[string]any{"target": "a~b"},
	}
	if err := validator.ValidateTaskInput(task, nil); err != nil {
		t.Fatalf("ValidateTaskInput(%q) = %v, want nil", task.ID, err)
	}
}
