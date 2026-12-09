// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package agentrunner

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

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

func TestPublicDocumentsIncludeEveryTaskID(t *testing.T) {
	for _, document := range []string{"SECURITY.md", "docs/agent-guide.md"} {
		t.Run(document, func(t *testing.T) {
			content, err := os.ReadFile(filepath.Join("..", "..", "..", document))
			if err != nil {
				t.Fatal(err)
			}
			text := string(content)
			for _, spec := range taskSpecs("", "", "", "", "") {
				id := runnerName + ":" + spec.ID
				if !strings.Contains(text, "`"+id+"`") {
					t.Errorf("%s: missing task ID %s", document, id)
				}
			}
		})
	}
}

func TestCommandSurvivesCancellation(t *testing.T) {
	dir := t.TempDir()
	writeGitFile(t, dir)
	r := newRunner(taskSpecs(os.Args[0], "", "", "", ""))
	task := taskByID(t, r, "agent:codex")
	for _, scoped := range []bool{false, true} {
		runnertest.CommandSurvivesCancellation(t, func(ctx context.Context) (*exec.Cmd, error) {
			if scoped {
				return r.BuildScopedCommand(ctx, dir, task, []string{"test prompt"})
			}
			return r.BuildCommand(ctx, dir, task, []string{"test prompt"})
		})
	}
}

func TestBuildCommandsRefuseMissingAgentBinary(t *testing.T) {
	dir := t.TempDir()
	writeGitFile(t, dir)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	installed := resolvedAgentRunner(t, executable, executable)
	task := taskByID(t, installed, "agent:codex")
	binary := filepath.Join(dir, "missing-codex")
	r := resolvedAgentRunner(t, binary, executable)
	for name, build := range map[string]func(
		context.Context, string, runner.Task, []string,
	) (*exec.Cmd, error){
		"BuildCommand":       r.BuildCommand,
		"BuildScopedCommand": r.BuildScopedCommand,
	} {
		t.Run(name, func(t *testing.T) {
			cmd, err := build(t.Context(), dir, task, []string{"test prompt"})
			if cmd != nil || !errors.Is(err, runner.ErrToolUnavailable) ||
				!strings.Contains(err.Error(), binary) {
				t.Fatalf("command = %v, error = %v, want unavailable tool %q", cmd, err, binary)
			}
		})
	}
}

