// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package docker implements Dockerfile and Docker Compose tasks.
package docker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

const (
	runnerName        = "docker"
	dockerfileName    = "Dockerfile"
	buildRow          = "build"
	composeUpRow      = "compose:up"
	composeServiceRow = "compose:up:<service>"
	composeDownRow    = "compose:down"
	buildTaskKind     = "build"
	composeTaskKind   = "compose"
	imageNamespace    = "jmw"
	imageTag          = "latest"
	fallbackImageName = "project"
	// digestBytes is the length of the project digest that keeps the image tags
	// of same-named projects apart. Eight hex characters stay readable and are
	// far more than a workspace needs to avoid a collision.
	digestBytes = 4
	// envFileName participates in the discovery fingerprint because Compose
	// interpolates it into the manifest before reporting the service list.
	envFileName = ".env"
	// Larger inputs remain available to Compose but are not buffered for caching.
	maxFingerprintFileBytes = 4 << 20
	// includeKey is the top-level Compose key that pulls in manifests this
	// package cannot enumerate, which is what disables the discovery cache.
	includeKey  = "include"
	profileKind = "profile"
	serviceKind = "service"
)

func rowPlaceholders() map[string][]string {
	return map[string][]string{
		buildRow:          {"<dockerfile>", "<image>"},
		composeUpRow:      {"<compose-files>"},
		composeServiceRow: {"<compose-files>", "<service>"},
		composeDownRow:    {"<compose-files>", "<profiles>"},
	}
}

// composeFamily is one Docker Compose file naming family. Compose combines a
// base file only with an override of the same family, so the override of
// another family must never join the invocation.
type composeFamily struct {
	base      []string
	overrides []string
}

func composeFamilies() []composeFamily {
	return []composeFamily{
		{
			base:      []string{"compose.yaml", "compose.yml"},
			overrides: []string{"compose.override.yaml", "compose.override.yml"},
		},
		{
			base:      []string{"docker-compose.yaml", "docker-compose.yml"},
			overrides: []string{"docker-compose.override.yaml", "docker-compose.override.yml"},
		},
	}
}

// composeLayout is the Docker Compose service and profile listing of one
// project. Profiles are named explicitly on every invocation that must reach
// beyond the default set, so no Compose release has to understand a wildcard.
type composeLayout struct {
	services []string
	profiles []string
}

func (l composeLayout) clone() composeLayout {
	return composeLayout{
		services: slices.Clone(l.services),
		profiles: slices.Clone(l.profiles),
	}
}

// Runner executes Dockerfile builds and Docker Compose lifecycle tasks.
type Runner struct {
	fingerprint    runner.FileProbe[string]
	commandContext func(context.Context, string, ...string) *exec.Cmd
	lookPath       func(string) (string, error)
	caches         runner.DirCache[composeLayout]
	binary         string
	mode           runner.Mode
	table          runner.TaskTable[dockerCommand]
}

type dockerCommand struct {
	arguments string
	argv      []string
}

type taskSpec = runner.TaskSpec[dockerCommand]

// New constructs a safe Docker runner. An empty binary uses "docker" from PATH.
func New(binary string) *Runner {
	return newRunner(binary, runner.ModeSafe, taskTable())
}

func newRunner(binary string, mode runner.Mode, table runner.TaskTable[dockerCommand]) *Runner {
	if binary == "" {
		binary = runnerName
	}
	table = table.Clone(func(command dockerCommand) dockerCommand {
		command.argv = slices.Clone(command.argv)
		return command
	})
	return &Runner{
		fingerprint:    runner.NewFileProbe[string](),
		binary:         binary,
		mode:           mode,
		table:          table,
		commandContext: exec.CommandContext,
	}
}

// Registration declares the reviewed Docker modes and validates their task table.
func Registration(binary string) runner.Registration {
	return registration(binary, taskTable())
}

func registration(binary string, table runner.TaskTable[dockerCommand]) runner.Registration {
	return runner.NewRegistration(
		runnerName,
		table.Permissions(),
		func(mode runner.Mode) (runner.Runner, error) {
			if err := validateTaskSpecs(table); err != nil {
				return nil, err
			}
			return newRunner(binary, mode, table), nil
		},
	)
}

