// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package just implements the just task runner.
package just

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

const runnerName = "just"

const (
	// minimumJustVersion is the oldest just with every feature the runner uses:
	// --one (1.36.0), [private] reflected in the dump's private field (1.37.0),
	// and the dump's source path, which included-dir discovery reads (1.39.0).
	minimumJustVersion = "1.39.0"
	publicRecipe       = "public"
	restrictedRecipe   = "restricted"
)

// Runner executes tasks using the installed just binary.
type Runner struct {
	binary string
	mode   runner.Mode
	table  runner.TaskTable[struct{}]
}

// New constructs a safe just runner. An empty binary uses "just" from PATH.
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
		Noun:     "just",
		Title:    "just",
		Summary:  "Runs the recipes of the justfiles in this workspace.",
		Default:  runner.ModeSafe,
		Policies: []runner.ArgumentPolicy{runner.ArgumentsRejected, runner.ArgumentsDeclared},
		Tasks: []runner.TaskSpec[struct{}]{
			{
				ID:   publicRecipe,
				Name: "public recipe",
				Description: "A public recipe without [confirm] or a + parameter, whose other " +
					"parameters have defaults or are * variadic.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsDeclared,
				},
			},
			{
				ID:   restrictedRecipe,
				Name: "restricted recipe",
				Description: "A private or [confirm] recipe, or one with a required parameter " +
					"(+, or a singular parameter without a default).",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeAll: runner.ArgumentsDeclared,
				},
			},
		},
		Choices: []runner.PermissionChoice{
			{
				Mode:  runner.ModeSafe,
				Label: "Reduced access (safe default)",
				Description: "Allow only public recipes without [confirm] or + parameters, whose " +
					"other parameters have defaults or are * variadic. " +
					"These recipes reject all caller arguments.",
				Warning: "Runner modes reduce exposed commands; they are not a sandbox. A recipe " +
					"runs the justfile's shell code, its dependencies and the justfile's " +
					"backtick assignments as your user.",
			},
			{
				Mode:  runner.ModeAll,
				Label: "All recipes",
				Description: "Add private recipes, [confirm] recipes and recipes with required " +
					"parameters, and pass caller arguments to recipe parameters. just refuses " +
					"[confirm] recipes, because just-mcp-work never confirms them.",
				Warning: "Includes every safe-mode risk; caller arguments also reach recipe " +
					"bodies, where {{param}} interpolation can turn a value into shell code.",
			},
			{
				Mode:        runner.ModeDisabled,
				Label:       "Disabled",
				Description: "Do not expose the just runner or any just recipes.",
			},
		},
	}
}

// Registration declares the reviewed just runner policies.
func Registration(binary string) runner.Registration {
	return runner.NewRegistration(
		runnerName,
		taskTable().Permissions(),
		func(mode runner.Mode) (runner.Runner, error) {
			if err := taskTable().Validate(); err != nil {
				return nil, err //nolint:wrapcheck // The table error already names the just runner.
			}
			return newRunner(binary, mode), nil
		},
	)
}

func (*Runner) Name() string { return runnerName }

