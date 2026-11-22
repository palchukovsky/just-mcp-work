// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package makerunner implements the GNU Make task runner.
package makerunner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

const (
	runnerName      = "make"
	targetRow       = "target"
	gnuMakefileName = "GNUmakefile"
	makefileName    = "Makefile"
	lowerMakefile   = "makefile"
)

// Runner executes targets using the installed GNU Make binary.
type Runner struct {
	binary string
	mode   runner.Mode
	table  runner.TaskTable[struct{}]
}

// New constructs a safe Make runner. An empty binary uses "make" from PATH.
func New(binary string) *Runner {
	return newRunner(binary, runner.ModeSafe)
}

func newRunner(binary string, mode runner.Mode) *Runner {
	if binary == "" {
		binary = runnerName
	}
	return &Runner{binary: binary, mode: mode, table: taskTable()}
}

func taskTable() runner.TaskTable[struct{}] {
	return runner.TaskTable[struct{}]{
		Runner:   runnerName,
		Noun:     "make",
		Title:    "GNU Make",
		Summary:  "Runs the targets of the Makefiles in this workspace.",
		Default:  runner.ModeSafe,
		Policies: []runner.ArgumentPolicy{runner.ArgumentsRejected, runner.ArgumentsForwarded},
		Tasks: []runner.TaskSpec[struct{}]{
			{
				ID:   targetRow,
				Name: "literal target",
				Description: "A literal explicit target or .PHONY prerequisite that safe " +
					"discovery lists without evaluating the Makefile.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
			},
		},
		Choices: []runner.PermissionChoice{
			{
				Mode:  runner.ModeSafe,
				Label: "Reduced access (safe default)",
				Description: "Allow the literal targets that safe discovery lists. These targets " +
					"reject all caller arguments, because make reads every extra argument as " +
					"another goal or a variable assignment.",
				Warning: "Runner modes reduce exposed commands; they are not a sandbox. A target " +
					"runs its recipe, its prerequisites' recipes, the Makefile's parse-time " +
					"code (such as $(shell ...) calls and != shell assignments) and any rule " +
					"that remakes the Makefile as your user. make also reads the server's " +
					"environment: environment variables become make variables, and some, such as " +
					"MAKEFLAGS or MAKEFILES, change how make runs.",
			},
			{
				Mode:  runner.ModeAll,
				Label: "All arguments",
				Description: "Pass caller arguments to make after the target. make reads each one " +
					"as another goal or a variable assignment.",
				Warning: "Includes every safe-mode risk; caller arguments can also run any target, " +
					"including ones safe discovery does not list, and override any variable the " +
					"Makefile does not set with override. Assignments such as SHELL=, MAKEFLAGS= " +
					"or MAKEFILES= can run arbitrary commands or read another makefile.",
			},
			{
				Mode:        runner.ModeDisabled,
				Label:       "Disabled",
				Description: "Do not expose the make runner or any Make targets.",
			},
		},
	}
}

// Registration declares the reviewed Make command policy.
func Registration(binary string) runner.Registration {
	return runner.NewRegistration(
		runnerName,
		taskTable().Permissions(),
		func(mode runner.Mode) (runner.Runner, error) {
			if err := taskTable().Validate(); err != nil {
				return nil, err //nolint:wrapcheck // The table error already names the make runner.
			}
			return newRunner(binary, mode), nil
		},
	)
}

// Name returns the stable runner name.
func (*Runner) Name() string { return runnerName }