func taskTable() runner.TaskTable[dockerCommand] {
	const upArguments = "Arguments are passed to \"compose up\" as options; " +
		"a bare word is taken by Compose as another service to start."
	return runner.TaskTable[dockerCommand]{
		Runner:  runnerName,
		Noun:    "Docker",
		Title:   "Docker",
		Summary: "Builds images from Dockerfiles and starts or stops Docker Compose services.",
		Default: runner.ModeSafe,
		Choices: []runner.PermissionChoice{
			{
				Mode:  runner.ModeSafe,
				Label: "Reduced access (safe default)",
				Description: "Allow only the project's fixed docker build, compose up of the " +
					"default services or of one service, and compose down. " +
					"These fixed tasks reject all caller arguments.",
				Warning: "Runner modes reduce exposed commands; they are not a sandbox. " +
					"Docker daemon access is root-equivalent on most hosts, and the project's " +
					"Dockerfile and Compose files decide what runs: they can start privileged " +
					"containers, mount host paths, use the host network, read env files and " +
					"include Compose files from outside the project, and build or pull images. " +
					"Compose also takes COMPOSE_* settings from the server's environment and " +
					"the project's .env file, which can change the Compose project name, " +
					"enable profiles and make compose up remove orphan containers; " +
					"COMPOSE_REMOVE_ORPHANS in the server's environment also makes compose " +
					"down remove one-off compose run and orphan containers. " +
					"compose down stops and removes the containers of the services the Compose " +
					"files declare, including ones started by hand, with their writable layers, " +
					"and the networks the project declares unless a remaining container still " +
					"uses them; without that setting it keeps one-off compose run and orphan " +
					"containers, and it keeps volumes, images and external networks.",
			},
			{
				Mode:  runner.ModeAll,
				Label: "All options",
				Description: "Pass caller arguments to the same tasks as docker build and " +
					"docker compose options.",
				Warning: "Includes every safe-mode risk; caller options can also choose another " +
					"Dockerfile, build context or builder (which can run the build on another " +
					"Docker context's daemon), write build output to host paths, " +
					"pass host secrets and the SSH agent, allow the host network or insecure " +
					"builds, overwrite or push image tags, start extra services, rebuild, " +
					"recreate or scale them, remove orphan containers, and delete volumes and " +
					"images with compose down.",
			},
			{
				Mode:        runner.ModeDisabled,
				Label:       "Disabled",
				Description: "Do not expose the Docker runner or any Docker tasks.",
			},
		},
		Policies: []runner.ArgumentPolicy{runner.ArgumentsRejected, runner.ArgumentsForwarded},
		Tasks: []taskSpec{
			{
				ID: buildRow, Name: "build",
				Description: "Build the project Dockerfile as <image>.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
				Command: dockerCommand{
					argv: []string{"build", "--file", "<dockerfile>", "--tag", "<image>", "<args>", "."},
					arguments: "Arguments are passed to \"docker build\" as options, " +
						"before the build context.",
				},
			},
			// No profiles: profiled services have their own tasks, and enabling all
			// profiles would also run opt-in one-shot services such as migrations.
			// Compose enables a named service's profiles itself, so its row needs none.
			{
				ID: composeUpRow, Name: "compose up",
				Description: "Start the default Docker Compose services in detached mode. " +
					"A service behind a profile has its own task.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
				Command: dockerCommand{
					argv:      []string{"compose", "<compose-files>", "up", "--detach", "<args>"},
					arguments: upArguments,
				},
			},
			{
				ID: composeServiceRow, Name: "compose up <service>",
				Description: "Start Docker Compose service <service> in detached mode.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
				Command: dockerCommand{
					argv: []string{
						"compose", "<compose-files>", "up", "--detach", "<args>", "<service>",
					},
					arguments: upArguments,
				},
			},
			// Name every profile: down otherwise leaves profile containers running,
			// and those services are startable through their own tasks.
			{
				ID: composeDownRow, Name: "compose down",
				Description: "Stop and remove the Docker Compose services of this project, " +
					"including services behind a profile.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
				Command: dockerCommand{
					argv:      []string{"compose", "<compose-files>", "<profiles>", "down", "<args>"},
					arguments: "Arguments are passed to \"compose down\" as options.",
				},
			},
		},
	}
}

