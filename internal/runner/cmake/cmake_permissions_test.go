// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package cmake

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

func TestCMakePermissionTable(t *testing.T) {
	table := taskTable()
	if err := table.Validate(); err != nil {
		t.Fatal(err)
	}
	catalog, err := runner.NewCatalog(Registration(""))
	if err != nil {
		t.Fatal(err)
	}
	requests := catalog.PermissionRequests()
	if len(requests) != 1 {
		t.Fatalf("permission requests = %#v", requests)
	}
	request := requests[0]
	if !request.Reviewed || request.Default != runner.ModeSafe ||
		request.Name != "cmake" || request.Title != "CMake" ||
		request.Summary != "Runs CMake presets and the targets of configured CMake build trees." {
		t.Fatalf("CMake permission request = %#v", request)
	}
	want := []runner.PermissionChoice{
		{
			Mode:  runner.ModeSafe,
			Label: "Reduced access (safe default)",
			Description: "Allow configure, build, test, package and workflow presets and the " +
				"ordinary targets of configured Ninja build trees; install and clean targets " +
				"stay hidden. These tasks reject all caller arguments.",
			Warning: "Runner modes reduce exposed commands; they are not a sandbox. A preset " +
				"or target runs the project's CMake code, custom commands, tests and packaging " +
				"scripts as your user, and a preset brings its own binary directory, cache " +
				"variables, environment and targets, which can include install or a clean " +
				"first build.",
		},
		{
			Mode:  runner.ModeAll,
			Label: "All presets and targets",
			Description: "Add install and clean targets, and pass caller arguments unchanged " +
				"to cmake, ctest and cpack.",
			Warning: "Includes every safe-mode risk; caller arguments can redefine cache " +
				"entries (-D, including the compiler), point CMake at other source or build " +
				"trees, run CMake or CTest scripts, select more targets or a clean first " +
				"build, forward any option to the native build tool after --, write logs, " +
				"reports and packages anywhere, and submit test results over the network. " +
				"Install targets write to the install prefix, by default outside the " +
				"workspace; clean targets delete build outputs and every ADDITIONAL_CLEAN_FILES path.",
		},
		{
			Mode:        runner.ModeDisabled,
			Label:       "Disabled",
			Description: "Do not expose the CMake runner or any CMake presets or targets.",
		},
	}
	if !reflect.DeepEqual(request.Choices, want) {
		t.Fatalf("CMake permission choices = %#v, want %#v", request.Choices, want)
	}
}

func TestCMakeSafeConstructor(t *testing.T) {
	table := taskTable()
	if len(table.Tasks) != 7 || New("").mode != runner.ModeSafe || New("").binary != "cmake" {
		t.Fatalf(
			"CMake table or safe constructor: rows=%d, mode=%s, binary=%q",
			len(table.Tasks),
			New("").mode,
			New("").binary,
		)
	}
}

func TestCMakePermissionMatrix(t *testing.T) {
	tasks := []runner.Task{
		presetTask(preset{kind: configurePreset, name: "debug"}),
		presetTask(preset{kind: buildPreset, name: "debug"}),
		presetTask(preset{kind: testPreset, name: "debug"}),
		presetTask(preset{kind: packagePreset, name: "debug"}),
		presetTask(preset{kind: workflowPreset, name: "debug"}),
		buildTargetTask(buildTarget{buildDir: "build/Debug", name: "app"}),
	}
	for _, name := range []string{
		"install",
		"install/local",
		"install/strip",
		"install/parallel",
		"clean",
		"install:Debug",
		"clean:Debug",
	} {
		tasks = append(tasks, buildTargetTask(buildTarget{buildDir: "build/Debug", name: name}))
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		r := newRunner("jmw-absent-cmake-fixture", mode)
		for index, task := range tasks {
			for _, args := range [][]string{nil, {"-DX=1"}, {"--clean-first"}, {"--"}, {"-j1"}} {
				t.Run(string(mode)+"/"+task.ID+"/"+strings.Join(args, "_"), func(t *testing.T) {
					err := r.ValidateTaskInput(task, args)
					want := mode == runner.ModeAll || index < 6 && len(args) == 0
					if (err == nil) != want {
						t.Fatalf(
							"ValidateTaskInput(%q, %v) = %v, want accepted=%t",
							task.ID,
							args,
							err,
							want,
						)
					}
					if err != nil && !strings.Contains(err.Error(), task.ID) {
						t.Fatalf("validation error does not name task: %v", err)
					}
				})
			}
		}
	}
}

