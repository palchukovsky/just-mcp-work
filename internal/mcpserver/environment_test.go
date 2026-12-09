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
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	agentrunner "github.com/palchukovsky/just-mcp-work/internal/runner/agent"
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

// TestTaskEnvReachesTheTask sets variables on both task tools and looks for them
// in the process, then for their names, and only the names, in the record.
func TestTaskEnvReachesTheTask(t *testing.T) {
	t.Setenv("JMW_TEST_INHERITED", "from the server")
	t.Setenv("JMW_TEST_REPLACED", "from the server")
	const command = `printf '%s|%s|%s|%s' "$JMW_TEST_INHERITED" "$JMW_TEST_REPLACED" ` +
		`"$JMW_TEST_ADDED" "${JMW_TEST_EMPTY-unset}"`
	withScriptedRuns(t, command, func(server *Server, session *mcp.ClientSession) {
		task := func() map[string]any {
			return map[string]any{
				"project_path": ".",
				"task_id":      "fake:echo",
				"env": map[string]any{
					"JMW_TEST_REPLACED": "from the call",
					"JMW_TEST_ADDED":    `a=b "c" $HOME`,
					"JMW_TEST_EMPTY":    "",
				},
			}
		}
		synchronous := task()
		synchronous["tail_bytes"] = 4096
		started := callToolOutput(t, session, "start_task", task())
		for tool, receipt := range map[string]map[string]any{
			"run_task": callToolOutput(t, session, "run_task", synchronous),
			"start_task": callToolOutput(t, session, "wait_run", map[string]any{
				"run_id": started["run_id"], "tail_bytes": 4096,
			}),
		} {
			if want := `from the server|from the call|a=b "c" $HOME|`; receipt["stdout_tail"] != want {
				t.Errorf("%s printed %#v, want %q", tool, receipt["stdout_tail"], want)
			}
			runID := taskTimeoutRunID(t, receipt)
			record := runRecordOverMCP(t, session, runID)
			wantNames := []any{"JMW_TEST_ADDED", "JMW_TEST_EMPTY", "JMW_TEST_REPLACED"}
			if !reflect.DeepEqual(record["env_names"], wantNames) {
				t.Errorf("%s recorded %#v, want %#v", tool, record["env_names"], wantNames)
			}
			stdoutPath, _, err := server.store.LogPaths(runID)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := os.ReadFile(filepath.Join(filepath.Dir(stdoutPath), "meta.json"))
			if err != nil {
				t.Fatal(err)
			}
			for place, text := range map[string]string{
				"get_run answer": fmt.Sprintf("%#v", record), "ledger": string(stored),
			} {
				if !strings.Contains(text, "JMW_TEST_REPLACED") || strings.Contains(text, "from the call") {
					t.Errorf("%s: want the name and no value in the %s: %s", tool, place, text)
				}
			}
		}
	})
}

// TestTaskEnvBeatsWhatTheServerSets names the variables the server changes on
// its own: the caller who sets one of them decides.
func TestTaskEnvBeatsWhatTheServerSets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the task is POSIX shell")
	}
	for _, testCase := range []struct {
		variable   string
		writeScope []string
	}{
		{variable: "VIRTUAL_ENV"},
		{variable: "TMPPREFIX", writeScope: []string{"allowed"}},
	} {
		t.Run(testCase.variable, func(t *testing.T) {
			if testCase.writeScope != nil && runtime.GOOS != "darwin" {
				t.Skip("a write scope is enforced only on macOS")
			}
			server := newCheckoutTestServerWith(t, scriptRunner{
				command: `printf %s "$` + testCase.variable + `"`,
			})
			mainDir := filepath.Join(server.workspace.Root(), filepath.FromSlash(checkoutMain))
			t.Setenv("VIRTUAL_ENV", newVenv(t, mainDir, "main"))
			t.Setenv("TMPDIR", t.TempDir())
			tail := int64(4096)
			_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: checkoutWorktree,
				TaskID:      "fake:echo",
				Env:         map[string]string{testCase.variable: "chosen"},
				WriteScope:  testCase.writeScope,
				TailBytes:   &tail,
			})
			if err != nil {
				t.Fatal(err)
			}
			if receipt.StdoutTail != "chosen" {
				t.Errorf("%s = %q in %#v, want the caller's", testCase.variable, receipt.StdoutTail, receipt)
			}
		})
	}
}