func validateTaskSpecs(table runner.TaskTable[dockerCommand]) error {
	if err := table.Validate(); err != nil {
		return err //nolint:wrapcheck // The table error already names the Docker runner.
	}
	contracts := rowPlaceholders()
	for _, spec := range table.Tasks {
		contract, known := contracts[spec.ID]
		if !known {
			return fmt.Errorf("docker task %q has no placeholder contract", spec.ID)
		}
		want := map[string]int{"<args>": 0}
		for _, placeholder := range contract {
			want[placeholder] = 1
		}
		for _, policy := range spec.Access {
			if policy == runner.ArgumentsForwarded {
				want["<args>"] = 1
			}
		}
		counts := make(map[string]int, len(want))
		for _, word := range spec.Command.argv {
			if !isPlaceholder(word) {
				continue
			}
			if _, allowed := want[word]; !allowed {
				for _, placeholders := range contracts {
					if slices.Contains(placeholders, word) {
						return fmt.Errorf("docker task %q has an unexpected %s", spec.ID, word)
					}
				}
				return unknownPlaceholder(spec.ID, word)
			}
			counts[word]++
		}
		for placeholder, count := range want {
			if counts[placeholder] != count {
				return fmt.Errorf(
					"docker task %q has invalid %s count %d",
					spec.ID,
					placeholder,
					counts[placeholder],
				)
			}
		}
	}
	return nil
}

func isPlaceholder(word string) bool {
	return strings.HasPrefix(word, "<") && strings.HasSuffix(word, ">")
}

func unknownPlaceholder(taskID string, word string) error {
	return fmt.Errorf("docker task %q has unknown placeholder %q", taskID, word)
}

// Name returns the stable runner name.
func (*Runner) Name() string { return runnerName }

// command builds an argv-only Docker invocation rooted at projectDir. An empty
// projectDir leaves the working directory at the calling process default.
func (r *Runner) command(ctx context.Context, projectDir string, argv ...string) *exec.Cmd {
	newCommand := r.commandContext
	if newCommand == nil {
		newCommand = exec.CommandContext
	}
	// #nosec G204 -- binary is local config; argv uses reviewed templates and discovery, no shell.
	cmd := newCommand(ctx, r.binary, argv...)
	cmd.Dir = projectDir
	return cmd
}

