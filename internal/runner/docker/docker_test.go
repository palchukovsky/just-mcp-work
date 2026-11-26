// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

const (
	dockerBuildTaskID = runnerName + ":" + buildRow
	composeUpTaskID   = runnerName + ":" + composeUpRow
	composeDownTaskID = runnerName + ":" + composeDownRow
	composeServiceID  = runnerName + ":" + composeUpRow + ":"
)

func TestCommandSurvivesCancellation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, dockerfileName),
		[]byte("FROM scratch\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	task := listedDockerTask(t, r, dir, dockerBuildTaskID)
	runnertest.CommandSurvivesCancellation(t, func(ctx context.Context) (*exec.Cmd, error) {
		return r.BuildCommand(ctx, dir, task, nil)
	})
}

func TestBuildCommandRefusesMissingDockerBinary(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, dockerfileName),
		[]byte("FROM scratch\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	task := listedDockerTask(t, newTestRunner(), dir, dockerBuildTaskID)
	binary := filepath.Join(dir, "missing-docker")
	cmd, err := New(binary).BuildCommand(t.Context(), dir, task, nil)
	if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) ||
		!strings.Contains(err.Error(), binary) {
		t.Fatalf("BuildCommand = %v, %v, want no command and unavailable tool %q", cmd, err, binary)
	}
}

// newTestRunner returns a runner whose Docker binary always resolves, so file
// discovery is tested without depending on the host installation.
func newTestRunner() *Runner {
	r := New("docker")
	r.lookPath = testLookPath
	return r
}

func testLookPath(binary string) (string, error) {
	return "/usr/bin/" + binary, nil
}

func resolvedDockerRunner(t *testing.T, mode runner.Mode) *Runner {
	t.Helper()
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: runnerName, Mode: mode}},
		Registration("docker"),
	)
	if err != nil {
		t.Fatal(err)
	}
	registered, found := registry.Get(runnerName)
	if !found {
		t.Fatal("Docker runner is absent")
	}
	r, ok := registered.(*Runner)
	if !ok {
		t.Fatalf("Docker runner type = %T, want *Runner", registered)
	}
	r.lookPath = testLookPath
	return r
}

// composeStub answers "docker compose config" from fixed name lists and records
// every invocation, so discovery is tested without a Docker installation.
type composeStub struct {
	calls [][]string
}

// stubCompose makes r answer the profile and service listings from the given
// lists. The selector of the recorded invocation decides which list is served.
func stubCompose(t *testing.T, r *Runner, profiles []string, services []string) *composeStub {
	t.Helper()
	helperBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stub := &composeStub{}
	r.commandContext = func(ctx context.Context, binary string, args ...string) *exec.Cmd {
		// Only the listing is served from the fixtures. Every other invocation
		// is built for real, so the tests keep asserting the whole argv.
		if len(args) < 2 || args[len(args)-2] != "config" {
			// #nosec G204 -- the runner binary and argv of the test fixtures.
			return exec.CommandContext(ctx, binary, args...)
		}
		stub.calls = append(stub.calls, append([]string(nil), args...))
		names := services
		if args[len(args)-1] == "--profiles" {
			names = profiles
		}
		// #nosec G204 -- fixed Go test binary and helper selector.
		cmd := exec.CommandContext(ctx, helperBinary, "-test.run=^TestDockerListHelper$")
		cmd.Env = append(
			os.Environ(),
			"JMW_DOCKER_HELPER=list",
			"JMW_DOCKER_LINES="+strings.Join(names, "\n"),
		)
		return cmd
	}
	return stub
}

