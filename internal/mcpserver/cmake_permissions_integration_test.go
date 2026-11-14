// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	cmakerunner "github.com/palchukovsky/just-mcp-work/internal/runner/cmake"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestCMakePermissionModesAtMCPBoundary(t *testing.T) {
	runnertest.RequireCMake(t, "ctest", "cpack", "ninja")
	root := t.TempDir()
	files := map[string]string{
		"CMakeLists.txt": `cmake_minimum_required(VERSION 3.25)
project(permission_fixture NONE)
file(WRITE "${CMAKE_SOURCE_DIR}/preset-marker" "configured")
file(WRITE "${CMAKE_SOURCE_DIR}/argument-marker" "[${JMW_ARGUMENT}]")
install(FILES CMakeLists.txt DESTINATION .)
`,
		"CMakePresets.json": `{"version":6,"configurePresets":[
  {"name":"safe","binaryDir":"${sourceDir}/build","generator":"Ninja"}
]}`,
	}
	for name, contents := range files {
		if writeErr := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	registry := newCMakePermissionRegistry(t, runner.ModeSafe)
	server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
	_, listed, err := server.listTasks(t.Context(), nil, listTasksInput{ProjectPath: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listedTaskIDs(listed.Tasks), "cmake:configure:safe") {
		t.Fatalf("safe preset absent: %#v", listed)
	}
	wait := int64(-1)
	_, result, err := server.runTask(t.Context(), nil, runTaskInput{
		ProjectPath: ".", TaskID: "cmake:configure:safe", MaxWaitMS: &wait,
	})
	if err != nil || !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("safe preset = %#v, %v", result, err)
	}
	marker := filepath.Join(root, "preset-marker")
	if _, statErr := os.Stat(marker); statErr != nil {
		t.Fatalf("safe preset did not run: %v", statErr)
	}
	if removeErr := os.Remove(marker); removeErr != nil {
		t.Fatal(removeErr)
	}
	assertCMakeAllModeListsInstall(t, root)
	assertCMakeAllModeRunsWithArgument(t, root)
	assertCMakePermissionRejections(t, server, store)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected CMake preset ran: %v", err)
	}
}

func newCMakePermissionRegistry(t *testing.T, mode runner.Mode) *runner.Registry {
	t.Helper()
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "cmake", Mode: mode}},
		cmakerunner.Registration(""),
	)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func assertCMakeAllModeListsInstall(t *testing.T, root string) {
	t.Helper()
	registry := newCMakePermissionRegistry(t, runner.ModeAll)
	server, _ := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
	_, listed, err := server.listTasks(t.Context(), nil, listTasksInput{ProjectPath: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(listedTaskIDs(listed.Tasks), "cmake:target:build:install") {
		t.Fatalf("all-mode listing lacks install target: %#v", listed)
	}
}

// assertCMakeAllModeRunsWithArgument runs the preset task the safe path already
// ran, now with a caller argument, and checks that cmake received it. It removes
// the markers it caused so the rejection checks that follow start clean.
func assertCMakeAllModeRunsWithArgument(t *testing.T, root string) {
	t.Helper()
	registry := newCMakePermissionRegistry(t, runner.ModeAll)
	server, _ := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
	wait := int64(-1)
	_, result, err := server.runTask(t.Context(), nil, runTaskInput{
		ProjectPath: ".",
		TaskID:      "cmake:configure:safe",
		Arguments:   []string{"-DJMW_ARGUMENT=1"},
		MaxWaitMS:   &wait,
	})
	if err != nil || !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("all-mode preset with an argument = %#v, %v", result, err)
	}
	argumentMarker := filepath.Join(root, "argument-marker")
	got, err := os.ReadFile(argumentMarker)
	if err != nil {
		t.Fatalf("all-mode preset did not run: %v", err)
	}
	if string(got) != "[1]" {
		t.Fatalf("argument marker = %q, want %q: cmake did not receive the argument", got, "[1]")
	}
	for _, name := range []string{"argument-marker", "preset-marker"} {
		if removeErr := os.Remove(filepath.Join(root, name)); removeErr != nil {
			t.Fatal(removeErr)
		}
	}
}

func assertCMakePermissionRejections(t *testing.T, server *Server, store *runstore.Store) {
	t.Helper()
	wait := int64(-1)
	for _, test := range []struct {
		id      string
		message string
		args    []string
	}{
		{
			"cmake:configure:safe",
			"does not accept arguments",
			[]string{"-DCMAKE_C_COMPILER=/bin/false"},
		},
		{"cmake:configure:unknown", "unknown task_id", nil},
		{"cmake:target:build:install", "unknown task_id", nil},
	} {
		_, rejected, err := server.runTask(t.Context(), nil, runTaskInput{
			ProjectPath: ".", TaskID: test.id, Arguments: test.args, MaxWaitMS: &wait,
		})
		if err != nil || rejected.OK || rejected.Status != runstore.StatusSpawnError ||
			!strings.Contains(rejected.Message, test.message) {
			t.Fatalf("CMake rejection = %#v, %v, want %q", rejected, err, test.message)
		}
		meta, err := store.Get(rejected.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if meta.PID != 0 || meta.RunnerVersion != "" || meta.EndedAt.IsZero() {
			t.Fatalf("rejection started a process or lacks terminal metadata: %#v", meta)
		}
	}
}
