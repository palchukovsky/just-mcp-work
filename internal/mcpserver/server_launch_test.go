// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/executor"
	"github.com/palchukovsky/just-mcp-work/internal/runmanager"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/writescope"
)

type warningAndFailureRunner struct {
	handlerRunner
}

type failedStartRunner struct {
	handlerRunner
	executable string
}

func (candidate failedStartRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	cmd, err := candidate.buildCommand(ctx, projectDir, task, args)
	if err != nil {
		return nil, err
	}
	cmd.Path = candidate.executable
	return cmd, nil
}

func TestLaunchFailureReceiptUsesRecordedReason(t *testing.T) {
	for _, tool := range []string{"start_task", "run_task", "start_shell_command"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			missing := filepath.Join(root, "missing-executable")
			server := newRunnerTestServer(t, root, failedStartRunner{executable: missing})
			withMCPClientSession(t, server, func(session *mcp.ClientSession) {
				args := map[string]any{"project_path": ".", "task_id": "fake:echo"}
				if tool == "start_shell_command" {
					block := callToolOutput(t, session, "define_shell_block", map[string]any{
						"argv": []string{missing},
					})
					args = map[string]any{"block_id": block["block_id"]}
				}
				receipt := callToolOutput(t, session, tool, args)
				if receipt["status"] != string(runstore.StatusSpawnError) {
					t.Fatalf("%s = %#v, want spawn_error", tool, receipt)
				}
				runID, ok := receipt["run_id"].(string)
				if !ok || runID == "" {
					t.Fatalf("%s run_id = %#v, want a recorded run", tool, receipt["run_id"])
				}
				_, recorded, err := server.getRun(context.Background(), nil, getRunInput{RunID: runID})
				if err != nil || recorded.Error != nil ||
					(!strings.Contains(recorded.Run.Error, missing) &&
						!strings.Contains(recorded.Run.Error, strconv.Quote(missing))) {
					t.Fatalf("launch error in ledger = %#v, %v", recorded, err)
				}
				status := callToolOutput(t, session, "get_run_status", map[string]any{"run_id": runID})
				if receipt["message"] != recorded.Run.Error || receipt["message"] != status["message"] ||
					receipt["message"] == "Failed to start task" {
					t.Errorf("%s message = %q, status = %q, recorded error = %q",
						tool, receipt["message"], status["message"], recorded.Run.Error)
				}
			})
		})
	}
}

func TestSyncTaskShutdownReceiptUsesRecordedReason(t *testing.T) {
	server := newTaskTimeoutTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	withMCPClientSession(t, server, func(session *mcp.ClientSession) {
		var receipt *mcp.CallToolResult
		var receiptErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			receipt, receiptErr = session.CallTool(ctx, &mcp.CallToolParams{
				Name: "run_task",
				Arguments: map[string]any{
					"project_path": ".",
					"task_id":      "fake:echo",
					"max_wait_ms":  -1,
				},
			})
		}()
		runID := waitForManagedRun(ctx, t, server)
		select {
		case <-done:
			t.Fatal("synchronous task returned before shutdown")
		default:
		}
		server.manager.Shutdown(ctx)
		if err := ctx.Err(); err != nil {
			t.Fatalf("shutdown synchronous task: %v", err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("shutdown synchronous task did not return a receipt")
		}
		output := requireToolOutput(t, "run_task", receipt, receiptErr)
		status := callToolOutput(t, session, "get_run_status", map[string]any{"run_id": runID})
		_, recorded, err := server.getRun(ctx, nil, getRunInput{RunID: runID})
		if err != nil || recorded.Error != nil || recorded.Run.Error == "" {
			t.Fatalf("shutdown reason in ledger = %#v, %v", recorded, err)
		}
		if output["run_id"] != runID || output["status"] != string(runstore.StatusCancelled) ||
			output["message"] != recorded.Run.Error || output["message"] != status["message"] ||
			!strings.Contains(recorded.Run.Error, runmanager.ErrServerShutdown.Error()) {
			t.Errorf("run_task = %#v, status = %#v, recorded shutdown reason = %q",
				output, status, recorded.Run.Error)
		}
	})
}

func waitForManagedRun(ctx context.Context, t *testing.T, server *Server) string {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		page, err := server.store.ListRecent(1)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Runs) == 1 {
			runID := page.Runs[0].Meta.RunID
			if _, live := server.manager.Get(runID); live {
				return runID
			}
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("synchronous task did not start a live run")
		}
	}
}

func (warningAndFailureRunner) ListTasks(ctx context.Context, _ string) ([]runner.Task, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, errors.Join(
		fmt.Errorf("find the fake binary: %w", runner.ErrToolUnavailable),
		errors.New("fake runner failed"),
	)
}

func TestLaunchUnknownTaskIncludesDiscoveryIssue(t *testing.T) {
	for _, tc := range []struct {
		name      string
		candidate runner.Runner
		taskID    string
		suffix    string
		taskCount int
	}{
		{
			name:      "warning",
			candidate: unavailableToolRunner{},
			taskID:    "fake:echo",
			suffix: "; fake discovery warning: find the fake binary: " +
				"runner tool is unavailable",
		},
		{
			name:      "error",
			candidate: issueRunner{name: "fake"},
			taskID:    "fake:echo",
			suffix:    "; fake discovery error: fake runner failed",
		},
		{
			name:      "no issue",
			candidate: handlerRunner{},
			taskID:    "fake:missing",
			taskCount: 1,
		},
		{
			name:      "error then warning",
			candidate: warningAndFailureRunner{},
			taskID:    "fake:echo",
			suffix: "; fake discovery error: fake runner failed" +
				"; fake discovery warning: find the fake binary: runner tool is unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newRunnerTestServer(t, t.TempDir(), tc.candidate)
			_, listed, err := server.listTasks(
				context.Background(),
				nil,
				listTasksInput{ProjectPath: "."},
			)
			if err != nil || len(listed.Tasks) != tc.taskCount {
				t.Fatalf("list_tasks = %#v, %v; want %d tasks", listed, err, tc.taskCount)
			}
			withMCPClientSession(t, server, func(session *mcp.ClientSession) {
				output := callToolOutput(
					t,
					session,
					"run_task",
					map[string]any{
						"project_path": ".",
						"task_id":      tc.taskID,
					},
				)
				if output["status"] != string(runstore.StatusSpawnError) {
					t.Fatalf("run_task = %#v, want a spawn_error receipt", output)
				}
				want := fmt.Sprintf("unknown task_id %q for project %q", tc.taskID, ".") + tc.suffix
				if output["message"] != want {
					t.Fatalf("message = %q, want %q", output["message"], want)
				}
				for _, tool := range []string{"get_run_status", "wait_run", "stop_run"} {
					view := callToolOutput(
						t,
						session,
						tool,
						map[string]any{"run_id": output["run_id"]},
					)
					if view["message"] != want {
						t.Errorf("%s message = %q, want %q", tool, view["message"], want)
					}
					if tool == "stop_run" && view["already_finished"] != true {
						t.Errorf("stop_run already_finished = %v, want true", view["already_finished"])
					}
				}
			})
		})
	}
}

type launchBlockingRunner struct {
	handlerRunner
	entered              chan struct{}
	cache                *runner.DirCacheEntry[bool]
	release              <-chan struct{}
	cancelOnBuild        context.CancelCauseFunc
	versionErr           error
	discovery            bool
	version              bool
	wrapCause            bool
	succeedAfterDeadline bool
}

type blockedDetectRunner struct {
	handlerRunner
	release chan struct{}
	calls   atomic.Int32
}

func (*blockedDetectRunner) Name() string { return "blocked" }

func (r *blockedDetectRunner) Detect(string) (bool, error) {
	r.calls.Add(1)
	<-r.release
	return true, nil
}

func TestLaunchDetectionDeadlineReleasesSlot(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		blocked := &blockedDetectRunner{release: make(chan struct{})}
		defer close(blocked.release)
		server := newRunnerTestServer(t, root, blocked, handlerRunner{})
		server.manager = runmanager.New(nil, 1)
		timeout := int64(50)
		input := runTaskInput{ProjectPath: ".", TaskID: "blocked:echo", TaskTimeoutMS: &timeout}
		want := "blocked project detection for . exceeded its task timeout of 50ms"
		for range 2 {
			_, receipt := server.startTaskRun(t.Context(), input)
			if receipt.Status != runstore.StatusSpawnError || !strings.Contains(receipt.Message, want) {
				t.Fatalf("blocked detection receipt = %+v", receipt)
			}
		}
		input.TaskID = "fake:echo"
		run, receipt := server.startTaskRun(t.Context(), input)
		if run == nil {
			t.Fatalf("healthy runner could not use released slot: %+v", receipt)
		}
		if err := run.Stop(); err != nil {
			t.Fatal(err)
		}
		if calls := blocked.calls.Load(); calls != 1 {
			t.Fatalf("started %d blocked probes, want one", calls)
		}
	})
}

