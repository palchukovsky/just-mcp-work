// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	justrunner "github.com/palchukovsky/just-mcp-work/internal/runner/just"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

//nolint:gocyclo // Check the receipt, marker, and run metadata for each version.
func TestJustVersionAtMCPBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake just executable requires a POSIX shell")
	}
	for _, test := range []struct {
		name     string
		version  string
		messages []string
	}{
		{
			name:     "too old",
			version:  "just 1.38.0",
			messages: []string{"just 1.38.0 is too old", "1.39.0"},
		},
		{
			name:     "too old for private attribute",
			version:  "just 1.36.0",
			messages: []string{"just 1.36.0 is too old", "1.39.0"},
		},
		{name: "minimum", version: "just 1.39.0"},
		{
			name:     "unrecognized",
			version:  "just version unknown",
			messages: []string{"unrecognized just version output", `"just version unknown"`},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("public:\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(root, "just")
			script := `#!/bin/sh
case "$1" in
    --version) printf '%s\n' '` + test.version + `' ;;
    --one) : > recipe-marker ;;
    *) printf '%s\n' '{"recipes":{"public":{"name":"public","namepath":"public"}},"source":"'"$PWD"'/justfile"}' ;;
esac
`
			// #nosec G306 -- the fixed test fixture must be executable.
			if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			registry, err := runnertest.ResolveRegistry(
				[]runner.Selection{{Name: "just", Mode: runner.ModeSafe}},
				justrunner.Registration(binary),
			)
			if err != nil {
				t.Fatal(err)
			}
			server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
			wait := int64(-1)
			_, result, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: ".", TaskID: "just:public", MaxWaitMS: &wait,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, markerErr := os.Stat(filepath.Join(root, "recipe-marker"))
			if len(test.messages) == 0 {
				if !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
					t.Fatalf("recipe with %q did not succeed: %#v", test.version, result)
				}
				if markerErr != nil {
					t.Fatalf("recipe marker missing: %v", markerErr)
				}
				return
			}
			if result.OK || result.Status != runstore.StatusSpawnError {
				t.Fatalf("%s: want spawn_error, got status=%s ok=%t, message=%q",
					test.version, result.Status, result.OK, result.Message)
			}
			for _, message := range test.messages {
				if !strings.Contains(result.Message, message) {
					t.Fatalf("rejection message = %q, want it to contain %q", result.Message, message)
				}
			}
			if !errors.Is(markerErr, os.ErrNotExist) {
				t.Fatalf("rejected recipe marker exists or cannot be checked: %v", markerErr)
			}
			meta, err := store.Get(result.RunID)
			if err != nil {
				t.Fatal(err)
			}
			if meta.PID != 0 {
				t.Fatalf("rejected recipe started with PID %d", meta.PID)
			}
		})
	}
}

