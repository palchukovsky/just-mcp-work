// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/cmake"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

func testCallDeadline() runner.Deadline {
	return runner.Deadline{Timeout: 30 * time.Second}
}

type discoveryCallRecord struct {
	ctx      context.Context
	started  time.Time
	deadline time.Time
}

type deadlineFakeJustRunner struct {
	fakeJustRunner
	t                    *testing.T
	listErr              error
	includedErr          error
	failDir              string
	calls                []discoveryCallRecord
	delay                time.Duration
	blockList            bool
	blockIncluded        bool
	wrapCause            bool
	succeedAfterDeadline bool
}

func (r *deadlineFakeJustRunner) recordCall(ctx context.Context) error {
	r.t.Helper()
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return err
	}
	started := time.Now()
	deadline, ok := ctx.Deadline()
	if !ok {
		r.t.Fatal("runner call has no deadline")
	}
	if len(r.calls) > 0 && r.calls[len(r.calls)-1].ctx.Err() == nil {
		r.t.Fatal("previous runner call context was not cancelled")
	}
	r.calls = append(r.calls, discoveryCallRecord{ctx: ctx, started: started, deadline: deadline})
	timer := time.NewTimer(r.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("test discovery call: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func (r *deadlineFakeJustRunner) ListTasks(ctx context.Context, dir string) ([]runner.Task, error) {
	if err := r.recordCall(ctx); err != nil {
		return nil, err
	}
	tasks, err := r.listTasks(dir)
	if r.failDir == "" || r.failDir == dir {
		if r.blockList {
			<-ctx.Done()
			if !r.succeedAfterDeadline {
				return tasks, fmt.Errorf("list tasks: %w", ctx.Err())
			}
		}
		if r.listErr != nil {
			return tasks, r.listErr
		}
	}
	return tasks, err
}

func (r *deadlineFakeJustRunner) IncludedProjectDirs(
	ctx context.Context,
	dir string,
) ([]string, error) {
	if err := r.recordCall(ctx); err != nil {
		return nil, err
	}
	if r.failDir != "" && r.failDir != dir {
		return nil, nil
	}
	if r.includedErr != nil {
		return nil, r.includedErr
	}
	if r.blockIncluded {
		<-ctx.Done()
		if r.succeedAfterDeadline {
			return nil, nil
		}
		if r.wrapCause {
			return nil, fmt.Errorf("included projects: %w", context.Cause(ctx))
		}
		return nil, fmt.Errorf("included projects: %w", ctx.Err())
	}
	return nil, nil
}

func TestDiscoverRejectsMissingCallDeadline(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "justfile"), "fixture")
	calls := 0
	runners, err := runnertest.NewRegistry(testRegistration(countingFakeJustRunner{calls: &calls}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, timeout := range []time.Duration{0, -time.Second} {
		projects, _, discoverErr := registry.Discover(context.Background(), Filter{
			CallDeadline: runner.Deadline{Timeout: timeout},
		})
		if discoverErr == nil || discoverErr.Error() != "CallDeadline.Timeout must be positive" ||
			len(projects) != 0 || calls != 0 {
			t.Fatalf("invalid deadline = %v, projects=%+v, calls=%d", discoverErr, projects, calls)
		}
	}
}

func TestDiscoverIncludedProjectDeadline(t *testing.T) {
	for _, wrapCause := range []bool{false, true} {
		for _, lateSuccess := range []bool{false, true} {
			t.Run(fmt.Sprintf("wrapCause=%t/lateSuccess=%t", wrapCause, lateSuccess), func(t *testing.T) {
				root := t.TempDir()
				synctest.Test(t, func(t *testing.T) {
					writeFile(t, filepath.Join(root, "justfile"), "fixture")
					candidate := &deadlineFakeJustRunner{
						t: t, blockIncluded: true, wrapCause: wrapCause, succeedAfterDeadline: lateSuccess,
					}
					runners, err := runnertest.NewRegistry(testRegistration(candidate))
					if err != nil {
						t.Fatal(err)
					}
					registry, err := NewRegistry(root, runners, nil)
					if err != nil {
						t.Fatal(err)
					}
					ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					projects, _, err := registry.Discover(ctx, Filter{
						CallDeadline: runner.Deadline{Timeout: 50 * time.Millisecond},
					})
					deadline := "just included-project discovery for . exceeded its 50ms deadline"
					want := deadline + ": included projects: context deadline exceeded"
					if wrapCause {
						want = "included projects: " + deadline
					}
					if lateSuccess {
						want = deadline
					}
					if ctx.Err() != nil || err != nil || len(projects) != 1 {
						t.Fatalf("included discovery = %v, projects=%+v, want %q", err, projects, want)
					}
					if project := projects[0]; project.Status != "error" || project.Errors["just"] != want {
						t.Fatalf("included discovery project = %+v, want error with %q", project, want)
					}
					if tasks := projects[0].Tasks["just"]; len(tasks) != 0 {
						t.Fatalf("expired included discovery kept runner tasks: %v", tasks)
					}
				})
			})
		}
	}
}

//nolint:gocyclo // One matrix checks isolation across runner outcomes, steps and worktrees.
func TestDiscoverRunnerFailureIsIsolated(t *testing.T) {
	for _, step := range []string{"task discovery", "included-project discovery"} {
		for _, outcome := range []string{"failure", "hang", "late success"} {
			for _, affected := range []string{"project", "project/.wt/feature"} {
				t.Run(step+"/"+outcome+"/"+affected, func(t *testing.T) {
					root := canonicalTempDir(t)
					synctest.Test(t, func(t *testing.T) {
						mainDir := filepath.Join(root, "project")
						worktreeDir := filepath.Join(mainDir, ".wt", "feature")
						for _, path := range []string{"project", "project/.wt/feature", "healthy"} {
							writeFile(t, filepath.Join(root, path, "justfile"), "fixture")
							writeFile(t, filepath.Join(root, path, "Makefile"), "fixture")
						}
						writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
						candidate := &deadlineFakeJustRunner{
							t: t, failDir: filepath.Join(root, filepath.FromSlash(affected)),
							succeedAfterDeadline: outcome == "late success",
						}
						want := "just " + step + " for " + affected
						if outcome == "failure" {
							want += ": runner failed"
							if step == "task discovery" {
								candidate.listErr = errors.New(want)
							} else {
								candidate.includedErr = errors.New("runner failed")
							}
						} else {
							want += " exceeded its 1s deadline"
							candidate.blockList = step == "task discovery"
							candidate.blockIncluded = step == "included-project discovery"
						}
						runners, err := runnertest.NewRegistry(
							testRegistration(candidate), testRegistration(fakeMakeRunner{}),
						)
						if err != nil {
							t.Fatal(err)
						}
						registry, err := NewRegistry(root, runners, nil)
						if err != nil {
							t.Fatal(err)
						}
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						deadline := runner.Deadline{Timeout: time.Second}
						projects, _, err := registry.Discover(ctx, Filter{CallDeadline: deadline, MaxDepth: 1})
						if err != nil || ctx.Err() != nil {
							t.Fatalf("runner failure aborted discovery: %v, parent=%v", err, ctx.Err())
						}
						if got := projectPaths(projects); !reflect.DeepEqual(got, []string{
							"healthy", "project", "project/.wt/feature",
						}) {
							t.Fatalf("runner failure removed projects: %v", got)
						}
						for _, project := range projects {
							if len(project.Tasks["make"]) != 1 {
								t.Fatalf("runner failure removed healthy runner tasks: %+v", project)
							}
							if project.RelPath != affected {
								if project.Status != "ready" || len(project.Tasks["just"]) != 1 {
									t.Fatalf("runner failure changed healthy project: %+v", project)
								}
								continue
							}
							if project.Status != "error" || !strings.Contains(project.Errors["just"], want) {
								t.Fatalf("runner issue = %+v, want error containing %q", project, want)
							}
							wantTasks := 1
							if outcome != "failure" {
								wantTasks = 0
							}
							if len(project.Tasks["just"]) != wantTasks {
								t.Fatalf("affected runner tasks = %v, want %d", project.Tasks["just"], wantTasks)
							}
						}
						if projectAt(t, projects, "project/.wt/feature").Worktree == nil {
							t.Fatal("runner failure removed registered worktree identity")
						}
						for _, path := range []string{"project", "project/.wt/feature", "healthy"} {
							project, findErr := registry.Find(ctx, path, deadline)
							if findErr != nil || project.RelPath != path || len(project.Tasks["make"]) != 1 {
								t.Fatalf("Find(%q) = %+v, %v, want project with healthy runner", path, project, findErr)
							}
						}
					})
				})
			}
		}
	}
}

func TestDiscoverGivesEachRunnerCallFreshDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		for _, dir := range []string{"a", "b", "c"} {
			writeFile(t, filepath.Join(root, dir, "justfile"), "fixture")
		}
		candidate := &deadlineFakeJustRunner{t: t, delay: 250 * time.Millisecond}
		runners, err := runnertest.NewRegistry(testRegistration(candidate))
		if err != nil {
			t.Fatal(err)
		}
		registry, err := NewRegistry(root, runners, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		timeout := time.Second
		started := time.Now()
		projects, _, err := registry.Discover(ctx, Filter{
			MaxDepth: 1, CallDeadline: runner.Deadline{Timeout: timeout},
		})
		if err != nil || len(projects) != 3 || len(candidate.calls) != 6 {
			t.Fatalf("fresh deadlines = %d projects, %d calls, err=%v",
				len(projects), len(candidate.calls), err)
		}
		for i, call := range candidate.calls {
			remaining := call.deadline.Sub(call.started)
			if remaining != timeout {
				t.Errorf("call %d deadline is %s after entry, want %s", i, remaining, timeout)
			}
			if call.ctx.Err() == nil {
				t.Errorf("call %d context was not cancelled", i)
			}
		}
		lastStart := candidate.calls[len(candidate.calls)-1].started.Sub(started)
		if want := 5 * candidate.delay; lastStart != want {
			t.Fatalf("last call started after %s, want %s", lastStart, want)
		}
	})
}

func TestDiscoverProjectsAndSurfaceInvalidJustfile(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "justfile"), "root")
	writeFile(t, filepath.Join(root, "nested", "Justfile"), "nested")
	writeFile(t, filepath.Join(root, "invalid", ".justfile"), "invalid syntax")
	writeFile(t, filepath.Join(root, ".git", "ignored", "justfile"), "ignored")

	runners, err := runnertest.NewRegistry(testRegistration(fakeJustRunner{}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, IncludeHidden: true},
	)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	paths := make([]string, 0, len(projects))
	for _, project := range projects {
		paths = append(paths, project.RelPath)
	}
	if want := []string{".", "invalid", "nested"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("project paths = %#v, want %#v", paths, want)
	}

	invalid := projectAt(t, projects, "invalid")
	if invalid.Status != "error" || !strings.Contains(invalid.Errors["just"], "invalid justfile") {
		t.Fatalf("invalid project status = %q, errors = %#v", invalid.Status, invalid.Errors)
	}
	if !reflect.DeepEqual(invalid.Runners, []string{"just"}) {
		t.Fatalf("invalid project runners = %#v", invalid.Runners)
	}
	foundProject := projectAt(t, projects, "nested")
	found, err := registry.Find(context.Background(), foundProject.RelPath, testCallDeadline())
	if err != nil || found.RelPath != "nested" {
		t.Fatalf("Find = %#v, %v", found, err)
	}
}