func TestCMakePermissionMatrixRejectsUndiscoverableTargets(t *testing.T) {
	for _, name := range []string{
		"install/local:Debug",
		"install/strip:Debug",
		"install/parallel:Debug",
		"test_prep/x:y/z",
	} {
		task := buildTargetTask(buildTarget{buildDir: "build/Debug", name: name})
		for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
			err := newRunner("jmw-absent-cmake-fixture", mode).ValidateTaskInput(task, nil)
			if err == nil || !strings.Contains(err.Error(), "invalid CMake target") {
				t.Fatalf("%s target %q: error=%v, want invalid CMake target", mode, name, err)
			}
		}
	}
}

func TestCMakeDisabledAndUnsupportedModes(t *testing.T) {
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: runnerName, Mode: runner.ModeDisabled}},
		Registration(""),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := registry.Get(runnerName); ok {
		t.Fatal("disabled mode constructed a CMake runner")
	}
	if _, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: runnerName, Mode: runner.Mode("unsupported")}},
		Registration(""),
	); err == nil {
		t.Fatal("catalog accepted an unsupported CMake mode")
	}
	task := presetTask(preset{kind: configurePreset, name: "debug"})
	for _, mode := range []runner.Mode{runner.ModeDisabled, "unsupported"} {
		if err := newRunner("", mode).ValidateTaskInput(task, nil); err == nil {
			t.Fatalf("ValidateTaskInput accepted mode %q", mode)
		}
	}
}

func TestCMakeTaskInputValidationIsSideEffectFree(t *testing.T) {
	imports, functions := validationSource(t)
	allowed := map[string]bool{
		"fmt.Errorf":          true,
		"strings.Cut":         true,
		"strings.CutPrefix":   true,
		"strings.HasPrefix":   true,
		"strings.TrimPrefix":  true,
		"strings.Contains":    true,
		"strings.ContainsAny": true,
		"url.QueryUnescape":   true,
		"path.IsAbs":          true,
		"path.Clean":          true,
		"filepath.FromSlash":  true,
		"filepath.IsAbs":      true,
		"filepath.Clean":      true,
		"filepath.ToSlash":    true,
	}
	// Builtins and calls on values, keyed by their printed callee. The value
	// is the cmake.go function to descend into; empty accepts the call as is.
	audited := map[string]string{
		"len":    "",
		"string": "",
		// Pure lookups on runner.TaskTable, which has its own tests.
		"r.table.Authorize": "",
		"r.table.TaskName":  "",
		// A cmakeCommand method in cmake.go; the walk descends into it.
		"row.Command.isPreset": "isPreset",
	}
	seen := make(map[string]bool)
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		fn, ok := functions[name]
		if !ok {
			t.Fatalf("validation helper %q is absent", name)
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch callee := call.Fun.(type) {
			case *ast.Ident:
				if _, local := functions[callee.Name]; local {
					visit(callee.Name)
					return true
				}
				if _, known := audited[callee.Name]; !known {
					t.Errorf("validation helper %s makes unclassified call %s", name, callee.Name)
				}
				return true
			case *ast.SelectorExpr:
				if base, named := callee.X.(*ast.Ident); named {
					if base.Name == "r" {
						visit(callee.Sel.Name)
						return true
					}
					if imports[base.Name] {
						if !allowed[base.Name+"."+callee.Sel.Name] {
							t.Errorf(
								"validation helper %s calls side-effect-capable API %s.%s",
								name,
								base.Name,
								callee.Sel.Name,
							)
						}
						return true
					}
				}
			}
			printed := types.ExprString(call.Fun)
			descend, known := audited[printed]
			switch {
			case !known:
				t.Errorf("validation helper %s makes unclassified call %s", name, printed)
			case descend != "":
				visit(descend)
			}
			return true
		})
	}
	visit("ValidateTaskInput")
}

