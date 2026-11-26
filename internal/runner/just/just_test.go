// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package just_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	justrunner "github.com/palchukovsky/just-mcp-work/internal/runner/just"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

func TestCommandSurvivesCancellation(t *testing.T) {
	requireJust(t)
	dir := filepath.Join("..", "..", "..", "testdata", "workspace", "modules")
	r := resolvedJustRunner(t, runner.ModeAll)
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	task := taskID(t, tasks, "just:tools::nested::nested-task")
	runnertest.CommandSurvivesCancellation(t, func(ctx context.Context) (*exec.Cmd, error) {
		return r.BuildCommand(ctx, dir, task, []string{"from-module"})
	})
}

func TestRegistrationDeclaresExactReviewedInitPrompt(t *testing.T) {
	catalog, err := runner.NewCatalog(justrunner.Registration(""))
	if err != nil {
		t.Fatal(err)
	}
	requests := catalog.PermissionRequests()
	if len(requests) != 1 {
		t.Fatalf("permission requests = %#v", requests)
	}
	request := requests[0]
	if request.Name != "just" || !request.Reviewed || request.Default != runner.ModeSafe ||
		request.Title != "just" ||
		request.Summary != "Runs the recipes of the justfiles in this workspace." {
		t.Fatalf("just permission request = %#v", request)
	}
	want := []runner.PermissionChoice{
		{
			Mode:  runner.ModeSafe,
			Label: "Reduced access (safe default)",
			Description: "Allow only public recipes without [confirm] or + parameters, whose " +
				"other parameters have defaults or are * variadic. " +
				"These recipes reject all caller arguments.",
			Warning: "Runner modes reduce exposed commands; they are not a sandbox. A recipe " +
				"runs the justfile's shell code, its dependencies and the justfile's " +
				"backtick assignments as your user.",
		},
		{
			Mode:  runner.ModeAll,
			Label: "All recipes",
			Description: "Add private recipes, [confirm] recipes and recipes with required " +
				"parameters, and pass caller arguments to recipe parameters. just refuses " +
				"[confirm] recipes, because just-mcp-work never confirms them.",
			Warning: "Includes every safe-mode risk; caller arguments also reach recipe " +
				"bodies, where {{param}} interpolation can turn a value into shell code.",
		},
		{
			Mode:        runner.ModeDisabled,
			Label:       "Disabled",
			Description: "Do not expose the just runner or any just recipes.",
		},
	}
	if !reflect.DeepEqual(request.Choices, want) {
		t.Fatalf("just permission choices = %#v, want %#v", request.Choices, want)
	}
}

func TestDetectAcceptsOnlyRegularJustfile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "recipes.just"),
		[]byte("task:\n    @echo task\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("recipes.just", filepath.Join(dir, "justfile")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	detected, err := justrunner.New("").Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if detected {
		t.Fatal("Detect accepted a symlinked justfile")
	}
}

func TestListTasksMapsRealDump(t *testing.T) {
	requireJust(t)

	r := resolvedJustRunner(t, runner.ModeAll)
	root := filepath.Join("..", "..", "..", "testdata", "workspace")
	rootTasks, err := r.ListTasks(context.Background(), filepath.Join(root, "root"))
	if err != nil {
		t.Fatalf("ListTasks(root): %v", err)
	}
	hello := taskNamed(t, rootTasks, "hello")
	if hello.ID != "just:hello" || hello.Runner != "just" {
		t.Fatalf("unexpected task identity: %#v", hello)
	}
	if len(hello.Params) != 1 ||
		hello.Params[0].Kind != runner.ParamSingular ||
		hello.Params[0].Default == nil ||
		*hello.Params[0].Default != "world" {
		t.Fatalf("unexpected hello parameters: %#v", hello.Params)
	}
	aliases, ok := hello.Meta["aliases"].([]string)
	if !ok || !reflect.DeepEqual(aliases, []string{"h"}) {
		t.Fatalf("unexpected aliases metadata: %#v", hello.Meta["aliases"])
	}
	if !taskNamed(t, rootTasks, "private-task").Private {
		t.Fatal("private-task was not marked private")
	}

	nestedTasks, err := r.ListTasks(context.Background(), filepath.Join(root, "nested"))
	if err != nil {
		t.Fatalf("ListTasks(nested): %v", err)
	}
	if got := taskNamed(t, nestedTasks, "many").Params[0].Kind; got != runner.ParamPlus {
		t.Fatalf("many parameter kind = %q, want plus", got)
	}
	if got := taskNamed(t, nestedTasks, "optional").Params[0].Kind; got != runner.ParamStar {
		t.Fatalf("optional parameter kind = %q, want star", got)
	}
}

