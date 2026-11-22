// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package gorunner implements fixed Go module commands.
package gorunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

const (
	runnerName = "go"
	moduleFile = "go.mod"
)

type taskSpec = runner.TaskSpec[[]string]

func taskSpecs() []taskSpec {
	return []taskSpec{
		{
			ID:          "build",
			Name:        "build",
			Description: "Build every package in the Go module.",
			Command:     []string{"build", "./..."},
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsRejected,
				runner.ModeAll:  runner.ArgumentsRejected,
			},
		},
		{
			ID:          "test",
			Name:        "test",
			Description: "Test every package in the Go module.",
			Command:     []string{"test", "./..."},
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsRejected,
				runner.ModeAll:  runner.ArgumentsRejected,
			},
		},
		{
			ID:          "vet",
			Name:        "vet",
			Description: "Run the Go analyzer on every package in the module.",
			Command:     []string{"vet", "./..."},
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsRejected,
				runner.ModeAll:  runner.ArgumentsRejected,
			},
		},
		{
			ID:          "mod:download",
			Name:        "mod download",
			Description: "Download dependencies declared by the Go module.",
			Command:     []string{"mod", "download"},
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeSafe: runner.ArgumentsRejected,
				runner.ModeAll:  runner.ArgumentsRejected,
			},
		},
		{
			ID:          "fmt",
			Name:        "fmt",
			Description: "Format every package in the Go module.",
			Command:     []string{"fmt", "./..."},
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeAll: runner.ArgumentsRejected,
			},
		},
		{
			ID:          "mod:tidy",
			Name:        "mod tidy",
			Description: "Add missing and remove unused Go module requirements.",
			Command:     []string{"mod", "tidy"},
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeAll: runner.ArgumentsRejected,
			},
		},
		{
			ID:          "any",
			Name:        "any",
			Description: "Run arbitrary Go argv exactly as supplied; this is unrestricted and risky.",
			Access: map[runner.Mode]runner.ArgumentPolicy{
				runner.ModeAll: runner.ArgumentsForwarded,
			},
		},
	}
}

// Runner executes fixed commands for a Go module.
type Runner struct {
	binary string
	mode   runner.Mode
	table  runner.TaskTable[[]string]
}

// New constructs a safe Go runner. An empty binary uses "go" from PATH.
func New(binary string) *Runner {
	return newRunner(binary, runner.ModeSafe, taskSpecs())
}

func newRunner(binary string, mode runner.Mode, specs []taskSpec) *Runner {
	if binary == "" {
		binary = runnerName
	}
	return &Runner{
		binary: binary,
		mode:   mode,
		table:  taskTable(specs).Clone(slices.Clone[[]string]),
	}
}

// Registration declares the reviewed safe, all, and disabled Go policies.
func Registration(binary string) runner.Registration {
	return registration(binary, taskSpecs())
}

func taskTable(specs []taskSpec) runner.TaskTable[[]string] {
	return runner.TaskTable[[]string]{
		Runner: runnerName,
		Noun:   "Go",
		Title:  "Golang",
		Summary: "Runs the go command on the Go modules of this workspace: build, test, vet, " +
			"and module downloads.",
		Default: runner.ModeSafe,
		Choices: []runner.PermissionChoice{
			{
				Mode:  runner.ModeSafe,
				Label: "Reduced access (safe default)",
				Description: "Allow only go build ./..., go test ./..., go vet ./..., and " +
					"go mod download. These fixed tasks reject all caller arguments.",
				Warning: "Runner modes reduce exposed commands; they are not a sandbox. go test " +
					"executes code from the checkout, Go may run toolchains and helper programs, and " +
					"go mod download may use the network and write the module cache.",
			},
			{
				Mode:        runner.ModeAll,
				Label:       "All commands",
				Description: "Add go fmt ./..., go mod tidy, and go:any to the safe commands.",
				Warning: "Includes every safe-mode risk and also exposes go:any, which forwards " +
					"arbitrary Go argv; exec and tool hooks can execute external programs as your user.",
			},
			{
				Mode:        runner.ModeDisabled,
				Label:       "Disabled",
				Description: "Do not expose the Go runner or any Go tasks.",
			},
		},
		Policies: []runner.ArgumentPolicy{runner.ArgumentsRejected, runner.ArgumentsForwarded},
		Tasks:    specs,
	}
}

func registration(binary string, specs []taskSpec) runner.Registration {
	return runner.NewRegistration(
		runnerName,
		taskTable(specs).Permissions(),
		func(mode runner.Mode) (runner.Runner, error) {
			if err := validateTaskSpecs(specs); err != nil {
				return nil, err
			}
			return newRunner(binary, mode, specs), nil
		},
	)
}

// Name returns the stable runner name.
func (*Runner) Name() string { return runnerName }