func TestProjectDetectionPreservesCancellationCause(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		blocked := &blockedDetectRunner{release: make(chan struct{})}
		defer close(blocked.release)
		server := newRunnerTestServer(t, root, blocked)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		done := make(chan error, 1)
		go func() {
			_, err := server.workspace.Find(ctx, ".", runner.Deadline{Timeout: time.Minute})
			done <- err
		}()
		synctest.Wait()
		if blocked.calls.Load() != 1 {
			t.Fatal("runner did not enter Detect")
		}
		cause := errors.New("stop project search")
		cancel(cause)
		if err := <-done; !errors.Is(err, cause) {
			t.Fatalf("Find returned %v, want %v", err, cause)
		}
	})
}

type slowDiscoveryRunner struct {
	handlerRunner
	name          string
	hangDir       string
	listDelay     time.Duration
	includedDelay time.Duration
}

func (r slowDiscoveryRunner) Name() string { return r.name }

func (r slowDiscoveryRunner) ListTasks(ctx context.Context, dir string) ([]runner.Task, error) {
	if dir == r.hangDir {
		<-ctx.Done()
		return nil, fmt.Errorf("list tasks: %w", ctx.Err())
	}
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	if err := waitDiscoveryCall(ctx, r.listDelay); err != nil {
		return nil, err
	}
	return []runner.Task{{ID: r.name + ":echo", Runner: r.name, Name: "echo"}}, nil
}

func (r slowDiscoveryRunner) IncludedProjectDirs(ctx context.Context, _ string) ([]string, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return nil, waitDiscoveryCall(ctx, r.includedDelay)
}

func waitDiscoveryCall(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("test discovery call: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func TestListProjectsHealthyScanExceedsCallDeadline(t *testing.T) {
	// Go 1.27.4 testing/synctest: keep TempDir cleanup outside the bubble for Windows retries.
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		server := newRunnerTestServer(t, root, slowDiscoveryRunner{
			name: "fake", listDelay: 250 * time.Millisecond,
		})
		for i := range 6 {
			dir := filepath.Join(root, fmt.Sprintf("project-%d", i))
			if err := os.Mkdir(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		server.listDiscoveryTimeout = time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		started := time.Now()
		result, output, err := server.listProjects(ctx, nil, listProjectsInput{})
		if err != nil || output.Error != nil || (result != nil && result.IsError) {
			t.Fatalf("healthy scan failed: result=%+v, error=%+v, err=%v", result, output.Error, err)
		}
		if len(output.Projects) != 7 || time.Since(started) <= time.Second {
			t.Fatalf("healthy scan = %d projects in %s, want 7 after 1s",
				len(output.Projects), time.Since(started))
		}
	})
}

func newSlowDiscoveryTestServer(t *testing.T, root string) *Server {
	t.Helper()
	return newRunnerTestServer(t, root,
		slowDiscoveryRunner{
			name: "fake", listDelay: 300 * time.Millisecond, includedDelay: 300 * time.Millisecond,
		},
		slowDiscoveryRunner{
			name: "other", listDelay: 300 * time.Millisecond, includedDelay: 300 * time.Millisecond,
		},
	)
}

func TestListTasksHealthyScanExceedsCallDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		server := newSlowDiscoveryTestServer(t, root)
		server.listDiscoveryTimeout = time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		started := time.Now()
		result, output, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: "."})
		if err != nil || output.Error != nil || (result != nil && result.IsError) ||
			len(output.Tasks) != 2 || time.Since(started) <= time.Second {
			t.Fatalf("healthy task scan = %+v, result=%+v, err=%v, elapsed=%s",
				output, result, err, time.Since(started))
		}
	})
}

func TestLaunchHealthyScanExceedsCallDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		server := newSlowDiscoveryTestServer(t, root)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		timeout := int64(1000)
		started := time.Now()
		run, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath: ".", TaskID: "fake:echo", TaskTimeoutMS: &timeout,
		})
		if run == nil {
			t.Fatalf("healthy launch failed: %+v", receipt)
		}
		if err := run.Stop(); err != nil {
			t.Fatal(err)
		}
		if receipt.Status == runstore.StatusSpawnError || time.Since(started) <= time.Second {
			t.Fatalf("healthy launch = %+v in %s, want task start after 1s", receipt, time.Since(started))
		}
	})
}

func (r *launchBlockingRunner) RunnerVersion(ctx context.Context) (string, error) {
	if !r.version || r.versionErr != nil {
		if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
			return "", err
		}
	}
	if r.versionErr != nil {
		return "discarded-test-version", r.versionErr
	}
	if r.version {
		close(r.entered)
		<-ctx.Done()
		if r.succeedAfterDeadline {
			return "late-test", nil
		}
		if r.wrapCause {
			return "", fmt.Errorf("runner version: %w", context.Cause(ctx))
		}
		return "", fmt.Errorf("runner version: %w", ctx.Err())
	}
	return "test", nil
}

func (r *launchBlockingRunner) Detect(dir string) (bool, error) {
	if r.discovery && r.succeedAfterDeadline {
		return true, nil
	}
	return r.handlerRunner.Detect(dir)
}

func (r *launchBlockingRunner) ListTasks(ctx context.Context, dir string) ([]runner.Task, error) {
	if r.discovery {
		close(r.entered)
		<-ctx.Done()
		if !r.succeedAfterDeadline {
			if r.wrapCause {
				return nil, fmt.Errorf("list tasks: %w", context.Cause(ctx))
			}
			return nil, fmt.Errorf("list tasks: %w", ctx.Err())
		}
		return r.listTasks()
	}
	return r.handlerRunner.ListTasks(ctx, dir)
}

func (r *launchBlockingRunner) BuildCommand(
	ctx context.Context,
	dir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	if r.cancelOnBuild != nil {
		if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
			return nil, err
		}
		r.cancelOnBuild(errors.New("cancelled after command construction"))
		return r.buildCommand(ctx, dir, task, args)
	}
	if r.versionErr != nil || r.succeedAfterDeadline && (r.discovery || r.version) {
		return (taskTimeoutRunner{handlerRunner: r.handlerRunner}).BuildCommand(ctx, dir, task, args)
	}
	close(r.entered)
	if r.cache != nil {
		if err := r.cache.Lock(ctx); err != nil {
			return nil, fmt.Errorf("wait for discovery cache: %w", err)
		}
		defer r.cache.Unlock()
		return r.handlerRunner.BuildCommand(ctx, dir, task, args)
	}
	if r.release != nil {
		<-r.release
		return nil, fmt.Errorf("wait for launch release: %w", context.Cause(ctx))
	}
	<-ctx.Done()
	if r.succeedAfterDeadline {
		return r.buildCommand(ctx, dir, task, args)
	}
	if r.wrapCause {
		return nil, fmt.Errorf("build command: %w", context.Cause(ctx))
	}
	return nil, fmt.Errorf("build command: %w", ctx.Err())
}

func TestLaunchCancellationStatusMessages(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{"stop_run", "launch stopped by stop_run"},
		{"shutdown", "server shutdown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &launchBlockingRunner{entered: make(chan struct{})}
			server := newRunnerTestServer(t, t.TempDir(), r)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			withMCPClientSession(t, server, func(session *mcp.ClientSession) {
				var receipt *mcp.CallToolResult
				var receiptErr error
				done := make(chan struct{})
				go func() {
					defer close(done)
					receipt, receiptErr = session.CallTool(ctx, &mcp.CallToolParams{
						Name: "start_task",
						Arguments: map[string]any{
							"project_path": ".",
							"task_id":      "fake:echo",
						},
					})
				}()
				select {
				case <-r.entered:
				case <-ctx.Done():
					t.Fatal("launch did not enter rediscovery")
				}

				want := "rediscovery of task \"fake:echo\": " + tc.reason
				var runID string
				if tc.name == "stop_run" {
					runID = listedLaunchingRunID(t, callToolOutput(t, session, "list_runs", nil))
					stopped := callToolOutput(t, session, "stop_run", map[string]any{"run_id": runID})
					if stopped["status"] != string(runstore.StatusCancelled) {
						t.Fatalf("stop_run = %#v, want cancelled", stopped)
					}
					if stopped["message"] != want {
						t.Errorf("stop_run message = %q, want %q", stopped["message"], want)
					}
				} else {
					server.manager.Shutdown(ctx)
				}
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("cancelled launch did not return a receipt")
				}
				started := requireToolOutput(t, "start_task", receipt, receiptErr)
				if started["status"] != string(runstore.StatusCancelled) ||
					started["message"] != want {
					t.Fatalf("start_task = %#v, want cancelled with message %q", started, want)
				}
				if tc.name == "stop_run" && started["run_id"] != runID {
					t.Fatalf("start_task run_id = %v, want %v", started["run_id"], runID)
				}
				args := map[string]any{"run_id": started["run_id"]}
				for _, tool := range []string{"get_run_status", "wait_run"} {
					view := callToolOutput(t, session, tool, args)
					if view["message"] != started["message"] {
						t.Errorf("%s message = %q, want %q", tool, view["message"], started["message"])
					}
				}
			})
		})
	}
}