// TestDiscoverReportsMissingToolAsWarning keeps a checkout usable on a host
// that lacks one of its build tools: the project stays ready, the runners that
// do work keep their tasks, and the missing tool is still reported.
func TestDiscoverReportsMissingToolAsWarning(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "justfile"), "root")
	writeFile(t, filepath.Join(root, "Makefile"), "root")

	runners, err := runnertest.NewRegistry(
		testRegistration(fakeJustRunner{}),
		testRegistration(unavailableToolRunner{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline: testCallDeadline(),
			Path:         ".",
		},
	)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	project := projectAt(t, projects, ".")
	if project.Status != "ready" {
		t.Fatalf("project status = %q, want ready", project.Status)
	}
	if len(project.Errors) != 0 {
		t.Fatalf("project errors = %#v, want none", project.Errors)
	}
	if !strings.Contains(project.Warnings["make"], "runner tool is unavailable") {
		t.Fatalf("project warnings = %#v", project.Warnings)
	}
	if len(project.Tasks["just"]) != 1 {
		t.Fatalf("just tasks = %#v, want the tasks of the working runner", project.Tasks["just"])
	}
}

func TestProjectAddIssueKeepsMarkedMissingToolAsWarning(t *testing.T) {
	_, lookupErr := exec.LookPath("jmw-absent-tool-fixture")
	if lookupErr == nil {
		t.Skip("the fixture name resolves on this host")
	}

	project := Project{}
	project.addIssue(
		"cmake",
		fmt.Errorf(
			"list CMake tasks: %w",
			runner.MarkMissingTool("jmw-absent-tool-fixture", lookupErr),
		),
	)

	if len(project.Errors) != 0 {
		t.Fatalf("project errors = %#v, want none", project.Errors)
	}
	if !strings.Contains(
		project.Warnings["cmake"],
		"runner tool is unavailable",
	) {
		t.Fatalf("project warnings = %#v", project.Warnings)
	}
}

func TestProjectAddIssueSplitsWarningsAndErrors(t *testing.T) {
	_, lookupErr := exec.LookPath("jmw-absent-tool-fixture")
	if lookupErr == nil {
		t.Skip("the fixture name resolves on this host")
	}

	project := Project{}
	project.addIssue(
		"cmake",
		fmt.Errorf(
			"list CMake tasks: %w",
			errors.Join(
				runner.MarkMissingTool(
					"jmw-absent-tool-fixture",
					lookupErr,
				),
				errors.New("parse configured build tree"),
			),
		),
	)

	if !strings.Contains(
		project.Warnings["cmake"],
		"runner tool is unavailable",
	) {
		t.Fatalf("project warnings = %#v", project.Warnings)
	}
	if !strings.Contains(
		project.Errors["cmake"],
		"parse configured build tree",
	) || strings.Contains(
		project.Errors["cmake"],
		"runner tool is unavailable",
	) {
		t.Fatalf("project errors = %#v", project.Errors)
	}
	if !strings.Contains(
		project.Errors["cmake"],
		"list CMake tasks: parse configured build tree",
	) {
		t.Fatalf("project errors = %#v, want the operation context", project.Errors)
	}
}

func TestProjectAddIssueDoesNotDowngradeJoinedUnavailableSentinel(t *testing.T) {
	project := Project{}
	project.addIssue(
		"cmake",
		errors.Join(
			runner.ErrToolUnavailable,
			errors.New("parse configured build tree"),
		),
	)

	if !strings.Contains(
		project.Warnings["cmake"],
		"runner tool is unavailable",
	) {
		t.Fatalf("project warnings = %#v", project.Warnings)
	}
	if !strings.Contains(
		project.Errors["cmake"],
		"parse configured build tree",
	) {
		t.Fatalf("project errors = %#v", project.Errors)
	}
}

// TestDiscoverKeepsProjectWithOnlyWarnings covers the directory whose single
// signal is a warning: dropping it would hide the diagnosis of why a project
// the operator expects to see reports nothing at all.
func TestDiscoverKeepsProjectWithOnlyWarnings(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Makefile"), "root")

	runners, err := runnertest.NewRegistry(testRegistration(detectUnavailableToolRunner{}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline: testCallDeadline(),
			Path:         ".",
		},
	)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	project := projectAt(t, projects, ".")
	if project.Status != "ready" {
		t.Fatalf("project status = %q, want ready", project.Status)
	}
	if len(project.Runners) != 0 {
		t.Fatalf("project runners = %#v, want none", project.Runners)
	}
	if !strings.Contains(project.Warnings["make"], "runner tool is unavailable") {
		t.Fatalf("project warnings = %#v", project.Warnings)
	}
}

// TestDiscoverKeepsPartiallyDiscoveredTasks covers a runner that reports what it
// could discover together with the failure of the rest: the usable tasks must
// survive, and the failure must still mark the project.
func TestDiscoverKeepsPartiallyDiscoveredTasks(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "Makefile"), "root")

	runners, err := runnertest.NewRegistry(testRegistration(partialFakeMakeRunner{}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline: testCallDeadline(),
			Path:         ".",
		},
	)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	project := projectAt(t, projects, ".")
	if project.Status != "error" {
		t.Fatalf("project status = %q, want error", project.Status)
	}
	if !strings.Contains(project.Errors["make"], "half of the targets") {
		t.Fatalf("project errors = %#v", project.Errors)
	}
	if got := project.Tasks["make"]; len(got) != 1 || got[0].ID != "make:task" {
		t.Fatalf("make tasks = %#v, want the discovered part", got)
	}
}

// TestFindRejectsAndExplainsUnusablePaths keeps the rejection of a path that
// cannot address a project, and makes it state the contract the path broke: a
// path written for a server with another root is exactly the case that otherwise
// sends the caller looking for the rule elsewhere.
func TestFindRejectsAndExplainsUnusablePaths(t *testing.T) {
	root := t.TempDir()
	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	outside := "the path is outside the server root " + root
	for _, testCase := range []struct {
		name   string
		path   string
		reason string
	}{
		{name: "absolute outside", path: t.TempDir(), reason: outside},
		{name: "absolute sibling", path: root + "-sibling", reason: outside},
		{name: "outside the workspace", path: "../outside", reason: outside},
		{name: "empty", path: "", reason: "the path is empty"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, findErr := registry.Find(context.Background(), testCase.path, testCallDeadline())
			if findErr == nil {
				t.Fatalf("Find(%q) was accepted", testCase.path)
			}
			for _, expected := range []string{
				fmt.Sprintf("invalid project path %q", testCase.path),
				testCase.reason,
				"project_path is a rel_path from list_projects",
				`"." for the server root`,
				"an absolute path inside it",
			} {
				if !strings.Contains(findErr.Error(), expected) {
					t.Errorf(
						"Find(%q) error = %v, want it to mention %q",
						testCase.path,
						findErr,
						expected,
					)
				}
			}
		})
	}
}

func TestFindUnknownProject(t *testing.T) {
	registry, calls := setupFindUnknownProject(t, 3)

	for _, path := range []string{"notes", "missing"} {
		t.Run(path, func(t *testing.T) {
			before := *calls
			_, err := registry.Find(context.Background(), path, testCallDeadline())
			want := fmt.Sprintf("unknown project_path %q under the server root %s", path, registry.Root())
			if err == nil || err.Error() != want {
				t.Errorf("Find(%q) error = %v, want %s", path, err, want)
			}
			if got := *calls - before; got != 0 {
				t.Errorf("Find(%q) ListTasks calls = %d, want 0", path, got)
			}
		})
	}

	t.Run("hit", func(t *testing.T) {
		before := *calls
		project, err := registry.Find(context.Background(), "project-0", testCallDeadline())
		if err != nil {
			t.Fatal(err)
		}
		if project.RelPath != "project-0" {
			t.Errorf("project path = %q, want project-0", project.RelPath)
		}
		want := []runner.Task{{ID: "just:task", Runner: "just", Name: "task"}}
		if got := project.Tasks["just"]; !reflect.DeepEqual(got, want) {
			t.Errorf("project tasks = %#v, want %#v", got, want)
		}
		if got := *calls - before; got != 1 {
			t.Errorf("Find(%q) ListTasks calls = %d, want 1", "project-0", got)
		}
	})
}