// RunnerVersion reports the installed Go version for run metadata.
func (r *Runner) RunnerVersion(ctx context.Context) (string, error) {
	// #nosec G204 -- binary is configured locally, never supplied over MCP.
	cmd := exec.CommandContext(ctx, r.binary, "version")
	cmd.WaitDelay = runner.DiscoveryWaitDelay
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("get Go version: %w", context.Cause(ctx))
	}
	if err != nil {
		return "", fmt.Errorf("get Go version: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// Detect reports whether projectDir contains a regular Go module file.
func (*Runner) Detect(projectDir string) (bool, error) {
	_, err := findModule(projectDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ListTasks returns the fixed commands authorized by the selected mode.
func (r *Runner) ListTasks(_ context.Context, projectDir string) ([]runner.Task, error) {
	if _, err := findModule(projectDir); err != nil {
		return nil, err
	}
	if err := runner.LookupTool(r.binary); err != nil {
		return nil, err //nolint:wrapcheck // Preserve the exact tool diagnostic.
	}
	tasks := make([]runner.Task, 0, len(r.table.Tasks))
	for _, spec := range r.table.Tasks {
		if _, granted := spec.Access[r.mode]; granted {
			tasks = append(tasks, canonicalTask(spec))
		}
	}
	return tasks, nil
}

// BuildCommand creates an argv-only invocation of a fixed Go module command.
func (r *Runner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	argv, err := r.commandArgs(task, args)
	if err != nil {
		return nil, err
	}
	if err := runner.LookupTool(r.binary); err != nil {
		return nil, err //nolint:wrapcheck // Preserve the exact tool diagnostic.
	}
	if _, err := findModule(projectDir); err != nil {
		return nil, err
	}
	// #nosec G204 -- argv is either fixed table metadata or explicitly authorized
	// all-mode go:any input; every argument remains separate and no shell is used.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), r.binary, argv...)
	cmd.Dir = projectDir
	return cmd, nil
}

// ValidateTaskInput performs the side-effect-free authorization check used by
// the MCP server before it collects runner metadata or starts any process.
func (r *Runner) ValidateTaskInput(task runner.Task, args []string) error {
	_, err := r.commandArgs(task, args)
	return err
}

func (r *Runner) commandArgs(task runner.Task, args []string) ([]string, error) {
	rowID, err := r.table.TaskName(task)
	if err != nil {
		return nil, err //nolint:wrapcheck // The table error already names the task and Go runner.
	}
	spec, policy, err := r.table.Authorize(task, rowID, r.mode, args)
	if err != nil {
		return nil, err //nolint:wrapcheck // The authorization error already names the task.
	}
	if !reflect.DeepEqual(task, canonicalTask(spec)) {
		return nil, fmt.Errorf("task %q has invalid Go metadata", task.ID)
	}
	switch policy {
	case runner.ArgumentsForwarded:
		if len(args) == 0 {
			return nil, fmt.Errorf("task %q requires non-empty Go argv", task.ID)
		}
		return slices.Clone(args), nil
	case runner.ArgumentsRejected:
		return slices.Clone(spec.Command), nil
	case runner.ArgumentsDeclared:
		fallthrough
	default:
		return nil, fmt.Errorf("task %q has unsupported Go argument policy %q", task.ID, policy)
	}
}

func canonicalTask(spec taskSpec) runner.Task {
	metadata := map[string]any{"command": strings.Join(spec.Command, " ")}
	if spec.Access[runner.ModeAll] == runner.ArgumentsForwarded {
		metadata = map[string]any{
			"arguments": "forwarded exactly as supplied",
			"risk":      "unrestricted arbitrary Go command execution",
		}
	}
	return runner.Task{
		ID:          runnerName + ":" + spec.ID,
		Runner:      runnerName,
		Name:        spec.Name,
		Description: spec.Description,
		Meta:        metadata,
	}
}

func validateTaskSpecs(specs []taskSpec) error {
	if err := taskTable(specs).Validate(); err != nil {
		return err //nolint:wrapcheck // The table error already names the Go runner.
	}
	for _, spec := range specs {
		if spec.Access[runner.ModeAll] == runner.ArgumentsForwarded {
			if len(spec.Command) != 0 {
				return fmt.Errorf("arbitrary Go task %q must not have fixed argv", spec.ID)
			}
			if len(spec.Access) != 1 {
				return fmt.Errorf("arbitrary Go task %q must be available only in all mode", spec.ID)
			}
		} else if len(spec.Command) == 0 {
			return fmt.Errorf("fixed Go task %q must have argv", spec.ID)
		}
	}
	return nil
}

func findModule(projectDir string) (string, error) {
	module, err := runner.FindRegularFile(projectDir, moduleFile)
	if err != nil {
		return "", fmt.Errorf("find %s in %q: %w", moduleFile, projectDir, err)
	}
	return module, nil
}