func listedLaunchingRunID(t *testing.T, listed map[string]any) string {
	t.Helper()
	runs, ok := listed["runs"].([]any)
	if !ok || len(runs) != 1 {
		t.Fatalf("list_runs = %#v, want one launching run", listed)
	}
	launching, ok := runs[0].(map[string]any)
	if !ok || launching["status"] != string(runstore.StatusRunning) {
		t.Fatalf("listed run = %#v, want running", runs[0])
	}
	runID, ok := launching["run_id"].(string)
	if !ok || runID == "" {
		t.Fatalf("listed run_id = %#v, want a nonempty string", launching["run_id"])
	}
	return runID
}

func TestTaskLaunchAfterShutdownIsRejected(t *testing.T) {
	server := newRunnerTestServer(t, t.TempDir(), handlerRunner{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server.manager.Shutdown(ctx)
	run, receipt := server.startTaskRun(ctx, runTaskInput{
		ProjectPath: ".",
		TaskID:      "fake:echo",
	})
	if run != nil {
		defer func() {
			if err := run.Stop(); err != nil {
				t.Errorf("stop unexpectedly started run: %v", err)
			}
		}()
	}
	if run != nil || receipt.Status != runstore.StatusSpawnError ||
		!strings.Contains(receipt.Message, "server is shutting down") {
		t.Fatalf("launch after shutdown = %#v, want spawn_error naming shutdown", receipt)
	}
	meta, err := server.store.Get(receipt.RunID)
	if err != nil || meta.Status != runstore.StatusSpawnError || meta.PID != 0 {
		t.Fatalf("rejected launch ledger = %#v, %v, want spawn_error without process", meta, err)
	}
}

func TestStartProcessAfterShutdownIsCancelled(t *testing.T) {
	server := newRunnerTestServer(t, t.TempDir(), handlerRunner{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handle, err := server.store.Begin(runstore.Meta{TaskID: "fake:echo"})
	if err != nil {
		t.Fatal(err)
	}
	_, cancelLaunch := context.WithCancelCause(ctx)
	defer cancelLaunch(nil)
	if reserveErr := server.manager.Reserve(handle.Meta.RunID, cancelLaunch); reserveErr != nil {
		t.Fatal(reserveErr)
	}
	defer server.manager.Release(handle.Meta.RunID)
	// Expiry lets shutdown return while this launch is still in its last start window.
	expired, expire := context.WithCancel(ctx)
	expire()
	server.manager.Shutdown(expired)
	cmd, err := (handlerRunner{}).BuildCommand(
		ctx,
		handle.WorktreeRoot(),
		runner.Task{ID: "fake:echo"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	run, receipt := server.startRun(
		context.Background(),
		handle,
		cmd,
		executor.Config{},
		nil,
		nil,
		nil,
	)
	if run != nil {
		defer func() {
			if stopErr := run.Stop(); stopErr != nil {
				t.Errorf("stop unexpectedly started process: %v", stopErr)
			}
		}()
	}
	const message = "start process: server shutdown"
	if run != nil || cmd.Process != nil ||
		receipt.Status != runstore.StatusCancelled || receipt.Message != message {
		t.Fatalf("start after shutdown = %#v, want cancelled without process", receipt)
	}
	assertCancelledLaunchLedger(t, server, receipt)
}

//nolint:gocyclo // Keep refusal, failed persistence and repair in one lifecycle assertion.
func TestStartManagedRunDuringShutdownIsCancelled(t *testing.T) {
	for _, test := range []struct {
		name         string
		failMetadata bool
	}{
		{name: "persisted"},
		{name: "metadata-repair", failMetadata: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.failMetadata && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("directory permissions do not block metadata writes here")
			}
			server := newRunnerTestServer(t, t.TempDir(), handlerRunner{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			handle, err := server.store.Begin(runstore.Meta{TaskID: "test:sleep"})
			if err != nil {
				t.Fatal(err)
			}
			launchCtx, cancelLaunch := context.WithCancelCause(ctx)
			defer cancelLaunch(nil)
			if reserveErr := server.manager.Reserve(handle.Meta.RunID, cancelLaunch); reserveErr != nil {
				t.Fatal(reserveErr)
			}
			defer server.manager.Release(handle.Meta.RunID)
			expired, expire := context.WithCancel(ctx)
			expire()
			server.manager.Shutdown(expired)
			select {
			case <-launchCtx.Done():
			case <-ctx.Done():
				t.Fatal("shutdown did not cancel launch reservation")
			}
			cmd, err := shellCommand(handle.WorktreeRoot(), shellSleepCommand())
			if err != nil {
				t.Fatal(err)
			}
			runDir := filepath.Join(server.store.LogRoot(), handle.Meta.RunID)
			if test.failMetadata {
				if chmodErr := os.Chmod(runDir, 0o500); chmodErr != nil {
					t.Fatal(chmodErr)
				}
				t.Cleanup(func() {
					//nolint:errcheck // Restoring test-directory permissions is best effort.
					_ = os.Chmod(runDir, 0o750)
				})
			}
			// Enter the body already admitted by the gate, after shutdown set closing.
			run, startErr, manageErr := server.startManagedRun(
				handle,
				cmd,
				executor.Config{Timeout: time.Minute, Grace: 10 * time.Millisecond},
			)
			if run == nil {
				t.Fatalf("start managed run returned no run: %v, %v", startErr, manageErr)
			}
			defer func() {
				select {
				case <-run.Done():
					return
				default:
				}
				if stopErr := run.Stop(); stopErr != nil && !run.NeedsMetadataRepair() {
					t.Errorf("stop refused run: %v", stopErr)
				}
			}()
			receipt := server.receiptFor(run.Meta(), nil)
			const message = "start process: server shutdown"
			if receipt.Status != runstore.StatusCancelled || receipt.Message != message {
				t.Fatalf("shutdown receipt = %s / %q, want cancelled / %q",
					receipt.Status, receipt.Message, message)
			}
			if startErr != nil || !errors.Is(manageErr, runmanager.ErrServerShutdown) {
				t.Fatalf("start errors = %v, %v, want only server shutdown", startErr, manageErr)
			}
			if _, tracked := server.manager.Get(receipt.RunID); tracked {
				t.Fatal("refused run must not remain tracked")
			}
			meta := run.Meta()
			if cmd.ProcessState == nil || runstore.ProcessMatches(meta.PID, meta.ProcessIdentity) {
				t.Fatal("refused process survived shutdown cancellation")
			}
			if test.failMetadata {
				if terminal, retained := server.manager.Terminal(receipt.RunID); !retained || terminal != run {
					t.Fatal("refused run was not retained for metadata repair")
				}
				stored, readErr := server.store.Get(receipt.RunID)
				if readErr != nil || stored.Status != runstore.StatusRunning {
					t.Fatalf("ledger before repair = %#v, %v, want stale running metadata", stored, readErr)
				}
				if chmodErr := os.Chmod(runDir, 0o750); chmodErr != nil {
					t.Fatal(chmodErr)
				}
			}
			_, status, statusErr := server.getRunStatus(ctx, nil, getRunStatusInput{RunID: receipt.RunID})
			if statusErr != nil || status.Status != receipt.Status || status.Message != receipt.Message {
				t.Fatalf("status = %#v, %v, want the refused receipt", status, statusErr)
			}
			assertCancelledLaunchLedger(t, server, receipt)
		})
	}
}

func assertCancelledLaunchLedger(t *testing.T, server *Server, receipt runReceipt) {
	t.Helper()
	meta, err := server.store.Get(receipt.RunID)
	if err != nil || meta.Status != runstore.StatusCancelled || meta.Error != receipt.Message {
		t.Fatalf("cancelled process ledger = %#v, %v, want receipt cancellation", meta, err)
	}
}

func TestLaunchCancelledAfterCommandConstruction(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	r := &launchBlockingRunner{cancelOnBuild: cancel}
	server := newRunnerTestServer(t, t.TempDir(), r)
	run, receipt := server.startTaskRun(ctx, runTaskInput{ProjectPath: ".", TaskID: "fake:echo"})
	if run != nil || receipt.Status != runstore.StatusCancelled ||
		!strings.Contains(receipt.Message, "cancelled after command construction") {
		if run != nil {
			if err := run.Stop(); err != nil {
				t.Errorf("stop unexpectedly started run: %v", err)
			}
		}
		t.Fatalf("cancelled constructed command = %#v, want cancelled without starting", receipt)
	}
}

func TestDiscoveryTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config executor.Config
		want   time.Duration
	}{
		{"unlimited", executor.Config{TimeoutUnlimited: true}, 30 * time.Second},
		{"long", executor.Config{Timeout: 15 * time.Minute}, 30 * time.Second},
		{"short", executor.Config{Timeout: 300 * time.Millisecond}, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := discoveryTimeout(tc.config); got != tc.want {
				t.Fatalf("discovery timeout = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestListTasksDiscoveryDeadline(t *testing.T) {
	for _, wrapCause := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrapCause=%t", wrapCause), func(t *testing.T) {
			r := &launchBlockingRunner{
				entered: make(chan struct{}), discovery: true, wrapCause: wrapCause,
			}
			server := newRunnerTestServer(t, t.TempDir(), r)
			server.listDiscoveryTimeout = 50 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, output, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: "."})
			if ctx.Err() != nil {
				t.Fatalf("list_tasks did not return within the test deadline: %v", ctx.Err())
			}
			deadline := `fake task discovery for . exceeded its 50ms deadline`
			want := deadline + ": list tasks: context deadline exceeded"
			if wrapCause {
				want = "list tasks: " + deadline
			}
			if err != nil || (result != nil && result.IsError) ||
				output.Error != nil || output.Errors["fake"] != want || len(output.Tasks) != 0 {
				t.Fatalf(
					"list_tasks deadline = %#v, result=%#v, err=%v, error=%+v, want %q",
					output, result, err, output.Error, want,
				)
			}
		})
	}
}

func TestListProjectsDiscoveryDeadline(t *testing.T) {
	for _, wrapCause := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrapCause=%t", wrapCause), func(t *testing.T) {
			r := &launchBlockingRunner{
				entered: make(chan struct{}), discovery: true, wrapCause: wrapCause,
			}
			server := newRunnerTestServer(t, t.TempDir(), r)
			server.listDiscoveryTimeout = 50 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result, output, err := server.listProjects(ctx, nil, listProjectsInput{})
			if ctx.Err() != nil {
				t.Fatalf("list_projects did not return within the test deadline: %v", ctx.Err())
			}
			deadline := `fake task discovery for . exceeded its 50ms deadline`
			want := deadline + ": list tasks: context deadline exceeded"
			if wrapCause {
				want = "list tasks: " + deadline
			}
			if err != nil || (result != nil && result.IsError) || output.Error != nil ||
				len(output.Projects) != 1 {
				t.Fatalf(
					"list_projects deadline = %#v, result=%#v, err=%v, error=%+v, want %q",
					output, result, err, output.Error, want,
				)
			}
			if project := output.Projects[0]; project.Status != "error" || project.Errors["fake"] != want {
				t.Fatalf("list_projects runner issue = %+v, want %q", project, want)
			}
		})
	}
}