func validationSource(t *testing.T) (map[string]bool, map[string]*ast.FuncDecl) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "cmake.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	imports := make(map[string]bool)
	for _, imp := range file.Imports {
		name, unquoteErr := strconv.Unquote(imp.Path.Value)
		if unquoteErr != nil {
			t.Fatal(unquoteErr)
		}
		imports[filepath.Base(name)] = true
	}
	functions := make(map[string]*ast.FuncDecl)
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			functions[fn.Name.Name] = fn
		}
	}
	return imports, functions
}

func TestCMakeRejectsForgedTaskMetadata(t *testing.T) {
	p := presetTask(preset{kind: configurePreset, name: "debug"})
	target := buildTargetTask(buildTarget{buildDir: "build/Debug", name: "app:Debug"})
	tests := []struct {
		edit func(*runner.Task)
		task runner.Task
		name string
	}{
		{func(v *runner.Task) { v.Meta = nil }, p, "missing preset metadata"},
		{func(v *runner.Task) { delete(v.Meta, "preset") }, p, "missing preset key"},
		{func(v *runner.Task) { v.Meta["kind"] = buildPreset }, p, "wrong preset kind"},
		{func(v *runner.Task) { v.Meta["kind"] = 1 }, p, "non-string preset kind"},
		{func(v *runner.Task) { v.Meta["preset"] = "release" }, p, "preset mismatch"},
		{func(v *runner.Task) { v.Meta["extra"] = true }, p, "extra preset key"},
		{func(v *runner.Task) { v.Meta = nil }, target, "missing target metadata"},
		{func(v *runner.Task) { delete(v.Meta, "target") }, target, "missing target key"},
		{func(v *runner.Task) { v.Meta["kind"] = configurePreset }, target, "wrong target kind"},
		{func(v *runner.Task) { v.Meta["build_dir"] = "build/Other" }, target, "build dir mismatch"},
		{func(v *runner.Task) { v.Meta["target"] = "other" }, target, "target mismatch"},
		{func(v *runner.Task) { v.Meta["extra"] = true }, target, "extra target key"},
		{func(v *runner.Task) { v.ID = "just:configure:debug" }, p, "another runner prefix"},
		{func(v *runner.Task) { v.Runner = "just" }, p, "another runner"},
		{func(v *runner.Task) {
			v.ID = "cmake:unknown:debug"
			v.Meta["kind"] = "unknown"
		}, p, "unknown kind"},
		{func(v *runner.Task) {
			v.ID = "cmake:configure:"
			v.Meta["preset"] = ""
		}, p, "empty preset"},
		{func(v *runner.Task) {
			v.ID = "cmake:target:..:app%3ADebug"
			v.Meta["build_dir"] = ".."
		}, target, "invalid build dir"},
		{func(v *runner.Task) {
			v.ID = "cmake:target:build%2FDebug:-j1"
			v.Meta["target"] = "-j1"
		}, target, "invalid target"},
		{func(v *runner.Task) { v.ID = "cmake:target:%zz:app" }, target, "invalid escaping"},
	}
	r := New("jmw-absent-cmake-fixture")
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := test.task
			task.Meta = maps.Clone(task.Meta)
			test.edit(&task)
			validation := r.ValidateTaskInput(task, nil)
			cmd, buildErr := r.BuildCommand(t.Context(), t.TempDir(), task, nil)
			if validation == nil || !strings.Contains(validation.Error(), task.ID) {
				t.Fatalf("ValidateTaskInput accepted forged task: %#v, %v", task, validation)
			}
			if cmd != nil || buildErr == nil || buildErr.Error() != validation.Error() {
				t.Fatalf(
					"BuildCommand did not reject before discovery: cmd=%v, error=%v, want %v",
					cmd,
					buildErr,
					validation,
				)
			}
		})
	}
	if err := r.ValidateTaskInput(target, nil); err != nil {
		t.Fatalf("valid escaped ID rejected: %v", err)
	}
}

func TestCMakeSafeRejectsSecondaryExecution(t *testing.T) {
	r := New("jmw-absent-cmake-fixture")
	for _, task := range []runner.Task{
		presetTask(preset{kind: configurePreset, name: "debug"}),
		buildTargetTask(buildTarget{buildDir: "build/Debug", name: "app"}),
	} {
		for _, args := range [][]string{
			{"-DCMAKE_C_COMPILER=/bin/false"},
			{"--target", "install"},
			{"--clean-first"},
			{"--", "-j1"},
			{"-S", "/x"},
			{"-B", "/x"},
		} {
			cmd, err := r.BuildCommand(t.Context(), t.TempDir(), task, args)
			if cmd != nil || err == nil || !strings.Contains(err.Error(), "does not accept arguments") {
				t.Fatalf("safe task %q with %v reached discovery: cmd=%v, error=%v", task.ID, args, cmd, err)
			}
		}
	}
}