// A main checkout registers its worktrees. A scan of it lists them, but finding
// the checkout itself must not pay for each of them.
func TestFindInspectsNoWorktreeOfTheProject(t *testing.T) {
	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "main")
	writeFile(t, filepath.Join(mainDir, "justfile"), "fixture")
	for _, name := range []string{"one", "two"} {
		worktree := filepath.Join(mainDir, ".wt", name)
		writeFile(t, filepath.Join(worktree, "justfile"), "fixture")
		writeWorktreeMarkers(t, mainDir, worktree, name)
	}
	calls := 0
	runners, err := runnertest.NewRegistry(testRegistration(countingFakeJustRunner{calls: &calls}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := discoveredPaths(t, registry, "main")
	if want := []string{"main", "main/.wt/one", "main/.wt/two"}; !reflect.DeepEqual(listed, want) {
		t.Fatalf("scan of the main checkout = %q, want %q", listed, want)
	}
	calls = 0
	project, err := registry.Find(context.Background(), "main", testCallDeadline())
	if err != nil || project.RelPath != "main" || len(project.Tasks["just"]) != 1 {
		t.Fatalf("Find = %+v, %v, want the main checkout with its task", project, err)
	}
	if calls != 1 {
		t.Errorf("Find listed the tasks of %d projects, want 1", calls)
	}
}

func BenchmarkFindUnknownProject(b *testing.B) {
	registry, calls := setupFindUnknownProject(b, 40)
	for _, testCase := range []struct {
		name string
		path string
		hit  bool
	}{
		{name: "non-project", path: "notes"},
		{name: "missing", path: "missing"},
		{name: "hit", path: "project-0", hit: true},
	} {
		b.Run(testCase.name, func(b *testing.B) {
			before := *calls
			ctx := context.Background()
			for b.Loop() {
				_, err := registry.Find(ctx, testCase.path, testCallDeadline())
				if (err == nil) != testCase.hit {
					b.Fatalf("Find(%q) error = %v, want hit = %t", testCase.path, err, testCase.hit)
				}
			}
			b.ReportMetric(float64(*calls-before)/float64(b.N), "listtasks/op")
		})
	}
}

func setupFindUnknownProject(t testing.TB, projects int) (*Registry, *int) {
	t.Helper()
	root := t.TempDir()
	for i := range projects {
		dir := filepath.Join(root, fmt.Sprintf("project-%d", i))
		writeFile(t, filepath.Join(dir, "justfile"), "fixture")
	}
	if err := os.Mkdir(filepath.Join(root, "notes"), 0o750); err != nil {
		t.Fatal(err)
	}
	calls := 0
	runners, err := runnertest.NewRegistry(testRegistration(countingFakeJustRunner{calls: &calls}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	return registry, &calls
}

func TestResolveDirErrorsNameCallerPath(t *testing.T) {
	root := t.TempDir()
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(root, "file"), "fixture")
	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		name string
		path string
	}{
		{name: "invalid", path: "../outside"},
		{name: "symlink", path: filepath.Join("linked", "child")},
		{name: "file", path: filepath.Join("file", "child")},
		{name: "inspect", path: strings.Repeat("x", 300)},
		{name: "missing", path: "missing"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.name == "symlink" {
				if err := os.Symlink(root, filepath.Join(root, "linked")); err != nil {
					t.Skipf("directory symlinks unavailable: %v", err)
				}
			}
			if testCase.name == "inspect" {
				if runtime.GOOS == "windows" {
					t.Skip("long components do not reliably cause a non-not-exist error on Windows")
				}
				if _, err := os.Lstat(filepath.Join(root, testCase.path)); err == nil ||
					errors.Is(err, fs.ErrNotExist) {
					t.Skipf("long component did not produce a non-not-exist inspect error: %v", err)
				}
			}
			_, resolveErr := registry.ResolveDir(testCase.path)
			_, findErr := registry.Find(context.Background(), testCase.path, testCallDeadline())
			for _, result := range []struct {
				err  error
				name string
			}{
				{name: "ResolveDir", err: resolveErr},
				{name: "Find", err: findErr},
			} {
				assertCallerPathError(t, result.name, result.err, testCase.path, root, canonicalRoot)
			}
			if got := errors.Is(resolveErr, fs.ErrNotExist); got != (testCase.name == "missing") {
				t.Errorf("ResolveDir error matches fs.ErrNotExist = %v", got)
			}
			if testCase.name == "missing" {
				want := fmt.Sprintf("unknown project_path %q under the server root %s", testCase.path, root)
				if findErr.Error() != want {
					t.Errorf("Find error = %q, want %q", findErr, want)
				}
			}
		})
	}
}

func assertCallerPathError(
	t *testing.T,
	name string,
	err error,
	callerPath string,
	root string,
	canonicalRoot string,
) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s(%q) succeeded", name, callerPath)
	}
	message := err.Error()
	t.Logf("%s: %s", name, message)
	if !strings.Contains(message, fmt.Sprintf("%q", callerPath)) {
		t.Errorf("%s error = %q, want quoted caller path %q", name, message, callerPath)
	}
	// The root may be named, but never glued to the path in place of the caller's.
	for _, base := range []string{root, canonicalRoot} {
		if resolved := filepath.Join(base, callerPath); strings.Contains(message, resolved) {
			t.Errorf("%s error contains resolved path %q: %s", name, resolved, message)
		}
	}
}

func TestResolveDir(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "nested", "fixture"), "fixture")
	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}

	resolved, err := registry.ResolveDir("nested")
	if err != nil || resolved != filepath.Join(root, "nested") {
		t.Fatalf("ResolveDir(nested) = %q, %v", resolved, err)
	}
	resolved, err = registry.ResolveDir("")
	if err != nil || resolved != root {
		t.Fatalf("ResolveDir(root) = %q, %v", resolved, err)
	}
	for _, relPath := range []string{"../outside", "nested/fixture", "missing"} {
		if _, err := registry.ResolveDir(relPath); err == nil {
			t.Errorf("ResolveDir(%q) succeeded", relPath)
		}
	}

	external := t.TempDir()
	if err := os.Symlink(external, filepath.Join(root, "linked")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	if _, err := registry.ResolveDir("linked"); err == nil {
		t.Fatal("ResolveDir followed a directory symlink")
	}
	if _, err := registry.ResolveDir(filepath.Join(root, "linked")); err == nil {
		t.Fatal("ResolveDir followed a directory symlink given as an absolute path")
	}
}

// TestAbsolutePathsInsideTheRootNameTheSameDirectory covers the form an agent
// gets its own directory in. The root is reached through a symbolic link, so
// both the configured spelling and the resolved one have to work.
func TestAbsolutePathsInsideTheRootNameTheSameDirectory(t *testing.T) {
	base := canonicalTempDir(t)
	resolvedRoot := filepath.Join(base, "workspace")
	writeFile(t, filepath.Join(resolvedRoot, "project", "justfile"), "fixture")
	root := filepath.Join(base, "alias")
	if err := os.Symlink(resolvedRoot, root); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct{ path, relPath string }{
		{path: root, relPath: "."},
		{path: resolvedRoot, relPath: "."},
		{path: filepath.Join(root, "project"), relPath: "project"},
		{path: filepath.Join(resolvedRoot, "project"), relPath: "project"},
	} {
		if got := registry.RelPath(testCase.path); got != testCase.relPath {
			t.Errorf("RelPath(%q) = %q, want %q", testCase.path, got, testCase.relPath)
		}
		want := filepath.Join(root, testCase.relPath)
		got, resolveErr := registry.ResolveDir(testCase.path)
		if resolveErr != nil || got != want {
			t.Errorf("ResolveDir(%q) = %q, %v, want %q", testCase.path, got, resolveErr, want)
		}
	}
	project, err := registry.Find(
		context.Background(),
		filepath.Join(resolvedRoot, "project"),
		testCallDeadline(),
	)
	if err != nil || project.RelPath != "project" {
		t.Errorf("Find by absolute path = %q, %v, want project", project.RelPath, err)
	}
	for _, path := range []string{base, resolvedRoot + "-sibling", "project", "../outside", ""} {
		if got := registry.RelPath(path); got != path {
			t.Errorf("RelPath(%q) = %q, want it unchanged", path, got)
		}
	}
}

func TestCheckoutRoot(t *testing.T) {
	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	for _, dir := range []string{
		filepath.Join(root, "plain", "nested"),
		filepath.Join(mainDir, "nested"),
		filepath.Join(worktreeDir, "nested"),
	} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct{ dir, want string }{
		{dir: root, want: root},
		{dir: filepath.Join(root, "plain", "nested"), want: root},
		{dir: mainDir, want: mainDir},
		{dir: filepath.Join(mainDir, "nested"), want: mainDir},
		{dir: worktreeDir, want: worktreeDir},
		{dir: filepath.Join(worktreeDir, "nested"), want: worktreeDir},
	} {
		got, checkoutErr := registry.CheckoutRoot(testCase.dir)
		if checkoutErr != nil || got != testCase.want {
			t.Errorf(
				"CheckoutRoot(%q) = %q, %v, want %q",
				testCase.dir, got, checkoutErr, testCase.want,
			)
		}
	}
	if got, outsideErr := registry.CheckoutRoot(filepath.Dir(root)); outsideErr == nil {
		t.Errorf("CheckoutRoot outside the root = %q, want an error", got)
	}

	for _, checkout := range []string{mainDir, worktreeDir} {
		nested, err := NewRegistry(filepath.Join(checkout, "nested"), mustRunnerRegistry(t), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := nested.CheckoutRoot(nested.Root()); err != nil || got != checkout {
			t.Errorf("CheckoutRoot under a nested root = %q, %v, want %q", got, err, checkout)
		}
	}
}

func TestDiscoverSkipsJustfileIncludedByParentProject(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "justfile"), "root")
	writeFile(t, filepath.Join(root, "nested", "justfile"), "nested")
	writeFile(t, filepath.Join(root, "invalid", "justfile"), "invalid")
	runners, err := runnertest.NewRegistry(
		testRegistration(includingFakeJustRunner{
			included: filepath.Join(root, "nested"),
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, IncludeHidden: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(projects))
	for _, project := range projects {
		paths = append(paths, project.RelPath)
	}
	if want := []string{".", "invalid"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("project paths = %#v, want %#v", paths, want)
	}
	scoped, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: "nested", MaxDepth: 0, IncludeHidden: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(scoped), []string{"nested"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("scoped project paths = %#v, want %#v", got, want)
	}
	found, err := registry.Find(context.Background(), "nested", testCallDeadline())
	if err != nil || found.RelPath != "nested" {
		t.Fatalf("Find scoped project = %#v, %v", found, err)
	}
}

func TestDiscoverSuppressesOnlyIncludedJustRunnerAfterFullScan(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "a", "shared")
	writeFile(t, filepath.Join(shared, "justfile"), "shared")
	writeFile(t, filepath.Join(shared, "Makefile"), "shared")
	writeFile(t, filepath.Join(root, "z", "app", "justfile"), "app")
	runners, err := runnertest.NewRegistry(
		testRegistration(includingFakeJustRunner{included: shared}),
		testRegistration(fakeMakeRunner{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, IncludeHidden: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(projects))
	for _, project := range projects {
		paths = append(paths, project.RelPath)
	}
	if want := []string{"a/shared", "z/app"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("project paths = %#v, want %#v", paths, want)
	}
	sharedProject := projectAt(t, projects, "a/shared")
	if want := []string{"make"}; !reflect.DeepEqual(sharedProject.Runners, want) {
		t.Fatalf("shared runners = %#v, want %#v", sharedProject.Runners, want)
	}
	if len(sharedProject.Tasks["just"]) != 0 || len(sharedProject.Tasks["make"]) != 1 {
		t.Fatalf("shared tasks = %#v", sharedProject.Tasks)
	}
	found, err := registry.Find(context.Background(), "a/shared", testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"just", "make"}; !reflect.DeepEqual(found.Runners, want) {
		t.Fatalf("found shared runners = %#v, want %#v", found.Runners, want)
	}
	if len(found.Tasks["just"]) != 1 || len(found.Tasks["make"]) != 1 {
		t.Fatalf("found shared tasks = %#v", found.Tasks)
	}
}

//nolint:gocyclo // This test pins every independent scan-filter boundary.
func TestDiscoverFilterPrunesBeforeInspection(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{
		"justfile",
		"top/justfile",
		"top/deeper/justfile",
		".hidden/justfile",
		".just-mcp-work/justfile",
		"target/justfile",
	} {
		writeFile(t, filepath.Join(root, path), "fixture")
	}
	calls := 0
	runners, err := runnertest.NewRegistry(
		testRegistration(countingFakeJustRunner{calls: &calls}),
	)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, pruned, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	// target is build output only when the workspace says so: nothing but .git
	// and .just-mcp-work is skipped unconditionally.
	if got, want := projectPaths(projects), []string{".", "target", "top"}; !reflect.DeepEqual(
		got,
		want,
	) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
	if want := (Pruned{Depth: 1, Hidden: 1, Excluded: 1}); pruned != want {
		t.Fatalf("pruned = %#v, want %#v", pruned, want)
	}
	if calls != len(projects) {
		t.Fatalf("ListTasks calls = %d, projects = %d", calls, len(projects))
	}

	projects, pruned, err = registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: "top", MaxDepth: 0},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{"top"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("base-relative project paths = %#v, want %#v", got, want)
	}
	if pruned.Depth != 1 {
		t.Fatalf("base-relative depth pruned = %#v", pruned)
	}

	projects, _, err = registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, IncludeHidden: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		".",
		".hidden",
		"target",
		"top",
		"top/deeper",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("unlimited project paths = %#v, want %#v", got, want)
	}

	projects, _, err = registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".hidden", MaxDepth: 0},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{".hidden"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("explicit hidden base paths = %#v, want %#v", got, want)
	}
	if _, _, discoverErr := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".just-mcp-work", MaxDepth: 0},
	); discoverErr == nil {
		t.Fatal("Discover accepted a built-in excluded base")
	}

	writeFile(t, filepath.Join(root, "ignored", "nested", "justfile"), "fixture")
	excludedRegistry, err := NewRegistry(
		root,
		runners,
		[]Exclusion{{Base: root, Pattern: "ignored"}, {Base: root, Pattern: "target"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, discoverErr := excludedRegistry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: "ignored/nested", MaxDepth: 0},
	); discoverErr == nil {
		t.Fatal("Discover accepted a base below a user-excluded directory")
	}
	projects, pruned, err = excludedRegistry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{".", "top"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths with declared exclusions = %#v, want %#v", got, want)
	}
	if want := (Pruned{Depth: 1, Hidden: 1, Excluded: 3}); pruned != want {
		t.Fatalf("pruned with declared exclusions = %#v, want %#v", pruned, want)
	}
}