//nolint:gocyclo // Check project, task and launch responses for the same partial scan.
func TestListDiscoveryKeepsHealthyProject(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		for _, name := range []string{"hung", "healthy"} {
			dir := filepath.Join(root, name)
			if err := os.Mkdir(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		server := newRunnerTestServer(t, root, slowDiscoveryRunner{
			name: "fake", hangDir: filepath.Join(root, "hung"),
		})
		server.listDiscoveryTimeout = time.Second
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		result, output, err := server.listProjects(ctx, nil, listProjectsInput{})
		if err != nil || (result != nil && result.IsError) ||
			output.Error != nil || len(output.Projects) != 3 {
			t.Fatalf("partial list_projects = %+v, %v, want all three projects", output, err)
		}
		wantIssue := "fake task discovery for hung exceeded its 1s deadline: " +
			"list tasks: context deadline exceeded"
		for _, project := range output.Projects {
			if project.RelPath == "hung" {
				if project.Status != "error" || project.Errors["fake"] != wantIssue {
					t.Fatalf("hung project = %+v, want runner issue %q", project, wantIssue)
				}
			} else if project.Status != "ready" || len(project.Errors) != 0 {
				t.Fatalf("healthy project changed: %+v", project)
			}
		}
		for _, path := range []string{"healthy", "hung"} {
			result, tasks, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: path})
			if err != nil || (result != nil && result.IsError) || tasks.Error != nil {
				t.Fatalf("list_tasks(%q) = %+v, %v, want no call error", path, tasks, err)
			}
			if path == "healthy" {
				if len(tasks.Tasks) != 1 || tasks.Tasks[0].ID != "fake:echo" || len(tasks.Errors) != 0 {
					t.Fatalf("healthy tasks = %+v, want fake:echo without issues", tasks)
				}
			} else if len(tasks.Tasks) != 0 || tasks.Errors["fake"] != wantIssue {
				t.Fatalf("hung tasks = %+v, want no tasks and runner issue %q", tasks, wantIssue)
			}
		}
		timeout := int64(20)
		run, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath: "hung", TaskID: "fake:echo", TaskTimeoutMS: &timeout,
		})
		want := `unknown task_id "fake:echo" for project "hung"; fake discovery error: ` +
			"fake task discovery for hung exceeded its task timeout of 20ms: " +
			"list tasks: context deadline exceeded"
		if ctx.Err() != nil || run != nil ||
			receipt.Status != runstore.StatusSpawnError || receipt.Message != want {
			t.Fatalf("hung launch = %+v, want spawn_error with %q", receipt, want)
		}
	})
}

func TestListDiscoveryDefaultDeadline(t *testing.T) {
	server := newRunnerTestServer(t, t.TempDir(), &launchBlockingRunner{})
	if server.listDiscoveryTimeout != 30*time.Second {
		t.Fatalf("list discovery timeout = %s, want 30s", server.listDiscoveryTimeout)
	}
}

// Each step of a launch has its own deadline, and enough steps in a row outlast
// the call. The bubble's clock makes the limit exact.
func TestLaunchEndsWithinOneCall(t *testing.T) {
	for _, tool := range []string{"run_task", "start_task"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				hung := make([]runner.Runner, 0, 5)
				for i := range cap(hung) {
					hung = append(hung, slowDiscoveryRunner{name: fmt.Sprintf("hung%d", i), hangDir: root})
				}
				server := newRunnerTestServer(t, root, hung...)
				unlimited, noWait := int64(0), int64(0)
				started := time.Now()
				var receipt runReceipt
				var err error
				if tool == "run_task" {
					_, receipt, err = server.runTask(t.Context(), nil, runTaskInput{
						ProjectPath:   ".",
						TaskID:        "hung0:echo",
						TaskTimeoutMS: &unlimited,
						MaxWaitMS:     &noWait,
					})
				} else {
					_, receipt, err = server.startTask(t.Context(), nil, startTaskInput{
						ProjectPath:   ".",
						TaskID:        "hung0:echo",
						TaskTimeoutMS: &unlimited,
					})
				}
				if waited := time.Since(started); waited != maxCallWait {
					t.Errorf("%s answered after %s, want %s", tool, waited, maxCallWait)
				}
				want := "project discovery: the launch took longer than one call may last, 1m50s"
				if err != nil || receipt.Status != runstore.StatusSpawnError || receipt.Message != want {
					t.Errorf("%s = %#v, %v, want spawn_error with %q", tool, receipt, err, want)
				}
			})
		})
	}
}

type launchDiscoveryDeadlineCase struct {
	versionErr error
	name       string
	step       string
	bareError  string
	wrapper    string
	wrapCauses []bool
	timeoutMS  int64
	discovery  bool
	included   bool
}