func TestDockerListHelper(_ *testing.T) {
	if os.Getenv("JMW_DOCKER_HELPER") != "list" {
		return
	}
	output := os.Getenv("JMW_DOCKER_LINES")
	if output != "" {
		output += "\n"
	}
	if _, err := os.Stdout.WriteString(output); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestDockerVersionHelper(_ *testing.T) {
	if os.Getenv("JMW_DOCKER_HELPER") != "version" {
		return
	}
	if _, err := os.Stdout.WriteString("Docker version 42.0.0, build test\n"); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestDetectRecognizesDockerFiles(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		detected, err := newTestRunner().Detect(dir)
		if err != nil {
			t.Fatalf("Detect(%s): %v", name, err)
		}
		if !detected {
			t.Fatalf("Detect(%s) = false, want true", name)
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDetectIgnoresDirectoryWithoutDockerFiles(t *testing.T) {
	detected, err := newTestRunner().Detect(t.TempDir())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if detected {
		t.Fatal("Detect accepted a directory without Docker files")
	}
}

// TestMissingDockerBinaryIsReportedNotHidden keeps a Docker-only project visible
// in discovery: Detect still accepts it and ListTasks explains the missing
// binary as an unavailable tool, which the workspace reports as a warning
// instead of a broken project.
func TestMissingDockerBinaryIsReportedNotHidden(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := New("")
	r.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }

	detected, err := r.Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if !detected {
		t.Fatal("Detect hid a Docker project instead of reporting the missing binary")
	}

	_, err = r.ListTasks(context.Background(), dir)
	if err == nil {
		t.Fatal("ListTasks accepted a project without the Docker binary")
	}
	if !strings.Contains(err.Error(), "find the docker binary") {
		t.Fatalf("ListTasks error = %v, want the missing Docker binary", err)
	}
	if !errors.Is(err, runner.ErrToolUnavailable) {
		t.Fatalf("ListTasks error = %v, want runner.ErrToolUnavailable", err)
	}
	warning, failure := runner.SplitIssues(err)
	if warning == nil || failure != nil {
		t.Fatalf("SplitIssues = (%v, %v), want warning only", warning, failure)
	}
}

func TestDetectRejectsSymlinkedDockerfile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "source"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("source", filepath.Join(dir, dockerfileName)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	detected, err := newTestRunner().Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if detected {
		t.Fatal("Detect accepted a symlinked Dockerfile")
	}
}

func TestListTasksIncludesDockerfileBuild(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, dockerfileName),
		[]byte("FROM scratch\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	tasks, err := newTestRunner().ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	wantTask := runner.Task{
		ID: dockerBuildTaskID, Runner: runnerName, Name: "build",
		Description: "Build the project Dockerfile as " + imageReference(dir) + ".",
		Meta:        map[string]any{"image": imageReference(dir), "kind": buildTaskKind},
	}
	if got, want := tasks, []runner.Task{wantTask}; !reflect.DeepEqual(
		got,
		want,
	) {
		t.Fatalf("ListTasks = %#v, want %#v", got, want)
	}
}

func TestListTasksIncludesComposeServicesFromDefaultFiles(t *testing.T) {
	dir := t.TempDir()
	for name, contents := range map[string]string{
		dockerfileName:         "FROM scratch\n",
		"compose.yaml":         "services: {}\n",
		"compose.override.yml": "services: {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	r := newTestRunner()
	stub := stubCompose(t, r, []string{"debug"}, []string{"worker", "api"})

	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	wantIDs := []string{
		"docker:build",
		"docker:compose:down",
		"docker:compose:up",
		"docker:compose:up:api",
		"docker:compose:up:worker",
	}
	if got := taskIDs(tasks); !reflect.DeepEqual(got, wantIDs) {
		t.Fatalf("ListTasks IDs = %#v, want %#v", got, wantIDs)
	}

	files := []string{
		"compose",
		"--file",
		filepath.Join(dir, "compose.yaml"),
		"--file",
		filepath.Join(dir, "compose.override.yml"),
	}
	wantCalls := [][]string{
		append(append([]string(nil), files...), "config", "--profiles"),
		append(append([]string(nil), files...), "--profile", "debug", "config", "--services"),
	}
	if !reflect.DeepEqual(stub.calls, wantCalls) {
		t.Fatalf("Docker calls = %#v, want %#v", stub.calls, wantCalls)
	}
}

// TestListTasksKeepsBuildTaskWhenComposeFails covers the project whose Compose
// manifest cannot be listed: the Dockerfile build stays runnable, and it is
// often the task that repairs the manifest.
func TestListTasksKeepsBuildTaskWhenComposeFails(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	r.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// #nosec G204 -- fixed missing-binary path used to exercise the error path.
		return exec.CommandContext(ctx, filepath.Join(dir, "absent-docker"))
	}

	tasks, err := r.ListTasks(context.Background(), dir)
	if err == nil {
		t.Fatal("ListTasks hid a failing Docker Compose listing")
	}
	if got, want := taskIDs(tasks), []string{dockerBuildTaskID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ListTasks IDs = %#v, want %#v", got, want)
	}
}

func TestListTasksReportsUnavailableDockerBinary(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	r.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// #nosec G204 -- fixed missing-binary path used to exercise the error path.
		return exec.CommandContext(ctx, filepath.Join(dir, "absent-docker"))
	}

	_, err := r.ListTasks(context.Background(), dir)
	if err == nil {
		t.Fatal("ListTasks accepted a missing Docker binary")
	}
	if !strings.Contains(err.Error(), "start Docker Compose profile listing") {
		t.Fatalf("ListTasks error = %v, want a profile listing failure", err)
	}
}

func TestRunnerVersionReportsDockerVersion(t *testing.T) {
	helperBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	r.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// #nosec G204 -- fixed Go test binary and helper selector.
		cmd := exec.CommandContext(ctx, helperBinary, "-test.run=^TestDockerVersionHelper$")
		cmd.Env = append(os.Environ(), "JMW_DOCKER_HELPER=version")
		return cmd
	}

	version, err := r.RunnerVersion(context.Background())
	if err != nil {
		t.Fatalf("RunnerVersion: %v", err)
	}
	if version != "Docker version 42.0.0, build test" {
		t.Fatalf("RunnerVersion = %q", version)
	}
}

func TestComposeTasksNameServices(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	stubCompose(t, r, nil, []string{"worker", "api"})
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := taskIDs(tasks), []string{
		"docker:compose:down",
		"docker:compose:up",
		"docker:compose:up:api",
		"docker:compose:up:worker",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("compose task IDs = %#v, want %#v", got, want)
	}
	if tasks[2].Name != "compose up api" || tasks[3].Name != "compose up worker" {
		t.Fatalf("service task names = %q, %q", tasks[2].Name, tasks[3].Name)
	}
}

func TestParseNamesRejectsInvalidName(t *testing.T) {
	for _, name := range []string{"invalid:name", "-api"} {
		if _, err := parseNames("api\n"+name+"\n", serviceKind); err == nil {
			t.Fatalf("parseNames accepted invalid name %q", name)
		}
	}
}

func TestParseNamesSortsAndDeduplicates(t *testing.T) {
	names, err := parseNames("worker\napi\nworker\n", serviceKind)
	if err != nil {
		t.Fatalf("parseNames: %v", err)
	}
	if got, want := names, []string{"api", "worker"}; !reflect.DeepEqual(
		got,
		want,
	) {
		t.Fatalf("parseNames = %#v, want %#v", got, want)
	}
}

func TestImageReferenceNormalizesProjectDirectory(t *testing.T) {
	for projectDir, wantName := range map[string]string{
		filepath.Join("workspace", "My Project"): "my-project",
		filepath.Join("workspace", "api_v2"):     "api-v2",
		filepath.Join("workspace", "--"):         "project",
	} {
		got := imageReference(projectDir)
		wantPrefix := "jmw/" + wantName + "-"
		if !strings.HasPrefix(got, wantPrefix) || !strings.HasSuffix(got, ":latest") {
			t.Fatalf("imageReference(%q) = %q, want %q…:latest", projectDir, got, wantPrefix)
		}
		if digest := strings.TrimSuffix(strings.TrimPrefix(got, wantPrefix), ":latest"); len(
			digest,
		) != 2*digestBytes {
			t.Fatalf("imageReference(%q) digest = %q", projectDir, digest)
		}
	}
}

// TestImageReferenceSeparatesSameNamedProjects covers two workspace projects
// whose directories share a name: a build of one must not replace the image of
// the other.
func TestImageReferenceSeparatesSameNamedProjects(t *testing.T) {
	first := imageReference(filepath.Join("workspace", "frontend", "api"))
	second := imageReference(filepath.Join("workspace", "backend", "api"))
	if first == second {
		t.Fatalf("same-named projects share the image reference %q", first)
	}
	if repeated := imageReference(filepath.Join("workspace", "frontend", "api")); repeated != first {
		t.Fatalf("imageReference is unstable: %q, then %q", first, repeated)
	}
}