func TestDiscoverFilterKeepsProjectDetailsAndValidatesInput(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "dual", "justfile"), "fixture")
	writeFile(t, filepath.Join(root, "dual", "Makefile"), "fixture")
	writeFile(t, filepath.Join(root, "just-only", "justfile"), "fixture")
	runners, err := runnertest.NewRegistry(
		testRegistration(fakeJustRunner{}),
		testRegistration(fakeMakeRunner{}),
	)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, pruned, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, Runners: []string{"just"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if pruned.RunnerMismatch != 0 {
		t.Fatalf("runner mismatch count = %d", pruned.RunnerMismatch)
	}
	if got, want := projectAt(t, projects, "dual").Runners, []string{
		"just",
		"make",
	}; !reflect.DeepEqual(
		got,
		want,
	) {
		t.Fatalf("filtered project runners = %#v, want %#v", got, want)
	}
	projects, pruned, err = registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, Runners: []string{"make"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{"dual"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("make-filtered project paths = %#v, want %#v", got, want)
	}
	if pruned.RunnerMismatch != 1 {
		t.Fatalf("runner mismatch count = %d, want 1", pruned.RunnerMismatch)
	}
	if _, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -2},
	); err == nil {
		t.Fatal("Discover accepted max_depth below -1")
	}
	if _, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, Runners: []string{"missing"}},
	); err == nil {
		t.Fatal("Discover accepted an unknown runner")
	}
	if _, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: "../outside", MaxDepth: -1},
	); err == nil {
		t.Fatal("Discover accepted a path outside the workspace")
	}
}

