// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

// validateTaskEnv refuses variables a task may not get, before the run is
// recorded. A variable such as PATH or BASH_ENV makes any task run code of the
// caller's choice, so only a caller who may run a shell command unconfirmed may
// set one: no client asks about the env of a task it may run.
func (s *Server) validateTaskEnv(env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	if s.config.Shell != policy.ShellEnabled {
		return errors.New(shellDisabledMessage("env"))
	}
	if s.config.ShellPermission != agentinit.ShellPermissionAllow {
		return errors.New("env is unavailable: it runs code of the caller's choice, and this " +
			"workspace does not record that shell commands may run without a confirmation; the " +
			"operator allows it with just-mcp-work init --shell-permission allow and a server restart")
	}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if name == "" || strings.ContainsAny(name, "=\x00") {
			return fmt.Errorf("env: %q is not a variable name", name)
		}
		if strings.ContainsRune(env[name], 0) {
			return fmt.Errorf("env: the value of %q contains a NUL byte", name)
		}
	}
	return nil
}

// addTaskEnv gives cmd the caller's variables. It comes after everything the
// server itself changes in the environment: the last value of a name wins, and
// what the caller asked for has to.
func addTaskEnv(cmd *exec.Cmd, env map[string]string) {
	if len(env) == 0 {
		return
	}
	cmd.Env = cmd.Environ()
	for _, name := range slices.Sorted(maps.Keys(env)) {
		cmd.Env = append(cmd.Env, name+"="+env[name])
	}
}

// undeclaredPath is a path a task has to write to although its caller did not
// declare it. A write scope admits one that comes from the server's environment.
type undeclaredPath struct {
	path string
	// movedBy names the variables of the caller that put the path in the place of
	// the server's. The scope does not follow them: such a path has to lie in it.
	movedBy []string
}

// undeclaredPaths returns what task writes besides the declared paths, and where
// env moves that or the temporary directory. The runner has no paths of its own
// when provider is nil. The command runs in dir.
func undeclaredPaths(
	provider runner.WriteScopeProvider,
	task runner.Task,
	dir string,
	env map[string]string,
) ([]undeclaredPath, error) {
	var paths []undeclaredPath
	move := func(path string, movedBy ...string) {
		if path != "" && !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		paths = append(paths, undeclaredPath{path: path, movedBy: movedBy})
	}
	if temporary, set := env["TMPDIR"]; set {
		move(temporary, "TMPDIR")
	}
	if provider == nil {
		return paths, nil
	}
	own, err := provider.TaskWriteScope(task, os.Getenv)
	if err != nil {
		return nil, fmt.Errorf("find what the task has to write: %w", err)
	}
	for _, path := range own {
		paths = append(paths, undeclaredPath{path: path})
	}
	var movedBy []string
	moved, err := provider.TaskWriteScope(task, func(name string) string {
		value, set := env[name]
		if !set {
			return os.Getenv(name)
		}
		movedBy = append(movedBy, name)
		return value
	})
	if err != nil {
		return nil, fmt.Errorf("find what the task has to write with the given env: %w", err)
	}
	if len(movedBy) > 0 {
		for _, path := range moved {
			move(path, movedBy...)
		}
	}
	return paths, nil
}

// leaveMainCheckoutVenv keeps the main checkout's Python environment out of a
// command that runs in one of its linked worktrees. The server inherits
// VIRTUAL_ENV from the shell that started it, and a tool that honors it would
// install the worktree's package into the main checkout's environment. The
// command loses what deactivate removes, so it finds the worktree's own .venv. It
// loses the same when the environment only may be the main checkout's: a run in a
// worktree the server cannot make out has to start all the same.
func (s *Server) leaveMainCheckoutVenv(cmd *exec.Cmd, meta runstore.Meta) {
	venv := os.Getenv("VIRTUAL_ENV")
	if venv == "" {
		return
	}
	foreign, err := belongsToMainCheckout(venv, meta.CWD)
	if err == nil && !foreign {
		return
	}
	cmd.Env = withoutVenv(cmd.Environ(), venv)
	if name := cmd.Args[0]; filepath.Base(name) == name && isVenvBin(filepath.Dir(cmd.Path), venv) {
		// Go found the bare name in the server's own PATH as it made the command.
		cmd.Path, cmd.Err = lookPathOutside(venv, name)
	}
	if err != nil {
		s.config.Logger.Warn(
			"cannot tell whose virtual environment is active; the run goes without it",
			"run_id",
			meta.RunID,
			"virtual_env",
			venv,
			"error",
			err,
		)
		return
	}
	s.config.Logger.Info(
		"kept the main checkout's virtual environment out of a worktree run",
		"run_id",
		meta.RunID,
		"virtual_env",
		venv,
	)
}

// belongsToMainCheckout reports whether path lies in the main checkout of the
// linked worktree that holds dir, and not in that worktree, which may itself
// lie inside the main checkout. Where Git's files do not make a sound worktree,
// it is enough that path may lie there.
func belongsToMainCheckout(path, dir string) (bool, error) {
	// Only the parent is resolved: .venv itself may be a link out of the checkout
	// that owns it.
	parent := filepath.Dir(path)
	worktree, linked, err := workspace.ResolveActiveWorktree(dir)
	mainRoot := ""
	if err == nil && linked {
		mainRoot, err = worktree.MainRoot()
	}
	if err != nil || !linked {
		atRisk, riskErr := workspace.MayLieInMainCheckout(parent, dir)
		if riskErr != nil {
			return false, fmt.Errorf("find the main checkout: %w", errors.Join(err, riskErr))
		}
		return atRisk, nil
	}
	if mainRoot == "" {
		// A bare repository has no main checkout.
		return false, nil
	}
	parent, err = filepath.EvalSymlinks(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("resolve the directory of %q: %w", path, err)
	}
	return lexicallyWithin(mainRoot, parent) && !lexicallyWithin(worktree.Root, parent), nil
}

// lookPathOutside finds the executable name in the server's PATH as Go does, but
// not in venv. A relative directory is passed over: Go runs nothing from one.
func lookPathOutside(venv, name string) (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) || isVenvBin(dir, venv) {
			continue
		}
		if path, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return path, nil
		}
	}
	return name, &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// isVenvBin reports whether dir is what activating venv puts on PATH.
func isVenvBin(dir, venv string) bool {
	dir = filepath.Clean(dir)
	return dir == filepath.Join(venv, "bin") || dir == filepath.Join(venv, "Scripts")
}

func lexicallyWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

// withoutVenv returns env without what activating venv added to it. Names are
// compared without case because Windows spells PATH as Path.
func withoutVenv(env []string, venv string) []string {
	kept := make([]string, 0, len(env))
	for _, entry := range env {
		name, value, _ := strings.Cut(entry, "=")
		switch {
		case strings.EqualFold(name, "VIRTUAL_ENV"), strings.EqualFold(name, "VIRTUAL_ENV_PROMPT"):
			continue
		case strings.EqualFold(name, "PATH"):
			dirs := slices.DeleteFunc(filepath.SplitList(value), func(dir string) bool {
				return isVenvBin(dir, venv)
			})
			entry = name + "=" + strings.Join(dirs, string(filepath.ListSeparator))
		}
		kept = append(kept, entry)
	}
	return kept
}