func TestBuildCommandCreatesDockerCommands(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yml", "compose.override.yml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	composeFiles := []string{
		"compose",
		"--file",
		filepath.Join(dir, "compose.yml"),
		"--file",
		filepath.Join(dir, "compose.override.yml"),
	}
	r := newTestRunner()
	stubCompose(t, r, []string{"debug", "seed"}, []string{"api"})
	tests := []struct {
		name string
		task runner.Task
		want []string
	}{
		{
			name: "build",
			task: listedDockerTask(t, r, dir, dockerBuildTaskID),
			want: []string{
				"docker",
				"build",
				"--file",
				filepath.Join(dir, dockerfileName),
				"--tag",
				imageReference(dir),
				".",
			},
		},
		{
			name: "compose up",
			task: listedDockerTask(t, r, dir, composeUpTaskID),
			want: append(append([]string{"docker"}, composeFiles...), "up", "--detach"),
		},
		{
			name: "compose down",
			task: listedDockerTask(t, r, dir, composeDownTaskID),
			want: append(
				append([]string{"docker"}, composeFiles...),
				"--profile", "debug", "--profile", "seed", "down",
			),
		},
		{
			name: "compose service",
			task: listedDockerTask(t, r, dir, composeServiceID+"api"),
			want: append(append([]string{"docker"}, composeFiles...), "up", "--detach", "api"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd, err := r.BuildCommand(context.Background(), dir, test.task, nil)
			if err != nil {
				t.Fatalf("BuildCommand: %v", err)
			}
			if got := cmd.Args; !reflect.DeepEqual(got, test.want) {
				t.Fatalf("command args = %#v, want %#v", got, test.want)
			}
			if cmd.Dir != dir {
				t.Fatalf("command dir = %q, want %q", cmd.Dir, dir)
			}
		})
	}
}

func TestBuildCommandKeepsDefaultProfilesOnComposeUp(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	stubCompose(t, r, []string{"debug"}, []string{"api"})
	task := listedDockerTask(t, r, dir, composeUpTaskID)
	cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if argv := strings.Join(cmd.Args, " "); strings.Contains(argv, "--profile") {
		t.Fatalf("compose up enabled every profile: %q", argv)
	}
}

// TestBuildCommandNamesNoProfileWithoutOne keeps the invocation of a project
// without profiles identical to a plain "docker compose down".
func TestBuildCommandNamesNoProfileWithoutOne(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	stubCompose(t, r, nil, []string{"api"})
	task := listedDockerTask(t, r, dir, composeDownTaskID)
	cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	want := []string{"docker", "compose", "--file", filepath.Join(dir, "compose.yaml"), "down"}
	if !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("command args = %#v, want %#v", cmd.Args, want)
	}
}

func TestBuildCommandReportsMissingProjectFiles(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	stubCompose(t, r, nil, nil)
	build := listedDockerTask(t, r, dir, dockerBuildTaskID)
	up := listedDockerTask(t, r, dir, composeUpTaskID)
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, expectations := range map[string]struct {
		task    runner.Task
		message string
	}{
		"build":   {task: build, message: dockerfileName},
		"compose": {task: up, message: "Docker Compose file"},
	} {
		_, err := newTestRunner().BuildCommand(
			context.Background(),
			dir,
			expectations.task,
			nil,
		)
		if err == nil {
			t.Fatalf("BuildCommand(%s) accepted a project without its files", name)
		}
		if !strings.Contains(err.Error(), expectations.message) ||
			!strings.Contains(err.Error(), strconv.Quote(dir)) {
			t.Fatalf("BuildCommand(%s) error = %v, want the missing file and project", name, err)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("BuildCommand(%s) error = %v, want os.ErrNotExist", name, err)
		}
	}
}