// RunnerVersion reports the installed just version for run metadata.
func (r *Runner) RunnerVersion(ctx context.Context) (string, error) {
	// #nosec G204 -- binary is configured locally, never supplied over MCP.
	cmd := exec.CommandContext(ctx, r.binary, "--version")
	cmd.WaitDelay = runner.DiscoveryWaitDelay
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("get just version: %w", context.Cause(ctx))
	}
	if err != nil {
		return "", fmt.Errorf("get just version: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func parseJustVersion(output string) (*semver.Version, error) {
	fields := strings.Fields(output)
	if len(fields) == 2 && fields[0] == "just" {
		version, err := semver.StrictNewVersion(fields[1])
		if err == nil {
			return version, nil
		}
	}
	return nil, fmt.Errorf(
		`unrecognized just version output %q: want "just <major>.<minor>.<patch>"`,
		output,
	)
}

// Detect reports whether a supported justfile exists in projectDir.
func (*Runner) Detect(projectDir string) (bool, error) {
	_, err := findJustfile(projectDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// ListTasks uses just's JSON dump instead of parsing a justfile itself.
func (r *Runner) ListTasks(ctx context.Context, projectDir string) ([]runner.Task, error) {
	dump, err := r.dump(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	tasks, err := tasksFromDump(dump)
	if err != nil {
		return nil, err
	}
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID < tasks[j].ID
	})
	kept := make([]runner.Task, 0, len(tasks))
	var warning error
	for _, task := range tasks {
		rowID, err := recipeClass(task)
		if err != nil {
			warning = errors.Join(warning, runner.MarkWarning(err))
			continue
		}
		if r.table.Grants(rowID, r.mode) {
			kept = append(kept, task)
		}
	}
	return kept, warning
}

// IncludedProjectDirs returns directories of justfiles reached through imports
// or modules, so their tasks are exposed only through the parent project.
func (r *Runner) IncludedProjectDirs(ctx context.Context, projectDir string) ([]string, error) {
	dump, err := r.dump(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	sources := make(map[string]struct{})
	collectSources(dump, sources)
	dirs := make([]string, 0, len(sources))
	for source := range sources {
		dirs = append(dirs, filepath.Dir(source))
	}
	sort.Strings(dirs)
	return dirs, nil
}

func (r *Runner) dump(ctx context.Context, projectDir string) (justDump, error) {
	if err := runner.LookupTool(r.binary); err != nil {
		return justDump{}, err //nolint:wrapcheck // Preserve the exact tool diagnostic.
	}
	justfile, err := findJustfile(projectDir)
	if err != nil {
		return justDump{}, err
	}

	// #nosec G204 -- binary and justfile are local workspace configuration.
	cmd := exec.CommandContext(ctx, r.binary, "-f", justfile, "--dump", "--dump-format", "json")
	cmd.Dir = projectDir
	cmd.WaitDelay = runner.DiscoveryWaitDelay
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return justDump{}, fmt.Errorf("just dump: %w", context.Cause(ctx))
	}
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return justDump{}, fmt.Errorf("just dump: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		if missing := runner.MarkMissingTool(r.binary, err); errors.Is(
			missing, runner.ErrToolUnavailable,
		) {
			return justDump{}, missing //nolint:wrapcheck // Preserve the exact tool diagnostic.
		}
		return justDump{}, fmt.Errorf("start just dump: %w", err)
	}

	var dump justDump
	if err := json.Unmarshal(output, &dump); err != nil {
		return justDump{}, fmt.Errorf("decode just dump: %w", err)
	}
	if dump.Source == "" {
		return justDump{}, fmt.Errorf("just dump has no source path: just-mcp-work needs just %s or newer", minimumJustVersion)
	}
	return dump, nil
}

func collectSources(dump justDump, sources map[string]struct{}) {
	if dump.Source != "" {
		sources[filepath.Clean(dump.Source)] = struct{}{}
	}
	for _, raw := range dump.Modules {
		var module justDump
		if json.Unmarshal(raw, &module) == nil {
			collectSources(module, sources)
		}
	}
}

func tasksFromDump(dump justDump) ([]runner.Task, error) {
	aliases := aliasesByTarget(dump.Aliases)
	names := sortedKeys(dump.Recipes)
	modules, err := jsonValue(dump.Modules)
	if err != nil {
		return nil, fmt.Errorf("encode just modules metadata: %w", err)
	}
	tasks := make([]runner.Task, 0, len(names))
	for _, name := range names {
		recipe := dump.Recipes[name]
		params := make([]runner.Param, 0, len(recipe.Parameters))
		for _, param := range recipe.Parameters {
			kind := runner.ParamKind(param.Kind)
			params = append(params, runner.Param{
				Name:    param.Name,
				Kind:    kind,
				Default: param.Default,
				Doc:     stringOrEmpty(param.Help),
			})
		}

		if recipe.Namepath == "" {
			return nil, fmt.Errorf(
				"just dump recipe %q has no namepath: just-mcp-work needs just %s or newer",
				recipe.Name,
				minimumJustVersion,
			)
		}
		namepath := recipe.Namepath
		metadata := map[string]any{
			"aliases":  aliases[recipe.Name],
			"confirm":  hasAttribute(recipe.Attributes, "confirm"),
			"group":    attributeString(recipe.Attributes, "group"),
			"modules":  modules,
			"namepath": namepath,
		}
		tasks = append(tasks, runner.Task{
			ID:          runnerName + ":" + namepath,
			Runner:      runnerName,
			Name:        recipe.Name,
			Description: stringOrEmpty(recipe.Doc),
			Params:      params,
			Private:     recipe.Private,
			Meta:        metadata,
		})
	}

	for _, moduleName := range sortedModuleNames(dump.Modules) {
		var moduleDump justDump
		if err := json.Unmarshal(dump.Modules[moduleName], &moduleDump); err != nil {
			return nil, fmt.Errorf(
				"decode just module %q: %w",
				joinNamepath(dump.ModulePath, moduleName),
				err,
			)
		}
		moduleTasks, err := tasksFromDump(moduleDump)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, moduleTasks...)
	}
	return tasks, nil
}

func recipeClass(task runner.Task) (string, error) {
	for _, param := range task.Params {
		switch param.Kind {
		case runner.ParamSingular, runner.ParamPlus, runner.ParamStar:
		default:
			return "", fmt.Errorf(
				"task %q has parameter %q of unsupported kind %q",
				task.ID,
				param.Name,
				param.Kind,
			)
		}
	}
	confirm, ok := task.Meta["confirm"].(bool)
	if !ok {
		return "", fmt.Errorf("task %q has invalid just confirm metadata", task.ID)
	}
	if task.Private || confirm {
		return restrictedRecipe, nil
	}
	for _, param := range task.Params {
		if param.Kind == runner.ParamPlus ||
			(param.Kind == runner.ParamSingular && param.Default == nil) {
			return restrictedRecipe, nil
		}
	}
	return publicRecipe, nil
}

