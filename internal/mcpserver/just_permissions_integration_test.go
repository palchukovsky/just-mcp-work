// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"errors"
	"fmt"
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

func TestJustVersionAtMCPBoundary(t *testing.T) {
	const script = `#!/bin/sh
case "$1" in
    --version)
        printf 'version\n' >> "${0%/*}/versions"
        printf 'just 1.39.0\n' ;;
    --one) : > "$5-marker" ;;
    *) printf '%s\n' '{"source":"'"$PWD"'/justfile","recipes":{
        "public":{"name":"public","namepath":"public","private":false},
        "hidden":{"name":"hidden","namepath":"hidden","private":true}}}' ;;
esac
`
	binary := fakeJust(t, script)
	root := t.TempDir()
	const justfile = "public:\n\n[private]\nhidden:\n"
	if err := os.WriteFile(filepath.Join(root, "justfile"), []byte(justfile), 0o600); err != nil {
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
	if got := listedTaskIDs(listed.Tasks); !slices.Equal(got, []string{"just:public"}) {
		t.Fatalf("listed just IDs = %v, want [just:public]", got)
	}
	wait := int64(-1)
	_, result, err := server.runTask(ctx, nil, runTaskInput{
		ProjectPath: ".", TaskID: "just:public", MaxWaitMS: &wait,
	})
	if err != nil || !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("public recipe = %#v, %v", result, err)
	}
	if _, markerErr := os.Stat(filepath.Join(root, "public-marker")); markerErr != nil {
		t.Fatalf("public recipe did not run: %v", markerErr)
	}
	versions, err := os.ReadFile(filepath.Join(filepath.Dir(binary), "versions"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(versions), "version\n"); got != 1 {
		t.Fatalf("just --version calls = %d, want 1 for a successful launch", got)
	}
	assertJustRunRejected(t, server, store, filepath.Join(root, "hidden-marker"), runTaskInput{
		ProjectPath: ".", TaskID: "just:hidden", MaxWaitMS: &wait,
	}, "unknown task_id")
}

// A just older than 1.39.0 dumps no source path; only before 1.37.0 does it
// also mark a [private] recipe as public. Discovery must refuse both shapes.
func TestJustDumpWithoutSourceIsRefusedAtMCPBoundary(t *testing.T) {
	for _, test := range []struct {
		version string
		private bool
	}{
		{version: "1.36.0", private: false},
		{version: "1.38.0", private: true},
	} {
		t.Run(test.version, func(t *testing.T) {
			const script = `#!/bin/sh
case "$1" in
    --version) printf 'just %s\n' ;;
    --one) : > "$5-marker" ;;
    *) printf '%%s\n' '{"recipes":{
        "public":{"name":"public","namepath":"public","private":false},
        "hidden":{"name":"hidden","namepath":"hidden","private":%t}}}' ;;
esac
`
			binary := fakeJust(t, fmt.Sprintf(script, test.version, test.private))
			root := t.TempDir()
			const justfile = "public:\n\n[private]\nhidden:\n"
			if err := os.WriteFile(filepath.Join(root, "justfile"), []byte(justfile), 0o600); err != nil {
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
			_, listed, err := server.listTasks(
				context.Background(),
				nil,
				listTasksInput{ProjectPath: "."},
			)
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
			for _, name := range []string{"hidden", "public"} {
				assertJustRunRejected(t, server, store, filepath.Join(root, name+"-marker"), runTaskInput{
					ProjectPath: ".", TaskID: "just:" + name, MaxWaitMS: &wait,
				}, "has no source path")
			}
		})
	}
}

func fakeJust(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake just executable requires a POSIX shell")
	}
	binary := filepath.Join(t.TempDir(), "just")
	// #nosec G306 -- the fixed just test fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary
}

func assertJustRunRejected(
	t *testing.T,
	server *Server,
	store *runstore.Store,
	marker string,
	input runTaskInput,
	message string,
) {
	t.Helper()
	_, rejected, err := server.runTask(context.Background(), nil, input)
	if err != nil || rejected.OK || rejected.Status != runstore.StatusSpawnError ||
		rejected.RunID == "" || !strings.Contains(rejected.Message, message) {
		t.Fatalf("%s rejection = %#v, %v, want %q", input.TaskID, rejected, err, message)
	}
	meta, err := store.Get(rejected.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Status != runstore.StatusSpawnError || meta.PID != 0 ||
		meta.RunnerVersion != "" || meta.EndedAt.IsZero() {
		t.Fatalf("rejection started a process or lacks terminal metadata: %#v", meta)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected %s marker exists or cannot be checked: %v", input.TaskID, err)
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

[private]
hidden:
    @echo hidden > hidden-marker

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
				wantIDs = []string{
					"just:_secret",
					"just:confirm",
					"just:hidden",
					"just:public",
					"just:recipe",
				}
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
					{id: "just:hidden", message: "unknown task_id"},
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
				if _, err := os.Stat(filepath.Join(root, "hidden-marker")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("rejected [private] recipe ran: %v", err)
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