// TestFindComposeFilesKeepsOverrideFamily covers a project that carries the
// override of the other naming family: Compose would not combine those two, so
// neither may jmw.
func TestFindComposeFilesKeepsOverrideFamily(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"compose.yaml", "docker-compose.override.yml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("services: {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	composeFiles, err := findComposeFiles(dir)
	if err != nil {
		t.Fatalf("findComposeFiles: %v", err)
	}
	if want := []string{filepath.Join(dir, "compose.yaml")}; !reflect.DeepEqual(composeFiles, want) {
		t.Fatalf("findComposeFiles = %#v, want %#v", composeFiles, want)
	}

	if writeErr := os.WriteFile(
		filepath.Join(dir, "compose.override.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); writeErr != nil {
		t.Fatal(writeErr)
	}
	composeFiles, err = findComposeFiles(dir)
	if err != nil {
		t.Fatalf("findComposeFiles: %v", err)
	}
	want := []string{
		filepath.Join(dir, "compose.yaml"),
		filepath.Join(dir, "compose.override.yaml"),
	}
	if !reflect.DeepEqual(composeFiles, want) {
		t.Fatalf("findComposeFiles = %#v, want %#v", composeFiles, want)
	}
}

// TestBuildCommandPlacesArgumentsBeforePositionals pins the argument position:
// after the positional build context or service name a bare word would become
// another build context or another started service.
func TestBuildCommandPlacesArgumentsBeforePositionals(t *testing.T) {
	dir := dockerProject(t)
	composeFile := filepath.Join(dir, "compose.yaml")
	r := resolvedDockerRunner(t, runner.ModeAll)
	stubCompose(t, r, nil, []string{"api"})
	tests := []struct {
		name string
		task runner.Task
		args []string
		want []string
	}{
		{
			name: "build",
			task: listedDockerTask(t, r, dir, dockerBuildTaskID),
			args: []string{"--build-arg", "MODE=test"},
			want: []string{
				"docker", "build",
				"--file", filepath.Join(dir, dockerfileName),
				"--tag", imageReference(dir),
				"--build-arg", "MODE=test",
				".",
			},
		},
		{
			name: "compose service",
			task: listedDockerTask(t, r, dir, composeServiceID+"api"),
			args: []string{"--build"},
			want: []string{
				"docker", "compose", "--file", composeFile,
				"up", "--detach", "--build", "api",
			},
		},
		{
			name: "compose down",
			task: listedDockerTask(t, r, dir, composeDownTaskID),
			args: []string{"--volumes"},
			want: []string{
				"docker", "compose", "--file", composeFile,
				"down", "--volumes",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cmd, err := r.BuildCommand(context.Background(), dir, test.task, test.args)
			if err != nil {
				t.Fatalf("BuildCommand: %v", err)
			}
			if got := cmd.Args; !reflect.DeepEqual(got, test.want) {
				t.Fatalf("command args = %#v, want %#v", got, test.want)
			}
		})
	}
}

// TestListTasksReusesListingUntilComposeFilesChange keeps discovery from paying
// for a "compose config" process per project on every workspace scan. The
// fingerprint follows the file contents, so rewriting a file unchanged keeps the
// cached listing while a real edit drops it.
func TestListTasksReusesListingUntilComposeFilesChange(t *testing.T) {
	dir := t.TempDir()
	composeFile := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := newTestRunner()
	stub := stubCompose(t, r, nil, []string{"api"})

	for range 2 {
		if _, err := r.ListTasks(context.Background(), dir); err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
	}
	if len(stub.calls) != 2 {
		t.Fatalf("Docker calls = %d, want the 2 calls of one reused listing", len(stub.calls))
	}

	if err := os.WriteFile(composeFile, []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ListTasks(context.Background(), dir); err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(stub.calls) != 2 {
		t.Fatalf("Docker calls = %d, want no listing after an unchanged rewrite", len(stub.calls))
	}

	replacement := filepath.Join(dir, "replacement.yaml")
	if err := os.WriteFile(replacement, []byte("services: {api: {}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, composeFile); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ListTasks(context.Background(), dir); err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(stub.calls) != 4 {
		t.Fatalf("Docker calls = %d, want a fresh listing after the edit", len(stub.calls))
	}
}

func TestComposeEnvironmentInput(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	stub := stubCompose(t, r, nil, []string{"api"})
	env := filepath.Join(dir, envFileName)
	for _, contents := range []string{"LABEL=first", "LABEL=second"} {
		if err := os.WriteFile(env, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := r.ListTasks(t.Context(), dir); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(stub.calls) != 4 {
		t.Fatalf("Compose calls = %d, want one listing for each .env value", len(stub.calls))
	}
	if err := os.Remove(env); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(env, 0o700); err != nil {
		t.Fatal(err)
	}
	tasks, err := r.ListTasks(t.Context(), dir)
	if err == nil || !strings.Contains(err.Error(), envFileName) ||
		!slices.Equal(taskIDs(tasks), []string{dockerBuildTaskID}) || len(stub.calls) != 4 {
		t.Fatalf("directory .env: tasks=%v, error=%v, calls=%d", taskIDs(tasks), err, len(stub.calls))
	}
}

func TestComposeEnvironmentLinks(t *testing.T) {
	dir := dockerProject(t)
	link := filepath.Join(dir, envFileName)
	shared := filepath.Join(dir, "shared.env")
	if err := os.WriteFile(shared, []byte("LABEL=shared\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.env")
	if err := os.WriteFile(outside, []byte("LABEL=other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"shared.env", shared, outside} {
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		r := newTestRunner()
		stub := stubCompose(t, r, nil, []string{"api"})
		tasks, err := r.ListTasks(t.Context(), dir)
		if target == outside {
			if err == nil || !strings.Contains(err.Error(), envFileName) || len(stub.calls) != 0 {
				t.Fatalf("external .env: error=%v, calls=%d", err, len(stub.calls))
			}
		} else if err != nil || !slices.Contains(taskIDs(tasks), composeServiceID+"api") {
			t.Fatalf("internal .env: tasks=%v, error=%v", taskIDs(tasks), err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLargeComposeInputRemainsAvailable(t *testing.T) {
	dir := dockerProject(t)
	manifest := filepath.Join(dir, "compose.yaml")
	comment := "#" + strings.Repeat("x", maxFingerprintFileBytes) + "\nservices: {}\n"
	if err := os.WriteFile(manifest, []byte(comment), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	stub := stubCompose(t, r, nil, []string{"api"})
	for range 2 {
		tasks, err := r.ListTasks(t.Context(), dir)
		if err != nil || !slices.Contains(taskIDs(tasks), composeServiceID+"api") {
			t.Fatalf("large manifest: tasks=%v, error=%v", taskIDs(tasks), err)
		}
	}
	if len(stub.calls) != 4 {
		t.Fatalf("Compose calls = %d, want a listing per request", len(stub.calls))
	}
}

// TestListTasksReusesFailedListing keeps a project whose manifest cannot be
// listed from spawning a failing Docker process on every workspace scan.
func TestListTasksReusesFailedListing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	calls := 0
	r.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		calls++
		// #nosec G204 -- fixed missing-binary path used to exercise the error path.
		return exec.CommandContext(ctx, filepath.Join(dir, "absent-docker"))
	}

	for range 2 {
		if _, err := r.ListTasks(context.Background(), dir); err == nil {
			t.Fatal("ListTasks hid a failing Docker Compose listing")
		}
	}
	if calls != 1 {
		t.Fatalf("Docker calls = %d, want 1 reused failure", calls)
	}
}

// TestListTasksDoesNotCacheCancelledListing keeps a scan that was cut short
// from poisoning the cache. The cancellation says nothing about the manifest,
// so caching it would keep reporting a broken project until a Compose file
// happens to change.
func TestListTasksDoesNotCacheCancelledListing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("services: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	stubCompose(t, r, nil, []string{"api"})

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.ListTasks(cancelled, dir); err == nil {
		t.Fatal("ListTasks hid the cancelled Docker Compose listing")
	}

	// A cached cancellation would answer this call with the same failure and no
	// service task, on files that never changed.
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks after cancellation: %v", err)
	}
	if !slices.Contains(taskIDs(tasks), composeServiceID+"api") {
		t.Fatalf("tasks = %#v, want the listing repeated after the cancellation", taskIDs(tasks))
	}
}

// TestListTasksReportsMissingComposePlugin covers a host that has the Docker
// binary but not the Compose v2 plugin: the Dockerfile build stays runnable and
// the gap is a warning about the host, not a broken project.
func TestListTasksReportsMissingComposePlugin(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	helperBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// #nosec G204 -- fixed Go test binary and helper selector.
		cmd := exec.CommandContext(ctx, helperBinary, "-test.run=^TestDockerMissingPluginHelper$")
		cmd.Env = append(os.Environ(), "JMW_DOCKER_HELPER=missing-plugin")
		return cmd
	}

	tasks, err := r.ListTasks(context.Background(), dir)
	if !errors.Is(err, runner.ErrToolUnavailable) {
		t.Fatalf("ListTasks error = %v, want ErrToolUnavailable", err)
	}
	if want := []string{dockerBuildTaskID}; !reflect.DeepEqual(taskIDs(tasks), want) {
		t.Fatalf("tasks = %#v, want %#v", taskIDs(tasks), want)
	}
}

func TestDockerMissingPluginHelper(_ *testing.T) {
	if os.Getenv("JMW_DOCKER_HELPER") != "missing-plugin" {
		return
	}
	if _, err := os.Stderr.WriteString("docker: 'compose' is not a docker command.\n"); err != nil {
		os.Exit(1)
	}
	os.Exit(1)
}

// TestListTasksDoesNotCacheIncludedManifests covers "include": it pulls in files
// this package cannot enumerate, so their edits would not invalidate a cached
// listing and the listing must be repeated instead.
func TestListTasksDoesNotCacheIncludedManifests(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, "compose.yaml"),
		[]byte("include:\n  - other/compose.yaml\nservices: {}\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	r := newTestRunner()
	stub := stubCompose(t, r, nil, []string{"api"})

	for range 2 {
		if _, err := r.ListTasks(context.Background(), dir); err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
	}
	if len(stub.calls) != 4 {
		t.Fatalf("Docker calls = %d, want a fresh listing per scan", len(stub.calls))
	}
}

func taskIDs(tasks []runner.Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

func listedDockerTask(t *testing.T, r *Runner, dir string, id string) runner.Task {
	t.Helper()
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %q was not listed: %v", id, taskIDs(tasks))
	return runner.Task{}
}

func dockerProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{dockerfileName, "compose.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestComposeCacheCancelledWaiter(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	stub := stubCompose(t, r, nil, []string{"api"})
	cache := r.caches.Entry(dir)
	if err := cache.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer cache.Unlock()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("compose step cancelled")
	done := make(chan error, 1)
	go func() {
		_, err := r.discoverCompose(ctx, dir, []string{"compose.yaml"})
		done <- err
	}()
	cancel(cause)
	select {
	case err := <-done:
		if !errors.Is(err, cause) || !strings.Contains(err.Error(), "wait for compose discovery") ||
			!strings.Contains(err.Error(), strconv.Quote(dir)) {
			t.Fatalf("compose cache wait = %v, want wait naming directory and cause", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancelled compose discovery waited for held cache entry")
	}
	if len(stub.calls) != 0 || cache.Valid {
		t.Fatalf(
			"cancelled wait ran listing or cached a result: calls=%v, valid=%v",
			stub.calls,
			cache.Valid,
		)
	}
}

func TestComposeFingerprintDeadline(t *testing.T) {
	dir := dockerProject(t)
	synctest.Test(t, func(t *testing.T) {
		r := newTestRunner()
		stub := stubCompose(t, r, nil, []string{"api"})
		entered, release := make(chan struct{}), make(chan struct{})
		holder := make(chan error, 1)
		go func() {
			_, err := r.fingerprint.Do(t.Context(), func() (string, error) {
				close(entered)
				<-release
				return "", nil
			})
			holder <- err
		}()
		<-entered
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		tasks, err := r.ListTasks(ctx, dir)
		close(release)
		if holderErr := <-holder; holderErr != nil {
			t.Fatal(holderErr)
		}
		if !errors.Is(err, context.DeadlineExceeded) || len(stub.calls) != 0 ||
			!slices.Equal(taskIDs(tasks), []string{dockerBuildTaskID}) {
			t.Fatalf("Compose deadline: tasks=%v, error=%v, calls=%d",
				taskIDs(tasks), err, len(stub.calls))
		}
		if _, err := r.ListTasks(t.Context(), dir); err != nil {
			t.Fatalf("discovery after the probe finished: %v", err)
		}
	})
}

func TestComposeCacheRejectsCancelledHit(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	stub := stubCompose(t, r, nil, []string{"api"})
	files := []string{"compose.yaml"}
	if _, err := r.discoverCompose(t.Context(), dir, files); err != nil {
		t.Fatal(err)
	}
	calls := len(stub.calls)
	cause := errors.New("compose step expired")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(cause)
	for range 128 {
		if _, err := r.discoverCompose(ctx, dir, files); !errors.Is(err, cause) {
			t.Fatalf("cancelled compose cache hit = %v, want %v", err, cause)
		}
	}
	if len(stub.calls) != calls {
		t.Fatal("cancelled compose cache hit ran listing")
	}
}

func TestDockerTaskTable(t *testing.T) {
	if err := taskTable().Validate(); err != nil {
		t.Fatalf("table validation: %v", err)
	}
	if err := validateTaskSpecs(taskTable()); err != nil {
		t.Fatalf("Docker validation: %v", err)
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
	const summary = "Builds images from Dockerfiles and starts or stops Docker Compose services."
	if request.Name != "docker" || !request.Reviewed || request.Default != runner.ModeSafe ||
		request.Title != "Docker" ||
		request.Summary != summary {
		t.Fatalf("Docker permission request = %#v", request)
	}
	want := []runner.PermissionChoice{
		{
			Mode:  runner.ModeSafe,
			Label: "Reduced access (safe default)",
			Description: "Allow only the project's fixed docker build, compose up of the " +
				"default services or of one service, and compose down. " +
				"These fixed tasks reject all caller arguments.",
			Warning: "Runner modes reduce exposed commands; they are not a sandbox. " +
				"Docker daemon access is root-equivalent on most hosts, and the project's " +
				"Dockerfile and Compose files decide what runs: they can start privileged " +
				"containers, mount host paths, use the host network, read env files and " +
				"include Compose files from outside the project, and build or pull images. " +
				"Compose also takes COMPOSE_* settings from the server's environment and " +
				"the project's .env file, which can change the Compose project name, " +
				"enable profiles and make compose up remove orphan containers; " +
				"COMPOSE_REMOVE_ORPHANS in the server's environment also makes compose " +
				"down remove one-off compose run and orphan containers. " +
				"compose down stops and removes the containers of the services the Compose " +
				"files declare, including ones started by hand, with their writable layers, " +
				"and the networks the project declares unless a remaining container still " +
				"uses them; without that setting it keeps one-off compose run and orphan " +
				"containers, and it keeps volumes, images and external networks.",
		},
		{
			Mode:  runner.ModeAll,
			Label: "All options",
			Description: "Pass caller arguments to the same tasks as docker build and " +
				"docker compose options.",
			Warning: "Includes every safe-mode risk; caller options can also choose another " +
				"Dockerfile, build context or builder (which can run the build on another " +
				"Docker context's daemon), write build output to host paths, " +
				"pass host secrets and the SSH agent, allow the host network or insecure " +
				"builds, overwrite or push image tags, start extra services, rebuild, " +
				"recreate or scale them, remove orphan containers, and delete volumes and " +
				"images with compose down.",
		},
		{
			Mode:        runner.ModeDisabled,
			Label:       "Disabled",
			Description: "Do not expose the Docker runner or any Docker tasks.",
		},
	}
	if !reflect.DeepEqual(request.Choices, want) {
		t.Fatalf("Docker permission choices = %#v, want %#v", request.Choices, want)
	}
}

func TestDockerCanonicalTaskUsesArgumentPolicy(t *testing.T) {
	table := taskTable()
	spec := &table.Tasks[0]
	spec.Access[runner.ModeAll] = runner.ArgumentsRejected
	spec.Command.argv = slices.DeleteFunc(spec.Command.argv, func(word string) bool {
		return word == "<args>"
	})
	if err := validateTaskSpecs(table); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		task := canonicalTask(*spec, mode, "test-image", "")
		want := "Build the project Dockerfile as test-image."
		if task.ID != dockerBuildTaskID || task.Description != want {
			t.Fatalf("%s task = %q: %q, want %q", mode, task.ID, task.Description, want)
		}
	}
}

func TestDockerTaskTableRejectsInvalidTemplates(t *testing.T) {
	for _, test := range []struct {
		name   string
		row    string
		change func(*taskSpec)
		want   string
	}{
		{
			name: "unknown placeholder",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = append(spec.Command.argv, "<unknown>")
			},
			want: "unknown placeholder",
		},
		{
			name: "missing arguments",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = slices.DeleteFunc(spec.Command.argv, func(word string) bool {
					return word == "<args>"
				})
			},
			want: "invalid <args> count 0",
		},
		{
			name: "duplicate arguments",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = append(spec.Command.argv, "<args>")
			},
			want: "invalid <args> count 2",
		},
		{
			name: "arguments without forwarding",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.Access[runner.ModeAll] = runner.ArgumentsRejected
			},
			want: "invalid <args> count 1",
		},
		{
			name: "service in build",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = append(spec.Command.argv, "<service>")
			},
			want: "unexpected <service>",
		},
		{
			name: "missing service",
			row:  composeServiceRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = slices.DeleteFunc(spec.Command.argv, func(word string) bool {
					return word == "<service>"
				})
			},
			want: "invalid <service> count 0",
		},
		{
			name: "profiles in up",
			row:  composeUpRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = append(spec.Command.argv, "<profiles>")
			},
			want: "unexpected <profiles>",
		},
		{
			name: "dockerfile in compose",
			row:  composeUpRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = append(spec.Command.argv, "<dockerfile>")
			},
			want: "unexpected <dockerfile>",
		},
		{
			name: "missing compose files in down",
			row:  composeDownRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = slices.DeleteFunc(spec.Command.argv, func(word string) bool {
					return word == "<compose-files>"
				})
			},
			want: "invalid <compose-files> count 0",
		},
		{
			name: "duplicate image",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.Command.argv = append(spec.Command.argv, "<image>")
			},
			want: "invalid <image> count 2",
		},
		{
			name: "unknown row",
			row:  buildRow,
			change: func(spec *taskSpec) {
				spec.ID = "unknown"
			},
			want: "no placeholder contract",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			table := taskTable()
			index := slices.IndexFunc(table.Tasks, func(spec taskSpec) bool {
				return spec.ID == test.row
			})
			if index < 0 {
				t.Fatalf("missing test row %q", test.row)
			}
			spec := &table.Tasks[index]
			test.change(spec)
			err := validateTaskSpecs(table)
			if err == nil || !strings.Contains(err.Error(), test.want) ||
				!strings.Contains(err.Error(), strconv.Quote(spec.ID)) {
				t.Fatalf("validation = %v, want row %q and %q", err, spec.ID, test.want)
			}
			catalog, err := runner.NewCatalog(registration("", table))
			if err != nil {
				t.Fatalf("NewCatalog structural validation: %v", err)
			}
			if _, err := catalog.Resolve(nil); err == nil {
				t.Fatal("Resolve accepted an invalid Docker command table")
			}
		})
	}
}

func TestDockerBuildCommandRejectsUnboundPlaceholders(t *testing.T) {
	for _, test := range []struct {
		row         string
		placeholder string
	}{
		{composeUpRow, "<dockerfile>"},
		{composeUpRow, "<image>"},
		{composeUpRow, "<profiles>"},
		{composeUpRow, "<service>"},
		{buildRow, "<compose-files>"},
		{buildRow, "<profiles>"},
		{buildRow, "<service>"},
		{composeServiceRow, "<profiles>"},
		{composeDownRow, "<service>"},
	} {
		t.Run(test.row+"/"+test.placeholder, func(t *testing.T) {
			dir := dockerProject(t)
			r := newTestRunner()
			stubCompose(t, r, nil, []string{"web"})
			index := slices.IndexFunc(r.table.Tasks, func(spec taskSpec) bool {
				return spec.ID == test.row
			})
			if index < 0 {
				t.Fatalf("missing test row %q", test.row)
			}
			spec := &r.table.Tasks[index]
			spec.Command.argv = append(spec.Command.argv, test.placeholder)
			service := ""
			if test.row == composeServiceRow {
				service = "web"
			}
			task := canonicalTask(*spec, runner.ModeSafe, imageReference(dir), service)
			cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
			if cmd != nil {
				t.Fatalf(
					"BuildCommand accepted unbound placeholder %q in row %q",
					test.placeholder,
					test.row,
				)
			}
			want := fmt.Sprintf(
				"docker task %q has unknown placeholder %q",
				test.row,
				test.placeholder,
			)
			if err == nil || err.Error() != want {
				t.Fatalf("error = %v, want %q", err, want)
			}
		})
	}
}

func TestDockerModeCommandMatrix(t *testing.T) {
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			dir := dockerProject(t)
			r := resolvedDockerRunner(t, mode)
			stubCompose(t, r, []string{"debug", "seed"}, []string{"web"})
			compose := []string{"docker", "compose", "--file", filepath.Join(dir, "compose.yaml")}
			for _, test := range []struct {
				id      string
				before  []string
				after   []string
				options []string
			}{
				{
					id: dockerBuildTaskID,
					before: []string{
						"docker", "build", "--file", filepath.Join(dir, dockerfileName),
						"--tag", imageReference(dir),
					},
					after: []string{"."}, options: []string{"--file", "-f"},
				},
				{
					id: composeUpTaskID, before: append(slices.Clone(compose), "up", "--detach"),
					options: []string{"--build"},
				},
				{
					id:     composeServiceID + "web",
					before: append(slices.Clone(compose), "up", "--detach"),
					after:  []string{"web"}, options: []string{"--build"},
				},
				{
					id: composeDownTaskID,
					before: append(
						slices.Clone(compose), "--profile", "debug", "--profile", "seed", "down",
					),
					options: []string{"--volumes"},
				},
			} {
				t.Run(test.id, func(t *testing.T) {
					task := listedDockerTask(t, r, dir, test.id)
					arguments := [][]string{nil, {"extra"}}
					for _, option := range test.options {
						arguments = append(arguments, []string{option})
					}
					for _, args := range arguments {
						t.Run(strings.Join(args, " "), func(t *testing.T) {
							validation := r.ValidateTaskInput(task, args)
							cmd, err := r.BuildCommand(context.Background(), dir, task, args)
							if mode == runner.ModeSafe && len(args) != 0 {
								for _, rejection := range []error{validation, err} {
									if rejection == nil || !strings.Contains(rejection.Error(), "does not accept arguments") {
										t.Fatalf("safe arguments accepted: validation=%v, command=%v", validation, err)
									}
								}
								if cmd != nil {
									t.Fatal("safe arguments produced a command")
								}
								return
							}
							if validation != nil || err != nil {
								t.Fatalf("validation=%v, BuildCommand=%v", validation, err)
							}
							want := append(slices.Clone(test.before), args...)
							want = append(want, test.after...)
							if !slices.Equal(cmd.Args, want) || cmd.Dir != dir {
								t.Fatalf("command = %v in %q, want %v in %q", cmd.Args, cmd.Dir, want, dir)
							}
						})
					}
				})
			}
		})
	}
}