// ValidateTaskInput checks task identity, metadata and mode without executing just.
func (r *Runner) ValidateTaskInput(task runner.Task, args []string) error {
	_, err := r.validateTaskInput(task, args)
	return err
}

func (r *Runner) validateTaskInput(task runner.Task, args []string) (string, error) {
	namepath, err := r.table.TaskName(task)
	if err != nil {
		return "", err //nolint:wrapcheck // The table error already names the task and just runner.
	}
	if namepath == "" {
		return "", fmt.Errorf("task %q has an empty just namepath", task.ID)
	}
	metadataNamepath, valid := task.Meta["namepath"].(string)
	if !valid || metadataNamepath == "" {
		return "", fmt.Errorf("task %q has an invalid just namepath", task.ID)
	}
	if metadataNamepath != namepath {
		return "", fmt.Errorf("task %q does not match just namepath %q", task.ID, metadataNamepath)
	}
	rowID, err := recipeClass(task)
	if err != nil {
		return "", err
	}
	if _, _, err := r.table.Authorize(task, rowID, r.mode, args); err != nil {
		return "", err //nolint:wrapcheck // The authorization error already names the task.
	}
	return namepath, nil
}

// BuildCommand creates an argv-only invocation of the real just binary.
func (r *Runner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	namepath, err := r.validateTaskInput(task, args)
	if err != nil {
		return nil, err
	}
	dump, err := r.dump(ctx, projectDir)
	if err != nil {
		return nil, err
	}
	tasks, err := tasksFromDump(dump)
	if err != nil {
		return nil, err
	}
	if err = runner.MatchDiscoveredTask(
		task,
		tasks,
		"just recipe",
		"recipe of this justfile",
	); err != nil {
		return nil, err //nolint:wrapcheck // Preserve the exact task discovery refusal.
	}
	justfile, err := findJustfile(projectDir)
	if err != nil {
		return nil, err
	}
	output, err := r.RunnerVersion(ctx)
	if err != nil {
		return nil, err
	}
	version, err := parseJustVersion(output)
	if err != nil {
		return nil, err
	}
	if version.LessThan(semver.MustParse(minimumJustVersion)) {
		return nil, fmt.Errorf(
			"just %s is too old: just-mcp-work needs just %s or newer",
			version,
			minimumJustVersion,
		)
	}
	argv := []string{"--one", "-f", justfile, "--", namepath}
	argv = append(argv, args...)
	// #nosec G204 -- task and argv come from discovered runner metadata, not a shell.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), r.binary, argv...)
	cmd.Dir = projectDir
	return cmd, nil
}

func findJustfile(projectDir string) (string, error) {
	path, err := runner.FindRegularFile(projectDir, "justfile", "Justfile", ".justfile")
	if err != nil {
		return "", fmt.Errorf("find justfile in %q: %w", projectDir, err)
	}
	return path, nil
}

type justDump struct {
	Aliases map[string]struct {
		Target string `json:"target"`
	} `json:"aliases"`
	ModulePath string                     `json:"module_path"`
	Modules    map[string]json.RawMessage `json:"modules"`
	Recipes    map[string]justRecipe      `json:"recipes"`
	Source     string                     `json:"source"`
}

type justRecipe struct {
	Attributes []json.RawMessage `json:"attributes"`
	Doc        *string           `json:"doc"`
	Name       string            `json:"name"`
	Namepath   string            `json:"namepath"`
	Parameters []struct {
		Default *string `json:"default"`
		Help    *string `json:"help"`
		Kind    string  `json:"kind"`
		Name    string  `json:"name"`
	} `json:"parameters"`
	Private bool `json:"private"`
}

func aliasesByTarget(aliases map[string]struct {
	Target string "json:\"target\""
}) map[string][]string {
	result := make(map[string][]string)
	for name, alias := range aliases {
		result[alias.Target] = append(result[alias.Target], name)
	}
	for _, names := range result {
		sort.Strings(names)
	}
	return result
}

func jsonValue(value any) (any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode JSON value: %w", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("decode JSON value: %w", err)
	}
	return decoded, nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedModuleNames(modules map[string]json.RawMessage) []string {
	return sortedKeys(modules)
}

func joinNamepath(parts ...string) string {
	nonempty := parts[:0]
	for _, part := range parts {
		if part != "" {
			nonempty = append(nonempty, part)
		}
	}
	return strings.Join(nonempty, "::")
}

func hasAttribute(attributes []json.RawMessage, wanted string) bool {
	for _, attribute := range attributes {
		var name string
		if json.Unmarshal(attribute, &name) == nil && name == wanted {
			return true
		}
		var object map[string]json.RawMessage
		if json.Unmarshal(attribute, &object) == nil {
			if _, ok := object[wanted]; ok {
				return true
			}
		}
	}
	return false
}

func attributeString(attributes []json.RawMessage, wanted string) string {
	for _, attribute := range attributes {
		var object map[string]string
		if json.Unmarshal(attribute, &object) == nil {
			if value, ok := object[wanted]; ok {
				return value
			}
		}
	}
	return ""
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
