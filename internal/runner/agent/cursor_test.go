// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package agentrunner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestCursorBuildCommandUsesExactArgv(t *testing.T) {
	useAgentLookupFixtures(t, "cursor-agent")
	r := newRunner(taskSpecs("", "", "", "", ""))
	task := taskByID(t, r, "agent:cursor")
	dir := t.TempDir()
	writeGitFile(t, dir)
	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "prompt",
			args: []string{"fix the test"},
			want: []string{
				"cursor-agent", "--print", "--output-format", "text", "--trust", "--force",
				"--", "fix the test",
			},
		},
		{
			name: "flag-shaped prompt",
			args: []string{"--force the change\n"},
			want: []string{
				"cursor-agent", "--print", "--output-format", "text", "--trust", "--force",
				"--", "--force the change\n",
			},
		},
		{
			name: "model",
			args: []string{"fix the test", "auto"},
			want: []string{
				"cursor-agent", "--print", "--output-format", "text", "--trust", "--force",
				"--model", "auto", "--", "fix the test",
			},
		},
		{
			name: "empty model",
			args: []string{"fix the test", ""},
			want: []string{
				"cursor-agent", "--print", "--output-format", "text", "--trust", "--force",
				"--", "fix the test",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd, err := r.BuildCommand(context.Background(), dir, task, test.args)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cmd.Args, test.want) || cmd.Dir != dir {
				t.Fatalf("Cursor command = %q in %q, want %q in %q", cmd.Args, cmd.Dir, test.want, dir)
			}
		})
	}
}

func TestCursorCommandScopeAndParameters(t *testing.T) {
	useAgentLookupFixtures(t, "cursor-agent")
	r := newRunner(taskSpecs("", "", "", "", ""))
	task := taskByID(t, r, "agent:cursor")
	if len(task.Params) != 2 || task.Params[1].Name != "model" {
		t.Fatalf("Cursor parameters = %#v", task.Params)
	}
	dir := t.TempDir()
	writeGitFile(t, dir)
	args := []string{"--force the change", "model-with-dashes"}
	cmd, err := r.BuildScopedCommand(context.Background(), dir, task, args)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"cursor-agent", "--print", "--output-format", "text", "--trust", "--force",
		"--sandbox", "disabled", "--model", "model-with-dashes", "--", "--force the change",
	}
	if !reflect.DeepEqual(cmd.Args, want) || cmd.Dir != dir {
		t.Fatalf("scoped Cursor command = %q in %q, want %q in %q", cmd.Args, cmd.Dir, want, dir)
	}
	for _, invalid := range [][]string{
		nil,
		{" "},
		{"valid prompt", "--force"},
		{"valid prompt", " model"},
		{"valid prompt", "model with spaces"},
		{"valid prompt", "model", "high"},
	} {
		if err = r.ValidateTaskInput(task, invalid); err == nil {
			t.Fatalf("Cursor accepted invalid arguments %q", invalid)
		}
		if _, err = r.BuildCommand(context.Background(), dir, task, invalid); err == nil {
			t.Fatalf("Cursor built invalid arguments %q", invalid)
		}
	}
	task.Description = "Run Cursor with arbitrary flags."
	err = r.ValidateTaskInput(task, []string{"valid prompt"})
	if err == nil || err.Error() != `task "agent:cursor" has invalid agent metadata` {
		t.Fatalf("tampered Cursor description error = %v, want invalid agent metadata", err)
	}
}

func TestCursorRejectsSingleWordPrompts(t *testing.T) {
	useAgentLookupFixtures(t, "cursor-agent")
	r := newRunner(taskSpecs("", "", "", "", ""))
	task := taskByID(t, r, "agent:cursor")
	dir := t.TempDir()
	writeGitFile(t, dir)
	for _, prompt := range []string{
		"update", "install-shell-integration", "uninstall-shell-integration",
		"logout", "login", "worker", "persist", "team", "bedrock", "create-chat",
		"rule", "ls", "resume", "status", "about", "models", "help",
		"noncommand", "--force", " help\n", "\t--force \n", " noncommand\t",
	} {
		t.Run(prompt, func(t *testing.T) {
			args := []string{prompt}
			validationErr := r.ValidateTaskInput(task, args)
			_, buildErr := r.BuildCommand(context.Background(), dir, task, args)
			_, scopedErr := r.BuildScopedCommand(context.Background(), dir, task, args)
			for name, err := range map[string]error{
				"validate": validationErr,
				"build":    buildErr,
				"scoped":   scopedErr,
			} {
				if err == nil ||
					!strings.Contains(err.Error(),
						"may be interpreted by cursor-agent as one of its own subcommands") ||
					!strings.Contains(err.Error(), "more than one word") {
					t.Errorf("%s single-word prompt error = %v", name, err)
				}
			}
		})
	}
}

func TestCursorMissingExecutableDoesNotUseAgent(t *testing.T) {
	useAgentLookupFixtures(t, "agent")
	r := newRunner(taskSpecs("", "", "", "", ""))
	tasks, err := r.ListTasks(t.Context(), t.TempDir())
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	assertUnavailableAgents(t, tasks, map[string]string{
		"agent:codex":       "codex",
		"agent:claude":      "claude",
		"agent:antigravity": "agy",
		"agent:cursor":      "cursor-agent",
		"agent:grok":        "grok",
	})
}

func TestCursorStateDirectoryResolution(t *testing.T) {
	r := newRunner(taskSpecs("", "", "", "", ""))
	task := taskByID(t, r, "agent:cursor")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CURSOR_CONFIG_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	assertScope := func(want string) {
		t.Helper()
		got, scopeErr := r.TaskWriteScope(task, os.Getenv)
		if scopeErr != nil || !reflect.DeepEqual(got, []string{want}) {
			t.Fatalf("Cursor state directory = %q, %v; want only %q", got, scopeErr, want)
		}
	}
	assertScope(filepath.Join(home, ".cursor"))
	t.Setenv("XDG_CONFIG_HOME", "custom-config-home")
	switch runtime.GOOS {
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly":
		assertScope(filepath.Join("custom-config-home", "cursor"))
	default:
		assertScope(filepath.Join(home, ".cursor"))
	}
	t.Setenv("CURSOR_CONFIG_DIR", "custom-cursor-home")
	assertScope("custom-cursor-home")
}