// RunnerVersion reports the installed Make version for run metadata.
func (r *Runner) RunnerVersion(ctx context.Context) (string, error) {
	// #nosec G204 -- binary is configured locally, never supplied over MCP.
	cmd := exec.CommandContext(ctx, r.binary, "--version")
	cmd.WaitDelay = runner.DiscoveryWaitDelay
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("get Make version: %w", context.Cause(ctx))
	}
	if err != nil {
		return "", fmt.Errorf("get Make version: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// Detect reports whether a supported Makefile exists in projectDir.
func (*Runner) Detect(projectDir string) (bool, error) {
	_, err := findMakefile(projectDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ListTasks discovers literal explicit Make targets without evaluating the Makefile.
func (r *Runner) ListTasks(ctx context.Context, projectDir string) ([]runner.Task, error) {
	makefile, err := findMakefile(projectDir)
	if err != nil {
		return nil, err
	}
	lookupErr := runner.LookupTool(r.binary)
	if errors.Is(lookupErr, runner.ErrToolUnavailable) {
		return nil, lookupErr //nolint:wrapcheck // Preserve the exact tool diagnostic.
	}
	tasks, err := discoverTargets(ctx, makefile)
	if err != nil {
		return nil, err
	}
	if !r.table.Grants(targetRow, r.mode) {
		tasks = nil
	}
	return tasks, lookupErr //nolint:wrapcheck // Preserve the tool error alongside discovered tasks.
}

// ValidateTaskInput checks a discovered target without reading the project or invoking make.
func (r *Runner) ValidateTaskInput(task runner.Task, args []string) error {
	_, err := r.validateTaskInput(task, args)
	return err
}

// BuildCommand re-parses the Makefile and creates an argv-only invocation of a
// target only when that fresh discovery still yields the identical task.
func (r *Runner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	target, err := r.validateTaskInput(task, args)
	if err != nil {
		return nil, err
	}
	if lookupErr := runner.LookupTool(r.binary); lookupErr != nil {
		return nil, lookupErr //nolint:wrapcheck // Preserve the exact tool diagnostic.
	}
	makefile, err := findMakefile(projectDir)
	if err != nil {
		return nil, err
	}
	tasks, err := discoverTargets(ctx, makefile)
	if err != nil {
		return nil, err
	}
	if err = runner.MatchDiscoveredTask(
		task,
		tasks,
		"Make target",
		"target of this Makefile",
	); err != nil {
		return nil, err //nolint:wrapcheck // Preserve the exact task discovery refusal.
	}
	argv := []string{"-f", makefile, "--", target}
	argv = append(argv, args...)
	// #nosec G204 -- task and argv come from discovered runner metadata, not a shell.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), r.binary, argv...)
	cmd.Dir = projectDir
	return cmd, nil
}

const maxMakefileLine = 1 << 20

type makefileParser struct {
	ctx      context.Context
	targets  map[string]struct{}
	makefile string
}

// discoverTargets reads makefile and parses its literal targets without evaluating it.
func discoverTargets(ctx context.Context, makefile string) ([]runner.Task, error) {
	// #nosec G304 -- makefile is one of the fixed regular filenames below projectDir.
	source, err := os.ReadFile(makefile)
	if err != nil {
		return nil, fmt.Errorf("read Makefile for safe discovery: %w", err)
	}
	tasks, err := tasksFromMakefile(ctx, string(source), makefile)
	if err != nil {
		return nil, fmt.Errorf("safe Make discovery: %w", err)
	}
	return tasks, nil
}

func tasksFromMakefile(
	ctx context.Context,
	source string,
	makefile string,
) ([]runner.Task, error) {
	parser := makefileParser{
		ctx:      ctx,
		makefile: makefile,
		targets:  make(map[string]struct{}),
	}
	scanner := bufio.NewScanner(strings.NewReader(source))
	scanner.Buffer(make([]byte, 64<<10), maxMakefileLine)
	parts := make([]string, 0, 2)
	lineNumber := 0
	logicalLine := 0
	recipeAllowed := false
	for scanner.Scan() {
		lineNumber++
		line := scanner.Text()
		if len(parts) == 0 {
			logicalLine = lineNumber
		}
		if makeLineContinues(line) {
			parts = append(parts, line[:len(line)-1])
			continue
		}
		parts = append(parts, line)
		var err error
		recipeAllowed, err = parser.parseLine(
			strings.Join(parts, " "),
			logicalLine,
			recipeAllowed,
		)
		if err != nil {
			return nil, err
		}
		parts = parts[:0]
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan Makefile: %w", err)
	}
	if len(parts) > 0 {
		if _, err := parser.parseLine(
			strings.Join(parts, " "),
			logicalLine,
			recipeAllowed,
		); err != nil {
			return nil, err
		}
	}
	return makeTasks(parser.targets), nil
}

func (p *makefileParser) parseLine(
	line string,
	lineNumber int,
	recipeAllowed bool,
) (bool, error) {
	if err := p.ctx.Err(); err != nil {
		return false, fmt.Errorf("parse Makefile: %w", err)
	}
	if strings.HasPrefix(line, "	") {
		if !recipeAllowed {
			return false, fmt.Errorf("line %d: recipe has no preceding literal rule", lineNumber)
		}
		return true, nil
	}
	line = strings.TrimSpace(stripMakeComment(line))
	if line == "" {
		return recipeAllowed, nil
	}
	if directive, unsupported := unsupportedMakeDirective(line); unsupported {
		return false, fmt.Errorf(
			"line %d: %s directives are unsupported",
			lineNumber,
			directive,
		)
	}
	if strings.Contains(line, "$(eval") || strings.Contains(line, "${eval") {
		return false, fmt.Errorf("line %d: eval expansion is unsupported", lineNumber)
	}
	if name, assignment := makeAssignmentName(line); assignment {
		if name == ".RECIPEPREFIX" {
			return false, fmt.Errorf("line %d: custom recipe prefixes are unsupported", lineNumber)
		}
		return false, nil
	}
	if makeEnvironmentDirective(line) {
		return false, nil
	}
	return p.parseRule(line, lineNumber)
}

func (p *makefileParser) parseRule(line string, lineNumber int) (bool, error) {
	left, prerequisites, found := strings.Cut(line, ":")
	if !found {
		return false, fmt.Errorf("line %d: unsupported top-level statement", lineNumber)
	}
	left = strings.TrimSpace(left)
	if left == "" {
		return false, fmt.Errorf("line %d: rule has no target", lineNumber)
	}
	if left == ".PHONY" {
		prerequisites = strings.TrimLeft(prerequisites, ":")
		if index := strings.IndexAny(prerequisites, ";|"); index >= 0 {
			prerequisites = prerequisites[:index]
		}
		if err := p.addTargets(prerequisites, lineNumber); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := p.addTargets(left, lineNumber); err != nil {
		return false, err
	}
	return true, nil
}

func (p *makefileParser) addTargets(expression string, lineNumber int) error {
	expression = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(expression), "&"))
	if expression == "" {
		return fmt.Errorf("line %d: rule has no literal target", lineNumber)
	}
	if strings.ContainsAny(expression, "$\\") {
		return fmt.Errorf("line %d: dynamic or escaped targets are unsupported", lineNumber)
	}
	if strings.ContainsAny(expression, "*?[") {
		return fmt.Errorf("line %d: wildcard targets are unsupported", lineNumber)
	}
	for target := range strings.FieldsSeq(expression) {
		if strings.Contains(target, "%") || !isTaskTarget(target, p.makefile) {
			continue
		}
		p.targets[target] = struct{}{}
	}
	return nil
}

func makeTasks(targets map[string]struct{}) []runner.Task {
	names := make([]string, 0, len(targets))
	for target := range targets {
		names = append(names, target)
	}
	sort.Strings(names)
	tasks := make([]runner.Task, 0, len(names))
	for _, target := range names {
		tasks = append(tasks, runner.Task{
			ID:     runnerName + ":" + target,
			Runner: runnerName,
			Name:   target,
			Meta:   map[string]any{"target": target},
		})
	}
	return tasks
}

func makeLineContinues(line string) bool {
	backslashes := 0
	for index := len(line) - 1; index >= 0 && line[index] == '\\'; index-- {
		backslashes++
	}
	return backslashes%2 != 0
}

func stripMakeComment(line string) string {
	backslashes := 0
	for index, character := range line {
		if character == '#' && backslashes%2 == 0 {
			return line[:index]
		}
		if character == '\\' {
			backslashes++
		} else {
			backslashes = 0
		}
	}
	return line
}

func unsupportedMakeDirective(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "", false
	}
	index := 0
	if fields[index] == "override" || fields[index] == "private" {
		index++
		if index == len(fields) {
			return fields[0], true
		}
	}
	switch fields[index] {
	case "include", "-include", "sinclude",
		"define", "endef",
		"ifeq", "ifneq", "ifdef", "ifndef", "else", "endif",
		"load":
		return fields[index], true
	default:
		return "", false
	}
}

func makeAssignmentName(line string) (string, bool) {
	line = strings.TrimSpace(line)
	for {
		modifier := ""
		for _, candidate := range []string{"export", "override", "private"} {
			if makeKeywordPrefix(line, candidate) {
				modifier = candidate
				break
			}
		}
		if modifier == "" {
			break
		}
		line = strings.TrimLeft(line[len(modifier):], " \t")
	}
	equal := strings.IndexByte(line, '=')
	if equal < 0 {
		return "", false
	}
	operator := equal
	for operator > 0 && strings.ContainsRune(":+?!", rune(line[operator-1])) {
		operator--
	}
	if colon := strings.IndexByte(line, ':'); colon >= 0 && colon < operator {
		return "", false
	}
	name := strings.TrimSpace(line[:operator])
	return name, name != ""
}

func makeEnvironmentDirective(line string) bool {
	for _, directive := range []string{"export", "unexport", "undefine", "vpath"} {
		if makeKeywordPrefix(line, directive) {
			return true
		}
	}
	return false
}

func makeKeywordPrefix(line string, keyword string) bool {
	if !strings.HasPrefix(line, keyword) {
		return false
	}
	if len(line) == len(keyword) {
		return true
	}
	separator := line[len(keyword)]
	return separator == ' ' || separator == '\t'
}

// isTaskTarget reports whether target may be listed and run as a literal goal.
// make does not enter every argument after "--" as that goal: it rejects ""
// (GNU Make 3.81) or skips it (4.x), skips a plain "-" (the default goal runs
// instead of a skipped argument), reads an argument containing
// "=" as a variable definition, tilde-expands a leading "~" and strips a
// leading "./" (held by the leading "." rule, which also hides special
// targets).
func isTaskTarget(target string, makefile ...string) bool {
	if target == "" || target == "-" ||
		strings.HasPrefix(target, ".") || strings.HasPrefix(target, "~") ||
		strings.ContainsAny(target, "%=") {
		return false
	}
	cleanTarget := filepath.Clean(target)
	for _, path := range makefile {
		if cleanTarget == filepath.Clean(path) {
			return false
		}
	}
	if cleanTarget == gnuMakefileName || cleanTarget == makefileName || cleanTarget == lowerMakefile {
		return false
	}
	return true
}

func (r *Runner) validateTaskInput(task runner.Task, args []string) (string, error) {
	target, err := r.table.TaskName(task)
	if err != nil {
		return "", err //nolint:wrapcheck // The table error already names the task and make runner.
	}
	if !isTaskTarget(target) {
		return "", fmt.Errorf("task %q has an invalid Make target", task.ID)
	}
	metadataTarget, valid := task.Meta["target"].(string)
	if !valid {
		return "", fmt.Errorf("task %q has invalid Make target metadata", task.ID)
	}
	if metadataTarget != target {
		return "", fmt.Errorf("task %q does not match Make target %q", task.ID, metadataTarget)
	}
	if _, _, err := r.table.Authorize(task, targetRow, r.mode, args); err != nil {
		return "", err //nolint:wrapcheck // The authorization error already names the task.
	}
	return target, nil
}

func findMakefile(projectDir string) (string, error) {
	path, err := runner.FindRegularFile(projectDir, makefileNames()...)
	if err != nil {
		return "", fmt.Errorf("find Makefile in %q: %w", projectDir, err)
	}
	return path, nil
}

func makefileNames() []string {
	return []string{gnuMakefileName, makefileName, lowerMakefile}
}
