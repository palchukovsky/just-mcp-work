// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package agentrunner exposes fixed tasks for supported CLI coding agents.
package agentrunner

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
	"slices"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

const (
	runnerName = "agent"
	gitPath    = ".git"
)

type taskSpec = runner.TaskSpec[agentCommand]

type agentCommand struct {
	binary           string
	stateDir         string
	stateDirEnv      string
	argv             []string
	scopedArgvPrefix []string
	params           []taskParam
}

const modelNamePunctuation = "._-@[]"

const modelDoc = "optional model: ASCII letter or digit first; " +
	"then ASCII letters, digits, or " + modelNamePunctuation

type taskParam struct {
	runner.Param
	namePunctuation string
	argv            []string
	allowedValues   []string
}

// Runner launches the fixed task table for CLI coding agents.
type Runner struct {
	table runner.TaskTable[agentCommand]
}

// Registration returns the reviewed registration for CLI coding agents.
// Empty binary values use the respective default command names.
func Registration(
	codexBinary string,
	claudeBinary string,
	grokBinary string,
	antigravityBinary string,
	cursorBinary string,
) runner.Registration {
	return registration(taskSpecs(
		codexBinary,
		claudeBinary,
		grokBinary,
		antigravityBinary,
		cursorBinary,
	))
}

func taskSpecs(
	codexBinary string,
	claudeBinary string,
	grokBinary string,
	antigravityBinary string,
	cursorBinary string,
) []taskSpec {
	if codexBinary == "" {
		codexBinary = "codex"
	}
	if claudeBinary == "" {
		claudeBinary = "claude"
	}
	if grokBinary == "" {
		grokBinary = "grok"
	}
	if antigravityBinary == "" {
		antigravityBinary = "agy"
	}
	if cursorBinary == "" {
		cursorBinary = "cursor-agent"
	}
	empty := ""
	// These are CLI-wide vocabularies; individual models may support fewer levels.
	codexEfforts := []string{"low", "medium", "high", "xhigh", "max", "ultra"}
	claudeEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	return []taskSpec{
		{
			ID:          "codex",
			Name:        "codex",
			Description: "Run Codex with a prompt in this checkout.",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{
				binary:           codexBinary,
				stateDir:         ".codex",
				stateDirEnv:      "CODEX_HOME",
				argv:             []string{"exec"},
				scopedArgvPrefix: []string{"--sandbox", "danger-full-access"},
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
							Doc:     modelDoc,
						},
						argv:            []string{"-m", "<model>"},
						namePunctuation: modelNamePunctuation,
					},
					{
						Param: runner.Param{
							Name:    "effort",
							Kind:    runner.ParamSingular,
							Default: &empty,
							Doc:     "optional model reasoning effort",
						},
						argv:          []string{"-c", "model_reasoning_effort=<effort>"},
						allowedValues: codexEfforts,
					},
				},
			},
		},
		{
			ID:          "claude",
			Name:        "claude",
			Description: "Run Claude with a prompt in this checkout.",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{
				binary:      claudeBinary,
				stateDir:    ".claude",
				stateDirEnv: "CLAUDE_CONFIG_DIR",
				argv:        []string{"-p"},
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
							Doc:     modelDoc,
						},
						argv:            []string{"--model", "<model>"},
						namePunctuation: modelNamePunctuation,
					},
					{
						Param: runner.Param{
							Name:    "effort",
							Kind:    runner.ParamSingular,
							Default: &empty,
							Doc:     "optional effort",
						},
						argv:          []string{"--effort", "<effort>"},
						allowedValues: claudeEfforts,
					},
				},
			},
		},
		{
			ID:          "antigravity",
			Name:        "antigravity",
			Description: "Run Antigravity CLI (agy) with a prompt in this checkout.",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{
				binary:   antigravityBinary,
				stateDir: ".gemini",
				argv:     []string{"--output-format", "text"},
				params: []taskParam{
					{
						Param: runner.Param{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
						argv:  []string{"--print=<prompt>"},
					},
					{
						Param: runner.Param{
							Name: "model", Kind: runner.ParamSingular, Default: &empty, Doc: modelDoc,
						},
						argv:            []string{"--model", "<model>"},
						namePunctuation: modelNamePunctuation,
					},
					{
						Param: runner.Param{
							Name:    "effort",
							Kind:    runner.ParamSingular,
							Default: &empty,
							Doc:     "optional reasoning effort",
						},
						argv:          []string{"--effort", "<effort>"},
						allowedValues: claudeEfforts,
					},
				},
			},
		},
		{
			ID:          "cursor",
			Name:        "cursor",
			Description: "Run Cursor Agent with a prompt in this checkout.",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{
				binary:           cursorBinary,
				stateDir:         ".cursor",
				stateDirEnv:      "CURSOR_CONFIG_DIR",
				argv:             []string{"--print", "--output-format", "text", "--trust", "--force"},
				scopedArgvPrefix: []string{"--sandbox", "disabled"},
				params: []taskParam{
					{
						Param: runner.Param{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
						argv:  []string{"--", "<prompt>"},
					},
					{
						Param: runner.Param{
							Name: "model", Kind: runner.ParamSingular, Default: &empty, Doc: modelDoc,
						},
						argv:            []string{"--model", "<model>"},
						namePunctuation: modelNamePunctuation,
					},
				},
			},
		},
		{
			ID:          "grok",
			Name:        "grok",
			Description: "Run Grok Build with a prompt in this checkout.",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsDeclared,
			},
			Command: agentCommand{
				binary:           grokBinary,
				stateDir:         ".grok",
				stateDirEnv:      "GROK_HOME",
				argv:             []string{"--output-format", "plain"},
				scopedArgvPrefix: []string{"--sandbox", "off"},
				params: []taskParam{
					{
						Param: runner.Param{Name: "prompt", Kind: runner.ParamSingular, Doc: "task prompt"},
						argv:  []string{"--single=<prompt>"},
					},
					{
						Param: runner.Param{
							Name: "model", Kind: runner.ParamSingular, Default: &empty, Doc: modelDoc,
						},
						argv:            []string{"--model", "<model>"},
						namePunctuation: modelNamePunctuation,
					},
					{
						Param: runner.Param{
							Name:    "effort",
							Kind:    runner.ParamSingular,
							Default: &empty,
							Doc:     "optional reasoning effort",
						},
						argv:          []string{"--reasoning-effort", "<effort>"},
						allowedValues: []string{"low", "medium", "high", "xhigh"},
					},
				},
			},
		},
	}
}