func TestLaunchDiscoveryDeadlines(t *testing.T) {
	for _, tc := range []launchDiscoveryDeadlineCase{
		{
			name:       "project discovery",
			timeoutMS:  50,
			discovery:  true,
			step:       `fake task discovery for .`,
			bareError:  "list tasks: context deadline exceeded",
			wrapper:    "list tasks: ",
			wrapCauses: []bool{false, true},
		},
		{
			name:       "included-project discovery",
			timeoutMS:  50,
			discovery:  true,
			included:   true,
			step:       `fake included-project discovery for .`,
			bareError:  "test discovery call: context deadline exceeded",
			wrapCauses: []bool{false},
		},
		{
			name:       "runner version",
			timeoutMS:  50,
			step:       `launch-time fake version query for task "fake:echo"`,
			bareError:  "runner version: context deadline exceeded",
			wrapper:    "runner version: ",
			wrapCauses: []bool{false, true},
		},
		{
			name:       "plain runner version error",
			timeoutMS:  1000,
			versionErr: errors.New("version query failed"),
			wrapCauses: []bool{false},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, wrapCause := range tc.wrapCauses {
				t.Run(fmt.Sprintf("wrapCause=%t", wrapCause), func(t *testing.T) {
					root := t.TempDir()
					synctest.Test(t, func(t *testing.T) {
						checkLaunchDiscoveryDeadline(t, root, tc, wrapCause)
					})
				})
			}
		})
	}
}

func checkLaunchDiscoveryDeadline(
	t *testing.T,
	root string,
	tc launchDiscoveryDeadlineCase,
	wrapCause bool,
) {
	t.Helper()
	var r runner.Runner = &launchBlockingRunner{
		entered:    make(chan struct{}),
		discovery:  tc.discovery,
		version:    !tc.discovery,
		wrapCause:  wrapCause,
		versionErr: tc.versionErr,
	}
	if tc.included {
		r = slowDiscoveryRunner{name: "fake", includedDelay: time.Second}
	}
	server := newRunnerTestServer(t, root, r)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	run, receipt := server.startTaskRun(ctx, runTaskInput{
		ProjectPath:   ".",
		TaskID:        "fake:echo",
		TaskTimeoutMS: &tc.timeoutMS,
	})
	if run != nil {
		if err := run.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("%s did not return within the test deadline: %v", tc.name, ctx.Err())
	}
	if tc.versionErr != nil {
		assertLaunchWithoutRunnerVersion(t, server, run, receipt)
		return
	}
	deadline := tc.step + " exceeded its task timeout of 50ms"
	want := deadline + ": " + tc.bareError
	if wrapCause {
		want = tc.wrapper + deadline
	}
	if tc.discovery {
		want = `unknown task_id "fake:echo" for project "."; fake discovery error: ` + want
	}
	if run != nil || receipt.Status != runstore.StatusSpawnError ||
		receipt.Message != want {
		t.Fatalf(
			"%s deadline receipt = %#v, want spawn_error with %q",
			tc.name, receipt, want,
		)
	}
	meta, err := server.store.Get(receipt.RunID)
	if err != nil || meta.Status != runstore.StatusSpawnError {
		t.Fatalf("deadline ledger = %#v, %v, want spawn_error", meta, err)
	}
}

func assertLaunchWithoutRunnerVersion(
	t *testing.T,
	server *Server,
	run *executor.Run,
	receipt runReceipt,
) {
	t.Helper()
	if run == nil || receipt.Status == runstore.StatusSpawnError {
		t.Fatalf("plain version error prevented launch: %#v", receipt)
	}
	meta, err := server.store.Get(run.Meta().RunID)
	if err != nil || meta.RunnerVersion != "" || meta.Status == runstore.StatusSpawnError {
		t.Fatalf("plain version error ledger = %#v, %v", meta, err)
	}
}

func newLateDiscoveryTestServer(t *testing.T) *Server {
	t.Helper()
	r := &launchBlockingRunner{
		entered: make(chan struct{}), discovery: true, succeedAfterDeadline: true,
	}
	root := t.TempDir()
	server := newRunnerTestServer(t, root, r)
	// An empty scan base lets discovery succeed without a later walk entry
	// checking the expired context.
	if err := os.Mkdir(filepath.Join(root, "app"), 0o750); err != nil {
		t.Fatal(err)
	}
	return server
}

func TestListTasksSuccessfulDiscoveryAfterDeadline(t *testing.T) {
	server := newLateDiscoveryTestServer(t)
	server.listDiscoveryTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result, output, err := server.listTasks(ctx, nil, listTasksInput{ProjectPath: "app"})
	if ctx.Err() != nil {
		t.Fatalf("list_tasks did not return within the test deadline: %v", ctx.Err())
	}
	want := `fake task discovery for app exceeded its 50ms deadline`
	if err != nil || (result != nil && result.IsError) ||
		output.Error != nil || output.Errors["fake"] != want || len(output.Tasks) != 0 {
		t.Fatalf(
			"successful discovery after deadline = %#v, err=%v, error=%+v, want runner issue %q",
			output, err, output.Error, want,
		)
	}
}

func TestListProjectsSuccessfulDiscoveryAfterDeadline(t *testing.T) {
	server := newLateDiscoveryTestServer(t)
	server.listDiscoveryTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	path := "app"
	result, output, err := server.listProjects(ctx, nil, listProjectsInput{Path: &path})
	if ctx.Err() != nil {
		t.Fatalf("list_projects did not return within the test deadline: %v", ctx.Err())
	}
	want := `fake task discovery for app exceeded its 50ms deadline`
	if err != nil || (result != nil && result.IsError) ||
		output.Error != nil || len(output.Projects) != 1 {
		t.Fatalf(
			"successful discovery after deadline = %#v, err=%v, error=%+v, want runner issue %q",
			output, err, output.Error, want,
		)
	}
	if project := output.Projects[0]; project.Status != "error" || project.Errors["fake"] != want {
		t.Fatalf("late discovery project = %+v, want runner issue %q", project, want)
	}
}

func TestLaunchSuccessfulDiscoveryAfterDeadline(t *testing.T) {
	server := newLateDiscoveryTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	timeout := int64(50)
	run, receipt := server.startTaskRun(ctx, runTaskInput{
		ProjectPath:   "app",
		TaskID:        "fake:echo",
		TaskTimeoutMS: &timeout,
	})
	if run != nil {
		if err := run.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	if ctx.Err() != nil {
		t.Fatalf("run_task did not return within the test deadline: %v", ctx.Err())
	}
	want := `unknown task_id "fake:echo" for project "app"; fake discovery error: ` +
		`fake task discovery for app` +
		" exceeded its task timeout of 50ms"
	if run != nil || receipt.Status != runstore.StatusSpawnError || receipt.Message != want {
		t.Fatalf("successful discovery after deadline = %#v, want spawn_error with %q", receipt, want)
	}
	meta, err := server.store.Get(receipt.RunID)
	if err != nil || meta.Status != runstore.StatusSpawnError || meta.Error != want {
		t.Fatalf("deadline ledger = %#v, %v, want spawn_error with %q", meta, err, want)
	}
}

func TestLaunchRejectsSuccessfulVersionAfterDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		r := &launchBlockingRunner{
			entered: make(chan struct{}), version: true, succeedAfterDeadline: true,
		}
		server := newRunnerTestServer(t, root, r)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		timeout := int64(50)
		run, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath:   ".",
			TaskID:        "fake:echo",
			TaskTimeoutMS: &timeout,
		})
		if run != nil {
			if err := run.Stop(); err != nil {
				t.Fatal(err)
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("runner version did not return within the test deadline: %v", ctx.Err())
		}
		want := `launch-time fake version query for task "fake:echo" exceeded its task timeout of 50ms`
		if run != nil || receipt.Status != runstore.StatusSpawnError || receipt.Message != want {
			t.Fatalf("late version receipt = %#v, want no process and spawn_error with %q", receipt, want)
		}
		meta, err := server.store.Get(receipt.RunID)
		if err != nil || meta.Status != runstore.StatusSpawnError ||
			meta.Error != want || meta.RunnerVersion != "" {
			t.Fatalf("late version ledger = %#v, %v, want spawn_error without runner_version", meta, err)
		}
	})
}