func TestDockerCatalogRunnersOwnTaskTables(t *testing.T) {
	catalog, err := runner.NewCatalog(Registration("docker"))
	if err != nil {
		t.Fatal(err)
	}
	var runners [2]*Runner
	for index := range runners {
		registry, err := catalog.Resolve([]runner.Selection{{Name: runnerName, Mode: runner.ModeSafe}})
		if err != nil {
			t.Fatal(err)
		}
		registered, found := registry.Get(runnerName)
		r, ok := registered.(*Runner)
		if !found || !ok {
			t.Fatalf("Docker runner = %#v", registered)
		}
		runners[index] = r
	}
	first, second := runners[0], runners[1]
	first.table.Tasks[0].Name = "changed"
	first.table.Tasks[0].Access[runner.ModeSafe] = runner.ArgumentsForwarded
	first.table.Tasks[0].Command.argv[0] = "changed"
	if got := second.table.Tasks[0].Name; got != "build" {
		t.Errorf("second runner task name = %q, want build", got)
	}
	if got := second.table.Tasks[0].Access[runner.ModeSafe]; got != runner.ArgumentsRejected {
		t.Errorf("second runner safe access = %q, want %q", got, runner.ArgumentsRejected)
	}
	if got := second.table.Tasks[0].Command.argv[0]; got != "build" {
		t.Errorf("second runner argv[0] = %q, want build", got)
	}
}