func TestListTasksMapsObjectAttributesFromRealDump(t *testing.T) {
	requireJust(t)

	dir := t.TempDir()
	justfile := "[group('checks')]\n[confirm]\ncheck:\n    @echo checked\n"
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte(justfile), 0o600); err != nil {
		t.Fatal(err)
	}
	tasks, err := resolvedJustRunner(t, runner.ModeAll).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	check := taskNamed(t, tasks, "check")
	if got := check.Meta["confirm"]; got != true {
		t.Fatalf("confirm metadata = %#v, want true", got)
	}
	if got := check.Meta["group"]; got != "checks" {
		t.Fatalf("group metadata = %#v, want checks", got)
	}
}

func TestListTasksUsesRecipeGroupAttributesFromRealDump(t *testing.T) {
	requireJust(t)
	dir := t.TempDir()
	writeJustfile(t, dir, `[group('a')]
[group('b')]
grouped:
    @echo grouped

plain:
    @echo plain

[group('tools')]
mod sub
`)
	submodule := "check:\n    @echo check\n"
	if err := os.WriteFile(filepath.Join(dir, "sub.just"), []byte(submodule), 0o600); err != nil {
		t.Fatal(err)
	}

	tasks, err := resolvedJustRunner(t, runner.ModeAll).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	for _, tt := range []struct {
		id    string
		group string
	}{
		{id: "just:grouped", group: "a"},
		{id: "just:plain", group: ""},
		{id: "just:sub::check", group: ""},
	} {
		task := taskID(t, tasks, tt.id)
		if got := task.Meta["group"]; got != tt.group {
			t.Errorf("%s group = %#v, want %q", tt.id, got, tt.group)
		}
	}
}

//nolint:govet // The test keeps each decoded metadata assertion adjacent to its fixture.
func TestListTasksDiscoversModulesFromRealDump(t *testing.T) {
	requireJust(t)

	dir := filepath.Join("..", "..", "..", "testdata", "workspace", "modules")
	tasks, err := resolvedJustRunner(t, runner.ModeAll).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if got, want := taskIDs(tasks), []string{
		"just:root",
		"just:tools::check",
		"just:tools::nested::nested-task",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("task IDs = %#v, want %#v", got, want)
	}

	check := taskID(t, tasks, "just:tools::check")
	if check.Name != "check" {
		t.Fatalf("module task name = %q, want check", check.Name)
	}
	if got := check.Meta["namepath"]; got != "tools::check" {
		t.Fatalf("namepath metadata = %#v, want tools::check", got)
	}
	if got := check.Meta["aliases"]; !reflect.DeepEqual(got, []string{"c"}) {
		t.Fatalf("aliases metadata = %#v, want []string{\"c\"}", got)
	}
	if got := check.Meta["confirm"]; got != true {
		t.Fatalf("confirm metadata = %#v, want true", got)
	}
	if got := check.Meta["group"]; got != "quality" {
		t.Fatalf("group metadata = %#v, want quality", got)
	}
	modules, ok := check.Meta["modules"].(map[string]any)
	if !ok {
		t.Fatalf("modules metadata = %#v, want object", check.Meta["modules"])
	}
	if _, ok := modules["nested"]; !ok {
		t.Fatalf("modules metadata = %#v, want nested module", modules)
	}

	rootTask := taskID(t, tasks, "just:root")
	rootModules, ok := rootTask.Meta["modules"].(map[string]any)
	if !ok {
		t.Fatalf("root modules metadata = %#v, want object", rootTask.Meta["modules"])
	}
	if _, ok := rootModules["tools"]; !ok {
		t.Fatalf("root modules metadata = %#v, want tools module", rootModules)
	}
}