func TestCMakeListingPermissionModes(t *testing.T) {
	requireCMake(t, ctestBinary, cpackBinary, "ninja")
	dir := permissionProject(t, "debug")
	configure := exec.CommandContext(
		t.Context(),
		"cmake",
		"-S",
		dir,
		"-B",
		filepath.Join(dir, "build", "Debug"),
		"-G",
		"Ninja",
	)
	if output, err := configure.CombinedOutput(); err != nil {
		t.Fatalf("configure Ninja tree: %v: %s", err, output)
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		r := newRunner("", mode)
		tasks, err := r.ListTasks(t.Context(), dir)
		warning, failure := runner.SplitIssues(err)
		if warning != nil || failure != nil {
			t.Fatalf("listing warning=%v, failure=%v", warning, failure)
		}
		ids := taskIDs(tasks)
		for _, id := range []string{"cmake:configure:debug", "cmake:target:build%2FDebug:app"} {
			if !slices.Contains(ids, id) {
				t.Fatalf("%s listing lacks %s: %v", mode, id, ids)
			}
		}
		for _, name := range []string{"install", "install/local", "clean"} {
			id := buildTargetTask(buildTarget{buildDir: "build/Debug", name: name}).ID
			if slices.Contains(ids, id) != (mode == runner.ModeAll) {
				t.Fatalf("%s listing restricted target %s: %v", mode, name, ids)
			}
		}
		if mode == runner.ModeAll {
			install := taskID(t, tasks, "cmake:target:build%2FDebug:install%2Flocal")
			cmd, err := r.BuildCommand(t.Context(), dir, install, []string{"--", "-n"})
			if err != nil {
				t.Fatal(err)
			}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("Ninja dry run of install/local: %v: %s", err, output)
			}
		}
	}
}

func TestCMakeOptionShapedPresetName(t *testing.T) {
	requireCMake(t, ctestBinary, cpackBinary)
	dir := permissionProject(t, "-Sevil")
	r := New("")
	task := permissionTask(t, r, dir, "cmake:configure:-Sevil")
	cmd, err := r.BuildCommand(t.Context(), dir, task, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cmd.Args, []string{"cmake", "--preset=-Sevil"}) {
		t.Fatalf("option-shaped preset argv = %q", cmd.Args)
	}
	if output, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("run option-shaped preset: %v: %s", runErr, output)
	}
	source, err := os.ReadFile(filepath.Join(dir, "build", "Debug", "source-dir"))
	if err != nil || filepath.Clean(filepath.FromSlash(string(source))) != filepath.Clean(dir) {
		t.Fatalf("preset changed source directory: %q, %v, want %q", source, err, dir)
	}
}

func TestCMakeAllForwardsPresetArguments(t *testing.T) {
	requireCMake(t, ctestBinary, cpackBinary)
	dir := permissionProject(t, "debug")
	r := newRunner("", runner.ModeAll)
	for _, test := range []struct {
		kind string
		want []string
	}{
		{configurePreset, []string{"cmake", "--preset=debug"}},
		{buildPreset, []string{"cmake", "--build", "--preset=debug"}},
		{testPreset, []string{"ctest", "--preset=debug"}},
		{packagePreset, []string{"cpack", "--preset=debug"}},
		{workflowPreset, []string{"cmake", "--workflow", "--preset=debug"}},
	} {
		task := permissionTask(t, r, dir, "cmake:"+test.kind+":debug")
		args := []string{"-DX=1", "--clean-first", "--", "-j1", "sentinel"}
		original := slices.Clone(args)
		cmd, err := r.BuildCommand(t.Context(), dir, task, args[:4])
		if err != nil {
			t.Fatal(err)
		}
		want := append(slices.Clone(test.want), original[:4]...)
		if !slices.Equal(cmd.Args, want) {
			t.Fatalf("all preset argv = %q, want %q", cmd.Args, want)
		}
		if !slices.Equal(args, original) {
			t.Fatalf("BuildCommand changed caller storage = %q, want %q", args, original)
		}
	}
}

