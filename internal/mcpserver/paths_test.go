// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

const (
	checkoutMain     = "project"
	checkoutWorktree = "project/.wt/feature"
)

// checkoutWritingRunner is a task that writes allowed/task below its project.
type checkoutWritingRunner struct{ handlerRunner }

func (checkoutWritingRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	_ runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return shellCommand(projectDir, shellBlockMarkerCommand(filepath.Join("allowed", "task")))
}

// newCheckoutTestServer serves a workspace that is no repository itself and
// holds a main checkout with a linked worktree, the layout agents work in.
func newCheckoutTestServer(t *testing.T) *Server {
	t.Helper()
	return newCheckoutTestServerWith(t, checkoutWritingRunner{})
}

func newCheckoutTestServerWith(t *testing.T, candidate runner.Runner) *Server {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(root, filepath.FromSlash(checkoutMain))
	worktreeDir := filepath.Join(root, filepath.FromSlash(checkoutWorktree))
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "feature")
	for path, content := range map[string]string{
		filepath.Join(mainDir, "justfile"):       "main",
		filepath.Join(mainDir, ".git", "config"): "[core]\n\tbare = false\n",
		filepath.Join(worktreeDir, "justfile"):   "worktree",
		filepath.Join(entryDir, "gitdir"):        filepath.Join(worktreeDir, ".git") + "\n",
		filepath.Join(worktreeDir, ".git"):       "gitdir: " + entryDir + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{root, mainDir, worktreeDir} {
		if err := os.Mkdir(filepath.Join(dir, "allowed"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return newRunnerTestServer(t, root, candidate)
}

// launchAt runs one launch tool at path and returns the finished receipt.
type launchAt func(t *testing.T, server *Server, path string, scope []string) runReceipt

func checkoutLaunches() map[string]launchAt {
	command := shellBlockMarkerCommand(filepath.Join("allowed", "task"))
	finished := func(t *testing.T, server *Server, started runReceipt) runReceipt {
		t.Helper()
		if started.RunID == "" {
			return started
		}
		_, output, err := server.waitRun(context.Background(), nil, waitRunInput{RunID: started.RunID})
		if err != nil {
			t.Fatal(err)
		}
		return output
	}
	return map[string]launchAt{
		"run_task": func(t *testing.T, server *Server, path string, scope []string) runReceipt {
			t.Helper()
			_, output, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: path, TaskID: "fake:echo", WriteScope: scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			return output
		},
		"start_task": func(t *testing.T, server *Server, path string, scope []string) runReceipt {
			t.Helper()
			_, output, err := server.startTask(context.Background(), nil, startTaskInput{
				ProjectPath: path, TaskID: "fake:echo", WriteScope: scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			return finished(t, server, output)
		},
		"run_shell_command": func(
			t *testing.T, server *Server, path string, scope []string,
		) runReceipt {
			t.Helper()
			_, output, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
				Command: command, WorkingDirectory: path, WriteScope: scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			return output.runReceipt
		},
		"start_shell_command": func(
			t *testing.T, server *Server, path string, scope []string,
		) runReceipt {
			t.Helper()
			_, output, err := server.startShellCommand(context.Background(), nil, startShellCommandInput{
				Command: command, WorkingDirectory: path, WriteScope: scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			return finished(t, server, output)
		},
		"define_shell_block": func(
			t *testing.T, server *Server, path string, scope []string,
		) runReceipt {
			t.Helper()
			_, block, err := server.defineShellBlock(context.Background(), nil, defineShellBlockInput{
				Command: command, WorkingDirectory: path,
			})
			if err != nil {
				t.Fatal(err)
			}
			if block.Error != nil {
				return runReceipt{Error: block.Error}
			}
			_, output, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
				BlockID: block.BlockID, WriteScope: scope,
			})
			if err != nil {
				t.Fatal(err)
			}
			return output.runReceipt
		},
	}
}

// TestLaunchToolsAcceptAbsolutePathsInsideTheRoot covers the form an agent knows
// its own directory in. The record keeps the workspace-relative path, so the
// history and the statistics of a project stay one whichever form was sent. The
// receipt of every tool says in cwd which of the checkouts the run worked in.
func TestLaunchToolsAcceptAbsolutePathsInsideTheRoot(t *testing.T) {
	for name, launch := range checkoutLaunches() {
		t.Run(name, func(t *testing.T) {
			server := newCheckoutTestServer(t)
			for _, relPath := range []string{".", checkoutMain, checkoutWorktree} {
				dir := filepath.Join(server.workspace.Root(), filepath.FromSlash(relPath))
				receipt := launch(t, server, dir, nil)
				if receipt.Status != runstore.StatusOK {
					t.Fatalf("%s at %s = %#v, want ok", name, dir, receipt)
				}
				if receipt.CWD != dir {
					t.Errorf("%s at %s answered cwd %q", name, dir, receipt.CWD)
				}
				meta, err := server.store.Get(receipt.RunID)
				if err != nil || meta.CWD != dir || meta.ProjectPath != relPath {
					t.Errorf(
						"%s at %s recorded cwd %q and project %q, %v; want %q and %q",
						name, dir, meta.CWD, meta.ProjectPath, err, dir, relPath,
					)
				}
				_, listed, err := server.listRuns(
					context.Background(),
					nil,
					listRunsInput{ProjectPath: dir},
				)
				if err != nil || len(listed.Runs) != 1 || listed.Runs[0].RunID != receipt.RunID {
					t.Errorf("list_runs at %s = %#v, %v, want the one run", dir, listed, err)
				}
			}
		})
	}
}

func TestLaunchToolsNameTheServerRootWhenRefusingAPath(t *testing.T) {
	for name, launch := range checkoutLaunches() {
		t.Run(name, func(t *testing.T) {
			server := newCheckoutTestServer(t)
			root := server.workspace.Root()
			for path, reason := range map[string]string{
				t.TempDir():           "outside the server root " + root,
				"../outside":          "outside the server root " + root,
				"feature/not/present": "under the server root " + root,
			} {
				receipt := launch(t, server, path, []string{"allowed"})
				message := receipt.Message
				if receipt.Error != nil {
					message = receipt.Error.Message
				}
				if receipt.Status == runstore.StatusOK || !strings.Contains(message, reason) {
					t.Errorf("%s at %s = %#v, want it to mention %q", name, path, receipt, reason)
				}
			}
		})
	}
}

// TestWriteScopeStartsAtTheCheckoutOfTheRun declares the same relative path for
// every checkout: only the directory of the run says which one it names.
func TestWriteScopeStartsAtTheCheckoutOfTheRun(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("write scope enforcement is available only on darwin")
	}
	for name, launch := range checkoutLaunches() {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			server := newCheckoutTestServer(t)
			for _, relPath := range []string{".", checkoutMain, checkoutWorktree} {
				dir := filepath.Join(server.workspace.Root(), filepath.FromSlash(relPath))
				receipt := launch(t, server, relPath, []string{"allowed"})
				if receipt.Status != runstore.StatusOK {
					t.Fatalf("%s scoped at %s = %#v, want ok", name, relPath, receipt)
				}
				if _, err := os.Stat(filepath.Join(dir, "allowed", "task")); err != nil {
					t.Errorf("%s scoped at %s wrote nothing: %v", name, relPath, err)
				}
				refused := launch(t, server, relPath, []string{"elsewhere"})
				if refused.Status != runstore.StatusNonzero ||
					!strings.Contains(strings.ToLower(refused.StderrTail), "operation not permitted") {
					t.Errorf("%s outside its scope at %s = %#v, want a refusal", name, relPath, refused)
				}
			}
		})
	}
}

// TestWriteScopeStartsAtACheckoutAboveTheServerRoot serves a subdirectory of an
// ordinary checkout: the root limits where a run starts, not what a scope names.
func TestWriteScopeStartsAtACheckoutAboveTheServerRoot(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("write scope enforcement is available only on darwin")
	}
	for name, launch := range checkoutLaunches() {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			checkout, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			served := filepath.Join(checkout, "cmd")
			for _, dir := range []string{
				filepath.Join(checkout, ".git"),
				filepath.Join(served, "allowed"),
			} {
				if err := os.MkdirAll(dir, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			server := newRunnerTestServer(t, served, checkoutWritingRunner{})
			receipt := launch(t, server, ".", []string{"cmd/allowed"})
			if receipt.Status != runstore.StatusOK {
				t.Fatalf("%s scoped from the checkout = %#v, want ok", name, receipt)
			}
			if _, err := os.Stat(filepath.Join(served, "allowed", "task")); err != nil {
				t.Errorf("%s wrote nothing: %v", name, err)
			}
			refused := launch(t, server, ".", []string{"allowed"})
			if refused.Status != runstore.StatusNonzero {
				t.Errorf("%s scoped from the server root = %#v, want a refusal", name, refused)
			}
		})
	}
}

// TestDeniedWriteBehindAZeroExitIsReported covers a shell list whose last
// command succeeds: the exit code alone would call the lost write a success.
func TestDeniedWriteBehindAZeroExitIsReported(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("write scope enforcement is available only on darwin")
	}
	t.Setenv("TMPDIR", t.TempDir())
	server := newCheckoutTestServer(t)
	for _, testCase := range []struct {
		name    string
		command string
		denied  bool
	}{
		{name: "in scope", command: "printf lost > allowed/file; true"},
		{name: "out of scope", command: "printf lost > refused; true", denied: true},
		{
			name:    "stderr joined to a pipe",
			command: "{ printf lost > refused; } 2>&1 | tail -n 5",
			denied:  true,
		},
		{
			name: "much stderr after it",
			command: "printf lost > refused; " +
				"i=0; while [ $i -lt 2000 ]; do echo " + strings.Repeat("x", 64) + " >&2; " +
				"i=$((i+1)); done",
			denied: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, receipt, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
				Command:          testCase.command,
				WorkingDirectory: checkoutWorktree,
				WriteScope:       []string{"allowed"},
			})
			if err != nil || receipt.Status != runstore.StatusOK {
				t.Fatalf("scoped shell list = %#v, %v, want status ok", receipt, err)
			}
			if !testCase.denied {
				if receipt.Message != "" {
					t.Errorf("message = %q, want none", receipt.Message)
				}
				return
			}
			for _, expected := range []string{
				"the exit code is 0", "refused", "only write_scope is writable",
			} {
				if !strings.Contains(receipt.Message, expected) {
					t.Errorf("message = %q, want it to mention %q", receipt.Message, expected)
				}
			}
		})
	}
}