func taskTable(specs []taskSpec) runner.TaskTable[agentCommand] {
	return runner.TaskTable[agentCommand]{
		Runner: runnerName,
		Noun:   "agent",
		Title:  "AI agent",
		Summary: "Launches Codex, Claude Code, Antigravity CLI, Cursor Agent, " +
			"or Grok Build with a prompt.",
		Default: runner.ModeSafe,
		Choices: []runner.PermissionChoice{
			{
				Mode:  runner.ModeSafe,
				Label: "Enabled (safe default)",
				Description: "Expose only the fixed coding-agent prompt tasks; " +
					"no extra CLI flags are accepted.",
				Warning: "The launched coding agent can act with your permissions in this checkout; " +
					"JMW does not sandbox it. Cursor uses --trust --force to apply edits and " +
					"commands without confirmation; Cursor deny rules and JMW write_scope still apply.",
			},
			{
				Mode:        runner.ModeDisabled,
				Label:       "Disabled",
				Description: "Do not expose the coding-agent runner or its tasks.",
			},
		},
		Policies: []runner.ArgumentPolicy{runner.ArgumentsDeclared},
		Tasks:    specs,
	}
}

func registration(specs []taskSpec) runner.Registration {
	return runner.NewRegistration(
		runnerName,
		taskTable(specs).Permissions(),
		func(mode runner.Mode) (runner.Runner, error) {
			if mode != runner.ModeSafe {
				return nil, fmt.Errorf("unsupported agent mode %q", mode)
			}
			if err := validateTaskSpecs(specs); err != nil {
				return nil, err
			}
			return newRunner(specs), nil
		},
	)
}

func newRunner(specs []taskSpec) *Runner {
	return &Runner{table: taskTable(specs).Clone(cloneAgentCommand)}
}

func (*Runner) Name() string {
	return runnerName
}

func (*Runner) Detect(projectDir string) (bool, error) {
	info, err := os.Lstat(filepath.Join(projectDir, gitPath))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lstat %s in %q: %w", gitPath, projectDir, err)
	}
	return info.IsDir() || info.Mode().IsRegular(), nil
}