func TestDockerRegistrationModes(t *testing.T) {
	if New("").mode != runner.ModeSafe {
		t.Fatal("New must use safe mode")
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll, runner.ModeDisabled} {
		t.Run(string(mode), func(t *testing.T) {
			registry, err := runnertest.ResolveRegistry(
				[]runner.Selection{{Name: runnerName, Mode: mode}}, Registration(""),
			)
			if err != nil {
				t.Fatal(err)
			}
			registered, found := registry.Get(runnerName)
			if mode == runner.ModeDisabled {
				if found {
					t.Fatal("disabled registry contains Docker")
				}
				return
			}
			r, ok := registered.(*Runner)
			if !found || !ok {
				t.Fatalf("Docker runner = %#v", registered)
			}
			dir := dockerProject(t)
			r.lookPath = testLookPath
			stubCompose(t, r, nil, []string{"web"})
			tasks, err := r.ListTasks(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			const upArguments = "Arguments are passed to \"compose up\" as options; " +
				"a bare word is taken by Compose as another service to start."
			want := map[string][2]string{
				dockerBuildTaskID: {
					"Build the project Dockerfile as " + imageReference(dir) + ".",
					"Arguments are passed to \"docker build\" as options, before the build context.",
				},
				composeUpTaskID: {
					"Start the default Docker Compose services in detached mode. " +
						"A service behind a profile has its own task.",
					upArguments,
				},
				composeServiceID + "web": {
					"Start Docker Compose service web in detached mode.", upArguments,
				},
				composeDownTaskID: {
					"Stop and remove the Docker Compose services of this project, " +
						"including services behind a profile.",
					"Arguments are passed to \"compose down\" as options.",
				},
			}
			if len(tasks) != len(want) {
				t.Fatalf("listed task IDs = %v", taskIDs(tasks))
			}
			for _, task := range tasks {
				parts, found := want[task.ID]
				if !found {
					t.Fatalf("unexpected task %q", task.ID)
				}
				description := parts[0]
				if mode == runner.ModeAll {
					description += " " + parts[1]
				}
				if task.Description != description {
					t.Errorf("%s description = %q, want %q", task.ID, task.Description, description)
				}
			}
		})
	}
}

func TestDockerRejectsTamperedTasks(t *testing.T) {
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			dir := dockerProject(t)
			r := resolvedDockerRunner(t, mode)
			stubCompose(t, r, nil, []string{"web"})
			for _, test := range []struct {
				name   string
				id     string
				change func(*runner.Task)
				want   string
			}{
				{
					name: "foreign runner", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Runner = "go" },
					want:   "does not belong to the docker runner",
				},
				{
					name: "make build", id: dockerBuildTaskID,
					change: func(task *runner.Task) {
						*task = runner.Task{ID: "make:build", Runner: "make"}
					},
					want: "does not belong to the docker runner",
				},
				{
					name: "publish", id: dockerBuildTaskID,
					change: func(task *runner.Task) {
						*task = runner.Task{ID: "docker:publish", Runner: "docker"}
					},
					want: "has an unsupported Docker command",
				},
				{
					name: "unprefixed ID", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.ID = "build" },
					want:   "does not belong to the docker runner",
				},
				{
					name: "unknown action", id: composeUpTaskID,
					change: func(task *runner.Task) { task.ID = "docker:compose:restart" },
					want:   "has an unsupported Docker command",
				},
				{
					name: "empty service", id: composeServiceID + "web",
					change: func(task *runner.Task) { task.ID = composeServiceID },
					want:   "has an invalid Docker Compose service",
				},
				{
					name: "option service", id: composeServiceID + "web",
					change: func(task *runner.Task) { task.ID = composeServiceID + "-x" },
					want:   "has an invalid Docker Compose service",
				},
				{
					name: "name", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Name = "other" },
					want:   "has invalid Docker metadata",
				},
				{
					name: "description", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Description = "other" },
					want:   "has invalid Docker metadata",
				},
				{
					name: "kind", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Meta["kind"] = "compose" },
					want:   "has invalid Docker metadata",
				},
				{
					name: "service metadata", id: composeServiceID + "web",
					change: func(task *runner.Task) { task.Meta["service"] = "worker" },
					want:   "has invalid Docker metadata",
				},
				{
					name: "missing image", id: dockerBuildTaskID,
					change: func(task *runner.Task) { delete(task.Meta, "image") },
					want:   "has invalid Docker metadata",
				},
				{
					name: "non-string image", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Meta["image"] = 1 },
					want:   "has invalid Docker metadata",
				},
				{
					name: "empty image", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Meta["image"] = "" },
					want:   "has invalid Docker metadata",
				},
				{
					name: "parameters", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Params = []runner.Param{{}} },
					want:   "has invalid Docker metadata",
				},
				{
					name: "private", id: dockerBuildTaskID,
					change: func(task *runner.Task) { task.Private = true },
					want:   "has invalid Docker metadata",
				},
			} {
				t.Run(test.name, func(t *testing.T) {
					task := listedDockerTask(t, r, dir, test.id)
					test.change(&task)
					validation := r.ValidateTaskInput(task, nil)
					cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
					if validation == nil || err == nil || cmd != nil ||
						!strings.Contains(validation.Error(), test.want) ||
						!strings.Contains(err.Error(), test.want) {
						t.Fatalf("tampering: validation=%v, BuildCommand=%v; want %q", validation, err, test.want)
					}
				})
			}
		})
	}
}

