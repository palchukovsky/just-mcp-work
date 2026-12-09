// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

// venvReportCommand names the environment a recipe would install into, then the
// PATH it would look python up in.
const venvReportCommand = `"${VIRTUAL_ENV:-.venv}/bin/python"; printf '%s' "$PATH"`

// venvRunner is a Python recipe: it uses the active environment, or the .venv of
// its own directory when none is active.
type venvRunner struct{ handlerRunner }

func (venvRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	_ runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	if err := runnertest.CheckFakeLaunchBudget(ctx); err != nil {
		return nil, err
	}
	return shellCommand(projectDir, venvReportCommand)
}

func newVenv(t *testing.T, dir, name string) string {
	t.Helper()
	venv := filepath.Join(dir, ".venv")
	if err := os.MkdirAll(filepath.Join(venv, "bin"), 0o750); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho " + name + "\n"
	// #nosec G306 -- the fake interpreter must be executable.
	if err := os.WriteFile(filepath.Join(venv, "bin", "python"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return venv
}

// TestRunsUseTheVenvOfTheirCheckout starts the server with an environment active,
// as a shell in the main checkout does, and runs a Python recipe elsewhere.
func TestRunsUseTheVenvOfTheirCheckout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the recipe is POSIX shell")
	}
	for _, testCase := range []struct {
		name   string
		active string
		at     string
		want   string
	}{
		{name: "main venv in the worktree", active: "main", at: checkoutWorktree, want: "worktree"},
		{name: "main venv in the main checkout", active: "main", at: checkoutMain, want: "main"},
		{name: "own venv in the worktree", active: "worktree", at: checkoutWorktree, want: "worktree"},
		{name: "unrelated venv in the worktree", active: "other", at: checkoutWorktree, want: "other"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := newCheckoutTestServerWith(t, venvRunner{})
			root := server.workspace.Root()
			venvs := map[string]string{
				"main":     newVenv(t, filepath.Join(root, filepath.FromSlash(checkoutMain)), "main"),
				"worktree": newVenv(t, filepath.Join(root, filepath.FromSlash(checkoutWorktree)), "worktree"),
				"other":    newVenv(t, t.TempDir(), "other"),
			}
			activeBin := filepath.Join(venvs[testCase.active], "bin")
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("VIRTUAL_ENV", venvs[testCase.active])
			t.Setenv("PATH", activeBin+string(filepath.ListSeparator)+os.Getenv("PATH"))

			tail := int64(65536)
			_, task, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: testCase.at, TaskID: "fake:echo", TailBytes: &tail,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, command, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
				Command: venvReportCommand, WorkingDirectory: testCase.at, TailBytes: &tail,
			})
			if err != nil {
				t.Fatal(err)
			}
			for tool, receipt := range map[string]runReceipt{
				"run_task": task, "run_shell_command": command.runReceipt,
			} {
				used, path, _ := strings.Cut(receipt.StdoutTail, "\n")
				if receipt.Status != runstore.StatusOK || used != testCase.want {
					t.Errorf("%s used the venv of %q, want %q: %#v", tool, used, testCase.want, receipt)
				}
				onPath := strings.Contains(path, activeBin)
				if want := testCase.want == testCase.active; onPath != want {
					t.Errorf("%s has %s on PATH: %t, want %t", tool, activeBin, onPath, want)
				}
			}
		})
	}
}

// TestRunIsRefusedWhenItsWorktreeCannotBeResolved breaks the registry entry of
// the worktree: passing the environment on would risk the main checkout's.
func TestRunIsRefusedWhenItsWorktreeCannotBeResolved(t *testing.T) {
	server := newCheckoutTestServer(t)
	entry := filepath.Join(
		server.workspace.Root(), checkoutMain, ".git", "worktrees", "feature", "gitdir",
	)
	if err := os.WriteFile(entry, []byte("elsewhere\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		name string
		venv string
		want runstore.Status
	}{
		{name: "no active venv", want: runstore.StatusOK},
		{name: "active venv", venv: t.TempDir(), want: runstore.StatusSpawnError},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("VIRTUAL_ENV", testCase.venv)
			_, receipt, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
				Command: "echo ran", WorkingDirectory: checkoutWorktree,
			})
			if err != nil {
				t.Fatal(err)
			}
			refused := strings.Contains(receipt.Message, "check VIRTUAL_ENV")
			if receipt.Status != testCase.want || refused != (testCase.venv != "") {
				t.Errorf("run = %#v, want status %q", receipt, testCase.want)
			}
		})
	}
}

func TestWithoutVenvRemovesWhatActivationAdded(t *testing.T) {
	venv := filepath.Join(t.TempDir(), ".venv")
	join := func(dirs ...string) string {
		return strings.Join(dirs, string(filepath.ListSeparator))
	}
	got := withoutVenv([]string{
		"HOME=home",
		"VIRTUAL_ENV=" + venv,
		"VIRTUAL_ENV_PROMPT=(.venv)",
		"PATH=" + join(filepath.Join(venv, "bin"), "first", filepath.Join(venv, "other"), "last"),
		"Path=" + join("first", filepath.Join(venv, "Scripts")+string(filepath.Separator)),
		"NOTE=VIRTUAL_ENV=" + venv,
	}, venv)
	want := []string{
		"HOME=home",
		"PATH=" + join("first", filepath.Join(venv, "other"), "last"),
		"Path=first",
		"NOTE=VIRTUAL_ENV=" + venv,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("withoutVenv = %q, want %q", got, want)
	}
}
