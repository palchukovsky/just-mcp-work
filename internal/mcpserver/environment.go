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

	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

// validateTaskEnv refuses variables a task may not get, before the run is
// recorded. A variable such as PATH or BASH_ENV makes any task run code of the
// caller's choice, so only a caller who has the shell tools may set one.
func (s *Server) validateTaskEnv(env map[string]string) error {
	if len(env) == 0 {
		return nil
	}
	if s.config.Shell != policy.ShellEnabled {
		return errors.New(shellDisabledMessage("env"))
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

// leaveMainCheckoutVenv keeps the main checkout's Python environment out of a
// command that runs in one of its linked worktrees. The server inherits
// VIRTUAL_ENV from the shell that started it, and a tool that honors it would
// install the worktree's package into the main checkout's environment. The
// command loses what deactivate removes, so it finds the worktree's own .venv.
func (s *Server) leaveMainCheckoutVenv(cmd *exec.Cmd, meta runstore.Meta) error {
	venv := os.Getenv("VIRTUAL_ENV")
	if venv == "" {
		return nil
	}
	foreign, err := belongsToMainCheckout(venv, meta.CWD)
	if err != nil {
		return fmt.Errorf("check VIRTUAL_ENV %q for a run in %s: %w", venv, meta.CWD, err)
	}
	if !foreign {
		return nil
	}
	cmd.Env = withoutVenv(cmd.Environ(), venv)
	s.config.Logger.Info(
		"kept the main checkout's virtual environment out of a worktree run",
		"run_id",
		meta.RunID,
		"virtual_env",
		venv,
	)
	return nil
}

// belongsToMainCheckout reports whether path lies in the main checkout of the
// linked worktree that holds dir, and not in that worktree, which may itself
// lie inside the main checkout. A worktree that cannot be resolved is an error
// only for a path that may be in the main checkout: no other path is at risk.
func belongsToMainCheckout(path, dir string) (bool, error) {
	mainRoot, worktreeRoot, resolveErr := linkedCheckouts(dir)
	if resolveErr == nil && mainRoot == "" {
		return false, nil
	}
	// Only the parent is resolved: .venv itself may be a link out of the checkout
	// that owns it.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, errors.Join(resolveErr, fmt.Errorf("resolve its directory: %w", err))
	}
	if resolveErr != nil {
		atRisk, err := workspace.MayLieInMainCheckout(parent, dir)
		if err != nil || atRisk {
			return false, errors.Join(resolveErr, err)
		}
		return false, nil
	}
	return lexicallyWithin(mainRoot, parent) && !lexicallyWithin(worktreeRoot, parent), nil
}

// linkedCheckouts returns the main checkout and the root of the linked worktree
// that holds dir. The main checkout is empty when no linked worktree holds dir or
// its repository is bare.
func linkedCheckouts(dir string) (string, string, error) {
	worktree, linked, err := workspace.ResolveActiveWorktree(dir)
	if err != nil {
		return "", "", fmt.Errorf("resolve the worktree: %w", err)
	}
	if !linked {
		return "", "", nil
	}
	mainRoot, err := worktree.MainRoot()
	if err != nil {
		return "", "", fmt.Errorf("resolve the main checkout: %w", err)
	}
	return mainRoot, worktree.Root, nil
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
				dir = filepath.Clean(dir)
				return dir == filepath.Join(venv, "bin") || dir == filepath.Join(venv, "Scripts")
			})
			entry = name + "=" + strings.Join(dirs, string(filepath.ListSeparator))
		}
		kept = append(kept, entry)
	}
	return kept
}