func TestExcludedGlobUsesSlashSeparatorSemantics(t *testing.T) {
	root := t.TempDir()
	registry, err := NewRegistry(
		root,
		mustRunnerRegistry(t),
		[]Exclusion{{Base: root, Pattern: "*/generated"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !registry.excluded(filepath.Join(root, "a", "generated")) {
		t.Fatal("exclude glob did not match one path segment")
	}
	if registry.excluded(filepath.Join(root, "a", "b", "generated")) {
		t.Fatal("exclude glob crossed multiple slash-separated path segments")
	}
}

func TestExclusionMatchesFromTheDirectoryItWasWrittenFor(t *testing.T) {
	scope := t.TempDir()
	root := filepath.Join(scope, "app")
	if err := os.MkdirAll(filepath.Join(root, "gen"), 0o755); err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(
		root,
		mustRunnerRegistry(t),
		[]Exclusion{
			{Base: scope, Pattern: "app/gen"},
			{Base: scope, Pattern: "app/*/out"},
			{Base: scope, Pattern: "other/tmp"},
			{Base: root, Pattern: "local"},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: filepath.Join(root, "gen"), want: true},
		{path: filepath.Join(root, "x", "gen"), want: false},
		{path: filepath.Join(root, "x", "out"), want: true},
		{path: filepath.Join(root, "tmp"), want: false},
		{path: filepath.Join(root, "a", "b", "local"), want: true},
	} {
		if got := registry.excluded(test.path); got != test.want {
			t.Errorf("excluded(%s) = %v, want %v", test.path, got, test.want)
		}
	}
}

func TestNewRegistryRefusesAnExclusionWrittenForAnotherTree(t *testing.T) {
	scope := t.TempDir()
	root := filepath.Join(scope, "app")
	if err := os.MkdirAll(filepath.Join(scope, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := NewRegistry(
		root,
		mustRunnerRegistry(t),
		[]Exclusion{{Base: filepath.Join(scope, "other"), Pattern: "gen"}},
	)
	if err == nil || !strings.Contains(err.Error(), "does not contain the workspace root") {
		t.Fatalf("NewRegistry error = %v, want a refusal of the foreign base", err)
	}
}

func TestNewRegistryValidatesExclusionPrefixChoice(t *testing.T) {
	root := t.TempDir()
	for _, exclude := range []Exclusion{
		{Pattern: "out"},
		{Base: root, Prefix: ".", Pattern: "out"},
		{Prefix: "../repo", Pattern: "out"},
		{Prefix: "/repo", Pattern: "out"},
		{Prefix: "repo/../other", Pattern: "out"},
	} {
		if _, err := NewRegistry(root, mustRunnerRegistry(t), []Exclusion{exclude}); err == nil {
			t.Errorf("invalid exclusion accepted: %+v", exclude)
		}
	}
	registry, err := NewRegistry(root, mustRunnerRegistry(t), []Exclusion{
		{Prefix: "repo", Pattern: "repo/build/out"},
		{Prefix: ".", Pattern: "local"},
		{Prefix: "repo", Pattern: "repo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, pruned, err := registry.Discover(
		context.Background(),
		Filter{
			MaxDepth:     -1,
			CallDeadline: testCallDeadline(),
		},
	)
	if err != nil || pruned.Excluded != 0 {
		t.Fatalf("mapped prefix excluded the served root itself: %+v, %v", pruned, err)
	}
	if !registry.excluded(filepath.Join(root, "build", "out")) ||
		!registry.excluded(filepath.Join(root, "local")) {
		t.Fatal("precomputed exclusion prefix did not match")
	}
}

func mustRunnerRegistry(t *testing.T) *runner.Registry {
	t.Helper()
	registry, err := runnertest.NewRegistry(testRegistration(fakeJustRunner{}))
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func TestDiscoverDoesNotDescendIntoDirectorySymlink(t *testing.T) {
	root := t.TempDir()
	external := t.TempDir()
	writeFile(t, filepath.Join(external, "justfile"), "external")
	if err := os.Symlink(external, filepath.Join(root, "linked")); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	runners, err := runnertest.NewRegistry(testRegistration(fakeJustRunner{}))
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewRegistry(root, runners, nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: -1, IncludeHidden: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 0 {
		t.Fatalf("discovered projects through symlink: %#v", projects)
	}
}

type fakeJustRunner struct{}

func (fakeJustRunner) Name() string { return "just" }

func TestDiscoverAdmitsRegisteredWorktreeWithoutWideningScan(t *testing.T) {
	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeFile(t, filepath.Join(root, ".ordinary-hidden", "justfile"), "hidden")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, pruned, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		"project",
		"project/.wt/feature",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
	if pruned.Hidden != 2 || pruned.Depth != 0 {
		t.Fatalf("pruned = %#v, want hidden 2 and depth 0", pruned)
	}
	if projectAt(t, projects, "project").Worktree != nil {
		t.Fatal("plain main checkout was annotated as a worktree")
	}
	worktree := projectAt(t, projects, "project/.wt/feature").Worktree
	if worktree == nil || worktree.MainCheckout != "project" {
		t.Fatalf("worktree annotation = %#v, want main checkout project", worktree)
	}
}

// TestDiscoverKeepsWorktreeAndSkipsBuildTreesAtAnyDepth covers the call an agent
// makes when a row is missing: a deeper scan must keep the worktree and must not
// answer with the sources a build tree unpacked.
func TestDiscoverKeepsWorktreeAndSkipsBuildTreesAtAnyDepth(t *testing.T) {
	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
	for _, checkout := range []string{mainDir, worktreeDir} {
		writeFile(t, filepath.Join(checkout, "CMakeLists.txt"), "fixture")
		for _, dependency := range []string{"first", "second"} {
			source := filepath.Join(checkout, "build", "_deps", dependency+"-src")
			writeFile(t, filepath.Join(source, "CMakeLists.txt"), "fixture")
			writeFile(t, filepath.Join(source, "test", "CMakeLists.txt"), "fixture")
		}
	}
	runners, err := runnertest.NewRegistry(testRegistration(cmake.New("")))
	if err != nil {
		t.Fatal(err)
	}
	// The exclusion init records for a build directory it finds.
	registry, err := NewRegistry(root, runners, []Exclusion{{Base: root, Pattern: "build"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, depth := range []int{1, 6, MaxDepthUnlimited} {
		projects, _, err := registry.Discover(
			context.Background(),
			Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: depth},
		)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"project", "project/.wt/feature"}
		if got := projectPaths(projects); !reflect.DeepEqual(got, want) {
			t.Errorf("project paths at depth %d = %#v, want %#v", depth, got, want)
		}
	}
}

func TestDiscoverNestedWorktreeThroughSymlinkedWorkspace(t *testing.T) {
	base := canonicalTempDir(t)
	root := filepath.Join(base, "workspace")
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeRelativeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
	alias := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(base, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	registry, err := NewRegistry(filepath.Join(alias, "workspace"), mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	project := projectAt(t, projects, "project/.wt/feature")
	if len(project.Errors) != 0 {
		t.Fatalf("worktree discovery errors: %#v", project.Errors)
	}
	if project.Worktree == nil || project.Worktree.MainCheckout != "project" {
		t.Fatalf("worktree annotation = %#v, want main checkout project", project.Worktree)
	}
}

func TestActiveWorktreeRootSupportsAbsoluteAndRelativeMarkers(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		relative bool
	}{
		{name: "absolute"},
		{name: "relative", relative: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			base := canonicalTempDir(t)
			mainDir := filepath.Join(base, "main")
			worktreeDir := filepath.Join(base, "linked")
			writeFile(t, filepath.Join(mainDir, "justfile"), "main")
			writeFile(t, filepath.Join(worktreeDir, "nested", "justfile"), "worktree")
			if testCase.relative {
				writeRelativeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
			} else {
				writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
			}

			root, linked, err := ActiveWorktreeRoot(filepath.Join(worktreeDir, "nested"))
			if err != nil || !linked || root != worktreeDir {
				t.Fatalf("ActiveWorktreeRoot = %q, %t, %v, want %q, true", root, linked, err, worktreeDir)
			}
			registry, err := NewRegistry(
				filepath.Join(worktreeDir, "nested"),
				mustRunnerRegistry(t),
				nil,
			)
			if err != nil {
				t.Fatal(err)
			}
			if registry.Root() != filepath.Join(worktreeDir, "nested") ||
				registry.WorktreeRoot() != worktreeDir {
				t.Fatalf(
					"registry roots = %q, %q, want explicit nested root and %q identity",
					registry.Root(),
					registry.WorktreeRoot(),
					worktreeDir,
				)
			}
		})
	}
}

func TestActiveWorktreeRootSupportsBareCommonGitDirectory(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		relative bool
	}{
		{name: "absolute"},
		{name: "relative", relative: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			base := canonicalTempDir(t)
			bareDir := filepath.Join(base, "repository.git")
			worktreeDir := filepath.Join(base, "linked")
			nested := filepath.Join(worktreeDir, "nested")
			writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree root")
			writeFile(t, filepath.Join(nested, "justfile"), "worktree")
			writeBareWorktreeMarkers(
				t,
				bareDir,
				worktreeDir,
				"feature",
				testCase.relative,
			)

			root, linked, err := ActiveWorktreeRoot(nested)
			if err != nil || !linked || root != worktreeDir {
				t.Fatalf(
					"ActiveWorktreeRoot = %q, %t, %v, want %q, true",
					root,
					linked,
					err,
					worktreeDir,
				)
			}
			registry, err := NewRegistry(nested, mustRunnerRegistry(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			if registry.WorktreeRoot() != worktreeDir {
				t.Fatalf("registry worktree root = %q, want %q", registry.WorktreeRoot(), worktreeDir)
			}
			discoveryRegistry, err := NewRegistry(base, mustRunnerRegistry(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			projects, _, err := discoveryRegistry.Discover(
				context.Background(),
				Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
			)
			if err != nil {
				t.Fatal(err)
			}
			var linkedProject *Project
			for index := range projects {
				if projects[index].RelPath == "linked" {
					linkedProject = &projects[index]
					break
				}
			}
			if linkedProject == nil || linkedProject.Worktree == nil ||
				linkedProject.Worktree.MainCheckout != "<bare-repository>" {
				t.Fatalf("bare linked project = %#v", linkedProject)
			}
		})
	}
}

//nolint:gocyclo // Table setup explicitly distinguishes case-sensitive filesystems.
func TestFindClassifiesCommonGitDirectoryFromConfig(t *testing.T) {
	const configWorktreeSentinel = "config-worktree-contents-must-not-be-disclosed"

	for _, testCase := range []struct {
		name                 string
		commonDir            func(string) string
		config               func(string, string) string
		wantMain             string
		wantError            string
		commonConfigWorktree string
		relative             bool
		linkedConfigWorktree bool
	}{
		{
			name: "ordinary-dot-git-non-bare",
			commonDir: func(base string) string {
				return filepath.Join(base, "main", ".git")
			},
			config:   func(string, string) string { return "[core]\n\tbare = false\n" },
			wantMain: "main",
		},
		{
			name: "bare-custom-name",
			commonDir: func(base string) string {
				return filepath.Join(base, "repository.git")
			},
			config:   func(string, string) string { return "[core]\n\tbare = true\n" },
			wantMain: bareRepositoryMainCheckout,
		},
		{
			name: "bare-named-dot-git",
			commonDir: func(base string) string {
				return filepath.Join(base, "bare-container", ".git")
			},
			config:   func(string, string) string { return "[core]\n\tbare = true\n" },
			wantMain: bareRepositoryMainCheckout,
		},
		{
			name: "separate-git-dir-relative-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "metadata.git")
			},
			config: func(commonDir, mainDir string) string {
				relative, err := filepath.Rel(commonDir, mainDir)
				if err != nil {
					t.Fatal(err)
				}
				return "[core]\n\tbare = false\n\tworktree = " + filepath.ToSlash(relative) + "\n"
			},
			wantMain: "main",
			relative: true,
		},
		{
			name: "separate-git-dir-absolute-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "absolute-metadata.git")
			},
			config: func(_ string, mainDir string) string {
				return "[core]\n\tbare = false\n\tworktree = " + filepath.ToSlash(mainDir) + "\n"
			},
			wantMain: "main",
		},
		{
			name: "worktree-config-extension-without-main-config-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "main", ".git")
			},
			config: func(string, string) string {
				return "[core]\n\tbare = false\n[extensions]\n\tworktreeConfig = true\n"
			},
			wantMain: "main",
		},
		{
			name: "worktree-config-extension-with-main-config-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "main", ".git")
			},
			config: func(string, string) string {
				return "[core]\n\tbare = false\n[extensions]\n\tworktreeConfig = true\n"
			},
			wantError:            "per-worktree configuration",
			commonConfigWorktree: "config.worktree",
		},
		{
			name: "worktree-config-extension-with-alternate-case-main-config-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "main", ".git")
			},
			config: func(string, string) string {
				return "[core]\n\tbare = false\n[extensions]\n\tworktreeConfig = true\n"
			},
			wantError:            "per-worktree configuration",
			commonConfigWorktree: "Config.worktree",
		},
		{
			name: "worktree-config-extension-with-linked-config-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "main", ".git")
			},
			config: func(string, string) string {
				return "[core]\n\tbare = false\n[extensions]\n\tworktreeConfig = true\n"
			},
			wantMain:             "main",
			linkedConfigWorktree: true,
		},
		{
			name: "missing-core-bare",
			commonDir: func(base string) string {
				return filepath.Join(base, "missing-bare.git")
			},
			config: func(commonDir, mainDir string) string {
				relative, err := filepath.Rel(commonDir, mainDir)
				if err != nil {
					t.Fatal(err)
				}
				return "[core]\n\tworktree = " + filepath.ToSlash(relative) + "\n"
			},
			wantError: "missing required core.bare",
		},
		{
			name: "invalid-core-bare",
			commonDir: func(base string) string {
				return filepath.Join(base, "invalid-bare.git")
			},
			config:    func(string, string) string { return "[core]\n\tbare = maybe\n" },
			wantError: "unsupported boolean value",
		},
		{
			name: "custom-non-bare-missing-worktree",
			commonDir: func(base string) string {
				return filepath.Join(base, "missing-worktree.git")
			},
			config:    func(string, string) string { return "[core]\n\tbare = false\n" },
			wantError: "missing required core.worktree",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			base := canonicalTempDir(t)
			mainDir := filepath.Join(base, "main")
			worktreeDir := filepath.Join(base, "linked")
			commonDir := testCase.commonDir(base)
			writeFile(t, filepath.Join(mainDir, "justfile"), "main")
			writeFile(t, filepath.Join(worktreeDir, "justfile"), "linked")
			writeConfiguredCommonWorktreeMarkers(
				t,
				commonDir,
				worktreeDir,
				"feature",
				testCase.config(commonDir, mainDir),
				testCase.relative,
			)
			if testCase.commonConfigWorktree != "" {
				writeFile(
					t,
					filepath.Join(commonDir, testCase.commonConfigWorktree),
					configWorktreeSentinel,
				)
				if testCase.commonConfigWorktree != "config.worktree" {
					_, statErr := os.Lstat(filepath.Join(commonDir, "config.worktree"))
					if errors.Is(statErr, os.ErrNotExist) {
						t.Skip("filesystem is case-sensitive; alternate-case config.worktree is not applicable")
					}
					if statErr != nil {
						t.Fatalf("inspect alternate-case config.worktree: %v", statErr)
					}
				}
			}
			if testCase.linkedConfigWorktree {
				writeFile(
					t,
					filepath.Join(commonDir, "worktrees", "feature", "config.worktree"),
					configWorktreeSentinel,
				)
			}

			registry, err := NewRegistry(base, mustRunnerRegistry(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			project, findErr := registry.Find(context.Background(), "linked", testCallDeadline())
			if findErr != nil {
				t.Fatal(findErr)
			}
			if testCase.wantError != "" {
				issue := project.Errors[worktreeIssue]
				if !strings.Contains(issue, testCase.wantError) {
					t.Fatalf("worktree issue = %q, want %q", issue, testCase.wantError)
				}
				if strings.Contains(issue, configWorktreeSentinel) {
					t.Fatalf("worktree issue disclosed config.worktree contents: %q", issue)
				}
				return
			}
			if project.Worktree == nil || project.Worktree.MainCheckout != testCase.wantMain {
				t.Fatalf("worktree annotation = %#v, want %q", project.Worktree, testCase.wantMain)
			}
		})
	}
}

func TestFindRejectsSymlinkedCustomCommonGitDirectory(t *testing.T) {
	base := canonicalTempDir(t)
	worktreeDir := filepath.Join(base, "linked")
	realCommonDir := filepath.Join(base, "real.git")
	aliasCommonDir := filepath.Join(base, "alias.git")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "linked")
	writeConfiguredCommonWorktreeMarkers(
		t,
		realCommonDir,
		worktreeDir,
		"feature",
		"[core]\n\tbare = true\n",
		false,
	)
	if err := os.Symlink(realCommonDir, aliasCommonDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	writeFile(
		t,
		filepath.Join(worktreeDir, ".git"),
		"gitdir: "+filepath.Join(aliasCommonDir, "worktrees", "feature")+"\n",
	)
	registry, err := NewRegistry(base, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	project, err := registry.Find(context.Background(), "linked", testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if issue := project.Errors[worktreeIssue]; !strings.Contains(issue, "unsafe or missing") {
		t.Fatalf("worktree issue = %q, want symlink rejection", issue)
	}
}

func TestReadGitCoreConfigRejectsOversizedFile(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config")
	writeFile(t, configPath, strings.Repeat("#", maxGitConfigBytes+1))

	_, err := readGitCoreConfig(configPath)
	wantError := fmt.Sprintf(
		"git config %q exceeds %d bytes",
		configPath,
		maxGitConfigBytes,
	)
	if err == nil || err.Error() != wantError {
		t.Fatalf("readGitCoreConfig error = %v, want %q", err, wantError)
	}
}

func TestReadGitCoreConfigRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	targetPath := filepath.Join(root, "valid-config")
	writeFile(t, targetPath, "[core]\n\tbare = false\n")
	configPath := filepath.Join(root, "config")
	if err := os.Symlink(targetPath, configPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := readGitCoreConfig(configPath)
	wantError := fmt.Sprintf(
		"git config %q is not a regular non-symlink file",
		configPath,
	)
	if err == nil || err.Error() != wantError {
		t.Fatalf("readGitCoreConfig error = %v, want %q", err, wantError)
	}
}

func TestParseGitCoreConfigRejectsAmbiguousClassification(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		config     string
		wantError  string
		wantAbsent string
	}{
		{
			name:      "duplicate-bare",
			config:    "[core]\n\tbare = true\n\tBARE = true\n",
			wantError: "duplicate core.bare",
		},
		{
			name:      "duplicate-worktree",
			config:    "[core]\n\tbare = false\n\tworktree = one\n\tWORKTREE = two\n",
			wantError: "duplicate core.worktree",
		},
		{
			name:      "conflicting-bare-and-worktree",
			config:    "[core]\n\tbare = true\n\tworktree = ..\n",
			wantError: "conflicting core.bare=true and core.worktree",
		},
		{
			name:      "include",
			config:    "[core]\n\tbare = false\n[include]\n\tpath = other\n",
			wantError: "include-driven config is unsupported",
		},
		{
			name:      "conditional-include",
			config:    "[includeIf \"gitdir:~/work/\"]\n\tpath = other\n[core]\n\tbare = false\n",
			wantError: "include-driven config is unsupported",
		},
		{
			name:      "ambiguous-section",
			config:    "[core\n\tbare = false\n",
			wantError: "invalid section header",
		},
		{
			name:       "invalid-section-name-redacted",
			config:     "[section-name-must-not-leak!]\n",
			wantError:  "invalid section name",
			wantAbsent: "section-name-must-not-leak",
		},
		{
			name:       "invalid-variable-name-redacted",
			config:     "[core]\n\tvariable-name-must-not-leak! = true\n",
			wantError:  "invalid variable name",
			wantAbsent: "variable-name-must-not-leak",
		},
		{
			name:       "unsupported-boolean-redacted",
			config:     "[core]\n\tbare = boolean-value-must-not-leak\n",
			wantError:  "unsupported boolean value",
			wantAbsent: "boolean-value-must-not-leak",
		},
		{
			name:      "assignment-before-section",
			config:    "bare = false\n[core]\n\tbare = false\n",
			wantError: "line 1: assignment outside a section is unsupported",
		},
		{
			name:      "unsupported-escape",
			config:    "[core]\n\tbare = false\n\tworktree = \"bad\\q\"\n",
			wantError: "unsupported escape sequence",
		},
		{
			name:      "unsupported-continuation",
			config:    "[core]\n\tbare = false\\\n",
			wantError: "line continuation is unsupported",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := parseGitCoreConfig(testCase.config)
			if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Fatalf("parseGitCoreConfig error = %v, want %q", err, testCase.wantError)
			}
			if testCase.wantAbsent != "" && strings.Contains(err.Error(), testCase.wantAbsent) {
				t.Fatalf("parseGitCoreConfig error disclosed config contents: %v", err)
			}
		})
	}
}

func TestFindRedactsConfiguredMainCheckoutResolverError(t *testing.T) {
	const sentinel = "configured-main-checkout-must-not-leak"

	base := canonicalTempDir(t)
	worktreeDir := filepath.Join(base, "linked")
	commonDir := filepath.Join(base, "metadata.git")
	unreadableDir := filepath.Join(base, sentinel)
	mainDir := filepath.Join(unreadableDir, "main")
	if err := os.MkdirAll(mainDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableDir, 0); err != nil {
		t.Skipf("cannot make configured main checkout unusable: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(unreadableDir, 0o750); err != nil {
			t.Errorf("restore configured main checkout permissions: %v", err)
		}
	})
	if _, err := os.ReadDir(unreadableDir); err == nil {
		t.Skip("directory permissions do not make configured main checkout unusable")
	}
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "linked")
	writeConfiguredCommonWorktreeMarkers(
		t,
		commonDir,
		worktreeDir,
		"feature",
		"[core]\n\tbare = false\n\tworktree = "+mainDir+"\n",
		false,
	)

	registry, err := NewRegistry(base, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	project, findErr := registry.Find(context.Background(), "linked", testCallDeadline())
	if findErr != nil {
		t.Fatal(findErr)
	}
	issue := project.Errors[worktreeIssue]
	if strings.Contains(issue, sentinel) {
		t.Fatalf("worktree issue disclosed configured main checkout: %q", issue)
	}
	if !strings.Contains(issue, "validate configured main checkout") {
		t.Fatalf("worktree issue = %q, want configured checkout validation error", issue)
	}
}

func TestActiveWorktreeRootStopsAtNestedRepositoryBoundary(t *testing.T) {
	for _, markerKind := range []string{"directory", "file"} {
		t.Run(markerKind, func(t *testing.T) {
			base := canonicalTempDir(t)
			mainDir := filepath.Join(base, "main")
			worktreeDir := filepath.Join(base, "linked")
			nestedRepo := filepath.Join(worktreeDir, "nested-repository")
			selectedDir := filepath.Join(nestedRepo, "service")
			writeFile(t, filepath.Join(selectedDir, "justfile"), "nested")
			writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
			switch markerKind {
			case "directory":
				if err := os.Mkdir(filepath.Join(nestedRepo, ".git"), 0o750); err != nil {
					t.Fatal(err)
				}
			case "file":
				submoduleGitDir := filepath.Join(mainDir, ".git", "modules", "nested-repository")
				writeFile(
					t,
					filepath.Join(nestedRepo, ".git"),
					"gitdir: "+submoduleGitDir+"\n",
				)
			}

			root, linked, err := ActiveWorktreeRoot(selectedDir)
			if err != nil || linked || root != "" {
				t.Fatalf(
					"ActiveWorktreeRoot = %q, %t, %v, want empty, false",
					root,
					linked,
					err,
				)
			}
		})
	}
}

func TestActiveWorktreeRootKeepsStandaloneCheckoutNonLinked(t *testing.T) {
	root := canonicalTempDir(t)
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	if got, linked, err := ActiveWorktreeRoot(root); err != nil || linked || got != "" {
		t.Fatalf("ActiveWorktreeRoot = %q, %t, %v, want empty, false", got, linked, err)
	}
}

func TestDiscoverSupportsRelativeWorktreeMarkers(t *testing.T) {
	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeRelativeWorktreeMarkers(t, mainDir, worktreeDir, "feature")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		"project",
		"project/.wt/feature",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
}

func TestActiveWorktreeRootRejectsMalformedAndUnsafeMarkers(t *testing.T) {
	t.Run("malformed active marker", func(t *testing.T) {
		worktreeDir := filepath.Join(canonicalTempDir(t), "linked")
		writeFile(t, filepath.Join(worktreeDir, ".git"), "gitdir: first\nsecond\n")
		if _, _, err := ActiveWorktreeRoot(worktreeDir); err == nil ||
			!strings.Contains(err.Error(), "must contain one line") {
			t.Fatalf("ActiveWorktreeRoot error = %v, want malformed marker error", err)
		}
	})

	t.Run("mismatched registry back-reference", func(t *testing.T) {
		base := canonicalTempDir(t)
		mainDir := filepath.Join(base, "main")
		worktreeDir := filepath.Join(base, "linked")
		writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
		writeFile(
			t,
			filepath.Join(mainDir, ".git", "worktrees", "feature", "gitdir"),
			filepath.Join(base, "other", ".git")+"\n",
		)
		if _, _, err := ActiveWorktreeRoot(worktreeDir); err == nil ||
			!strings.Contains(err.Error(), "back-reference") {
			t.Fatalf("ActiveWorktreeRoot error = %v, want unsafe back-reference error", err)
		}
	})

	t.Run("symlink active marker", func(t *testing.T) {
		base := canonicalTempDir(t)
		worktreeDir := filepath.Join(base, "linked")
		writeFile(t, filepath.Join(base, "marker"), "gitdir: invalid\n")
		if err := os.MkdirAll(worktreeDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(
			filepath.Join(base, "marker"),
			filepath.Join(worktreeDir, ".git"),
		); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, _, err := ActiveWorktreeRoot(worktreeDir); err == nil ||
			!strings.Contains(err.Error(), "not a regular file or directory") {
			t.Fatalf("ActiveWorktreeRoot error = %v, want symlink rejection", err)
		}
	})
}

func TestDiscoverRejectsRegisteredWorktreeOutsideWorkspace(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	externalWorktree := t.TempDir()
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(externalWorktree, "justfile"), "external")
	writeWorktreeMarkers(t, mainDir, externalWorktree, "external")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{"project"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
}

func TestDiscoverRejectsWorktreeWithMismatchedBackReference(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "stale")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "stale")
	wrongEntry := filepath.Join(mainDir, ".git", "worktrees", "other")
	writeFile(t, filepath.Join(worktreeDir, ".git"), "gitdir: "+wrongEntry+"\n")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{"project"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
}

func TestDiscoverRejectsWorktreeBackReferenceThroughSymlinkAlias(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
	mainAlias := filepath.Join(root, "project-alias")
	if err := os.Symlink(mainDir, mainAlias); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}
	writeFile(
		t,
		filepath.Join(worktreeDir, ".git"),
		"gitdir: "+filepath.Join(mainAlias, ".git", "worktrees", "feature")+"\n",
	)

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{"project"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
}

func TestDiscoverDeduplicatesWalkedAndAdmittedWorktree(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline:  testCallDeadline(),
			Path:          ".",
			MaxDepth:      MaxDepthUnlimited,
			IncludeHidden: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		"project",
		"project/.wt/feature",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
}

func TestDiscoverDoesNotAnnotateWalkedWorktreeWithMismatchedBackReference(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "stale")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "stale")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "stale")
	wrongGitFile := filepath.Join(mainDir, ".wt", "other", ".git")
	writeFile(t, filepath.Join(entryDir, "gitdir"), wrongGitFile+"\n")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline:  testCallDeadline(),
			Path:          ".",
			MaxDepth:      MaxDepthUnlimited,
			IncludeHidden: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		"project",
		"project/.wt/stale",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
	if worktree := projectAt(t, projects, "project/.wt/stale").Worktree; worktree != nil {
		t.Fatalf("stale worktree annotation = %#v, want nil", worktree)
	}
}

func TestDiscoverDoesNotAnnotateCandidateThroughSymlinkAlias(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
	candidateAlias := filepath.Join(root, "candidate-alias")
	if err := os.Symlink(worktreeDir, candidateAlias); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "feature")
	writeFile(t, filepath.Join(entryDir, "gitdir"), filepath.Join(candidateAlias, ".git")+"\n")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline:  testCallDeadline(),
			Path:          ".",
			MaxDepth:      MaxDepthUnlimited,
			IncludeHidden: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		"project",
		"project/.wt/feature",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
	if worktree := projectAt(t, projects, "project/.wt/feature").Worktree; worktree != nil {
		t.Fatalf("aliased worktree annotation = %#v, want nil", worktree)
	}
}

func TestDiscoverReportsWorktreeClassificationFailureOnProject(t *testing.T) {
	const configSentinel = "git-config-content-must-not-be-disclosed"

	root := canonicalTempDir(t)
	mainDir := filepath.Join(root, "main")
	worktreeDir := filepath.Join(root, "linked")
	healthyDir := filepath.Join(root, "healthy")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "linked")
	writeFile(t, filepath.Join(healthyDir, "justfile"), "healthy")
	writeConfiguredCommonWorktreeMarkers(
		t,
		filepath.Join(mainDir, ".git"),
		worktreeDir,
		"feature",
		"[core]\n\tbare = "+configSentinel+"\n",
		false,
	)

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: ".", MaxDepth: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := projectPaths(projects)
	want := []string{"healthy", "linked", "main"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
	linked := projectAt(t, projects, "linked")
	issue := linked.Errors[worktreeIssue]
	if linked.Status != "error" || !strings.Contains(issue, "unsupported boolean value") {
		t.Fatalf("linked project = %#v, want worktree classification error", linked)
	}
	if strings.Contains(issue, configSentinel) {
		t.Fatalf("worktree issue disclosed git config contents: %q", issue)
	}
	healthy := projectAt(t, projects, "healthy")
	if healthy.Status != "ready" || len(healthy.Errors) != 0 {
		t.Fatalf("healthy project = %#v, want ready without errors", healthy)
	}
}

func TestDiscoverReturnsWorktreeDirectoryInspectionError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are required for this error path")
	}
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	gitDir := filepath.Join(mainDir, ".git")
	worktreesDir := filepath.Join(gitDir, "worktrees")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreesDir, "placeholder"), "metadata")
	if err := os.Chmod(gitDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(gitDir, 0o750); err != nil {
			t.Errorf("restore git directory permissions: %v", err)
		}
	})
	if _, err := os.Lstat(worktreesDir); err == nil {
		t.Skip("filesystem permits traversal through a mode-zero directory")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("probe worktree registry: %v", err)
	}

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = registry.Discover(
		context.Background(),
		Filter{
			CallDeadline: testCallDeadline(),
			Path:         ".",
			MaxDepth:     1,
		},
	)
	if err == nil {
		t.Fatal("Discover succeeded with an unreadable worktree registry")
	}
	if !errors.Is(err, os.ErrPermission) ||
		!strings.Contains(err.Error(), "git worktree registry") {
		t.Fatalf("Discover error = %v, want contextual permission error", err)
	}
}