// ListTasks returns every agent task. The agents are alternatives, so one whose
// binary is not installed is an unavailable task, not an issue of the runner.
func (r *Runner) ListTasks(_ context.Context, _ string) ([]runner.Task, error) {
	tasks := make([]runner.Task, 0, len(r.table.Tasks))
	issues := make([]error, 0, len(r.table.Tasks))
	for _, spec := range r.table.Tasks {
		task := canonicalTask(spec)
		if err := runner.LookupTool(spec.Command.binary); errors.Is(err, runner.ErrToolUnavailable) {
			task.Unavailable = err.Error()
		} else if err != nil {
			issues = append(issues, err)
			continue
		}
		tasks = append(tasks, task)
	}
	return tasks, errors.Join(issues...)
}

func (r *Runner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	return r.buildCommand(ctx, projectDir, task, args, false)
}

// BuildScopedCommand builds an agent command for JMW to wrap in a write boundary.
func (r *Runner) BuildScopedCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	return r.buildCommand(ctx, projectDir, task, args, true)
}

func (r *Runner) buildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
	scoped bool,
) (*exec.Cmd, error) {
	spec, argv, err := r.commandArgs(task, args)
	if err != nil {
		return nil, err
	}
	if lookupErr := runner.LookupTool(spec.Command.binary); lookupErr != nil {
		return nil, lookupErr //nolint:wrapcheck // Preserve the exact tool diagnostic.
	}
	if scoped {
		argv = slices.Insert(argv, len(spec.Command.argv), spec.Command.scopedArgvPrefix...)
	}
	detected, err := r.Detect(projectDir)
	if err != nil {
		return nil, err
	}
	if !detected {
		return nil, fmt.Errorf("find %s in %q: %w", gitPath, projectDir, fs.ErrNotExist)
	}
	// #nosec G204 -- binary and flags come from the fixed task table;
	// values are validated and passed as separate argv elements.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), spec.Command.binary, argv...)
	cmd.Dir = projectDir
	return cmd, nil
}

// TaskWriteScope reports the CLI state directory required by task.
func (r *Runner) TaskWriteScope(
	task runner.Task,
	getenv func(string) string,
) ([]string, error) {
	spec, err := r.taskSpecFor(task)
	if err != nil {
		return nil, err
	}
	if override := getenv(spec.Command.stateDirEnv); override != "" {
		return []string{override}, nil
	}
	homeEnv := "HOME"
	switch runtime.GOOS {
	case "linux", "freebsd", "openbsd", "netbsd", "dragonfly":
		if configHome := getenv("XDG_CONFIG_HOME"); spec.ID == "cursor" && configHome != "" {
			return []string{filepath.Join(configHome, "cursor")}, nil
		}
	case "windows":
		homeEnv = "USERPROFILE"
	}
	home := getenv(homeEnv)
	if home == "" {
		return nil, fmt.Errorf("find the home directory for task %q: %s is not set", task.ID, homeEnv)
	}
	return []string{filepath.Join(home, spec.Command.stateDir)}, nil
}

func (r *Runner) ValidateTaskInput(task runner.Task, args []string) error {
	_, _, err := r.commandArgs(task, args)
	return err
}

func (r *Runner) commandArgs(task runner.Task, args []string) (taskSpec, []string, error) {
	spec, err := r.taskSpecFor(task)
	if err != nil {
		return taskSpec{}, nil, err
	}
	if len(args) == 0 {
		return taskSpec{}, nil, fmt.Errorf("task %q requires a prompt argument", task.ID)
	}
	if len(args) > len(spec.Command.params) {
		return taskSpec{},
			nil,
			fmt.Errorf("task %q accepts at most %d arguments", task.ID, len(spec.Command.params))
	}
	if strings.TrimSpace(args[0]) == "" {
		return taskSpec{}, nil, fmt.Errorf("task %q requires a non-empty prompt", task.ID)
	}
	if spec.ID == "cursor" && len(strings.Fields(args[0])) == 1 {
		return taskSpec{}, nil, fmt.Errorf(
			"task %q prompt may be interpreted by cursor-agent as one of its own subcommands; "+
				"provide a prompt of more than one word",
			task.ID,
		)
	}
	for index, value := range args[1:] {
		param := spec.Command.params[index+1]
		if err := param.validateValue(task.ID, value); err != nil {
			return taskSpec{}, nil, err
		}
	}

	argv := slices.Clone(spec.Command.argv)
	for index, value := range args[1:] {
		if value == "" {
			continue
		}
		argv = append(argv, spec.Command.params[index+1].render(value)...)
	}
	argv = append(argv, spec.Command.params[0].render(args[0])...)
	return spec, argv, nil
}