// A just older than 1.39.0 dumps no source path and marks no [private] recipe
// as private, so discovery must refuse it instead of listing the recipe.
func TestJustDumpWithoutSourceIsRefusedAtMCPBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake just executable requires a POSIX shell")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte("[private]\nhidden:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(root, "just")
	script := `#!/bin/sh
case "$1" in
    --version) printf '%s\n' 'just 1.36.0' ;;
    --one) : > recipe-marker ;;
    *) printf '%s\n' '{"recipes":{"hidden":{"name":"hidden","namepath":"hidden","private":false}}}' ;;
esac
`
	// #nosec G306 -- the fixed test fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: "just", Mode: runner.ModeSafe}},
		justrunner.Registration(binary),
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
	if got := listedTaskIDs(listed.Tasks); len(got) != 0 {
		t.Fatalf("listed just IDs = %v, want none", got)
	}
	message := strings.Join(slices.Collect(maps.Values(listed.Errors)), "\n")
	for _, want := range []string{"has no source path", "1.39.0"} {
		if !strings.Contains(message, want) {
			t.Fatalf("listing errors = %v, want %q", listed.Errors, want)
		}
	}
	wait := int64(-1)
	_, result, err := server.runTask(ctx, nil, runTaskInput{
		ProjectPath: ".", TaskID: "just:hidden", MaxWaitMS: &wait,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.OK || result.Status != runstore.StatusSpawnError {
		t.Fatalf("run = status %s ok=%t message=%q, want spawn_error", result.Status, result.OK, result.Message)
	}
	if _, markerErr := os.Stat(filepath.Join(root, "recipe-marker")); !errors.Is(markerErr, os.ErrNotExist) {
		t.Fatalf("rejected recipe marker exists or cannot be checked: %v", markerErr)
	}
	meta, err := store.Get(result.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.PID != 0 {
		t.Fatalf("rejected recipe started with PID %d", meta.PID)
	}
}

//nolint:gocyclo // Each mode exercises one complete recipe authorization and execution boundary.
func TestJustPermissionModesAtMCPBoundary(t *testing.T) {
	if _, err := exec.LookPath("just"); err != nil {
		t.Skip("just is not installed")
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			root := t.TempDir()
			const justfile = `public:
    @echo public > public-marker

recipe value:
    @echo {{value}} > value-marker

_secret:
    @echo secret > secret-marker

[confirm]
confirm:
    @echo confirmed > confirm-marker
`
			if err := os.WriteFile(filepath.Join(root, "justfile"), []byte(justfile), 0o600); err != nil {
				t.Fatal(err)
			}
			registry, err := runnertest.ResolveRegistry(
				[]runner.Selection{{Name: "just", Mode: mode}},
				justrunner.Registration(""),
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
			wantIDs := []string{"just:public"}
			if mode == runner.ModeAll {
				wantIDs = []string{"just:_secret", "just:confirm", "just:public", "just:recipe"}
			}
			if got := listedTaskIDs(listed.Tasks); !slices.Equal(got, wantIDs) {
				t.Fatalf("listed just IDs = %v, want %v", got, wantIDs)
			}
			wait := int64(-1)
			_, result, err := server.runTask(ctx, nil, runTaskInput{
				ProjectPath: ".", TaskID: "just:public", MaxWaitMS: &wait,
			})
			if err != nil || !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
				t.Fatalf("public recipe = %#v, %v", result, err)
			}
			if _, err := os.Stat(filepath.Join(root, "public-marker")); err != nil {
				t.Fatalf("public recipe did not run: %v", err)
			}
			if mode == runner.ModeSafe {
				if err := os.Remove(filepath.Join(root, "public-marker")); err != nil {
					t.Fatal(err)
				}
				for _, test := range []struct {
					id      string
					message string
					args    []string
				}{
					{id: "just:public", args: []string{"_secret"}, message: "does not accept arguments"},
					{id: "just:_secret", message: "unknown task_id"},
				} {
					_, rejected, err := server.runTask(ctx, nil, runTaskInput{
						ProjectPath: ".", TaskID: test.id, Arguments: test.args, MaxWaitMS: &wait,
					})
					if err != nil || rejected.OK || rejected.Status != runstore.StatusSpawnError ||
						!strings.Contains(rejected.Message, test.message) {
						t.Fatalf("rejection = %#v, %v, want %q", rejected, err, test.message)
					}
					meta, err := store.Get(rejected.RunID)
					if err != nil {
						t.Fatal(err)
					}
					if meta.PID != 0 || meta.RunnerVersion != "" || meta.EndedAt.IsZero() {
						t.Fatalf("rejection started a process or lacks terminal metadata: %#v", meta)
					}
				}
				if _, err := os.Stat(filepath.Join(root, "public-marker")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rejected public recipe ran: %v", err)
				}
			} else {
				_, requiredResult, err := server.runTask(ctx, nil, runTaskInput{
					ProjectPath: ".", TaskID: "just:recipe", Arguments: []string{"value"}, MaxWaitMS: &wait,
				})
				if err != nil || !requiredResult.OK {
					t.Fatalf("required parameter recipe = %#v, %v", requiredResult, err)
				}
				value, err := os.ReadFile(filepath.Join(root, "value-marker"))
				if err != nil || strings.TrimSpace(string(value)) != "value" {
					t.Fatalf("required parameter result = %q, %v", value, err)
				}
				if removeErr := os.Remove(filepath.Join(root, "value-marker")); removeErr != nil {
					t.Fatal(removeErr)
				}
				_, refused, err := server.runTask(ctx, nil, runTaskInput{
					ProjectPath: ".", TaskID: "just:recipe",
					Arguments: []string{"value", "_secret"}, MaxWaitMS: &wait,
				})
				if err != nil || refused.OK || refused.ExitCode == nil || *refused.ExitCode == 0 {
					t.Fatalf("secondary recipe was not refused: %#v, %v", refused, err)
				}
				if _, err := os.Stat(filepath.Join(root, "value-marker")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused invocation ran its first recipe: %v", err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "secret-marker")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("secondary private recipe ran: %v", err)
			}
		})
	}
}