func TestIncludedProjectDirsUsesDumpSources(t *testing.T) {
	requireJust(t)

	dir := filepath.Join("..", "..", "..", "testdata", "workspace", "included")
	dirs, err := justrunner.New("").IncludedProjectDirs(context.Background(), dir)
	if err != nil {
		t.Fatalf("IncludedProjectDirs: %v", err)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := dirs, []string{absDir, filepath.Join(absDir, "nested")}; !reflect.DeepEqual(
		got,
		want,
	) {
		t.Fatalf("included directories = %#v, want %#v", got, want)
	}
}

func TestBuildCommandExecutesModuleRecipe(t *testing.T) {
	requireJust(t)

	dir := filepath.Join("..", "..", "..", "testdata", "workspace", "modules")
	r := resolvedJustRunner(t, runner.ModeAll)
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	task := taskID(t, tasks, "just:tools::nested::nested-task")
	cmd, err := r.BuildCommand(context.Background(), dir, task, []string{"from-module"})
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("run module command: %v", err)
	}
	if got, want := strings.TrimSpace(string(output)), "from-module"; got != want {
		t.Fatalf("module output = %q, want %q", got, want)
	}
}

func resolvedJustRunner(t *testing.T, mode runner.Mode, binary ...string) runner.Runner {
	t.Helper()
	configuredBinary := ""
	if len(binary) > 0 {
		configuredBinary = binary[0]
	}
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "just", Mode: mode}},
		justrunner.Registration(configuredBinary),
	)
	if err != nil {
		t.Fatal(err)
	}
	r, found := registry.Get("just")
	if !found {
		t.Fatal("just runner is absent")
	}
	return r
}

func writeJustfile(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

//nolint:gocyclo // Each mode exercises the complete recipe and argument permission matrix.
func TestRecipePermissionMatrix(t *testing.T) {
	requireJust(t)
	dir := t.TempDir()
	// The [private] mod pins a documented upstream limitation (the just section
	// of SECURITY.md): just's JSON dump does not record [private] on a mod, so
	// its public recipe is listed in safe mode. A fix upstream flips this on purpose.
	writeJustfile(t, dir, `mod tools

[private]
mod hidden

import 'lib.just'

public:
    @echo public

defaulted value='default':
    @echo {{value}}

star *values:
    @echo {{values}}

_hidden:
    @echo hidden

[private]
private:
    @echo private

[confirm]
confirm:
    @echo confirm

required value:
    @echo {{value}}

plus +values:
    @echo {{values}}
`)
	if err := os.WriteFile(
		filepath.Join(dir, "tools.just"),
		[]byte("public:\n    @echo module\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "hidden.just"),
		[]byte("public:\n    @echo hidden module\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(dir, "lib.just"),
		[]byte("imported:\n    @echo imported\n\n_imp:\n    @echo imp\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	allTasks, err := resolvedJustRunner(t, runner.ModeAll).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	wantAll := []string{
		"just:_hidden", "just:_imp", "just:confirm", "just:defaulted", "just:hidden::public",
		"just:imported", "just:plus", "just:private", "just:public", "just:required",
		"just:star", "just:tools::public",
	}
	wantSafe := []string{
		"just:defaulted", "just:hidden::public", "just:imported", "just:public", "just:star",
		"just:tools::public",
	}
	if got := taskIDs(allTasks); !slices.Equal(got, wantAll) {
		t.Fatalf("all IDs = %v, want %v", got, wantAll)
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			r := resolvedJustRunner(t, mode)
			tasks, listErr := r.ListTasks(context.Background(), dir)
			if listErr != nil {
				t.Fatal(listErr)
			}
			want := wantAll
			if mode == runner.ModeSafe {
				want = wantSafe
			}
			if got := taskIDs(tasks); !slices.Equal(got, want) {
				t.Fatalf("listed IDs = %v, want %v", got, want)
			}
			validator, ok := r.(runner.TaskInputValidator)
			if !ok {
				t.Fatal("just runner does not implement runner.TaskInputValidator")
			}
			for _, task := range allTasks {
				for _, args := range [][]string{nil, {"value"}} {
					wantError := ""
					if mode == runner.ModeSafe {
						if !slices.Contains(wantSafe, task.ID) {
							wantError = fmt.Sprintf(
								"task %q is not authorized in just mode %q", task.ID, mode,
							)
						} else if len(args) > 0 {
							wantError = fmt.Sprintf("task %q does not accept arguments", task.ID)
						}
					}
					validationErr := validator.ValidateTaskInput(task, args)
					if wantError == "" && validationErr != nil ||
						wantError != "" && (validationErr == nil || validationErr.Error() != wantError) {
						t.Errorf(
							"ValidateTaskInput(%s, %v) = %v, want %q", task.ID, args, validationErr, wantError,
						)
					}
				}
			}
		})
	}
	defaultTasks, err := justrunner.New("").ListTasks(context.Background(), dir)
	if err != nil || !slices.Equal(taskIDs(defaultTasks), wantSafe) {
		t.Fatalf("default tasks = %v, %v, want safe", taskIDs(defaultTasks), err)
	}
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "just", Mode: runner.ModeDisabled}},
		justrunner.Registration(""),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, found := registry.Get("just"); found {
		t.Fatal("disabled mode constructed just")
	}
}