func (param taskParam) validateValue(taskID, value string) error {
	if value == "" {
		return nil
	}
	if param.namePunctuation != "" {
		if !runner.IsASCIIName(value, param.namePunctuation) {
			return fmt.Errorf(
				"task %q parameter %q must start with an ASCII letter or digit "+
					"and contain only ASCII letters, digits, or %s",
				taskID,
				param.Name,
				param.namePunctuation,
			)
		}
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf(
			"task %q parameter %q must not have surrounding whitespace",
			taskID,
			param.Name,
		)
	}
	if strings.HasPrefix(value, "-") {
		return fmt.Errorf("task %q parameter %q must be a value, not a flag", taskID, param.Name)
	}
	if len(param.allowedValues) > 0 && !slices.Contains(param.allowedValues, value) {
		return fmt.Errorf(
			"task %q parameter %q must be one of %s",
			taskID,
			param.Name,
			strings.Join(param.allowedValues, ", "),
		)
	}
	return nil
}

func (param taskParam) render(value string) []string {
	argv := make([]string, len(param.argv))
	placeholder := "<" + param.Name + ">"
	for index, element := range param.argv {
		argv[index] = strings.ReplaceAll(element, placeholder, value)
	}
	return argv
}

func (r *Runner) taskSpecFor(task runner.Task) (taskSpec, error) {
	rowID, err := r.table.TaskName(task)
	if err != nil {
		return taskSpec{}, err //nolint:wrapcheck // The table error already names the task.
	}
	spec, _, err := r.table.Authorize(task, rowID, runner.ModeSafe, nil)
	if err != nil {
		return taskSpec{}, err //nolint:wrapcheck // The authorization error already names the task.
	}
	if !reflect.DeepEqual(task, canonicalTask(spec)) {
		return taskSpec{}, fmt.Errorf("task %q has invalid agent metadata", task.ID)
	}
	return spec, nil
}

func canonicalTask(spec taskSpec) runner.Task {
	params := make([]runner.Param, len(spec.Command.params))
	for index, param := range spec.Command.params {
		params[index] = param.Param
		if param.Default != nil {
			value := *param.Default
			params[index].Default = &value
		}
	}
	command := slices.Clone(spec.Command.argv)
	for _, param := range spec.Command.params[1:] {
		command = append(command, "["+strings.Join(param.argv, " ")+"]")
	}
	command = append(command, spec.Command.params[0].argv...)
	return runner.Task{
		ID:          runnerName + ":" + spec.ID,
		Runner:      runnerName,
		Name:        spec.Name,
		Description: spec.Description,
		Params:      params,
		Meta:        map[string]any{"command": strings.Join(command, " ")},
	}
}

func validateTaskSpecs(specs []taskSpec) error {
	if err := taskTable(specs).Validate(); err != nil {
		return err //nolint:wrapcheck // The table error already names the agent runner.
	}
	for _, spec := range specs {
		command := spec.Command
		if command.binary == "" || command.stateDir == "" {
			return fmt.Errorf("agent command table contains an incomplete task")
		}
		if len(command.argv) == 0 {
			return fmt.Errorf("agent task %q has no argv", spec.ID)
		}
		if len(command.params) == 0 ||
			command.params[0].Name != "prompt" || command.params[0].Default != nil {
			return fmt.Errorf("agent task %q has no required prompt parameter", spec.ID)
		}
		for _, param := range command.params {
			if len(param.argv) == 0 {
				return fmt.Errorf("agent task %q parameter %q has no renderer", spec.ID, param.Name)
			}
			if param.Name != "prompt" && len(param.allowedValues) == 0 && param.namePunctuation == "" {
				return fmt.Errorf(
					"agent task %q parameter %q has no value constraint",
					spec.ID,
					param.Name,
				)
			}
		}
	}
	return nil
}

func cloneTaskSpecs(specs []taskSpec) []taskSpec {
	return taskTable(specs).Clone(cloneAgentCommand).Tasks
}

func cloneAgentCommand(command agentCommand) agentCommand {
	command.argv = slices.Clone(command.argv)
	command.scopedArgvPrefix = slices.Clone(command.scopedArgvPrefix)
	command.params = slices.Clone(command.params)
	for index, param := range command.params {
		command.params[index].argv = slices.Clone(param.argv)
		command.params[index].allowedValues = slices.Clone(param.allowedValues)
		if param.Default != nil {
			value := *param.Default
			command.params[index].Default = &value
		}
	}
	return command
}