func TestDiscoverReturnsWorktreeMarkerReadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are required for this error path")
	}
	root := t.TempDir()
	mainDir := filepath.Join(root, "project")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, mainDir, worktreeDir, "feature")
	marker := filepath.Join(mainDir, ".git", "worktrees", "feature", "gitdir")
	if err := os.Chmod(marker, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(marker, 0o600); err != nil {
			t.Errorf("restore registry marker permissions: %v", err)
		}
	})
	if _, err := os.ReadFile(marker); err == nil {
		t.Skip("filesystem permits reading a mode-zero file")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("probe registry marker: %v", err)
	}

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = registry.Discover(
		context.Background(),
		Filter{
			CallDeadline: testCallDeadline(),
			Path:         ".",
			MaxDepth:     1,
		},
	)
	if err == nil {
		t.Fatal("Discover succeeded with an unreadable registry marker")
	}
	if !errors.Is(err, os.ErrPermission) ||
		!strings.Contains(err.Error(), "git worktree entry") {
		t.Fatalf("Discover error = %v, want contextual permission error", err)
	}
}

func TestFindReportsWorktreeMarkerReadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are required for this error path")
	}
	root := t.TempDir()
	worktreeDir := filepath.Join(root, "linked")
	externalMain := t.TempDir()
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, externalMain, worktreeDir, "linked")
	marker := filepath.Join(worktreeDir, ".git")
	if err := os.Chmod(marker, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(marker, 0o600); err != nil {
			t.Errorf("restore worktree marker permissions: %v", err)
		}
	})
	if _, err := os.ReadFile(marker); err == nil {
		t.Skip("filesystem permits reading a mode-zero file")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("probe worktree marker: %v", err)
	}

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	project, err := registry.Find(context.Background(), "linked", testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if issue := project.Errors[worktreeIssue]; !strings.Contains(issue, "read marker") {
		t.Fatalf("worktree issue = %q, want contextual permission error", issue)
	}
}