func TestCMakeRediscoveryRejectsStaleOrChangedTasks(t *testing.T) {
	requireCMake(t, ctestBinary, cpackBinary)
	for _, kind := range []string{
		"preset removed",
		"preset changed",
		"target absent",
		"target changed",
		"target outside walk",
		"wrong source",
		"unsupported generator",
		"discovery failure",
	} {
		t.Run(kind, func(t *testing.T) {
			dir := permissionProject(t, "debug")
			writeInternalBuildTree(t, dir, ninjaGenerator)
			r := New("")
			id := "cmake:configure:debug"
			if strings.HasPrefix(kind, "target") || kind == "wrong source" ||
				kind == "unsupported generator" {
				id = "cmake:target:build%2FDebug:app"
			}
			task := permissionTask(t, r, dir, id)
			switch kind {
			case "preset removed":
				writePermissionFile(
					t,
					filepath.Join(dir, presetsName),
					"{\"version\":6,\"configurePresets\":[]}",
				)
			case "preset changed", "target changed":
				task.Description = "forged description"
			case "target absent":
				writePermissionFile(
					t,
					filepath.Join(dir, "build", "Debug", ninjaBuildFileName),
					"build other: phony\n",
				)
			case "target outside walk":
				writeInternalBuildTree(t, filepath.Join(dir, "src"), ninjaGenerator)
				writePermissionFile(
					t,
					filepath.Join(dir, "src", "build", "Debug", cmakeCacheName),
					cacheSourceEntry+dir+"\n"+cacheGeneratorEntry+ninjaGenerator+"\n",
				)
				task = buildTargetTask(buildTarget{buildDir: "src/build/Debug", name: "app"})
			case "wrong source":
				writePermissionFile(
					t,
					filepath.Join(dir, "build", "Debug", cmakeCacheName),
					cacheSourceEntry+t.TempDir()+"\n"+cacheGeneratorEntry+ninjaGenerator+"\n",
				)
			case "unsupported generator":
				writeInternalBuildTree(t, dir, "Unix Makefiles")
			case "discovery failure":
				writePermissionFile(t, filepath.Join(dir, presetsName), "{invalid")
			}
			cmd, err := r.BuildCommand(t.Context(), dir, task, nil)
			if cmd != nil || err == nil || !strings.Contains(err.Error(), task.ID) {
				t.Fatalf("BuildCommand accepted stale/changed task: cmd=%v, error=%v", cmd, err)
			}
		})
	}
}

func TestCMakeMissingToolsRefuseBeforeStart(t *testing.T) {
	cmake := requireCMake(t)
	if runtime.GOOS == "windows" {
		t.Skip("isolated PATH fixture uses a symlink")
	}
	dir := permissionProject(t, "debug")
	r := New("")
	testTask := presetTask(preset{kind: testPreset, name: "debug"})
	packageTask := presetTask(preset{kind: packagePreset, name: "debug"})
	binDir := t.TempDir()
	if err := os.Symlink(cmake, filepath.Join(binDir, "cmake")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	tasks, listingErr := r.ListTasks(t.Context(), dir)
	for _, task := range []runner.Task{testTask, packageTask} {
		for _, listed := range tasks {
			if listed.ID == task.ID {
				t.Fatalf("ListTasks returned %q without its binary", task.ID)
			}
		}
		tool := "ctest"
		if task.Meta["kind"] == packagePreset {
			tool = "cpack"
		}
		if !errors.Is(listingErr, runner.ErrToolUnavailable) ||
			!strings.Contains(listingErr.Error(), tool) {
			t.Fatalf("listing missing %s diagnostic = %v", tool, listingErr)
		}
		cmd, err := r.BuildCommand(t.Context(), dir, task, nil)
		if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) ||
			!strings.Contains(err.Error(), tool) {
			t.Fatalf("missing %s command = %v, error = %v", tool, cmd, err)
		}
	}
	// Only the selected family is re-listed, so missing siblings cannot block configure.
	task := taskID(t, tasks, "cmake:configure:debug")
	if _, err := r.BuildCommand(t.Context(), dir, task, nil); err != nil {
		t.Fatalf("configure re-discovered unrelated tools: %v", err)
	}
	writeInternalBuildTree(t, dir, ninjaGenerator)
	target := buildTargetTask(buildTarget{buildDir: "build/Debug", name: "app"})
	missing := New("jmw-absent-cmake-fixture")
	cmd, err := missing.BuildCommand(t.Context(), dir, target, nil)
	if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) {
		t.Fatalf("missing cmake target command = %v, error = %v", cmd, err)
	}
}