func TestLaunchRediscoveryDeadline(t *testing.T) {
	for _, wrapCause := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrapCause=%t", wrapCause), func(t *testing.T) {
			root := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				r := &launchBlockingRunner{entered: make(chan struct{}), wrapCause: wrapCause}
				server := newRunnerTestServer(t, root, r)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				timeout := int64(50)
				receipts := make(chan runReceipt, 1)
				go func() {
					_, receipt := server.startTaskRun(ctx, runTaskInput{
						ProjectPath:   ".",
						TaskID:        "fake:echo",
						TaskTimeoutMS: &timeout,
					})
					receipts <- receipt
				}()
				var receipt runReceipt
				select {
				case receipt = <-receipts:
				case <-ctx.Done():
					t.Fatal("rediscovery did not return within the test deadline")
				}
				if receipt.Status != runstore.StatusSpawnError ||
					!strings.Contains(receipt.Message, "launch-time rediscovery") ||
					!strings.Contains(receipt.Message, "task timeout of 50ms") ||
					!strings.Contains(receipt.Message, "fake:echo") {
					t.Fatalf(
						"rediscovery deadline receipt = %#v, want spawn_error naming task and deadline",
						receipt,
					)
				}
				if strings.Count(receipt.Message, "task timeout of 50ms") != 1 ||
					strings.Contains(receipt.Message, "\n") {
					t.Fatalf("deadline message = %q, want deadline once and no newline", receipt.Message)
				}
				meta, err := server.store.Get(receipt.RunID)
				if err != nil || meta.Status != runstore.StatusSpawnError {
					t.Fatalf("deadline ledger = %#v, %v, want spawn_error", meta, err)
				}
			})
		})
	}
}

func TestLaunchRejectsSuccessfulBuildAfterRediscoveryDeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		r := &launchBlockingRunner{entered: make(chan struct{}), succeedAfterDeadline: true}
		server := newRunnerTestServer(t, root, r)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		timeout := int64(50)
		run, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath:   ".",
			TaskID:        "fake:echo",
			TaskTimeoutMS: &timeout,
		})
		if run != nil {
			if err := run.Stop(); err != nil {
				t.Fatal(err)
			}
		}
		want := `launch-time rediscovery of task "fake:echo" exceeded its task timeout of 50ms`
		if ctx.Err() != nil || run != nil ||
			receipt.Status != runstore.StatusSpawnError || receipt.Message != want {
			t.Fatalf("late build receipt = %#v, want no process and spawn_error with %q", receipt, want)
		}
		meta, err := server.store.Get(receipt.RunID)
		if err != nil || meta.Status != runstore.StatusSpawnError || meta.Error != want {
			t.Fatalf("late build ledger = %#v, %v, want spawn_error with %q", meta, err, want)
		}
	})
}

//nolint:gocyclo // Each step and cancellation source shares the same ledger assertions.
func TestLaunchCancellation(t *testing.T) {
	for _, step := range []string{"rediscovery", "project discovery", "runner version"} {
		for _, source := range []string{"stop_run", "client", "shutdown"} {
			t.Run(step+"/"+source, func(t *testing.T) {
				r := &launchBlockingRunner{
					entered:   make(chan struct{}),
					discovery: step == "project discovery",
					version:   step == "runner version",
				}
				server := newRunnerTestServer(t, t.TempDir(), r)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				launchCtx, cancelLaunch := context.WithCancelCause(ctx)
				defer cancelLaunch(nil)
				receipts := make(chan runReceipt, 1)
				go func() {
					_, receipt := server.startTaskRun(launchCtx, runTaskInput{
						ProjectPath: ".",
						TaskID:      "fake:echo",
					})
					receipts <- receipt
				}()
				select {
				case <-r.entered:
				case <-ctx.Done():
					t.Fatal("launch did not enter blocked step")
				}
				reason := "client disconnected"
				shutdownDone := make(chan struct{})
				switch source {
				case "stop_run":
					_, listed, err := server.listRuns(ctx, nil, listRunsInput{})
					if err != nil || len(listed.Runs) != 1 {
						t.Fatalf("launching runs = %#v, %v", listed, err)
					}
					reason = "launch stopped by stop_run"
					_, stopped, err := server.stopRun(ctx, nil, stopRunInput{RunID: listed.Runs[0].RunID})
					if err != nil || stopped.Error != nil || stopped.Status != runstore.StatusCancelled ||
						stopped.AlreadyFinished {
						t.Fatalf("stop launching run = %#v, %v, want cancelled", stopped, err)
					}
				case "client":
					cancelLaunch(errors.New(reason))
				case "shutdown":
					reason = "server shutdown"
					go func() {
						server.manager.Shutdown(ctx)
						close(shutdownDone)
					}()
				}
				select {
				case receipt := <-receipts:
					if receipt.Status != runstore.StatusCancelled ||
						!strings.Contains(receipt.Message, step) ||
						!strings.Contains(receipt.Message, reason) {
						t.Fatalf("launch cancellation = %#v, want cancelled naming step and cause", receipt)
					}
					meta, err := server.store.Get(receipt.RunID)
					if err != nil || meta.Status != runstore.StatusCancelled ||
						!strings.Contains(meta.Error, reason) {
						t.Fatalf("cancelled ledger = %#v, %v", meta, err)
					}
				case <-ctx.Done():
					t.Fatal("launch did not resolve cancellation")
				}
				if source == "shutdown" {
					select {
					case <-shutdownDone:
					case <-ctx.Done():
						t.Fatal("shutdown did not finish after launch cancellation")
					}
				}
			})
		}
	}
}

func TestStartedTaskSurvivesLaunchCancellation(t *testing.T) {
	server := newTaskTimeoutTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run, receipt := server.startTaskRun(ctx, runTaskInput{ProjectPath: ".", TaskID: "fake:echo"})
	if run == nil {
		t.Fatalf("start task = %#v", receipt)
	}
	cancel()
	select {
	case <-run.Done():
		t.Fatalf("started task ended with launch context: %#v", run.Meta())
	case <-time.After(100 * time.Millisecond):
	}
	if err := run.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchingTaskHoldsConcurrencySlot(t *testing.T) {
	r := &launchBlockingRunner{entered: make(chan struct{})}
	server := newRunnerTestServer(t, t.TempDir(), r)
	server.manager = runmanager.New(nil, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.startTaskRun(ctx, runTaskInput{ProjectPath: ".", TaskID: "fake:echo"})
	}()
	select {
	case <-r.entered:
	case <-ctx.Done():
		t.Fatal("launch did not enter rediscovery")
	}
	receipts := make(chan runReceipt, 1)
	go func() {
		_, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath: ".",
			TaskID:      "fake:echo",
		})
		receipts <- receipt
	}()
	var receipt runReceipt
	select {
	case receipt = <-receipts:
	case <-ctx.Done():
		t.Fatal("excess launch did not return within the test deadline")
	}
	if receipt.Status != runstore.StatusSpawnError ||
		receipt.Message != "too many concurrent runs: limit is 1" {
		t.Fatalf("concurrent launch = %#v, want concurrency rejection", receipt)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled launch retained concurrency slot")
	}
	if err := server.manager.Reserve("after-cancellation", func(error) {}); err != nil {
		t.Fatalf("reserve after cancelled launch: %v", err)
	}
	server.manager.Release("after-cancellation")
}

