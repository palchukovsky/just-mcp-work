// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	dockerrunner "github.com/palchukovsky/just-mcp-work/internal/runner/docker"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestDockerPermissionModesAtMCPBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake Docker executable requires a POSIX shell")
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll, runner.ModeDisabled} {
		t.Run(string(mode), func(t *testing.T) {
			root := t.TempDir()
			for name, contents := range map[string]string{
				"Dockerfile":   "FROM scratch\n",
				"compose.yaml": "services: {}\n",
			} {
				if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			binary, record := fakePermissionDocker(t)
			registry, err := runnertest.ResolveRegistry(
				[]runner.Selection{{Name: "docker", Mode: mode}},
				dockerrunner.Registration(binary),
			)
			if err != nil {
				t.Fatal(err)
			}
			server, store := newPermissionBoundaryServer(t, root, registry, aiprofile.Profile{})
			ctx := context.Background()
			_, listed, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: "."})
			if mode == runner.ModeDisabled {
				assertDockerPermissionListRejected(t, listed, err)
				wait := int64(-1)
				assertDockerPermissionRejected(t, server, store, record, runTaskInput{
					ProjectPath: ".", TaskID: "docker:build", MaxWaitMS: &wait,
				}, "unknown project_path")
				return
			}
			if err != nil || listed.Error != nil || len(listed.Errors)+len(listed.Warnings) != 0 {
				t.Fatalf("list Docker tasks: response=%#v, error=%+v, call=%v", listed, listed.Error, err)
			}
			wantIDs := []string{
				"docker:build", "docker:compose:down", "docker:compose:up",
				"docker:compose:up:web", "docker:compose:up:worker",
			}
			if got := listedTaskIDs(listed.Tasks); !slices.Equal(got, wantIDs) {
				t.Fatalf("listed Docker IDs = %v, want %v", got, wantIDs)
			}
			wait := int64(-1)
			reject := func(id string, args []string, message string) {
				t.Helper()
				assertDockerPermissionRejected(t, server, store, record, runTaskInput{
					ProjectPath: ".", TaskID: id, Arguments: args, MaxWaitMS: &wait,
				}, message)
			}
			run := func(id string, args []string, want []string) {
				t.Helper()
				assertDockerPermissionRun(t, server, record, runTaskInput{
					ProjectPath: ".", TaskID: id, Arguments: args, MaxWaitMS: &wait,
				}, want)
			}
			image, ok := listed.Tasks[0].Meta["image"].(string)
			if !ok || image == "" {
				t.Fatalf("build task image = %#v", listed.Tasks[0].Meta)
			}
			build := []string{"build", "--file", filepath.Join(root, "Dockerfile"), "--tag", image}
			if mode == runner.ModeAll {
				args := []string{"--file", "other.Dockerfile"}
				run("docker:build", args, append(append(build, args...), "."))
				run("docker:compose:down", []string{"--volumes"}, []string{
					"compose", "--file", filepath.Join(root, "compose.yaml"),
					"--profile", "debug", "down", "--volumes",
				})
				return
			}
			run("docker:build", nil, append(build, "."))
			reject("docker:build", []string{"--file", "other.Dockerfile"}, "does not accept arguments")
			reject("docker:build", []string{"--build-context", "ctx=/"}, "does not accept arguments")
			reject("docker:compose:up:web", []string{"worker"}, "does not accept arguments")
			reject("docker:compose:down", []string{"--volumes"}, "does not accept arguments")
			reject("docker:compose:up:ghost", nil, "unknown task_id")
			reject("docker:compose:restart", nil, "unknown task_id")
		})
	}
}

func assertDockerPermissionListRejected(t *testing.T, listed listTasksOutput, err error) {
	t.Helper()
	if err != nil || listed.Error == nil ||
		!strings.Contains(listed.Error.Message, "unknown project_path") {
		t.Fatalf(
			"list disabled Docker tasks: error=%+v, call=%v, want unknown project_path",
			listed.Error,
			err,
		)
	}
}

func assertDockerPermissionRejected(
	t *testing.T,
	server *Server,
	store *runstore.Store,
	record string,
	input runTaskInput,
	message string,
) {
	t.Helper()
	before := dockerPermissionCalls(t, record)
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
	if after := dockerPermissionCalls(t, record); !slices.Equal(before, after) {
		t.Fatalf("rejected %s invoked Docker: before=%q, after=%q", input.TaskID, before, after)
	}
}

func assertDockerPermissionRun(
	t *testing.T,
	server *Server,
	record string,
	input runTaskInput,
	want []string,
) {
	t.Helper()
	before := len(dockerPermissionCalls(t, record))
	_, result, err := server.runTask(context.Background(), nil, input)
	if err != nil || !result.OK || result.ExitCode == nil || *result.ExitCode != 0 {
		t.Fatalf("%s run = %#v, %v", input.TaskID, result, err)
	}
	calls := dockerPermissionCalls(t, record)
	if len(calls) <= before {
		t.Fatalf("%s did not invoke Docker", input.TaskID)
	}
	got := strings.Split(strings.TrimSuffix(calls[len(calls)-1], "\t"), "\t")
	if !slices.Equal(got, want) {
		t.Fatalf("%s argv = %q, want %q", input.TaskID, got, want)
	}
}

func fakePermissionDocker(t *testing.T) (binary, record string) {
	t.Helper()
	dir := t.TempDir()
	binary = filepath.Join(dir, "docker")
	record = filepath.Join(dir, "argv")
	const script = `#!/bin/sh
printf '%s\t' "$@" >> "${0%/*}/argv"
printf '\n' >> "${0%/*}/argv"
case "$*" in
    --version) printf 'Docker version test\n' ;;
    compose*"config --profiles") printf 'debug\n' ;;
    compose*"config --services") printf 'web\nworker\n' ;;
esac
exit 0
`
	// #nosec G306 -- the fixed Docker test fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return binary, record
}

func dockerPermissionCalls(t *testing.T, record string) []string {
	t.Helper()
	contents, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if len(contents) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(contents), "\n"), "\n")
}