func TestDockerRejectsDescriptionFromAnotherMode(t *testing.T) {
	dir := dockerProject(t)
	all := resolvedDockerRunner(t, runner.ModeAll)
	stubCompose(t, all, nil, []string{"web"})
	task := listedDockerTask(t, all, dir, dockerBuildTaskID)
	safe := newTestRunner()
	validation := safe.ValidateTaskInput(task, nil)
	_, err := safe.BuildCommand(context.Background(), dir, task, nil)
	if validation == nil || err == nil ||
		!strings.Contains(validation.Error(), "has invalid Docker metadata") ||
		!strings.Contains(err.Error(), "has invalid Docker metadata") {
		t.Fatalf("all description in safe mode: validation=%v, BuildCommand=%v", validation, err)
	}
}

func TestDockerBuildRejectsAnotherProjectImage(t *testing.T) {
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			dir := dockerProject(t)
			other := dockerProject(t)
			r := resolvedDockerRunner(t, mode)
			stubCompose(t, r, nil, nil)
			task := listedDockerTask(t, r, other, dockerBuildTaskID)
			if err := r.ValidateTaskInput(task, nil); err != nil {
				t.Fatalf("pure validation rejected a canonical task: %v", err)
			}
			cmd, err := r.BuildCommand(context.Background(), dir, task, nil)
			if err == nil || cmd != nil ||
				!strings.Contains(err.Error(), "does not match the image of this project") {
				t.Fatalf("foreign project image accepted: cmd=%v, error=%v", cmd, err)
			}
		})
	}
}