// RunnerVersion reports the installed Docker version for run metadata.
func (r *Runner) RunnerVersion(ctx context.Context) (string, error) {
	cmd := r.command(ctx, "", "--version")
	cmd.WaitDelay = runner.DiscoveryWaitDelay
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("get Docker version: %w", context.Cause(ctx))
	}
	if err != nil {
		return "", fmt.Errorf("get Docker version: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// Detect reports whether projectDir holds Docker files. A missing Docker binary
// is reported by ListTasks instead, so a project whose only runner is Docker
// stays visible with a diagnosis rather than disappearing from discovery.
func (*Runner) Detect(projectDir string) (bool, error) {
	return hasDockerFiles(projectDir)
}

// checkInstalled reports whether the configured Docker binary resolves on PATH.
// The failure is marked as a missing tool, not as a broken project: a checkout
// that carries a Dockerfile is common on hosts without Docker.
func (r *Runner) checkInstalled() error {
	if r.lookPath == nil {
		return runner.LookupTool(r.binary) //nolint:wrapcheck // Keep the tool diagnostic.
	}
	_, err := r.lookPath(r.binary)
	return runner.MarkMissingTool(r.binary, err) //nolint:wrapcheck // Keep the tool diagnostic.
}

// ListTasks discovers Dockerfile builds and Docker Compose lifecycle tasks. An
// unusable Compose manifest is reported together with the Dockerfile build
// task, which stays runnable and is often what repairs the manifest.
func (r *Runner) ListTasks(ctx context.Context, projectDir string) ([]runner.Task, error) {
	if err := r.checkInstalled(); err != nil {
		return nil, err
	}

	var tasks []runner.Task
	if _, err := findDockerfile(projectDir); err == nil {
		for _, spec := range r.table.Tasks {
			if spec.ID == buildRow && r.table.Grants(spec.ID, r.mode) {
				tasks = append(tasks, canonicalTask(spec, r.mode, imageReference(projectDir), ""))
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	composeFiles, err := findComposeFiles(projectDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sortTasks(tasks), nil
		}
		return sortTasks(tasks), err
	}
	layout, err := r.discoverCompose(ctx, projectDir, composeFiles)
	if err != nil {
		return sortTasks(tasks), err
	}
	for _, spec := range r.table.Tasks {
		if !r.table.Grants(spec.ID, r.mode) {
			continue
		}
		switch spec.ID {
		case composeUpRow, composeDownRow:
			tasks = append(tasks, canonicalTask(spec, r.mode, "", ""))
		case composeServiceRow:
			for _, service := range layout.services {
				tasks = append(tasks, canonicalTask(spec, r.mode, "", service))
			}
		}
	}
	return sortTasks(tasks), nil
}

func sortTasks(tasks []runner.Task) []runner.Task {
	sort.Slice(tasks, func(i, j int) bool {
		return tasks[i].ID < tasks[j].ID
	})
	return tasks
}

// BuildCommand creates an argv-only invocation for a discovered Docker task.
// The table places authorized arguments before the build context or service.
func (r *Runner) BuildCommand(
	ctx context.Context,
	projectDir string,
	task runner.Task,
	args []string,
) (*exec.Cmd, error) {
	spec, service, err := r.commandSpec(task, args)
	if err != nil {
		return nil, err
	}
	if err := r.checkInstalled(); err != nil {
		return nil, err
	}
	values := map[string][]string{"<args>": args}
	if spec.ID == buildRow {
		image := imageReference(projectDir)
		if task.Meta["image"] != image {
			return nil, fmt.Errorf("task %q does not match the image of this project", task.ID)
		}
		dockerfile, err := findDockerfile(projectDir)
		if err != nil {
			return nil, err
		}
		values["<dockerfile>"] = []string{dockerfile}
		values["<image>"] = []string{image}
	} else {
		composeFiles, err := findComposeFiles(projectDir)
		if err != nil {
			return nil, err
		}
		values["<compose-files>"] = composeFlags("--file", composeFiles)
		if spec.ID == composeDownRow {
			layout, err := r.discoverCompose(ctx, projectDir, composeFiles)
			if err != nil {
				return nil, err
			}
			values["<profiles>"] = composeFlags("--profile", layout.profiles)
		}
		if spec.ID == composeServiceRow {
			values["<service>"] = []string{service}
		}
	}
	var argv []string
	for _, word := range spec.Command.argv {
		if value, known := values[word]; known {
			argv = append(argv, value...)
		} else {
			if isPlaceholder(word) {
				return nil, unknownPlaceholder(spec.ID, word)
			}
			argv = append(argv, word)
		}
	}
	return r.command(context.WithoutCancel(ctx), projectDir, argv...), nil
}

// ValidateTaskInput checks the mode and canonical task without discovery or I/O.
func (r *Runner) ValidateTaskInput(task runner.Task, args []string) error {
	_, _, err := r.commandSpec(task, args)
	return err
}

func (r *Runner) commandSpec(
	task runner.Task,
	args []string,
) (taskSpec, string, error) {
	rowID, err := r.table.TaskName(task)
	if err != nil {
		return taskSpec{}, "", err //nolint:wrapcheck // Names the task.
	}
	service := ""
	if suffix, found := strings.CutPrefix(rowID, composeUpRow+":"); found {
		service = suffix
		if !validComposeName(service) {
			return taskSpec{}, "",
				fmt.Errorf("task %q has an invalid Docker Compose service", task.ID)
		}
		rowID = composeServiceRow
	}
	spec, _, err := r.table.Authorize(task, rowID, r.mode, args)
	if err != nil {
		return taskSpec{}, "", err //nolint:wrapcheck // Names the task.
	}
	image := ""
	if rowID == buildRow {
		var valid bool
		image, valid = task.Meta["image"].(string)
		if !valid || image == "" {
			return taskSpec{}, "",
				fmt.Errorf("task %q has invalid Docker metadata", task.ID)
		}
	}
	if !reflect.DeepEqual(task, canonicalTask(spec, r.mode, image, service)) {
		return taskSpec{}, "",
			fmt.Errorf("task %q has invalid Docker metadata", task.ID)
	}
	return spec, service, nil
}

// discoverCompose reports the Compose profiles and services of projectDir,
// reusing the last result while the discovery inputs are unchanged. Discovery
// runs for every project of a scan, and "compose config" costs a Docker CLI
// process that parses and interpolates the whole manifest. A failed listing is
// cached too: a manifest that cannot be read stays unreadable until it changes,
// and re-running the failure on every scan only multiplies the cost.
func (r *Runner) discoverCompose(
	ctx context.Context,
	projectDir string,
	composeFiles []string,
) (composeLayout, error) {
	cache := r.caches.Entry(projectDir)
	if err := cache.Lock(ctx); err != nil {
		return composeLayout{}, fmt.Errorf("wait for compose discovery in %q: %w", projectDir, err)
	}
	defer cache.Unlock()
	fingerprint, err := r.fingerprint.Do(ctx, func() (string, error) {
		return composeFingerprint(ctx, projectDir, composeFiles)
	})
	if err != nil {
		return composeLayout{}, fmt.Errorf("inspect Compose inputs in %q: %w", projectDir, err)
	}
	cacheable := fingerprint != ""
	if cacheable && cache.Valid && cache.Fingerprint == fingerprint {
		return cache.Value.clone(), cache.Err
	}
	layout, err := r.listCompose(ctx, projectDir, composeFiles)
	cache.Valid = cacheable && cacheableResult(ctx, err)
	cache.Fingerprint = fingerprint
	cache.Value = layout.clone()
	cache.Err = err
	return layout, err
}

// cacheableResult reports whether a listing outcome describes the manifest
// rather than the call that read it. A run that was cancelled or that hit the
// deadline of its scan says nothing about the project, and caching it would
// keep reporting a broken manifest until a Compose file happens to change.
func cacheableResult(ctx context.Context, err error) bool {
	if err == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// composeFingerprint describes the inputs of the Compose listing: the contents
// of the Compose files, the contents of the interpolated environment file, and
// the environment of this process, which Compose interpolates as well. A file
// that is absent is recorded as such, so creating it invalidates the cache too.
//
// The result is cacheable only when every input is enumerable. A manifest with
// a top-level "include" pulls in files this package does not know about, so its
// listing is recomputed instead of being trusted.
func composeFingerprint(
	ctx context.Context,
	projectDir string,
	composeFiles []string,
) (fingerprint string, err error) {
	root, err := os.OpenRoot(projectDir)
	if err != nil {
		return "", fmt.Errorf("open Compose project directory: %w", err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close Compose project directory: %w", closeErr)
		}
	}()
	var inputs strings.Builder
	cacheable := true
	paths := append(slices.Clone(composeFiles), filepath.Join(projectDir, envFileName))
	for _, path := range paths {
		if cause := context.Cause(ctx); cause != nil {
			return "", fmt.Errorf("fingerprint Compose inputs: %w", cause)
		}
		inputs.WriteString(path + "\n")
		contents, complete, err := readFingerprintInput(root, filepath.Base(path))
		if errors.Is(err, os.ErrNotExist) && filepath.Base(path) == envFileName {
			inputs.WriteString("missing\n")
			continue
		}
		if err != nil {
			return "", err
		}
		if !complete {
			cacheable = false
			continue
		}
		fileDigest := sha256.Sum256(contents)
		inputs.WriteString(hex.EncodeToString(fileDigest[:]) + "\n")
		if declaresInclude(contents) {
			cacheable = false
		}
	}
	if !cacheable {
		return "", nil
	}
	environment := os.Environ()
	sort.Strings(environment)
	for _, variable := range environment {
		inputs.WriteString(variable + "\n")
	}
	digest := sha256.Sum256([]byte(inputs.String()))
	return hex.EncodeToString(digest[:]), nil
}

func readFingerprintInput(root *os.Root, name string) (data []byte, complete bool, err error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, false, fmt.Errorf("inspect %q: %w", name, err)
	}
	path := name
	if name == envFileName && info.Mode()&os.ModeSymlink != 0 {
		path, err = environmentLinkTarget(root)
		if err != nil {
			return nil, false, err
		}
		info, err = root.Stat(path)
		if err != nil {
			return nil, false, fmt.Errorf("inspect target of %q: %w", name, err)
		}
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("compose input %q must be a regular file", name)
	}
	f, err := root.OpenFile(path, os.O_RDONLY|nonblockingFileFlag, 0)
	if err != nil {
		return nil, false, fmt.Errorf("open %q: %w", name, err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close %q: %w", name, closeErr)
		}
	}()
	opened, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("inspect opened %q: %w", name, err)
	}
	// Editors may replace a regular file atomically between the two inspections.
	// Root confines the open; the descriptor determines what we actually read.
	if !opened.Mode().IsRegular() {
		return nil, false, fmt.Errorf("opened compose input %q must be a regular file", name)
	}
	if opened.Size() > maxFingerprintFileBytes {
		return nil, false, nil
	}
	data, err = io.ReadAll(io.LimitReader(f, maxFingerprintFileBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %q: %w", name, err)
	}
	return data, len(data) <= maxFingerprintFileBytes, nil
}

func environmentLinkTarget(root *os.Root) (string, error) {
	target, err := root.Readlink(envFileName)
	if err != nil {
		return "", fmt.Errorf("read %q link: %w", envFileName, err)
	}
	if !filepath.IsAbs(target) {
		return target, nil
	}
	// Root resolves relative links within the project. Express a direct absolute
	// target under that same root without simplifying any symlink/.. components.
	if filepath.Clean(target) != target {
		return "", fmt.Errorf("absolute %q link target must be a clean project path", envFileName)
	}
	path, err := filepath.Rel(root.Name(), target)
	if err != nil || !filepath.IsLocal(path) {
		return "", fmt.Errorf("absolute %q link target is outside the Compose project", envFileName)
	}
	return path, nil
}

// declaresInclude reports a top-level "include" key. Compose resolves it into
// manifests outside this directory, and their contents cannot join the
// fingerprint without parsing the manifest here.
//
// The manifest is matched line by line rather than parsed: the key is accepted
// with optional quoting and with spaces before its colon, and a nested or
// commented occurrence is not distinguished from a real one. A false positive
// only turns the cache off for that project, which stays correct.
func declaresInclude(contents []byte) bool {
	for line := range strings.Lines(string(contents)) {
		key, _, found := strings.Cut(strings.TrimRight(line, "\r\n"), ":")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		key = strings.Trim(key, `"'`)
		if key == includeKey {
			return true
		}
	}
	return false
}

// listCompose asks Compose for the declared profiles first, then lists the
// services with those profiles enabled, so services behind a profile become
// discoverable without relying on a wildcard profile name.
func (r *Runner) listCompose(
	ctx context.Context,
	projectDir string,
	composeFiles []string,
) (composeLayout, error) {
	profiles, err := r.listComposeNames(
		ctx, projectDir, composeCommand(composeFiles, nil), "--profiles", profileKind,
	)
	if err != nil {
		return composeLayout{}, err
	}
	services, err := r.listComposeNames(
		ctx, projectDir, composeCommand(composeFiles, profiles), "--services", serviceKind,
	)
	if err != nil {
		return composeLayout{}, err
	}
	return composeLayout{services: services, profiles: profiles}, nil
}

func (r *Runner) listComposeNames(
	ctx context.Context,
	projectDir string,
	base []string,
	selector string,
	kind string,
) ([]string, error) {
	argv := append(slices.Clone(base), "config", selector)
	cmd := r.command(ctx, projectDir, argv...)
	cmd.WaitDelay = runner.DiscoveryWaitDelay
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("list Docker Compose %ss: %w", kind, context.Cause(ctx))
	}
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			details := strings.TrimSpace(string(exitErr.Stderr))
			if missingComposePlugin(details) {
				return nil, fmt.Errorf(
					"run %q: %w: %s",
					r.binary+" compose", runner.ErrToolUnavailable, details,
				)
			}
			if details == "" {
				return nil, fmt.Errorf("list Docker Compose %ss: %w", kind, err)
			}
			return nil, fmt.Errorf("list Docker Compose %ss: %w: %s", kind, err, details)
		}
		return nil, fmt.Errorf(
			"start Docker Compose %s listing: %w",
			kind, runner.MarkMissingTool(r.binary, err),
		)
	}
	return parseNames(string(output), kind)
}

// missingComposePlugin recognises the Docker CLI refusing "compose" itself. The
// binary is installed, only the Compose v2 plugin is not, which is the same
// kind of host gap as a missing Docker: the checkout is fine and the Dockerfile
// build still runs, so this must not fail the whole project.
func missingComposePlugin(details string) bool {
	lowered := strings.ToLower(details)
	if !strings.Contains(lowered, "compose") {
		return false
	}
	return strings.Contains(lowered, "not a docker command") ||
		strings.Contains(lowered, "unknown command")
}

func composeCommand(composeFiles []string, profiles []string) []string {
	argv := append([]string{"compose"}, composeFlags("--file", composeFiles)...)
	return append(argv, composeFlags("--profile", profiles)...)
}

func composeFlags(flag string, values []string) []string {
	var argv []string
	for _, value := range values {
		argv = append(argv, flag, value)
	}
	return argv
}

func canonicalTask(
	spec taskSpec,
	mode runner.Mode,
	image string,
	service string,
) runner.Task {
	replace := strings.NewReplacer("<image>", image, "<service>", service)
	metadata := map[string]any{"kind": composeTaskKind, "service": service}
	if spec.ID == buildRow {
		metadata = map[string]any{"kind": buildTaskKind, "image": image}
	}
	description := replace.Replace(spec.Description)
	if spec.Access[mode] == runner.ArgumentsForwarded {
		description += " " + spec.Command.arguments
	}
	return runner.Task{
		ID:          runnerName + ":" + replace.Replace(spec.ID),
		Runner:      runnerName,
		Name:        replace.Replace(spec.Name),
		Description: description,
		Meta:        metadata,
	}
}

func parseNames(output string, kind string) ([]string, error) {
	unique := make(map[string]struct{})
	for line := range strings.Lines(output) {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if !validComposeName(name) {
			return nil, fmt.Errorf("invalid Docker Compose %s %q", kind, name)
		}
		unique[name] = struct{}{}
	}
	names := make([]string, 0, len(unique))
	for name := range unique {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// validComposeName accepts the service and profile names that can safely become
// a task identifier and an argv word.
func validComposeName(name string) bool {
	return name != "" &&
		!strings.HasPrefix(name, "-") &&
		!strings.ContainsAny(name, " \t\r\n:")
}

// imageReference names the image built from the project Dockerfile. The jmw
// namespace keeps that tag away from the images a project publishes itself, and
// the project digest keeps two same-named project directories from replacing
// each other's image.
func imageReference(projectDir string) string {
	return imageNamespace + "/" +
		imageName(projectDir) + "-" + projectDigest(projectDir) +
		":" + imageTag
}

// imageName maps the project directory name to a Docker repository component.
func imageName(projectDir string) string {
	var name strings.Builder
	separator := false
	for _, symbol := range strings.ToLower(filepath.Base(projectDir)) {
		if (symbol < 'a' || symbol > 'z') && (symbol < '0' || symbol > '9') {
			separator = name.Len() > 0
			continue
		}
		if separator {
			name.WriteByte('-')
			separator = false
		}
		name.WriteRune(symbol)
	}
	if name.Len() == 0 {
		return fallbackImageName
	}
	return name.String()
}

// projectDigest identifies the project directory itself. It is a name, not a
// security boundary: it only has to be stable for one path and different for
// two paths that share a directory name.
func projectDigest(projectDir string) string {
	digest := sha256.Sum256([]byte(filepath.ToSlash(filepath.Clean(projectDir))))
	return hex.EncodeToString(digest[:digestBytes])
}

func findDockerfile(projectDir string) (string, error) {
	path, err := runner.FindRegularFile(projectDir, dockerfileName)
	if err != nil {
		return "", fmt.Errorf("find %s in %q: %w", dockerfileName, projectDir, err)
	}
	return path, nil
}

// findComposeFiles reports the Compose files of projectDir in invocation order.
// The override file is only looked up within the family of the base file, the
// way Compose itself pairs them.
func findComposeFiles(projectDir string) ([]string, error) {
	for _, family := range composeFamilies() {
		baseFile, err := runner.FindRegularFile(projectDir, family.base...)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("find Docker Compose file in %q: %w", projectDir, err)
		}
		composeFiles := []string{baseFile}

		overrideFile, err := runner.FindRegularFile(projectDir, family.overrides...)
		if err == nil {
			return append(composeFiles, overrideFile), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf(
				"find Docker Compose override file in %q: %w",
				projectDir,
				err,
			)
		}
		return composeFiles, nil
	}
	return nil, fmt.Errorf(
		"find Docker Compose file in %q: %w",
		projectDir,
		os.ErrNotExist,
	)
}

func hasDockerFiles(projectDir string) (bool, error) {
	if _, err := findDockerfile(projectDir); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	_, err := findComposeFiles(projectDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
