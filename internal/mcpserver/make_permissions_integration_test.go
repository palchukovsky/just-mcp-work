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
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	makerunner "github.com/palchukovsky/just-mcp-work/internal/runner/make"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

//nolint:gocyclo // One flow keeps both make permission modes at the MCP boundary together.
func TestMakePermissionModesAtMCPBoundary(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make is not installed")
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			root := t.TempDir()
			const makefile = ".PHONY: hello extra value\n.NOTPARALLEL:\n" +
				"hello:\n\t@echo hello > hello-marker\n\t@echo hello >> order-marker\n" +
				"extra:\n\t@echo extra > extra-marker\n\t@echo extra >> order-marker\n" +
				"value:\n\t@echo '$(VAR)' > value-marker\n\t@echo value >> order-marker\n"
			if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(makefile), 0o600); err != nil {
				t.Fatal(err)
			}
			registry, err := runnertest.ResolveRegistry(
				[]runner.Selection{{Name: "make", Mode: mode}},
				makerunner.Registration(""),
			)
			if err != nil {
				t.Fatal(err)
			}
			server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
			ctx := context.Background()
			_, listed, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: "."})
			if err != nil {
				t.Fatal(err)
			}
			wantIDs := []string{"make:extra", "make:hello", "make:value"}
			if got := listedTaskIDs(listed.Tasks); !slices.Equal(got, wantIDs) {
				t.Fatalf("listed make IDs = %v, want %v", got, wantIDs)
			}
			wait := int64(-1)
			_, result, err := server.runTask(ctx, nil, runTaskInput{
				ProjectPath: ".", TaskID: "make:hello", MaxWaitMS: &wait,
			})
			if err != nil || !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
				t.Fatalf("literal target = %#v, %v", result, err)
			}
			if _, err := os.Stat(filepath.Join(root, "hello-marker")); err != nil {
				t.Fatalf("literal target did not run: %v", err)
			}
			for _, marker := range []string{"hello-marker", "order-marker"} {
				if err := os.Remove(filepath.Join(root, marker)); err != nil {
					t.Fatal(err)
				}
			}
			type refusalCase struct {
				name    string
				id      string
				message string
				args    []string
			}
			var refusals []refusalCase
			if mode == runner.ModeSafe {
				refusals = []refusalCase{
					{
						name:    "extra target",
						id:      "make:hello",
						args:    []string{"extra"},
						message: `task "make:hello" does not accept arguments`,
					},
					{
						name:    "variable assignment",
						id:      "make:hello",
						args:    []string{"VAR=value"},
						message: `task "make:hello" does not accept arguments`,
					},
					{
						name:    "unknown target",
						id:      "make:missing",
						message: "unknown task_id",
					},
				}
			} else {
				_, forwarded, err := server.runTask(ctx, nil, runTaskInput{
					ProjectPath: ".", TaskID: "make:hello",
					Arguments: []string{"value", "VAR=value", "extra"}, MaxWaitMS: &wait,
				})
				if err != nil || !forwarded.OK || forwarded.ExitCode == nil || *forwarded.ExitCode != 0 {
					t.Fatalf("forwarded arguments = %#v, %v", forwarded, err)
				}
				for _, marker := range []string{"hello-marker", "extra-marker"} {
					if _, statErr := os.Stat(filepath.Join(root, marker)); statErr != nil {
						t.Fatalf("extra target invocation did not create %s: %v", marker, statErr)
					}
				}
				order, err := os.ReadFile(filepath.Join(root, "order-marker"))
				if err != nil || string(order) != "hello\nvalue\nextra\n" {
					t.Fatalf("target order = %q, %v", order, err)
				}
				value, err := os.ReadFile(filepath.Join(root, "value-marker"))
				if err != nil || strings.TrimSpace(string(value)) != "value" {
					t.Fatalf("variable assignment result = %q, %v", value, err)
				}
				for _, marker := range []string{
					"hello-marker", "extra-marker", "value-marker", "order-marker",
				} {
					if removeErr := os.Remove(filepath.Join(root, marker)); removeErr != nil {
						t.Fatal(removeErr)
					}
				}
				refusals = []refusalCase{
					{
						name:    "unknown target",
						id:      "make:missing",
						message: "unknown task_id",
					},
				}
			}
			for _, test := range refusals {
				t.Run(test.name, func(t *testing.T) {
					_, rejected, err := server.runTask(ctx, nil, runTaskInput{
						ProjectPath: ".", TaskID: test.id, Arguments: test.args, MaxWaitMS: &wait,
					})
					assertMakePermissionRejected(t, store, root, rejected, err, test.message)
				})
			}
		})
	}
}

func TestMissingMakeBinaryAtMCPBoundary(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(root, "Makefile"), []byte("hello:\n\t@echo hello > hello-marker\n"), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "missing-make")
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "make", Mode: runner.ModeSafe}},
		makerunner.Registration(binary),
	)
	if err != nil {
		t.Fatal(err)
	}
	server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
	ctx := context.Background()
	_, listed, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: "."})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := listedTaskIDs(listed.Tasks), []string{"make:hello"}; !slices.Equal(got, want) {
		t.Fatalf("listed missing-tool IDs = %v, want %v", got, want)
	}
	if len(listed.Errors) != 0 ||
		!strings.Contains(listed.Warnings["make"], runner.ErrToolUnavailable.Error()) ||
		!strings.Contains(listed.Warnings["make"], binary) {
		t.Fatalf("missing tool errors = %v, warnings = %v", listed.Errors, listed.Warnings)
	}
	for _, operation := range []string{"run_task", "start_task"} {
		t.Run(operation, func(t *testing.T) {
			var result runTaskOutput
			var err error
			if operation == "run_task" {
				wait := int64(-1)
				_, result, err = server.runTask(ctx, nil, runTaskInput{
					ProjectPath: ".", TaskID: "make:hello", MaxWaitMS: &wait,
				})
			} else {
				_, result, err = server.startTask(ctx, nil, startTaskInput{
					ProjectPath: ".", TaskID: "make:hello",
				})
			}
			assertMakePermissionRejected(
				t, store, root, result, err, runner.ErrToolUnavailable.Error(),
			)
			if !strings.Contains(result.Message, binary) ||
				strings.Contains(result.Message, "unknown task_id") {
				t.Fatalf("%s = %#v, %v, want missing tool rejection", operation, result, err)
			}
		})
	}
}

func assertMakePermissionRejected(
	t *testing.T,
	store *runstore.Store,
	root string,
	rejected runTaskOutput,
	callErr error,
	message string,
) {
	t.Helper()
	if callErr != nil || rejected.OK || rejected.Status != runstore.StatusSpawnError ||
		rejected.RunID == "" || !strings.Contains(rejected.Message, message) {
		t.Fatalf("rejection = %#v, %v, want %q", rejected, callErr, message)
	}
	meta, err := store.Get(rejected.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Status != runstore.StatusSpawnError || meta.PID != 0 ||
		meta.RunnerVersion != "" || meta.EndedAt.IsZero() {
		t.Fatalf("rejection started a process or lacks terminal metadata: %#v", meta)
	}
	for _, marker := range []string{
		"hello-marker", "extra-marker", "value-marker", "order-marker",
	} {
		if _, err := os.Stat(filepath.Join(root, marker)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("rejected invocation created %s: %v", marker, err)
		}
	}
}