func TestStopLaunchRefusesPromotion(t *testing.T) {
	server := newTaskTimeoutTestServer(t)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "fake:echo"})
	if err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan struct{})
	if reserveErr := server.manager.Reserve(
		handle.Meta.RunID,
		func(error) { close(cancelled) },
	); reserveErr != nil {
		t.Fatal(reserveErr)
	}
	defer server.manager.Release(handle.Meta.RunID)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	stopped := make(chan runReceipt, 1)
	go func() {
		_, receipt, stopErr := server.stopRun(ctx, nil, stopRunInput{RunID: handle.Meta.RunID})
		if stopErr != nil {
			t.Errorf("stop launching run: %v", stopErr)
		}
		stopped <- receipt
	}()
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("stop_run did not cancel reservation")
	}
	cmd, err := (taskTimeoutRunner{}).BuildCommand(
		ctx,
		handle.WorktreeRoot(),
		runner.Task{ID: "fake:echo"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	run, err := executor.Start(cmd, handle, executor.Config{Grace: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if stopErr := run.Stop(); stopErr != nil {
			t.Error(stopErr)
		}
	}()
	assertCancelledPromotion(t, server, run, stopped)
	select {
	case receipt := <-stopped:
		if receipt.Error != nil {
			t.Fatalf("stop_run failed: %s", receipt.Error.Message)
		}
		if receipt.Status != runstore.StatusCancelled || receipt.AlreadyFinished {
			t.Fatalf("stop refused promotion = %#v, want cancelled", receipt)
		}
	case <-ctx.Done():
		t.Fatal("stop_run did not resolve refused promotion")
	}
}

func assertCancelledPromotion(
	t *testing.T,
	server *Server,
	run *executor.Run,
	stopped <-chan runReceipt,
) {
	t.Helper()
	runID := run.Meta().RunID
	if err := server.manager.Start(run); err == nil ||
		!strings.Contains(err.Error(), "launch stopped by stop_run") {
		t.Errorf("cancelled promotion = %v, want stop_run cause", err)
	}
	if _, live := server.manager.Get(runID); live {
		t.Error("cancelled promotion registered live run")
	}
	select {
	case receipt := <-stopped:
		if receipt.Error != nil {
			t.Fatalf("stop_run failed: %s", receipt.Error.Message)
		}
		t.Fatal("stop_run returned before refused process was terminal")
	default:
	}
	if err := run.StopWithReason("launch stopped by stop_run"); err != nil {
		t.Fatal(err)
	}
	if err := server.manager.Start(run); err != nil {
		t.Fatal(err)
	}
}

func TestStopLaunchCacheWait(t *testing.T) {
	var cache runner.DirCache[bool]
	entry := cache.Entry(t.TempDir())
	if err := entry.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer entry.Unlock()
	r := &launchBlockingRunner{entered: make(chan struct{}), cache: entry}
	server := newRunnerTestServer(t, t.TempDir(), r)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	receipts := make(chan runReceipt, 1)
	go func() {
		_, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath: ".",
			TaskID:      "fake:echo",
		})
		receipts <- receipt
	}()
	select {
	case <-r.entered:
	case <-ctx.Done():
		t.Fatal("launch did not reach cache wait")
	}
	_, listed, err := server.listRuns(ctx, nil, listRunsInput{})
	if err != nil || len(listed.Runs) != 1 {
		t.Fatalf("launching runs = %#v, %v", listed, err)
	}
	runID := listed.Runs[0].RunID
	stopped := make(chan runReceipt, 1)
	go func() {
		_, output, stopErr := server.stopRun(ctx, nil, stopRunInput{RunID: runID})
		if stopErr != nil {
			t.Errorf("stop cache-blocked launch: %v", stopErr)
		}
		stopped <- output
	}()
	select {
	case output := <-stopped:
		if output.Error != nil || output.Status != runstore.StatusCancelled ||
			!strings.Contains(output.Message, "launch stopped by stop_run") {
			t.Fatalf("stop cache-blocked launch = %#v, want cancelled with stop_run cause", output)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("stop_run did not cancel launch while cache entry was held")
	}
	select {
	case receipt := <-receipts:
		if receipt.Status != runstore.StatusCancelled {
			t.Fatalf("cache-blocked launch = %#v, want cancelled with stop_run cause", receipt)
		}
		assertCancelledLaunchLedger(t, server, receipt)
	case <-ctx.Done():
		t.Fatal("cache-blocked launch did not resolve")
	}
}

type launchAdmissionContext struct {
	context.Context
	onStart func()
}

func (ctx launchAdmissionContext) Done() <-chan struct{} {
	ctx.onStart()
	return nil
}

type admissionCheckContext struct {
	context.Context
	checked chan struct{}
	reads   atomic.Int32
}

func (ctx *admissionCheckContext) Err() error {
	err := ctx.Context.Err()
	// Without write_scope, startRun reads Err at entry and immediately before
	// WithLaunchGate. Signal after the second read has captured its result.
	if ctx.reads.Add(1) == 2 && err == nil {
		close(ctx.checked)
	}
	//nolint:wrapcheck // Preserve the context result captured before signalling the test.
	return err
}

//nolint:gocyclo // Keep admission ordering, process absence and ledger assertions in one scenario.
func TestStartRunRequestCancelledBeforeAdmissionDoesNotSpawn(t *testing.T) {
	server := newTaskTimeoutTestServer(t)
	watchdog, stopWatchdog := context.WithTimeout(t.Context(), 10*time.Second)
	defer stopWatchdog()

	requestCtx, cancelRequest := context.WithCancelCause(t.Context())
	defer cancelRequest(nil)
	launchCtx, cancelLaunch := context.WithCancelCause(requestCtx)
	defer cancelLaunch(nil)

	handle, err := server.store.Begin(runstore.Meta{
		ProjectPath: ".",
		TaskID:      "shell:command",
		Runner:      "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	runID := handle.Meta.RunID
	if reserveErr := server.manager.Reserve(runID, cancelLaunch); reserveErr != nil {
		t.Fatal(reserveErr)
	}
	defer server.manager.Release(runID)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204,G702 -- re-execute the existing fixed test helper.
	cmd := exec.CommandContext(
		context.Background(),
		executable,
		"-test.run=^TestMCPServerHelperProcess$",
	)
	cmd.Dir = handle.WorktreeRoot()
	cmd.Env = append(os.Environ(), "JMW_TEST_HELPER_PROCESS=sleep")

	// CancelLaunch invokes this unrelated reservation's callback while holding
	// manager.mu. It holds admission closed without cancelling the target run.
	const blockerID = "admission-blocker"
	lockHeld := make(chan struct{})
	unlock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unlock) })

	if reserveErr := server.manager.Reserve(blockerID, func(error) {
		close(lockHeld)
		<-unlock
	}); reserveErr != nil {
		t.Fatal(reserveErr)
	}
	defer server.manager.Release(blockerID)
	// Release the mutex before either deferred reservation release.
	defer release()

	lockResult := make(chan error, 1)
	go func() {
		_, found, cancelErr := server.manager.CancelLaunch(
			blockerID,
			errors.New("hold admission closed"),
		)
		if cancelErr == nil && !found {
			cancelErr = errors.New("admission blocker reservation disappeared")
		}
		lockResult <- cancelErr
	}()

	select {
	case <-lockHeld:
	case <-watchdog.Done():
		t.Fatal("manager mutex was not acquired:", watchdog.Err())
	}

	checked := make(chan struct{})
	gateCtx := &admissionCheckContext{
		Context: launchCtx,
		checked: checked,
	}
	type launchResult struct {
		run     *executor.Run
		receipt runReceipt
	}
	started := make(chan launchResult, 1)
	go func() {
		run, receipt := server.startRun(
			gateCtx,
			handle,
			cmd,
			executor.Config{
				TimeoutUnlimited: true,
				Grace:            time.Millisecond,
			},
			nil,
			nil,
			nil,
		)
		started <- launchResult{run: run, receipt: receipt}
	}()

	select {
	case <-checked:
	case result := <-started:
		t.Fatalf("launch returned before its final check: %#v", result.receipt)
	case <-watchdog.Done():
		t.Fatal("launch did not reach its final context check:", watchdog.Err())
	}

	// The final underlying Err read observed nil. Admission is still locked.
	// Cancel the actual parent request, not the manager reservation.
	requestCause := errors.New("client cancelled before admission")
	cancelRequest(requestCause)
	if !errors.Is(launchCtx.Err(), context.Canceled) {
		t.Fatal("request cancellation did not reach the launch context")
	}
	release()

	select {
	case lockErr := <-lockResult:
		if lockErr != nil {
			t.Fatal("release admission blocker:", lockErr)
		}
	case <-watchdog.Done():
		t.Fatal("admission blocker did not return:", watchdog.Err())
	}

	var result launchResult
	select {
	case result = <-started:
	case <-watchdog.Done():
		t.Fatal("launch did not resolve:", watchdog.Err())
	}

	if result.run != nil {
		defer func() {
			if stopErr := result.run.Stop(); stopErr != nil {
				t.Errorf("stop unexpectedly started process: %v", stopErr)
			}
		}()
	}

	if _, live := server.manager.Get(runID); live {
		t.Error("request cancelled before admission registered a live run")
	}
	if cmd.Process != nil {
		t.Errorf(
			"request cancelled before admission spawned PID %d",
			cmd.Process.Pid,
		)
	}
	if result.run != nil {
		t.Error("request cancelled before admission returned an executor run")
	}
	if result.receipt.Status != runstore.StatusCancelled {
		t.Errorf(
			"receipt status = %q, want %q",
			result.receipt.Status,
			runstore.StatusCancelled,
		)
	}

	assertCancelledLaunchLedger(t, server, result.receipt)
	meta, err := server.store.Get(runID)
	if err != nil {
		t.Fatal("read launch ledger:", err)
	}
	if meta.PID != 0 {
		t.Errorf("ledger PID = %d, want 0", meta.PID)
	}
	wantError := "start process: " + requestCause.Error()
	if !strings.Contains(result.receipt.Message, wantError) {
		t.Errorf("receipt message = %q, want %q", result.receipt.Message, wantError)
	}
}