func TestCMakeMissingConfiguredTargetBinary(t *testing.T) {
	dir := t.TempDir()
	writeInternalBuildTree(t, dir, ninjaGenerator)
	// Both task kinds are refused before either target or preset discovery.
	for _, task := range []runner.Task{
		buildTargetTask(buildTarget{buildDir: "build/Debug", name: "app"}),
		presetTask(preset{kind: configurePreset, name: "debug"}),
	} {
		for _, binary := range []string{
			"jmw-absent-cmake-fixture",
			filepath.Join(t.TempDir(), "missing-cmake"),
		} {
			r := New(binary)
			listed, err := r.ListTasks(t.Context(), dir)
			want := "find the " + binary + " binary: " + runner.ErrToolUnavailable.Error() + ": "
			if len(listed) != 0 || !errors.Is(err, runner.ErrToolUnavailable) ||
				!strings.HasPrefix(err.Error(), want) {
				t.Fatalf("ListTasks = %v, %v, want no tasks and unavailable tool %q", listed, err, binary)
			}
			cmd, buildErr := r.BuildCommand(t.Context(), dir, task, nil)
			if cmd != nil || !errors.Is(buildErr, runner.ErrToolUnavailable) ||
				!strings.HasPrefix(buildErr.Error(), want) {
				t.Fatalf(
					"missing configured binary %q for %s: command=%v, error=%v",
					binary,
					task.ID,
					cmd,
					buildErr,
				)
			}
		}
	}
}

func TestCMakeListingWarnsForUnclassifiableTask(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := New(binary).listTasks(
		t.Context(),
		t.TempDir(),
		func(context.Context, string) ([]buildTarget, error) {
			return []buildTarget{{buildDir: "..", name: "app"}}, nil
		},
	)
	warning, failure := runner.SplitIssues(err)
	if len(tasks) != 0 || warning == nil || failure != nil ||
		!strings.Contains(warning.Error(), "invalid CMake build directory") {
		t.Fatalf("unclassifiable listing = %#v, warning=%v, failure=%v", tasks, warning, failure)
	}
}

func permissionProject(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	writePermissionFile(t, filepath.Join(dir, cmakeListsName), `cmake_minimum_required(VERSION 3.25)
project(permission_fixture NONE)
file(WRITE "${CMAKE_BINARY_DIR}/source-dir" "${CMAKE_SOURCE_DIR}")
add_custom_target(app COMMAND ${CMAKE_COMMAND} -E echo app)
install(FILES CMakeLists.txt DESTINATION .)
`)
	presets := `{"version":6,
  "configurePresets":[{"name":"PRESET","binaryDir":"${sourceDir}/build/Debug"}],
  "buildPresets":[{"name":"debug","configurePreset":"PRESET"}],
  "testPresets":[{"name":"debug","configurePreset":"PRESET"}],
  "packagePresets":[{"name":"debug","configurePreset":"PRESET"}],
  "workflowPresets":[{"name":"debug","steps":[{"type":"configure","name":"PRESET"}]}]
}`
	writePermissionFile(
		t,
		filepath.Join(dir, presetsName),
		strings.ReplaceAll(presets, "PRESET", name),
	)
	return dir
}

func permissionTask(t *testing.T, r *Runner, dir string, id string) runner.Task {
	t.Helper()
	tasks, err := r.ListTasks(t.Context(), dir)
	warning, failure := runner.SplitIssues(err)
	if warning != nil || failure != nil {
		t.Fatalf("listing warning=%v, failure=%v", warning, failure)
	}
	return taskID(t, tasks, id)
}

func writePermissionFile(t *testing.T, path string, contents string) {
	t.Helper()
	// #nosec G703 -- callers provide paths inside their temporary fixture directories.
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}