func TestBuildCommandRefusesSecondaryExecution(t *testing.T) {
	requireJust(t)
	for _, test := range []struct {
		name   string
		prefix string
		recipe string
		args   []string
	}{
		{
			name:   "positional",
			recipe: "entry value:\n    @echo {{value}}\n",
			args:   []string{"value", "_secret"},
		},
		{
			name:   "option parameter",
			recipe: "[arg('value', long)]\nentry value='default':\n    @echo {{value}}\n",
			args:   []string{"_secret"},
		},
		{
			name:   "backtick assignment",
			prefix: "stamp := `touch backtick-marker`\n",
			recipe: "entry value:\n    @echo {{value}}\n",
			args:   []string{"value", "_secret"},
		},
		{name: "confirm", recipe: "[confirm]\nentry:\n    @touch confirm-marker\n"},
		{
			name:   "caller cannot confirm",
			recipe: "[confirm]\nentry:\n    @touch confirm-marker\n",
			args:   []string{"--yes"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			writeJustfile(t, dir, test.prefix+test.recipe+"\n_secret:\n    @touch secret-marker\n")
			r := resolvedJustRunner(t, runner.ModeAll)
			tasks, err := r.ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := r.BuildCommand(context.Background(), dir, taskNamed(t, tasks, "entry"), test.args)
			if err != nil {
				t.Fatal(err)
			}
			wantArgv := append([]string{
				"--one", "-f", filepath.Join(dir, "justfile"), "--", "entry",
			}, test.args...)
			if !slices.Equal(cmd.Args[1:], wantArgv) {
				t.Fatalf("argv = %v, want %v", cmd.Args[1:], wantArgv)
			}
			if output, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("just accepted refused invocation: %s", output)
			}
			for _, marker := range []string{"secret-marker", "backtick-marker", "confirm-marker"} {
				if _, err := os.Stat(filepath.Join(dir, marker)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("marker %q exists or cannot be checked: %v", marker, err)
				}
			}
		})
	}
}

func TestValidateTaskInputRejectsTamperedMetadata(t *testing.T) {
	r := justrunner.New(filepath.Join(t.TempDir(), "missing-just"))
	base := runner.Task{
		ID: "just:public", Runner: "just", Name: "public",
		Meta: map[string]any{"namepath": "public", "confirm": false},
	}
	for _, test := range []struct {
		name    string
		change  func(*runner.Task)
		message string
	}{
		{
			name:    "foreign runner",
			change:  func(task *runner.Task) { task.Runner = "go" },
			message: "does not belong to the just runner",
		},
		{
			name:    "missing prefix",
			change:  func(task *runner.Task) { task.ID = "public" },
			message: "does not belong to the just runner",
		},
		{
			name:    "empty namepath",
			change:  func(task *runner.Task) { task.ID = "just:" },
			message: "has an empty just namepath",
		},
		{
			name:    "missing namepath",
			change:  func(task *runner.Task) { delete(task.Meta, "namepath") },
			message: "has an invalid just namepath",
		},
		{
			name:    "non-string namepath",
			change:  func(task *runner.Task) { task.Meta["namepath"] = true },
			message: "has an invalid just namepath",
		},
		{
			name:    "blank namepath",
			change:  func(task *runner.Task) { task.Meta["namepath"] = "" },
			message: "has an invalid just namepath",
		},
		{
			name:    "mismatched namepath",
			change:  func(task *runner.Task) { task.Meta["namepath"] = "other" },
			message: "does not match just namepath \"other\"",
		},
		{
			name:    "missing confirm",
			change:  func(task *runner.Task) { delete(task.Meta, "confirm") },
			message: "has invalid just confirm metadata",
		},
		{
			name:    "non-bool confirm",
			change:  func(task *runner.Task) { task.Meta["confirm"] = "false" },
			message: "has invalid just confirm metadata",
		},
		{
			name: "unknown kind",
			change: func(task *runner.Task) {
				task.Params = []runner.Param{{Name: "value", Kind: "future"}}
			},
			message: "has parameter \"value\" of unsupported kind \"future\"",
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
			if _, err := r.BuildCommand(context.Background(), t.TempDir(), task, nil); err == nil ||
				err.Error() != want {
				t.Fatalf("BuildCommand = %v, want %q", err, want)
			}
		})
	}
	if err := r.ValidateTaskInput(base, nil); err != nil {
		t.Fatalf("pure validation accessed missing binary: %v", err)
	}
	if err := r.ValidateTaskInput(base, []string{"_secret"}); err == nil ||
		!strings.Contains(err.Error(), "does not accept arguments") {
		t.Fatalf("safe secondary recipe was not rejected before start: %v", err)
	}
	all := resolvedJustRunner(t, runner.ModeAll, filepath.Join(t.TempDir(), "missing-just"))
	validator, ok := all.(runner.TaskInputValidator)
	if !ok {
		t.Fatal("just runner does not implement runner.TaskInputValidator")
	}
	if err := validator.ValidateTaskInput(base, []string{"stamp=zzz"}); err != nil {
		t.Fatalf("runner rejected a plain caller value: %v", err)
	}
}