func TestLaunchCancelledDuringSpawn(t *testing.T) {
	for _, failSpawn := range []bool{false, true} {
		t.Run(fmt.Sprintf("spawn-error=%t", failSpawn), func(t *testing.T) {
			server := newTaskTimeoutTestServer(t)
			handle, err := server.store.Begin(runstore.Meta{TaskID: "fake:echo"})
			if err != nil {
				t.Fatal(err)
			}
			_, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if err := server.manager.Reserve(handle.Meta.RunID, cancel); err != nil {
				t.Fatal(err)
			}
			defer server.manager.Release(handle.Meta.RunID)
			cause := errors.New("cancel after gate admission")
			var resolved <-chan struct{}
			// #nosec G204,G702 -- the test re-executes its own fixed helper process.
			cmd := exec.CommandContext(
				launchAdmissionContext{
					Context: context.Background(),
					onStart: func() {
						var cancelErr error
						resolved, _, cancelErr = server.manager.CancelLaunch(handle.Meta.RunID, cause)
						if cancelErr != nil {
							t.Errorf("cancel spawn reservation: %v", cancelErr)
						}
					},
				},
				os.Args[0],
				"-test.run=TestMCPServerHelperProcess",
			)
			cmd.Dir = handle.WorktreeRoot()
			cmd.Env = append(os.Environ(), "JMW_TEST_HELPER_PROCESS=sleep")
			if failSpawn {
				cmd.Dir = filepath.Join(t.TempDir(), "missing-directory")
			}
			var run *executor.Run
			var startErr, manageErr error
			if err := server.manager.WithLaunchGate(t.Context(), handle.Meta.RunID, func() {
				run, startErr, manageErr = server.startManagedRun(
					handle,
					cmd,
					executor.Config{
						TimeoutUnlimited: true,
						Grace:            time.Millisecond,
					},
				)
			}); err != nil {
				t.Fatal(err)
			}
			if run == nil {
				t.Fatalf("spawn returned no run: %v", startErr)
			}
			defer func() {
				if err := run.Stop(); err != nil {
					t.Error(err)
				}
			}()
			want := runstore.StatusCancelled
			if failSpawn {
				want = runstore.StatusSpawnError
			} else {
				wantMessage := "start process: " + cause.Error()
				if !errors.Is(manageErr, cause) || run.Meta().Error != wantMessage {
					t.Errorf(
						"spawn cancellation = %v, %q, want %s",
						manageErr,
						run.Meta().Error,
						wantMessage,
					)
				}
			}
			if got := run.Meta(); got.Status != want {
				t.Errorf("cancel during spawn = %#v, want %s", got, want)
			}
			if _, live := server.manager.Get(handle.Meta.RunID); live {
				t.Error("cancelled spawn registered a live process")
			}
			select {
			case <-resolved:
			default:
				t.Error("terminal spawn did not resolve reservation")
			}
		})
	}
}

func TestStopLaunchDuringPreparation(t *testing.T) {
	for _, path := range []string{"task", "shell"} {
		for _, reason := range []string{"bound", "request"} {
			t.Run(path+"/"+reason, func(t *testing.T) {
				server := newTaskTimeoutTestServer(t)
				server.config.Grace = time.Millisecond
				entered, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				server.resolveWriteScope = func(
					root string,
					declared, _ []string,
				) (writescope.Scope, error) {
					close(entered)
					<-resume
					return writescope.Resolve(root, declared, nil)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				type launchResult struct {
					run     *executor.Run
					receipt runReceipt
				}
				started := make(chan launchResult, 1)
				go func() {
					var run *executor.Run
					var receipt runReceipt
					unlimited := int64(0)
					if path == "task" {
						run, receipt = server.startTaskRun(ctx, runTaskInput{
							ProjectPath:   ".",
							TaskID:        "fake:echo",
							WriteScope:    []string{"."},
							TaskTimeoutMS: &unlimited,
						})
					} else {
						run, receipt = server.startShellRun(ctx, runShellCommandInput{
							WorkingDirectory: ".",
							Command:          "sleep 60",
							WriteScope:       []string{"."},
							TaskTimeoutMS:    &unlimited,
						})
					}
					started <- launchResult{run, receipt}
				}()
				select {
				case <-entered:
				case launched := <-started:
					t.Fatalf("launch finished before preparation: %#v", launched.receipt)
				case <-ctx.Done():
					t.Fatal("launch did not enter preparation:", ctx.Err())
				}
				_, listed, listErr := server.listRuns(ctx, nil, listRunsInput{})
				if listErr != nil || len(listed.Runs) != 1 {
					t.Fatalf("launching runs = %#v, %v", listed, listErr)
				}
				runID := listed.Runs[0].RunID
				stopBlockedPreparation(t, server, runID, reason)
				release()
				select {
				case launched := <-started:
					assertCancelledPreparation(t, server, runID, launched.run, launched.receipt)
				case <-ctx.Done():
					t.Fatal("launch did not finish preparation:", ctx.Err())
				}
			})
		}
	}
}

func stopBlockedPreparation(t *testing.T, server *Server, runID, reason string) {
	t.Helper()
	stopCtx, cancelStop := context.WithCancel(t.Context())
	defer cancelStop()
	if reason == "request" {
		cancelStop()
	}
	result, stopped, err := server.stopRun(stopCtx, nil, stopRunInput{RunID: runID})
	switch {
	case err != nil || result == nil || !result.IsError || stopped.Error == nil:
		t.Errorf("stop blocked preparation = %#v, %v, want bounded error", stopped, err)
	case reason == "request":
		if stopped.Error.Message != context.Canceled.Error() {
			t.Errorf("stop error = %q, want request cancellation", stopped.Error.Message)
		}
	case !strings.Contains(stopped.Error.Message, "did not stop within"):
		t.Errorf("stop error = %q, want resolution bound", stopped.Error.Message)
	}
}

func assertCancelledPreparation(
	t *testing.T,
	server *Server,
	runID string,
	run *executor.Run,
	receipt runReceipt,
) {
	t.Helper()
	if run != nil {
		t.Error("process started AFTER stop_run returned")
		if err := run.Stop(); err != nil {
			t.Error(err)
		}
	}
	if receipt.Status != runstore.StatusCancelled {
		t.Errorf("released launch = %#v, want terminal cancelled", receipt)
	}
	if want := "prepare process: launch stopped by stop_run"; receipt.Message != want {
		t.Errorf("cancelled preparation message = %q, want %q", receipt.Message, want)
	}
	if _, live := server.manager.Get(runID); live {
		t.Error("cancelled preparation became a managed process")
	}
	assertCancelledLaunchLedger(t, server, receipt)
	meta, err := server.store.Get(runID)
	if err != nil || meta.PID != 0 {
		t.Errorf("cancelled preparation ledger = %#v, %v", meta, err)
	}
}

func TestStopLaunchResolutionBound(t *testing.T) {
	release := make(chan struct{})
	r := &launchBlockingRunner{entered: make(chan struct{}), release: release}
	server := newRunnerTestServer(t, t.TempDir(), r)
	server.config.Grace = 5 * time.Millisecond
	budget := shutdownBudget(server.config.Grace)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	receipts := make(chan runReceipt, 1)
	go func() {
		_, receipt := server.startTaskRun(ctx, runTaskInput{
			ProjectPath: ".",
			TaskID:      "fake:echo",
		})
		receipts <- receipt
	}()
	defer func() {
		close(release)
		select {
		case <-receipts:
		case <-ctx.Done():
			t.Error("released launch did not resolve")
		}
	}()
	select {
	case <-r.entered:
	case <-ctx.Done():
		t.Fatal("launch did not enter uncancellable wait")
	}
	_, listed, err := server.listRuns(ctx, nil, listRunsInput{})
	if err != nil || len(listed.Runs) != 1 {
		t.Fatalf("launching runs = %#v, %v", listed, err)
	}
	runID := listed.Runs[0].RunID
	want := fmt.Sprintf(
		"launch of run %q did not stop within %s after stop_run cancelled it",
		runID,
		budget,
	)
	stopped := make(chan runReceipt, 1)
	started := time.Now()
	go func() {
		result, output, stopErr := server.stopRun(ctx, nil, stopRunInput{RunID: runID})
		if stopErr != nil || result == nil || !result.IsError {
			t.Errorf("stop unresolved launch = %#v, %v, want tool error", result, stopErr)
		}
		stopped <- output
	}()
	select {
	case output := <-stopped:
		if output.Error == nil || output.Error.Message != want {
			t.Fatalf("stop unresolved launch = %#v, want %q", output, want)
		}
		if elapsed := time.Since(started); elapsed < budget {
			t.Fatalf("stop_run returned after %s, before launch resolution budget %s", elapsed, budget)
		}
	case <-time.After(budget + 500*time.Millisecond):
		t.Fatal("stop_run exceeded launch resolution budget")
	}
}