func TestRegistrationDeclaresExactReviewedPermissionPrompt(t *testing.T) {
	catalog, err := runner.NewCatalog(Registration("", "", "", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	requests := catalog.PermissionRequests()
	if len(requests) != 1 {
		t.Fatalf("permission requests = %#v", requests)
	}
	request := requests[0]
	wantSummary := "Launches Codex, Claude Code, Antigravity CLI, Cursor Agent, " +
		"or Grok Build with a prompt."
	if request.Name != "agent" || !request.Reviewed || request.Default != runner.ModeSafe ||
		request.Title != "AI agent" ||
		request.Summary != wantSummary {
		t.Fatalf("agent permission request = %#v", request)
	}
	want := []runner.PermissionChoice{
		{
			Mode:        runner.ModeSafe,
			Label:       "Enabled (safe default)",
			Description: "Expose only the fixed coding-agent prompt tasks; no extra CLI flags are accepted.",
			Warning: "The launched coding agent can act with your permissions in this checkout; " +
				"JMW does not sandbox it. Cursor uses --trust --force to apply edits and " +
				"commands without confirmation; Cursor deny rules and JMW write_scope still apply.",
		},
		{
			Mode:        runner.ModeDisabled,
			Label:       "Disabled",
			Description: "Do not expose the coding-agent runner or its tasks.",
		},
	}
	if !reflect.DeepEqual(request.Choices, want) {
		t.Fatalf("agent permission choices = %#v, want %#v", request.Choices, want)
	}
}

func TestRegistrationRejectsAllMode(t *testing.T) {
	catalog, err := runner.NewCatalog(Registration("", "", "", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Resolve(
		[]runner.Selection{{Name: runnerName, Mode: runner.ModeAll}},
	); err == nil {
		t.Fatal("agent runner accepted all mode")
	}
}

func TestRunnerDoesNotImplementVersionProvider(t *testing.T) {
	r := newRunner(taskSpecs("", "", "", "", ""))
	if _, implemented := any(r).(runner.VersionProvider); implemented {
		t.Fatal("agent runner must not implement VersionProvider")
	}
}

func TestDetectAcceptsGitDirectoryAndRegularFileOnly(t *testing.T) {
	r := newRunner(taskSpecs("", "", "", "", ""))

	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, gitPath), 0o700); err != nil {
		t.Fatal(err)
	}
	assertDetected(t, r, directory, true)

	file := t.TempDir()
	writeGitFile(t, file)
	assertDetected(t, r, file, true)

	link := t.TempDir()
	if err := os.Symlink(filepath.Join(file, gitPath), filepath.Join(link, gitPath)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	assertDetected(t, r, link, false)

	assertDetected(t, r, t.TempDir(), false)
}

func TestListTasksMarksAgentsWithoutBinariesUnavailableWithoutRedetecting(t *testing.T) {
	dir := t.TempDir()

	t.Run("both present", func(t *testing.T) {
		tasks, err := resolvedAgentRunner(t, "go", "go").ListTasks(context.Background(), dir)
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		want := []string{
			"agent:codex", "agent:claude", "agent:antigravity", "agent:cursor", "agent:grok",
		}
		if got := taskIDs(tasks); !reflect.DeepEqual(got, want) {
			t.Fatalf("task IDs = %#v, want %#v", got, want)
		}
		empty := ""
		modelDescription := "optional model: ASCII letter or digit first; " +
			"then ASCII letters, digits, or ._-@[]"
		wantCodex := []runner.Param{
			{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
			{Name: "model", Kind: runner.ParamSingular, Default: &empty, Doc: modelDescription},
			{
				Name:    "effort",
				Kind:    runner.ParamSingular,
				Default: &empty,
				Doc:     "optional model reasoning effort",
			},
		}
		wantClaude := []runner.Param{
			{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
			{Name: "model", Kind: runner.ParamSingular, Default: &empty, Doc: modelDescription},
			{Name: "effort", Kind: runner.ParamSingular, Default: &empty, Doc: "optional effort"},
		}
		if got, want := tasks[0].Params, wantCodex; !reflect.DeepEqual(got, want) {
			t.Fatalf("codex parameters = %#v, want %#v", got, want)
		}
		if got, want := tasks[1].Params, wantClaude; !reflect.DeepEqual(got, want) {
			t.Fatalf("claude parameters = %#v, want %#v", got, want)
		}
		if got, want := tasks[0].Meta["command"],
			"exec [-m <model>] [-c model_reasoning_effort=<effort>] -- <prompt>"; got != want {
			t.Fatalf("codex command metadata = %#v, want %#v", got, want)
		}
		if got, want := tasks[1].Meta["command"],
			"-p [--model <model>] [--effort <effort>] -- <prompt>"; got != want {
			t.Fatalf("claude command metadata = %#v, want %#v", got, want)
		}
	})

	t.Run("one missing", func(t *testing.T) {
		tasks, err := resolvedAgentRunner(t, "go", "jmw-absent-claude-fixture").ListTasks(
			context.Background(),
			dir,
		)
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		assertUnavailableAgents(t, tasks, map[string]string{
			"agent:claude":      "jmw-absent-claude-fixture",
			"agent:antigravity": "jmw-absent-claude-fixture",
		})
	})

	t.Run("both missing", func(t *testing.T) {
		agentRunner := resolvedAgentRunner(
			t,
			"jmw-absent-codex-fixture",
			"jmw-absent-claude-fixture",
		)
		tasks, err := agentRunner.ListTasks(context.Background(), dir)
		if err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
		assertUnavailableAgents(t, tasks, map[string]string{
			"agent:codex":       "jmw-absent-codex-fixture",
			"agent:claude":      "jmw-absent-claude-fixture",
			"agent:antigravity": "jmw-absent-claude-fixture",
			"agent:cursor":      "jmw-absent-codex-fixture",
			"agent:grok":        "jmw-absent-codex-fixture",
		})
	})
}

// assertUnavailableAgents requires every agent task in table order, with a
// missing-binary reason on exactly the wanted ones.
func assertUnavailableAgents(t *testing.T, tasks []runner.Task, want map[string]string) {
	t.Helper()
	ids := []string{
		"agent:codex", "agent:claude", "agent:antigravity", "agent:cursor", "agent:grok",
	}
	if got := taskIDs(tasks); !reflect.DeepEqual(got, ids) {
		t.Fatalf("task IDs = %#v, want %#v", got, ids)
	}
	for _, task := range tasks {
		binary, missing := want[task.ID]
		if !missing {
			if task.Unavailable != "" {
				t.Errorf("%s is unavailable: %s", task.ID, task.Unavailable)
			}
			continue
		}
		prefix := "find the " + binary + " binary: " + runner.ErrToolUnavailable.Error()
		if !strings.HasPrefix(task.Unavailable, prefix) {
			t.Errorf("%s reason = %q, want prefix %q", task.ID, task.Unavailable, prefix)
		}
	}
}

func TestListTasksLooksUpEachBinaryWithoutExecutingIt(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "agent-fixture")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	r := newRunner(taskSpecs(binary, binary, binary, binary, binary))

	tasks, err := r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks before install: %v", err)
	}
	for _, task := range tasks {
		if task.Unavailable == "" {
			t.Fatalf("%s is available before install", task.ID)
		}
	}

	// #nosec G306 -- the fixture must be executable for exec.LookPath to find it.
	if err = os.WriteFile(binary, []byte("#!/bin/sh\ntouch \"$0.ran\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	tasks, err = r.ListTasks(context.Background(), dir)
	if err != nil {
		t.Fatalf("ListTasks after install: %v", err)
	}
	assertUnavailableAgents(t, tasks, nil)
	if _, err := os.Stat(binary + ".ran"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("discovery executed agent binary: %v", err)
	}
}

func TestListTasksDiscoversNewClientsWithoutCodexOrClaude(t *testing.T) {
	r := newRunner(taskSpecs(
		"jmw-absent-codex",
		"jmw-absent-claude",
		os.Args[0],
		os.Args[0],
		os.Args[0],
	))
	tasks, err := r.ListTasks(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	assertUnavailableAgents(t, tasks, map[string]string{
		"agent:codex":  "jmw-absent-codex",
		"agent:claude": "jmw-absent-claude",
	})
	for _, task := range tasks[2:] {
		err = r.ValidateTaskInput(task, []string{"valid prompt", "--unsafe"})
		wantError := fmt.Sprintf(
			"task %q parameter %q must start with an ASCII letter or digit "+
				"and contain only ASCII letters, digits, or ._-@[]",
			task.ID,
			"model",
		)
		if err == nil || err.Error() != wantError {
			t.Fatalf("%s model flag error = %v, want %s", task.ID, err, wantError)
		}
		if err = r.ValidateTaskInput(task, []string{"prompt", "", "ultra"}); err == nil {
			t.Fatalf("%s accepted an unsupported effort", task.ID)
		}
	}
	if err = r.ValidateTaskInput(taskByID(t, r, "agent:grok"),
		[]string{"prompt", "", "max"}); err == nil {
		t.Fatal("Grok accepted max effort")
	}
}

func TestBuildCommandUsesExactArgv(t *testing.T) {
	useAgentLookupFixtures(t, "codex", "claude", "grok", "agy")
	dir := t.TempDir()
	writeGitFile(t, dir)
	r := newRunner(taskSpecs("", "", "", "", ""))

	for _, test := range []struct {
		name string
		id   string
		args []string
		want []string
	}{
		{
			"codex prompt",
			"agent:codex",
			[]string{"fix the test"},
			[]string{"codex", "exec", "--", "fix the test"},
		},
		{
			"codex flag-shaped prompt",
			"agent:codex",
			[]string{"--cd=/tmp"},
			[]string{"codex", "exec", "--", "--cd=/tmp"},
		},
		{
			"codex model",
			"agent:codex",
			[]string{"fix the test", "gpt-5"},
			[]string{"codex", "exec", "-m", "gpt-5", "--", "fix the test"},
		},
		{
			"codex model effort",
			"agent:codex",
			[]string{"fix the test", "gpt-5", "high"},
			[]string{
				"codex",
				"exec",
				"-m",
				"gpt-5",
				"-c",
				"model_reasoning_effort=high",
				"--",
				"fix the test",
			},
		},
		{
			"codex default model effort",
			"agent:codex",
			[]string{"fix the test", "", "high"},
			[]string{"codex", "exec", "-c", "model_reasoning_effort=high", "--", "fix the test"},
		},
		{
			"claude prompt",
			"agent:claude",
			[]string{"fix the test"},
			[]string{"claude", "-p", "--", "fix the test"},
		},
		{
			"claude flag-shaped prompt",
			"agent:claude",
			[]string{"--cd=/tmp"},
			[]string{"claude", "-p", "--", "--cd=/tmp"},
		},
		{
			"claude model",
			"agent:claude",
			[]string{"fix the test", "sonnet"},
			[]string{"claude", "-p", "--model", "sonnet", "--", "fix the test"},
		},
		{
			"claude model effort",
			"agent:claude",
			[]string{"fix the test", "sonnet", "high"},
			[]string{"claude", "-p", "--model", "sonnet", "--effort", "high", "--", "fix the test"},
		},
		{
			"claude default model effort",
			"agent:claude",
			[]string{"fix the test", "", "max"},
			[]string{"claude", "-p", "--effort", "max", "--", "fix the test"},
		},
		{
			"grok prompt",
			"agent:grok",
			[]string{"fix the test"},
			[]string{"grok", "--output-format", "plain", "--single=fix the test"},
		},
		{
			"grok flag-shaped prompt",
			"agent:grok",
			[]string{"--always-approve"},
			[]string{"grok", "--output-format", "plain", "--single=--always-approve"},
		},
		{
			"grok model effort",
			"agent:grok",
			[]string{"fix the test", "grok-model", "xhigh"},
			[]string{
				"grok",
				"--output-format",
				"plain",
				"--model",
				"grok-model",
				"--reasoning-effort",
				"xhigh",
				"--single=fix the test",
			},
		},
		{
			"grok default model effort",
			"agent:grok",
			[]string{"fix the test", "", "medium"},
			[]string{
				"grok",
				"--output-format",
				"plain",
				"--reasoning-effort",
				"medium",
				"--single=fix the test",
			},
		},
		{
			"antigravity prompt",
			"agent:antigravity",
			[]string{"fix the test"},
			[]string{"agy", "--output-format", "text", "--print=fix the test"},
		},
		{
			"antigravity flag-shaped prompt",
			"agent:antigravity",
			[]string{"--dangerously-skip-permissions"},
			[]string{"agy", "--output-format", "text", "--print=--dangerously-skip-permissions"},
		},
		{
			"antigravity model effort",
			"agent:antigravity",
			[]string{"fix the test", "gemini-model", "xhigh"},
			[]string{
				"agy",
				"--output-format",
				"text",
				"--model",
				"gemini-model",
				"--effort",
				"xhigh",
				"--print=fix the test",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd, err := r.BuildCommand(context.Background(), dir, taskByID(t, r, test.id), test.args)
			if err != nil {
				t.Fatalf("BuildCommand: %v", err)
			}
			if !reflect.DeepEqual(cmd.Args, test.want) {
				t.Fatalf("command args = %#v, want %#v", cmd.Args, test.want)
			}
			if cmd.Dir != dir {
				t.Fatalf("command dir = %q, want %q", cmd.Dir, dir)
			}
		})
	}
}

func TestClaudeRejectsModelDispatchPrefixes(t *testing.T) {
	useAgentLookupFixtures(t, "claude")
	r := newRunner(taskSpecs("", "", "", "", ""))
	task := taskByID(t, r, "agent:claude")
	dir := t.TempDir()
	writeGitFile(t, dir)
	for _, model := range []string{"cc://x", "cc+unix://x"} {
		t.Run(model, func(t *testing.T) {
			args := []string{"update", model}
			want := `task "agent:claude" parameter "model" must start with an ASCII letter ` +
				`or digit and contain only ASCII letters, digits, or ._-@[]`
			if err := r.ValidateTaskInput(task, args); err == nil || err.Error() != want {
				t.Errorf("ValidateTaskInput = %v, want %s", err, want)
			}
			if cmd, err := r.BuildCommand(context.Background(), dir, task, args); err == nil ||
				err.Error() != want || cmd != nil {
				t.Errorf("BuildCommand = %v, %v, want nil, %s", cmd, err, want)
			}
		})
	}
}

func TestAgentModelAllowlistRejectsInvalidValues(t *testing.T) {
	useAgentLookupFixtures(t, "codex", "claude", "grok", "agy", "cursor-agent")
	specs := taskSpecs("", "", "", "", "")
	r := newRunner(specs)
	dir := t.TempDir()
	writeGitFile(t, dir)
	for _, spec := range specs {
		t.Run(spec.ID, func(t *testing.T) {
			task := taskByID(t, r, "agent:"+spec.ID)
			for _, model := range []string{
				"a/b", "a:b", "a b", "a+b", "a=b", "é", "aé", "model with spaces",
				"_model", ".model", "@model", "[model]", "a\x00b", "a\nb", "a\tb",
			} {
				t.Run(model, func(t *testing.T) {
					args := []string{"review this change", model}
					want := fmt.Sprintf(
						"task %q parameter %q must start with an ASCII letter or digit "+
							"and contain only ASCII letters, digits, or ._-@[]",
						task.ID,
						"model",
					)
					if err := r.ValidateTaskInput(task, args); err == nil || err.Error() != want {
						t.Errorf("ValidateTaskInput = %v, want %s", err, want)
					}
					for _, build := range []func(
						context.Context,
						string,
						runner.Task,
						[]string,
					) (*exec.Cmd, error){r.BuildCommand, r.BuildScopedCommand} {
						if cmd, err := build(context.Background(), dir, task, args); err == nil ||
							err.Error() != want || cmd != nil {
							t.Errorf("build = %v, %v, want nil, %s", cmd, err, want)
						}
					}
				})
			}
		})
	}
}

func TestAgentModelAllowlistArgv(t *testing.T) {
	useAgentLookupFixtures(t, "codex", "claude", "grok", "agy", "cursor-agent")
	r := newRunner(taskSpecs("", "", "", "", ""))
	dir := t.TempDir()
	writeGitFile(t, dir)
	for _, test := range []struct {
		id     string
		prefix []string
		flag   string
		suffix []string
	}{
		{"codex", []string{"codex", "exec"}, "-m", []string{"--", "review this change"}},
		{"claude", []string{"claude", "-p"}, "--model", []string{"--", "review this change"}},
		{
			"cursor",
			[]string{"cursor-agent", "--print", "--output-format", "text", "--trust", "--force"},
			"--model",
			[]string{"--", "review this change"},
		},
		{
			"antigravity",
			[]string{"agy", "--output-format", "text"},
			"--model",
			[]string{"--print=review this change"},
		},
		{
			"grok",
			[]string{"grok", "--output-format", "plain"},
			"--model",
			[]string{"--single=review this change"},
		},
	} {
		t.Run(test.id, func(t *testing.T) {
			for _, model := range []string{
				"", "gpt-6.1-sol", "opus", "claude-opus-5-5", "grok-4",
				"claude-sonnet-4-5@20250929", "opus[1m]", "0AZ_a.-@[]", strings.Repeat("a", 129),
			} {
				t.Run(model, func(t *testing.T) {
					task := taskByID(t, r, "agent:"+test.id)
					args := []string{"review this change", model}
					if err := r.ValidateTaskInput(task, args); err != nil {
						t.Fatal(err)
					}
					cmd, err := r.BuildCommand(context.Background(), dir, task, args)
					if err != nil {
						t.Fatal(err)
					}
					want := append([]string(nil), test.prefix...)
					if model != "" {
						want = append(want, test.flag, model)
					}
					want = append(want, test.suffix...)
					if !reflect.DeepEqual(cmd.Args, want) {
						t.Errorf("argv = %q, want %q", cmd.Args, want)
					}
				})
			}
		})
	}
}

func TestTaskSpecsRejectUnconstrainedParameter(t *testing.T) {
	specs := taskSpecs("", "", "", "", "")
	empty := ""
	specs[0].Command.params = append(specs[0].Command.params, taskParam{
		Param: runner.Param{Name: "unbounded", Kind: runner.ParamSingular, Default: &empty},
		argv:  []string{"--unbounded", "<unbounded>"},
	})
	want := `agent task "codex" parameter "unbounded" has no value constraint`
	if err := validateTaskSpecs(specs); err == nil || err.Error() != want {
		t.Fatalf("validateTaskSpecs = %v, want %s", err, want)
	}
}

func TestTaskSpecsEnforceCombinedParameterConstraints(t *testing.T) {
	specs := taskSpecs("", "", "", "", "")
	empty := ""
	param := taskParam{
		Param:           runner.Param{Name: "bounded", Kind: runner.ParamSingular, Default: &empty},
		argv:            []string{"--bounded", "<bounded>"},
		allowedValues:   []string{"allowed-value"},
		namePunctuation: "-",
	}
	specs[0].Command.params = append(specs[0].Command.params, param)
	if err := validateTaskSpecs(specs); err != nil {
		t.Fatalf("validateTaskSpecs: %v", err)
	}
	r := newRunner(specs)
	want := `task "agent:codex" parameter "bounded" must be one of allowed-value`
	err := r.ValidateTaskInput(
		canonicalTask(specs[0]),
		[]string{"valid prompt", "", "", "other-value"},
	)
	if err == nil || err.Error() != want {
		t.Fatalf("ValidateTaskInput = %v, want %s", err, want)
	}
}

func TestAgentPromptSafetyMatrix(t *testing.T) {
	useAgentLookupFixtures(t, "codex", "claude", "grok", "agy", "cursor-agent")
	specs := taskSpecs("", "", "", "", "")
	r := newRunner(specs)
	dir := t.TempDir()
	writeGitFile(t, dir)
	matrix := map[string]struct {
		basis  string
		prompt string
		argv   []string
	}{
		"codex": {
			"after --, CLI stops subcommand parsing (source-derived)",
			"resume",
			[]string{"codex", "exec", "--", "resume"},
		},
		"claude": {
			"-p skips subcommand registration (source-derived); " +
				"cc:// and cc+unix:// triggers excluded by the model allowlist",
			"update",
			[]string{"claude", "-p", "--", "update"},
		},
		"cursor": {
			"after --, plus single-word refusal in TestCursorRejectsSingleWordPrompts",
			"update now",
			[]string{
				"cursor-agent",
				"--print",
				"--output-format",
				"text",
				"--trust",
				"--force",
				"--",
				"update now",
			},
		},
		"grok": {
			"bound --flag=",
			"--help",
			[]string{"grok", "--output-format", "plain", "--single=--help"},
		},
		"antigravity": {
			"bound --flag=",
			"--help",
			[]string{"agy", "--output-format", "text", "--print=--help"},
		},
	}
	if len(matrix) != len(specs) {
		t.Errorf("prompt safety matrix has %d rows for %d tasks", len(matrix), len(specs))
	}
	for _, spec := range specs {
		t.Run(spec.ID, func(t *testing.T) {
			test, ok := matrix[spec.ID]
			if !ok || test.basis == "" {
				t.Fatal("task requires an explicit prompt safety basis and argv regression")
			}
			cmd, err := r.BuildCommand(
				context.Background(),
				dir,
				taskByID(t, r, "agent:"+spec.ID),
				[]string{test.prompt},
			)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cmd.Args, test.argv) {
				t.Errorf("%s: argv = %q, want %q", test.basis, cmd.Args, test.argv)
			}
		})
	}
}

func TestBuildScopedCommandUsesScopedPrefixFromTaskTable(t *testing.T) {
	useAgentLookupFixtures(t, "codex", "claude")
	dir := t.TempDir()
	writeGitFile(t, dir)
	r := newRunner(taskSpecs("", "", "", "", ""))

	codex := taskByID(t, r, "agent:codex")
	scopedCodex, err := r.BuildScopedCommand(
		context.Background(),
		dir,
		codex,
		[]string{"fix the test", "gpt-5", "high"},
	)
	if err != nil {
		t.Fatalf("BuildScopedCommand(codex): %v", err)
	}
	wantCodex := []string{
		"codex", "exec", "--sandbox", "danger-full-access",
		"-m", "gpt-5", "-c", "model_reasoning_effort=high", "--", "fix the test",
	}
	if !reflect.DeepEqual(scopedCodex.Args, wantCodex) {
		t.Fatalf("scoped codex args = %#v, want %#v", scopedCodex.Args, wantCodex)
	}

	claude := taskByID(t, r, "agent:claude")
	args := []string{"fix the test", "sonnet", "high"}
	unscopedClaude, err := r.BuildCommand(context.Background(), dir, claude, args)
	if err != nil {
		t.Fatalf("BuildCommand(claude): %v", err)
	}
	scopedClaude, err := r.BuildScopedCommand(context.Background(), dir, claude, args)
	if err != nil {
		t.Fatalf("BuildScopedCommand(claude): %v", err)
	}
	if !reflect.DeepEqual(scopedClaude.Args, unscopedClaude.Args) {
		t.Fatalf(
			"scoped claude args = %#v, want unscoped args %#v",
			scopedClaude.Args,
			unscopedClaude.Args,
		)
	}
}

func TestTaskWriteScopeUsesCLIStateDirectoryRule(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(taskSpecs(os.Args[0], os.Args[0], os.Args[0], os.Args[0], os.Args[0]))
	for _, test := range []struct {
		name  string
		id    string
		env   string
		value string
		want  string
		unset bool
	}{
		{
			name:  "codex override",
			id:    "agent:codex",
			env:   "CODEX_HOME",
			value: "relative-codex-home",
			want:  "relative-codex-home",
		},
		{
			name: "codex empty override",
			id:   "agent:codex",
			env:  "CODEX_HOME",
			want: filepath.Join(home, ".codex"),
		},
		{
			name:  "codex unset override",
			id:    "agent:codex",
			env:   "CODEX_HOME",
			unset: true,
			want:  filepath.Join(home, ".codex"),
		},
		{
			name:  "claude override",
			id:    "agent:claude",
			env:   "CLAUDE_CONFIG_DIR",
			value: "relative-claude-home",
			want:  "relative-claude-home",
		},
		{
			name: "claude empty override",
			id:   "agent:claude",
			env:  "CLAUDE_CONFIG_DIR",
			want: filepath.Join(home, ".claude"),
		},
		{
			name:  "claude unset override",
			id:    "agent:claude",
			env:   "CLAUDE_CONFIG_DIR",
			unset: true,
			want:  filepath.Join(home, ".claude"),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(test.env, test.value)
			if test.unset {
				if unsetErr := os.Unsetenv(test.env); unsetErr != nil {
					t.Fatal(unsetErr)
				}
			}
			got, scopeErr := r.TaskWriteScope(taskByID(t, r, test.id), os.Getenv)
			want := []string{test.want}
			if scopeErr != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("TaskWriteScope(%q) = %q, %v; want %q", test.id, got, scopeErr, want)
			}
		})
	}
}

func TestNewAgentsKeepTheirStateInsideTheWriteScope(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	r := newRunner(taskSpecs("", "", "", "", ""))
	t.Setenv("GROK_HOME", "")
	for id, relative := range map[string]string{
		"agent:grok":        ".grok",
		"agent:antigravity": ".gemini",
	} {
		paths, scopeErr := r.TaskWriteScope(taskByID(t, r, id), os.Getenv)
		if scopeErr != nil || !reflect.DeepEqual(paths, []string{filepath.Join(home, relative)}) {
			t.Fatalf("TaskWriteScope(%s) = %q, %v", id, paths, scopeErr)
		}
	}
	t.Setenv("GROK_HOME", "custom-grok-home")
	paths, err := r.TaskWriteScope(taskByID(t, r, "agent:grok"), os.Getenv)
	if err != nil || !reflect.DeepEqual(paths, []string{"custom-grok-home"}) {
		t.Fatalf("Grok home override = %q, %v", paths, err)
	}
	_, err = r.TaskWriteScope(taskByID(t, r, "agent:grok"), func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "is not set") {
		t.Fatalf("Grok state without a home directory = %v, want an error", err)
	}
}

func TestGrokScopedCommandDisablesTheNestedSandbox(t *testing.T) {
	useAgentLookupFixtures(t, "grok")
	dir := t.TempDir()
	writeGitFile(t, dir)
	r := newRunner(taskSpecs("", "", "", "", ""))
	cmd, err := r.BuildScopedCommand(context.Background(), dir,
		taskByID(t, r, "agent:grok"), []string{"prompt"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"grok", "--output-format", "plain", "--sandbox", "off", "--single=prompt"}
	if !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("scoped Grok args = %q, want %q", cmd.Args, want)
	}
}

func useAgentLookupFixtures(t *testing.T, binaries ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, binary := range binaries {
		if runtime.GOOS == "windows" {
			binary += ".exe"
		}
		// #nosec G306 -- these files must be executable to pass lookup during command construction.
		if err := os.WriteFile(filepath.Join(dir, binary), nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
}

func TestCommandRenderingComesFromTaskTable(t *testing.T) {
	empty := ""
	spec := taskSpec{
		ID:          "fixture",
		Name:        "fixture",
		Description: "Run the fixture agent.",
		Access: map[runner.Mode]runner.ArgumentPolicy{
			runner.ModeSafe: runner.ArgumentsDeclared,
		},
		Command: agentCommand{
			binary:      "fixture-agent",
			stateDir:    ".fixture-agent",
			stateDirEnv: "FIXTURE_AGENT_HOME",
			argv:        []string{"run"},
			params: []taskParam{
				{
					Param: runner.Param{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
					argv:  []string{"--", "<prompt>"},
				},
				{
					Param: runner.Param{
						Name:    "model",
						Kind:    runner.ParamSingular,
						Default: &empty,
						Doc:     "optional model",
					},
					argv:            []string{"--fixture-model", "<model>"},
					namePunctuation: modelNamePunctuation,
				},
			},
		},
	}
	if err := validateTaskSpecs([]taskSpec{spec}); err != nil {
		t.Fatalf("validateTaskSpecs: %v", err)
	}
	r := newRunner([]taskSpec{spec})
	task := taskByID(t, r, "agent:fixture")
	if got, want := task.Meta["command"], "run [--fixture-model <model>] -- <prompt>"; got != want {
		t.Fatalf("command metadata = %#v, want %#v", got, want)
	}
	_, argv, err := r.commandArgs(task, []string{"review", "fixture-model"})
	if err != nil {
		t.Fatalf("commandArgs: %v", err)
	}
	if want := []string{
		"run",
		"--fixture-model",
		"fixture-model",
		"--",
		"review",
	}; !reflect.DeepEqual(argv, want) {
		t.Fatalf("command args = %#v, want %#v", argv, want)
	}
}

func TestValidateTaskInputRejectsInvalidInputs(t *testing.T) {
	r := newRunner(taskSpecs("", "", "", "", ""))
	codex := taskByID(t, r, "agent:codex")
	claude := taskByID(t, r, "agent:claude")

	//nolint:govet // Field order follows the reading order of the table rows below.
	for _, test := range []struct {
		name string
		task runner.Task
		args []string
		want string
	}{
		{"empty prompt", codex, []string{" \t "}, `task "agent:codex" requires a non-empty prompt`},
		{"zero arguments", codex, nil, `task "agent:codex" requires a prompt argument`},
		{
			"too many arguments",
			claude,
			[]string{"prompt", "model", "effort", "extra"},
			`task "agent:claude" accepts at most 3 arguments`,
		},
		{
			"model flag",
			codex,
			[]string{"prompt", "--danger"},
			`task "agent:codex" parameter "model" must start with an ASCII letter or digit ` +
				`and contain only ASCII letters, digits, or ._-@[]`,
		},
		{
			"effort flag",
			codex,
			[]string{"prompt", "model", "-c"},
			`task "agent:codex" parameter "effort" must be a value, not a flag`,
		},
		{
			"model surrounding whitespace",
			codex,
			[]string{"prompt", " gpt-5"},
			`task "agent:codex" parameter "model" must start with an ASCII letter or digit ` +
				`and contain only ASCII letters, digits, or ._-@[]`,
		},
		{
			"blank optional slot",
			codex,
			[]string{"prompt", " "},
			`task "agent:codex" parameter "model" must start with an ASCII letter or digit ` +
				`and contain only ASCII letters, digits, or ._-@[]`,
		},
		{
			"invalid codex effort",
			codex,
			[]string{"prompt", "", "maximum"},
			`task "agent:codex" parameter "effort" must be one of low, medium, high, xhigh, max, ultra`,
		},
		{
			"invalid claude effort",
			claude,
			[]string{"prompt", "", "ultra"},
			`task "agent:claude" parameter "effort" must be one of low, medium, high, xhigh, max`,
		},
		{
			"foreign runner",
			runner.Task{ID: "go:test", Runner: "go"},
			[]string{"prompt"},
			`task "go:test" does not belong to the agent runner`,
		},
		{
			"unknown command",
			runner.Task{ID: "agent:any", Runner: "agent"},
			[]string{"prompt"},
			`task "agent:any" has an unsupported agent command`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := r.ValidateTaskInput(test.task, test.args)
			if err == nil {
				t.Fatal("ValidateTaskInput accepted invalid input")
			}
			if err.Error() != test.want {
				t.Fatalf("ValidateTaskInput error = %q, want %q", err, test.want)
			}
		})
	}

	t.Run("tampered metadata", func(t *testing.T) {
		tampered := taskByID(t, r, "agent:codex")
		tampered.Meta["command"] = "exec --danger <prompt>"
		if err := r.ValidateTaskInput(tampered, []string{"prompt"}); err == nil {
			t.Fatal("ValidateTaskInput accepted tampered task metadata")
		}
	})
	t.Run("tampered parameters", func(t *testing.T) {
		tampered := taskByID(t, r, "agent:codex")
		tampered.Params[1].Name = "extra"
		if err := r.ValidateTaskInput(tampered, []string{"prompt"}); err == nil {
			t.Fatal("ValidateTaskInput accepted tampered task parameters")
		}
	})
}

func TestInvalidTaskTablesAreRejectedAtResolve(t *testing.T) {
	valid := taskSpecs("codex", "claude", "grok", "agy", "cursor-agent")
	missingRenderer := cloneTaskSpecs(valid)
	missingRenderer[0].Command.params[1].argv = nil
	missingStateDir := cloneTaskSpecs(valid)
	missingStateDir[0].Command.stateDir = ""
	rejectedPolicy := cloneTaskSpecs(valid)
	rejectedPolicy[0].Access = map[runner.Mode]runner.ArgumentPolicy{
		runner.ModeSafe: runner.ArgumentsRejected,
	}
	for _, test := range []struct {
		name  string
		specs []taskSpec
	}{
		{"empty", nil},
		{"duplicate id", append(valid, valid[0])},
		{"rejected policy", rejectedPolicy[:1]},
		{"missing binary", []taskSpec{{
			ID: "codex", Name: "codex", Description: "run",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{argv: []string{"exec"}, params: valid[0].Command.params},
		}}},
		{"missing state directory", missingStateDir[:1]},
		{"missing prompt", []taskSpec{{
			ID: "codex", Name: "codex", Description: "run",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{
				binary: "codex", argv: []string{"exec"},
				params: []taskParam{{Param: runner.Param{Name: "model", Kind: runner.ParamSingular}}},
			},
		}}},
		{"missing parameter renderer", missingRenderer[:1]},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalog, err := runner.NewCatalog(registration(test.specs))
			if err != nil {
				t.Fatalf("NewCatalog: %v", err)
			}
			if _, err := catalog.Resolve(
				[]runner.Selection{{Name: runnerName, Mode: runner.ModeSafe}},
			); err == nil {
				t.Fatal("Resolve accepted invalid task table")
			}
		})
	}
}

func resolvedAgentRunner(t *testing.T, codexBinary, claudeBinary string) *Runner {
	t.Helper()
	registry, err := runnertest.ResolveRegistry(
		[]runner.Selection{{Name: runnerName, Mode: runner.ModeSafe}},
		registration(taskSpecs(codexBinary, claudeBinary, codexBinary, claudeBinary, codexBinary)),
	)
	if err != nil {
		t.Fatal(err)
	}
	resolved, found := registry.Get(runnerName)
	if !found {
		t.Fatal("agent runner is absent")
	}
	r, ok := resolved.(*Runner)
	if !ok {
		t.Fatalf("resolved runner = %T, want *Runner", resolved)
	}
	return r
}

func assertDetected(t *testing.T, r *Runner, dir string, want bool) {
	t.Helper()
	detected, err := r.Detect(dir)
	if err != nil {
		t.Fatalf("Detect(%q): %v", dir, err)
	}
	if detected != want {
		t.Fatalf("Detect(%q) = %t, want %t", dir, detected, want)
	}
}

func writeGitFile(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(
		filepath.Join(dir, gitPath),
		[]byte("gitdir: /tmp/elsewhere\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
}

func taskByID(t *testing.T, r *Runner, id string) runner.Task {
	t.Helper()
	for _, spec := range r.table.Tasks {
		if runnerName+":"+spec.ID == id {
			return canonicalTask(spec)
		}
	}
	t.Fatalf("task %q not found", id)
	return runner.Task{}
}

func taskIDs(tasks []runner.Task) []string {
	ids := make([]string, len(tasks))
	for index, task := range tasks {
		ids[index] = task.ID
	}
	return ids
}