func TestDockerValidationAndComposeUpDoNotDiscover(t *testing.T) {
	dir := dockerProject(t)
	r := newTestRunner()
	stubCompose(t, r, []string{"debug"}, []string{"web"})
	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	r.caches = runner.DirCache[composeLayout]{}
	r.lookPath = func(string) (string, error) {
		t.Fatal("input validation looked up the Docker binary")
		return "", exec.ErrNotFound
	}
	commands := 0
	r.commandContext = func(ctx context.Context, binary string, args ...string) *exec.Cmd {
		commands++
		if slices.Contains(args, "config") {
			t.Fatal("compose up command construction started discovery")
		}
		// #nosec G204 -- constructing the test's Docker command without starting it.
		return exec.CommandContext(ctx, binary, args...)
	}
	for _, task := range tasks {
		if err := r.ValidateTaskInput(task, nil); err != nil {
			t.Fatalf("ValidateTaskInput(%s): %v", task.ID, err)
		}
	}
	if commands != 0 {
		t.Fatal("input validation constructed a process")
	}
	r.lookPath = testLookPath
	for _, task := range tasks {
		if task.ID == composeUpTaskID || task.ID == composeServiceID+"web" {
			if _, err := r.BuildCommand(context.Background(), dir, task, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if commands != 2 {
		t.Fatalf("compose up constructed %d commands, want 2", commands)
	}
}

func TestDockerMissingToolsInAllMode(t *testing.T) {
	dir := dockerProject(t)
	r := resolvedDockerRunner(t, runner.ModeAll)
	r.lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	if _, err := r.ListTasks(context.Background(), dir); !errors.Is(err, runner.ErrToolUnavailable) {
		t.Fatalf("missing Docker error = %v, want ErrToolUnavailable", err)
	}
	r.lookPath = testLookPath
	helperBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		// #nosec G204 -- fixed Go test binary and helper selector.
		cmd := exec.CommandContext(ctx, helperBinary, "-test.run=^TestDockerMissingPluginHelper$")
		cmd.Env = append(os.Environ(), "JMW_DOCKER_HELPER=missing-plugin")
		return cmd
	}
	tasks, err := r.ListTasks(context.Background(), dir)
	warning, failure := runner.SplitIssues(err)
	if !errors.Is(warning, runner.ErrToolUnavailable) || failure != nil ||
		!slices.Equal(taskIDs(tasks), []string{dockerBuildTaskID}) {
		t.Fatalf("missing Compose: tasks=%v, warning=%v, failure=%v", taskIDs(tasks), warning, failure)
	}
}