// TestTaskEnvStaysInTheWriteScope moves the directories a scope is computed
// from: the state directory of the agent and the temporary directory. The scope
// follows the environment of the server, so a directory outside it would only
// fail the agent's own writes.
func TestTaskEnvStaysInTheWriteScope(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("a write scope is enforced only on macOS")
	}
	fixture, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, home, outside := filepath.Join(fixture, "worktree"), filepath.Join(fixture, "home"),
		filepath.Join(fixture, "outside")
	allowed := filepath.Join(root, "allowed")
	for _, dir := range []string{
		filepath.Join(root, ".git"), allowed, filepath.Join(home, ".codex"), outside,
		filepath.Join(fixture, "tmp"),
	} {
		if err = os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.Symlink(outside, filepath.Join(allowed, "link")); err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(fixture, "codex")
	script := "#!/bin/sh\nset -e\nstate=${CODEX_HOME:-$HOME/.codex}\n" +
		`mkdir -p "$state" "$TMPDIR"; touch "$state/state" "$TMPDIR/scratch"` + "\n"
	// #nosec G306 -- the fake agent must be executable.
	if err = os.WriteFile(codex, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("TMPDIR", filepath.Join(fixture, "tmp"))
	runners, err := runnertest.NewRegistry(agentrunner.Registration(codex, "", "", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	agent, _ := runners.Get("agent")
	server := newRunnerTestServer(t, root, agent)
	for _, testCase := range []struct {
		env     map[string]string
		name    string
		refused string
	}{
		{name: "state outside", env: map[string]string{"CODEX_HOME": outside}, refused: "CODEX_HOME"},
		{
			name: "state behind a link", refused: "CODEX_HOME",
			env: map[string]string{"CODEX_HOME": filepath.Join(allowed, "link")},
		},
		{
			name: "state inside",
			env:  map[string]string{"CODEX_HOME": filepath.Join(allowed, "new", "state")},
		},
		{name: "relative state inside", env: map[string]string{"CODEX_HOME": "allowed/relative"}},
		{
			name: "relative state outside", refused: "CODEX_HOME",
			env: map[string]string{"CODEX_HOME": "elsewhere"},
		},
		{name: "default state", env: map[string]string{"CODEX_HOME": ""}},
		{name: "home outside", env: map[string]string{"HOME": outside}, refused: "HOME"},
		{
			name: "home that holds no state",
			env:  map[string]string{"HOME": outside, "CODEX_HOME": filepath.Join(allowed, "state")},
		},
		{name: "temporary files outside", env: map[string]string{"TMPDIR": outside}, refused: "TMPDIR"},
		{name: "temporary files inside", env: map[string]string{"TMPDIR": filepath.Join(allowed, "tmp")}},
		{name: "no temporary directory", env: map[string]string{"TMPDIR": ""}, refused: "TMPDIR"},
		{name: "another variable", env: map[string]string{"JMW_TEST_OTHER": outside}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, receipt, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: ".", TaskID: "agent:codex", Arguments: []string{"a prompt"},
				Env: testCase.env, WriteScope: []string{"allowed"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if testCase.refused == "" {
				if receipt.Status != runstore.StatusOK {
					t.Errorf("run = %#v, want it to write where the caller sent it", receipt)
				}
				return
			}
			if receipt.Status != runstore.StatusSpawnError ||
				!strings.Contains(receipt.Message, "env: "+testCase.refused+" ") ||
				strings.Contains(receipt.Message, fixture) {
				t.Errorf("run = %#v, want a refusal with the name %s and no value", receipt, testCase.refused)
			}
		})
	}
}

// TestTaskEnvIsRefusedBeforeARunExists covers both task tools: a refused call
// leaves no run, and the refusal does not repeat a value.
func TestTaskEnvIsRefusedBeforeARunExists(t *testing.T) {
	const secret = "hunter2"
	const unconfirmed = "env is unavailable: it runs code of the caller's choice, and this " +
		"workspace does not record that shell commands may run without a confirmation; the " +
		"operator allows it with just-mcp-work init --shell-permission allow and a server restart"
	for _, testCase := range []struct {
		env        map[string]string
		name       string
		want       string
		shell      policy.Shell
		permission agentinit.ShellPermission
	}{
		{
			name:  "shell disabled",
			env:   map[string]string{"NAME": secret},
			shell: policy.ShellDisabled,
			want:  `env is unavailable: the workspace policy sets "shell": "disabled"`,
		},
		{
			name:       "shell commands ask",
			env:        map[string]string{"NAME": secret},
			shell:      policy.ShellEnabled,
			permission: agentinit.ShellPermissionAsk,
			want:       unconfirmed,
		},
		{
			name:  "no recorded permission",
			env:   map[string]string{"NAME": secret},
			shell: policy.ShellEnabled,
			want:  unconfirmed,
		},
		{
			name:       "empty name",
			env:        map[string]string{"": secret},
			shell:      policy.ShellEnabled,
			permission: agentinit.ShellPermissionAllow,
			want:       `env: "" is not a variable name`,
		},
		{
			name:       "name with an equals sign",
			env:        map[string]string{"A=B": secret},
			shell:      policy.ShellEnabled,
			permission: agentinit.ShellPermissionAllow,
			want:       `env: "A=B" is not a variable name`,
		},
		{
			name:       "name with a NUL",
			env:        map[string]string{"A\x00": secret},
			shell:      policy.ShellEnabled,
			permission: agentinit.ShellPermissionAllow,
			want:       `env: "A\x00" is not a variable name`,
		},
		{
			name:       "value with a NUL",
			env:        map[string]string{"A": secret + "\x00"},
			shell:      policy.ShellEnabled,
			permission: agentinit.ShellPermissionAllow,
			want:       `env: the value of "A" contains a NUL byte`,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := newRunnerTestServer(t, t.TempDir(), scriptRunner{command: "true"})
			server.config.Shell, server.config.ShellPermission = testCase.shell, testCase.permission
			_, ran, runErr := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: ".", TaskID: "fake:echo", Env: testCase.env,
			})
			_, started, startErr := server.startTask(context.Background(), nil, startTaskInput{
				ProjectPath: ".", TaskID: "fake:echo", Env: testCase.env,
			})
			if err := errors.Join(runErr, startErr); err != nil {
				t.Fatal(err)
			}
			for tool, receipt := range map[string]runReceipt{"run_task": ran, "start_task": started} {
				if receipt.RunID != "" || receipt.Error == nil || receipt.Error.Message != testCase.want {
					t.Errorf("%s = %#v, want the refusal %q and no run", tool, receipt, testCase.want)
				}
			}
			_, listed, err := server.listRuns(context.Background(), nil, listRunsInput{})
			if err != nil || len(listed.Runs) != 0 {
				t.Errorf("runs after the refusals = %#v, %v, want none", listed.Runs, err)
			}
		})
	}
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

// TestLaunchesFindNoBinaryInTheMainCheckoutsVenv names a tool without its
// directory. Go looks it up as the command is made, before the environment is
// taken out of it.
func TestLaunchesFindNoBinaryInTheMainCheckoutsVenv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the tool is a POSIX shell script")
	}
	const tool = "jmw-test-tool"
	install := func(t *testing.T, dir, name string) {
		t.Helper()
		script := "#!/bin/sh\necho " + name + "\n"
		// #nosec G306 -- the fake tool must be executable.
		if err := os.WriteFile(filepath.Join(dir, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, testCase := range []struct {
		name      string
		at        string
		want      string
		elsewhere bool
	}{
		{name: "also elsewhere", at: checkoutWorktree, elsewhere: true, want: "elsewhere\n"},
		{name: "only in the environment", at: checkoutWorktree},
		{name: "in the main checkout", at: checkoutMain, elsewhere: true, want: "main\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := newCheckoutTestServerWith(t, bareNameRunner{tool: tool})
			mainDir := filepath.Join(server.workspace.Root(), filepath.FromSlash(checkoutMain))
			venv := newVenv(t, mainDir, "main")
			install(t, filepath.Join(venv, "bin"), "main")
			other := t.TempDir()
			if testCase.elsewhere {
				install(t, other, "elsewhere")
			}
			t.Setenv("VIRTUAL_ENV", venv)
			t.Setenv("PATH", strings.Join(
				[]string{filepath.Join(venv, "bin"), other, os.Getenv("PATH")},
				string(filepath.ListSeparator),
			))

			tail := int64(4096)
			_, task, err := server.runTask(context.Background(), nil, runTaskInput{
				ProjectPath: testCase.at, TaskID: "fake:echo", TailBytes: &tail,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, block, err := server.defineShellBlock(context.Background(), nil, defineShellBlockInput{
				Argv: []string{tool}, WorkingDirectory: testCase.at,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, command, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
				BlockID: block.BlockID, TailBytes: &tail,
			})
			if err != nil {
				t.Fatal(err)
			}
			for launch, receipt := range map[string]runReceipt{
				"run_task": task, "argv block": command.runReceipt,
			} {
				if testCase.want == "" {
					if receipt.Status != runstore.StatusSpawnError ||
						!strings.Contains(receipt.Message, tool) {
						t.Errorf("%s = %#v, want a refusal that names %s", launch, receipt, tool)
					}
				} else if receipt.StdoutTail != testCase.want {
					t.Errorf("%s printed %q, want %q: %#v", launch, receipt.StdoutTail, testCase.want, receipt)
				}
			}
		})
	}
}

// bareNameRunner runs a tool the way every runner does: by its bare name.
type bareNameRunner struct {
	handlerRunner

	tool string
}

func (candidate bareNameRunner) BuildCommand(
	ctx context.Context,
	projectDir string,
	_ runner.Task,
	_ []string,
) (*exec.Cmd, error) {
	// #nosec G204 -- the test runs its own fixed tool.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), candidate.tool)
	cmd.Dir = projectDir
	return cmd, nil
}

// TestUnresolvedWorktreeLosesOnlyItsMainCheckoutsVenv breaks the link between a
// worktree and its repository in every way a run can meet. Every run starts, and
// it loses only an environment that may be that of the main checkout.
func TestUnresolvedWorktreeLosesOnlyItsMainCheckoutsVenv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the command is POSIX shell")
	}
	for _, broken := range []struct {
		spoil func(mainDir, worktree string) error
		name  string
	}{
		{
			name: "registry entry names another place",
			spoil: func(mainDir, _ string) error {
				entry := filepath.Join(mainDir, ".git", "worktrees", "feature", "gitdir")
				return os.WriteFile(entry, []byte("elsewhere\n"), 0o600)
			},
		},
		{
			name: "marker names a repository that moved away",
			spoil: func(mainDir, worktree string) error {
				gone := filepath.Join(filepath.Dir(mainDir), "gone", ".git", "worktrees", "feature")
				return os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gone+"\n"), 0o600)
			},
		},
		{
			name: "marker is damaged",
			spoil: func(_, worktree string) error {
				return os.WriteFile(filepath.Join(worktree, ".git"), []byte("damaged\n"), 0o600)
			},
		},
		{
			name: "repository has a per-worktree configuration",
			spoil: func(mainDir, _ string) error {
				gitDir := filepath.Join(mainDir, ".git")
				config := []byte("[core]\n\tbare = false\n[extensions]\n\tworktreeConfig = true\n")
				return errors.Join(
					os.WriteFile(filepath.Join(gitDir, "config"), config, 0o600),
					os.WriteFile(filepath.Join(gitDir, "config.worktree"), nil, 0o600),
				)
			},
		},
		{
			name: "marker is a symbolic link",
			spoil: func(mainDir, worktree string) error {
				marker := filepath.Join(worktree, ".git")
				return errors.Join(os.Remove(marker), os.Symlink(filepath.Join(mainDir, ".git"), marker))
			},
		},
		{
			name: "marker names the repository and not its registry",
			spoil: func(mainDir, worktree string) error {
				marker := "gitdir: " + filepath.Join(mainDir, ".git") + "\n"
				return os.WriteFile(filepath.Join(worktree, ".git"), []byte(marker), 0o600)
			},
		},
	} {
		t.Run(broken.name, func(t *testing.T) {
			server := newCheckoutTestServer(t)
			mainDir := filepath.Join(server.workspace.Root(), filepath.FromSlash(checkoutMain))
			worktree := filepath.Join(server.workspace.Root(), filepath.FromSlash(checkoutWorktree))
			if err := broken.spoil(mainDir, worktree); err != nil {
				t.Skipf("the link cannot be broken this way here: %v", err)
			}
			repository := t.TempDir()
			if err := os.MkdirAll(filepath.Join(repository, ".git", "worktrees"), 0o750); err != nil {
				t.Fatal(err)
			}
			// Whether this repository lists the worktree cannot be found out.
			unreadable := t.TempDir()
			if err := errors.Join(
				os.Mkdir(filepath.Join(unreadable, ".git"), 0o750),
				os.WriteFile(filepath.Join(unreadable, ".git", "worktrees"), nil, 0o600),
			); err != nil {
				t.Fatal(err)
			}
			for _, testCase := range []struct {
				name  string
				venv  string
				loses bool
			}{
				{name: "none"},
				{name: "outside any checkout", venv: t.TempDir()},
				{name: "of another repository", venv: filepath.Join(repository, ".venv")},
				{name: "of the worktree", venv: filepath.Join(worktree, ".venv")},
				{name: "of the main checkout", venv: filepath.Join(mainDir, ".venv"), loses: true},
				{name: "of a damaged repository", venv: filepath.Join(unreadable, ".venv"), loses: true},
			} {
				t.Run(testCase.name, func(t *testing.T) {
					t.Setenv("VIRTUAL_ENV", testCase.venv)
					tail := int64(4096)
					_, receipt, err := server.runShellCommand(context.Background(), nil, runShellCommandInput{
						Command:          `printf %s "$VIRTUAL_ENV"`,
						WorkingDirectory: checkoutWorktree,
						TailBytes:        &tail,
					})
					if err != nil {
						t.Fatal(err)
					}
					want := testCase.venv
					if testCase.loses {
						want = ""
					}
					if receipt.Status != runstore.StatusOK || receipt.StdoutTail != want {
						t.Errorf("run = %#v, want it to see VIRTUAL_ENV %q", receipt, want)
					}
				})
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