func TestFindRejectsSymlinkedCommonGitDirectory(t *testing.T) {
	root := t.TempDir()
	externalMain := t.TempDir()
	mainLink := filepath.Join(root, "main-link")
	if err := os.Symlink(externalMain, mainLink); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}
	worktreeDir := filepath.Join(root, "linked")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeFile(t, filepath.Join(externalMain, ".git", "config"), "[core]\n\tbare = false\n")
	writeFile(
		t,
		filepath.Join(externalMain, ".git", "worktrees", "linked", "gitdir"),
		filepath.Join(worktreeDir, ".git")+"\n",
	)
	writeFile(
		t,
		filepath.Join(worktreeDir, ".git"),
		"gitdir: "+filepath.Join(mainLink, ".git", "worktrees", "linked")+"\n",
	)

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	project, err := registry.Find(context.Background(), "linked", testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if issue := project.Errors[worktreeIssue]; !strings.Contains(issue, "unsafe or missing") {
		t.Fatalf("worktree issue = %q, want symlink rejection", issue)
	}
}

func TestFindRejectsInternalRegistryThroughSymlink(t *testing.T) {
	root := t.TempDir()
	mainDir := filepath.Join(root, "main")
	worktreeDir := filepath.Join(root, "linked")
	externalGitDir := t.TempDir()
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(externalGitDir, "config"), "[core]\n\tbare = false\n")
	if err := os.Symlink(externalGitDir, filepath.Join(mainDir, ".git")); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeFile(
		t,
		filepath.Join(externalGitDir, "worktrees", "linked", "gitdir"),
		filepath.Join(worktreeDir, ".git")+"\n",
	)
	writeFile(
		t,
		filepath.Join(worktreeDir, ".git"),
		"gitdir: "+filepath.Join(mainDir, ".git", "worktrees", "linked")+"\n",
	)

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	project, err := registry.Find(context.Background(), "linked", testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if issue := project.Errors[worktreeIssue]; !strings.Contains(issue, "unsafe or missing") {
		t.Fatalf("worktree issue = %q, want symlink rejection", issue)
	}
}

func TestDiscoverUsesWindowsFilesystemIdentityForWorktreePaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows case-insensitive path identity is required")
	}
	root := t.TempDir()
	mainDir := filepath.Join(root, "ProjectCase")
	worktreeDir := filepath.Join(mainDir, ".wt", "FeatureCase")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "FeatureCase")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, filepath.Join(mainDir, ".git", "config"), "[core]\n\tbare = false\n")
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeFile(
		t,
		filepath.Join(entryDir, "gitdir"),
		strings.ToUpper(filepath.Join(worktreeDir, ".git"))+"\n",
	)
	writeFile(
		t,
		filepath.Join(worktreeDir, ".git"),
		"gitdir: "+strings.ToUpper(entryDir)+"\n",
	)

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{
			CallDeadline:  testCallDeadline(),
			Path:          ".",
			MaxDepth:      MaxDepthUnlimited,
			IncludeHidden: true,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{
		"ProjectCase",
		"ProjectCase/.wt/FeatureCase",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
	worktree := projectAt(t, projects, "ProjectCase/.wt/FeatureCase").Worktree
	if worktree == nil || worktree.MainCheckout != "ProjectCase" {
		t.Fatalf("worktree annotation = %#v, want main checkout ProjectCase", worktree)
	}
}

func TestWindowsPathResolutionRejectsAmbiguousCaseFold(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows case-fold resolution is required")
	}
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	upperVariant := filepath.Join(parent, "Feature")
	lowerVariant := filepath.Join(parent, "feature")
	if err := os.MkdirAll(upperVariant, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lowerVariant, 0o750); err != nil {
		t.Fatal(err)
	}
	upperInfo, err := os.Lstat(upperVariant)
	if err != nil {
		t.Fatal(err)
	}
	lowerInfo, err := os.Lstat(lowerVariant)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(upperInfo, lowerInfo) {
		t.Skip("temporary directory is not case-sensitive")
	}

	resolver := newPathResolver(context.Background())
	resolved, state, err := resolver.resolveWithin(
		parent,
		upperVariant,
		resolvedDirectory,
	)
	if err != nil {
		t.Fatal(err)
	}
	if state != pathResolved || resolved != upperVariant {
		t.Fatalf("exact path resolution = (%q, %d), want %q", resolved, state, upperVariant)
	}
	ambiguous := filepath.Join(parent, "FEATURE")
	resolved, state, err = resolver.resolveWithin(parent, ambiguous, resolvedDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if state != pathAmbiguous || resolved != "" {
		t.Fatalf("folded path resolution = (%q, %d), want ambiguous", resolved, state)
	}
}

func TestFindRejectsAlternateCaseGitRegistryComponentsOnCaseSensitiveWindows(
	t *testing.T,
) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows case-sensitive path identity is required")
	}
	testCases := []struct {
		canonicalParent func(string) string
		alternateParent func(string) string
		entryDir        func(string) string
		name            string
	}{
		{
			name: "git directory",
			canonicalParent: func(mainDir string) string {
				return filepath.Join(mainDir, ".git")
			},
			alternateParent: func(mainDir string) string {
				return filepath.Join(mainDir, ".GIT")
			},
			entryDir: func(mainDir string) string {
				return filepath.Join(mainDir, ".GIT", "worktrees", "linked")
			},
		},
		{
			name: "worktrees directory",
			canonicalParent: func(mainDir string) string {
				return filepath.Join(mainDir, ".git", "worktrees")
			},
			alternateParent: func(mainDir string) string {
				return filepath.Join(mainDir, ".git", "WORKTREES")
			},
			entryDir: func(mainDir string) string {
				return filepath.Join(mainDir, ".git", "WORKTREES", "linked")
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			mainDir := filepath.Join(root, "main")
			worktreeDir := filepath.Join(root, "linked")
			canonicalParent := testCase.canonicalParent(mainDir)
			alternateParent := testCase.alternateParent(mainDir)
			canonicalRegistry := filepath.Join(mainDir, ".git", "worktrees")
			if err := os.MkdirAll(canonicalRegistry, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(testCase.entryDir(mainDir), 0o750); err != nil {
				t.Fatal(err)
			}
			canonicalInfo, err := os.Lstat(canonicalParent)
			if err != nil {
				t.Fatal(err)
			}
			alternateInfo, err := os.Lstat(alternateParent)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(canonicalInfo, alternateInfo) {
				t.Skip("temporary directory is not case-sensitive")
			}
			writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
			writeFile(
				t,
				filepath.Join(testCase.entryDir(mainDir), "gitdir"),
				filepath.Join(worktreeDir, ".git")+"\n",
			)
			writeFile(
				t,
				filepath.Join(worktreeDir, ".git"),
				"gitdir: "+testCase.entryDir(mainDir)+"\n",
			)

			registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			project, err := registry.Find(context.Background(), "linked", testCallDeadline())
			if err != nil {
				t.Fatal(err)
			}
			if project.Worktree != nil {
				t.Fatalf("worktree annotation = %#v, want nil", project.Worktree)
			}
		})
	}
}

