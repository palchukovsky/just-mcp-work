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
	justrunner "github.com/palchukovsky/just-mcp-work/internal/runner/just"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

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