func TestBuildCommandRejectsForgedDiscoveredTask(t *testing.T) {
	requireJust(t)
	dir := t.TempDir()
	writeJustfile(t, dir, `[private]
private:
    @echo private

[confirm]
confirm:
    @echo confirm

required value:
    @echo {{value}}
`)
	tasks, err := resolvedJustRunner(t, runner.ModeAll).ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	safe := justrunner.New("")
	for _, name := range []string{"private", "confirm", "required"} {
		t.Run(name, func(t *testing.T) {
			task := taskNamed(t, tasks, name)
			task.Meta = maps.Clone(task.Meta)
			switch name {
			case "private":
				task.Private = false
			case "confirm":
				task.Meta["confirm"] = false
			case "required":
				task.Params = nil
			}
			if validationErr := safe.ValidateTaskInput(task, nil); validationErr != nil {
				t.Fatalf("forged public task failed initial validation: %v", validationErr)
			}
			_, buildErr := safe.BuildCommand(context.Background(), dir, task, nil)
			want := fmt.Sprintf("task %q does not match its discovered just recipe", task.ID)
			if buildErr == nil || buildErr.Error() != want {
				t.Fatalf("BuildCommand = %v, want %q", buildErr, want)
			}
		})
	}
	unknown := runner.Task{
		ID: "just:absent", Runner: "just", Name: "absent",
		Meta: map[string]any{"namepath": "absent", "confirm": false},
	}
	_, err = safe.BuildCommand(context.Background(), dir, unknown, nil)
	if err == nil || err.Error() != `task "just:absent" is not a recipe of this justfile` {
		t.Fatalf("unknown recipe error = %v", err)
	}
}

func TestMissingJustBinaryIsToolUnavailable(t *testing.T) {
	dir := t.TempDir()
	writeJustfile(t, dir, "public:\n    @echo public\n")
	binary := filepath.Join(dir, "missing-just")
	r := resolvedJustRunner(t, runner.ModeSafe, binary)
	tasks, err := r.ListTasks(t.Context(), dir)
	if len(tasks) != 0 || !errors.Is(err, runner.ErrToolUnavailable) ||
		!strings.Contains(err.Error(), binary) {
		t.Fatalf("ListTasks = %v, %v, want no tasks and unavailable tool %q", tasks, err, binary)
	}
	task := runner.Task{
		ID: "just:public", Runner: "just", Name: "public",
		Meta: map[string]any{"namepath": "public", "confirm": false},
	}
	cmd, err := r.BuildCommand(t.Context(), dir, task, nil)
	if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) ||
		!strings.Contains(err.Error(), binary) {
		t.Fatalf("BuildCommand = %v, %v, want no command and unavailable tool %q", cmd, err, binary)
	}
}

func requireJust(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("just"); err != nil {
		t.Skip("just is not installed")
	}
}

func taskNamed(t *testing.T, tasks []runner.Task, name string) runner.Task {
	t.Helper()
	for _, task := range tasks {
		if task.Name == name {
			return task
		}
	}
	t.Fatalf("task %q not found in %#v", name, tasks)
	return runner.Task{}
}

func taskID(t *testing.T, tasks []runner.Task, id string) runner.Task {
	t.Helper()
	for _, task := range tasks {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task ID %q not found in %#v", id, tasks)
	return runner.Task{}
}

func taskIDs(tasks []runner.Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}