func TestDiscoverRejectsAlternateCaseWorktreeMarkerOnCaseSensitiveWindows(
	t *testing.T,
) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows case-sensitive path identity is required")
	}
	root := t.TempDir()
	mainDir := filepath.Join(root, "main")
	worktreeDir := filepath.Join(mainDir, ".wt", "linked")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "linked")
	canonicalMarker := filepath.Join(worktreeDir, ".git")
	alternateMarker := filepath.Join(worktreeDir, ".GIT")
	writeFile(t, filepath.Join(mainDir, "justfile"), "main")
	writeFile(t, canonicalMarker, "gitdir: "+entryDir+"\n")
	writeFile(t, alternateMarker, "gitdir: "+entryDir+"\n")
	canonicalInfo, err := os.Lstat(canonicalMarker)
	if err != nil {
		t.Fatal(err)
	}
	alternateInfo, err := os.Lstat(alternateMarker)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(canonicalInfo, alternateInfo) {
		t.Skip("temporary directory is not case-sensitive")
	}
	writeFile(t, filepath.Join(entryDir, "gitdir"), alternateMarker+"\n")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	projects, _, err := registry.Discover(
		context.Background(),
		Filter{CallDeadline: testCallDeadline(), Path: "main", MaxDepth: 0},
	)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := projectPaths(projects), []string{"main"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("project paths = %#v, want %#v", got, want)
	}
}

func TestFindAnnotatesWorktreeWhoseMainCheckoutIsOutsideWorkspace(t *testing.T) {
	root := canonicalTempDir(t)
	worktreeDir := filepath.Join(root, "linked")
	externalMain := canonicalTempDir(t)
	writeFile(t, filepath.Join(worktreeDir, "justfile"), "worktree")
	writeWorktreeMarkers(t, externalMain, worktreeDir, "linked")
	writeFile(t, filepath.Join(externalMain, ".git", "config"), "[invalid-section\n")

	registry, err := NewRegistry(root, mustRunnerRegistry(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	project, err := registry.Find(context.Background(), "linked", testCallDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if project.Worktree == nil ||
		project.Worktree.MainCheckout != outsideWorkspaceMainCheckout {
		t.Fatalf("worktree annotation = %#v", project.Worktree)
	}
}

func writeWorktreeMarkers(t *testing.T, mainDir, worktreeDir, name string) {
	t.Helper()
	mainDir = canonicalTestPath(t, mainDir)
	worktreeDir = canonicalTestPath(t, worktreeDir)
	entryDir := filepath.Join(mainDir, ".git", "worktrees", name)
	writeFile(t, filepath.Join(mainDir, ".git", "config"), "[core]\n\tbare = false\n")
	writeFile(t, filepath.Join(entryDir, "gitdir"), filepath.Join(worktreeDir, ".git")+"\n")
	writeFile(t, filepath.Join(worktreeDir, ".git"), "gitdir: "+entryDir+"\n")
}

func writeRelativeWorktreeMarkers(t *testing.T, mainDir, worktreeDir, name string) {
	t.Helper()
	mainDir = canonicalTestPath(t, mainDir)
	worktreeDir = canonicalTestPath(t, worktreeDir)
	entryDir := filepath.Join(mainDir, ".git", "worktrees", name)
	writeFile(t, filepath.Join(mainDir, ".git", "config"), "[core]\n\tbare = false\n")
	backReference, err := filepath.Rel(entryDir, filepath.Join(worktreeDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	gitDir, err := filepath.Rel(worktreeDir, entryDir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(entryDir, "gitdir"), backReference+"\n")
	writeFile(t, filepath.Join(worktreeDir, ".git"), "gitdir: "+gitDir+"\n")
}

func writeBareWorktreeMarkers(
	t *testing.T,
	bareDir string,
	worktreeDir string,
	name string,
	relative bool,
) {
	t.Helper()
	writeConfiguredCommonWorktreeMarkers(
		t,
		bareDir,
		worktreeDir,
		name,
		"[core]\n\tbare = true\n",
		relative,
	)
}

func writeConfiguredCommonWorktreeMarkers(
	t *testing.T,
	commonDir string,
	worktreeDir string,
	name string,
	config string,
	relative bool,
) {
	t.Helper()
	commonDir = canonicalTestPath(t, commonDir)
	worktreeDir = canonicalTestPath(t, worktreeDir)
	entryDir := filepath.Join(commonDir, "worktrees", name)
	writeFile(t, filepath.Join(commonDir, "config"), config)
	markerPath := filepath.Join(worktreeDir, ".git")
	gitDirValue := entryDir
	backReference := markerPath
	if relative {
		var err error
		gitDirValue, err = filepath.Rel(worktreeDir, entryDir)
		if err != nil {
			t.Fatal(err)
		}
		backReference, err = filepath.Rel(entryDir, markerPath)
		if err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(entryDir, "gitdir"), backReference+"\n")
	writeFile(t, markerPath, "gitdir: "+gitDirValue+"\n")
}

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func canonicalTestPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := canonicalPathWithMissing(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func testRegistration(candidate runner.Runner) runner.Registration {
	return runnertest.StaticRegistration(
		candidate,
		runner.UnreviewedPermissions("Test", "Runs test tasks."),
	)
}

func (fakeJustRunner) Detect(projectDir string) (bool, error) {
	for _, name := range []string{"justfile", "Justfile", ".justfile"} {
		if info, err := os.Stat(filepath.Join(projectDir, name)); err == nil && !info.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

func (r fakeJustRunner) ListTasks(ctx context.Context, projectDir string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return r.listTasks(projectDir)
}

func (fakeJustRunner) listTasks(projectDir string) ([]runner.Task, error) {
	for _, name := range []string{"justfile", "Justfile", ".justfile"} {
		// #nosec G304 -- test runner reads one of its fixed justfile names below the test project.
		data, err := os.ReadFile(filepath.Join(projectDir, name))
		if err == nil {
			if strings.Contains(string(data), "invalid") {
				return nil, errors.New("invalid justfile")
			}
			return []runner.Task{{ID: "just:task", Runner: "just", Name: "task"}}, nil
		}
	}
	return nil, errors.New("justfile disappeared")
}

func (fakeJustRunner) BuildCommand(
	ctx context.Context,
	_ string,
	_ runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, errors.New("not used")
}

//nolint:govet // Embedded runner keeps the test double compact.
type countingFakeJustRunner struct {
	calls *int
	fakeJustRunner
}

func (r countingFakeJustRunner) ListTasks(
	ctx context.Context,
	projectDir string,
) ([]runner.Task, error) {
	*r.calls++
	return r.fakeJustRunner.ListTasks(ctx, projectDir)
}

type fakeMakeRunner struct{}

func (fakeMakeRunner) Name() string { return "make" }

func (fakeMakeRunner) Detect(projectDir string) (bool, error) {
	info, err := os.Lstat(filepath.Join(projectDir, "Makefile"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect Makefile: %w", err)
	}
	return info.Mode().IsRegular(), nil
}

func (fakeMakeRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return []runner.Task{{ID: "make:task", Runner: "make", Name: "task"}}, nil
}

func (fakeMakeRunner) BuildCommand(
	ctx context.Context,
	_ string,
	_ runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, errors.New("not used")
}

// unavailableToolRunner stands for a runner whose build tool is not installed
// on this host.
type unavailableToolRunner struct{ fakeMakeRunner }

func (unavailableToolRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("find the Make binary: %w", runner.ErrToolUnavailable)
}

// detectUnavailableToolRunner stands for a runner that cannot even detect a
// project because its build tool is missing, so the warning is the only thing
// the directory contributes.
type detectUnavailableToolRunner struct{ fakeMakeRunner }

func (detectUnavailableToolRunner) Detect(string) (bool, error) {
	return false, fmt.Errorf("find the Make binary: %w", runner.ErrToolUnavailable)
}

// partialFakeMakeRunner stands for a runner that discovers part of a project and
// reports why the rest is missing.
type partialFakeMakeRunner struct{ fakeMakeRunner }

func (r partialFakeMakeRunner) ListTasks(
	ctx context.Context,
	projectDir string,
) ([]runner.Task, error) {
	tasks, err := r.fakeMakeRunner.ListTasks(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	return tasks, errors.New("half of the targets are unreadable")
}

type includingFakeJustRunner struct {
	fakeJustRunner
	included string
}

func (r includingFakeJustRunner) IncludedProjectDirs(
	ctx context.Context,
	_ string,
) ([]string, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return []string{r.included}, nil
}

func writeFile(t testing.TB, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func projectAt(t *testing.T, projects []Project, relPath string) Project {
	t.Helper()
	for _, project := range projects {
		if project.RelPath == relPath {
			return project
		}
	}
	t.Fatalf("project %q not found in %#v", relPath, projects)
	return Project{}
}

func projectPaths(projects []Project) []string {
	paths := make([]string, 0, len(projects))
	for _, project := range projects {
		paths = append(paths, project.RelPath)
	}
	return paths
}

func TestActiveWorktreeMainRootUsesCommonRepositoryClassification(t *testing.T) {
	for _, kind := range []string{"conventional", "absolute", "relative", "bare"} {
		t.Run(kind, func(t *testing.T) {
			base := canonicalTempDir(t)
			main := filepath.Join(base, "main")
			linked := filepath.Join(base, "linked")
			common := filepath.Join(base, "common")
			config := "[core]\n bare = false\n"
			want := main
			switch kind {
			case "conventional":
				common = filepath.Join(main, ".git")
			case "absolute":
				config += " worktree = " + filepath.ToSlash(main) + "\n"
			case "relative":
				config += " worktree = ../main\n"
			case "bare":
				config = "[core]\n bare = true\n"
				want = ""
			}
			if err := os.MkdirAll(main, 0o750); err != nil {
				t.Fatal(err)
			}
			writeConfiguredCommonWorktreeMarkers(t, common, linked, "linked", config, true)
			active, found, err := ResolveActiveWorktree(linked)
			if err != nil || !found || active.Root != linked {
				t.Fatalf("active worktree = %+v, %t, %v", active, found, err)
			}
			// Classification must use the validated git dir, not re-read this marker.
			writeErr := os.WriteFile(filepath.Join(linked, ".git"), []byte("changed"), 0o600)
			if writeErr != nil {
				t.Fatal(writeErr)
			}
			got, err := active.MainRoot()
			if err != nil || got != want {
				t.Fatalf("main checkout = %q, %v, want %q", got, err, want)
			}
		})
	}
}
