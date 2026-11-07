// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// ArgumentPolicy says which caller arguments a task accepts in one mode.
type ArgumentPolicy string

const (
	ArgumentsRejected  ArgumentPolicy = "rejected"  // no caller arguments
	ArgumentsDeclared  ArgumentPolicy = "declared"  // values for the task's declared parameters
	ArgumentsForwarded ArgumentPolicy = "forwarded" // unrestricted caller argv; all mode only
)

// TaskSpec is one row of a runner's task table: one fixed task, or one class
// of discovered tasks. Command carries the runner-specific payload.
type TaskSpec[C any] struct {
	Access      map[Mode]ArgumentPolicy
	Command     C
	ID          string
	Name        string
	Description string
}

// TaskTable is a runner's one authoritative permission table: the rows it
// exposes and the init choices, descriptions and warnings for its modes.
type TaskTable[C any] struct {
	Runner   string
	Noun     string
	Title    string
	Summary  string
	Default  Mode
	Choices  []PermissionChoice
	Policies []ArgumentPolicy // Rows using other policies fail Validate.
	Tasks    []TaskSpec[C]
}

// Permissions declares the table's reviewed modes for init.
func (t TaskTable[C]) Permissions() PermissionDeclaration {
	return ReviewedPermissions(t.Title, t.Summary, t.Default, t.Choices...)
}

// Validate checks the structure and permission rules of the table.
//
//nolint:gocyclo // The table invariants stay together in their explicit validation order.
func (t TaskTable[C]) Validate() error {
	if len(t.Tasks) == 0 {
		return fmt.Errorf("%s command table must not be empty", t.Runner)
	}
	if t.Runner == "" {
		return fmt.Errorf("task table has no runner name")
	}
	if t.Noun == "" {
		return fmt.Errorf("%s task table has no noun", t.Runner)
	}
	if len(t.Policies) == 0 {
		return fmt.Errorf("%s task table has no argument policies", t.Runner)
	}
	for _, policy := range t.Policies {
		switch policy {
		case ArgumentsRejected, ArgumentsDeclared, ArgumentsForwarded:
		default:
			return fmt.Errorf("%s task table has invalid argument policy %q", t.Runner, policy)
		}
	}
	modes := make(map[Mode]bool, len(t.Choices))
	for _, choice := range t.Choices {
		modes[choice.Mode] = true
	}
	seen := make(map[string]bool, len(t.Tasks))
	for index, task := range t.Tasks {
		if task.ID == "" {
			return fmt.Errorf("%s task row %d has no ID", t.Runner, index)
		}
		if task.Name == "" {
			return fmt.Errorf("%s task %q has no name", t.Runner, task.ID)
		}
		if task.Description == "" {
			return fmt.Errorf("%s task %q has no description", t.Runner, task.ID)
		}
		if seen[task.ID] {
			return fmt.Errorf("%s command table contains duplicate task %q", t.Runner, task.ID)
		}
		seen[task.ID] = true
		if len(task.Access) == 0 {
			return fmt.Errorf("%s task %q has no modes", t.Runner, task.ID)
		}
		for mode, policy := range task.Access {
			if mode != ModeSafe && mode != ModeAll {
				return fmt.Errorf("%s task %q has invalid mode %q", t.Runner, task.ID, mode)
			}
			if !modes[mode] {
				return fmt.Errorf("%s task %q has undeclared mode %q", t.Runner, task.ID, mode)
			}
			if !slices.Contains(t.Policies, policy) {
				return fmt.Errorf(
					"%s task %q has unsupported argument policy %q",
					t.Runner,
					task.ID,
					policy,
				)
			}
			if policy == ArgumentsForwarded && mode != ModeAll {
				return fmt.Errorf("%s task %q forwards arguments outside all mode", t.Runner, task.ID)
			}
		}
		if _, safe := task.Access[ModeSafe]; safe && modes[ModeAll] {
			if _, all := task.Access[ModeAll]; !all {
				return fmt.Errorf("safe %s task %q must also be available in all mode", t.Noun, task.ID)
			}
		}
	}
	return nil
}

// Clone copies the table and delegates copying the runner-specific payload.
func (t TaskTable[C]) Clone(cloneCommand func(C) C) TaskTable[C] {
	t.Choices = slices.Clone(t.Choices)
	t.Policies = slices.Clone(t.Policies)
	t.Tasks = slices.Clone(t.Tasks)
	for index := range t.Tasks {
		t.Tasks[index].Access = maps.Clone(t.Tasks[index].Access)
		t.Tasks[index].Command = cloneCommand(t.Tasks[index].Command)
	}
	return t
}

// TaskName checks the task's runner and returns its unprefixed ID.
func (t TaskTable[C]) TaskName(task Task) (string, error) {
	prefix := t.Runner + ":"
	if task.Runner != t.Runner || !strings.HasPrefix(task.ID, prefix) {
		return "", fmt.Errorf("task %q does not belong to the %s runner", task.ID, t.Runner)
	}
	return strings.TrimPrefix(task.ID, prefix), nil
}

// Grants reports whether the row with rowID is available in mode.
func (t TaskTable[C]) Grants(rowID string, mode Mode) bool {
	for _, spec := range t.Tasks {
		if spec.ID == rowID {
			_, granted := spec.Access[mode]
			return granted
		}
	}
	return false
}

// Authorize checks the row's mode and argument policy before runner-specific validation.
func (t TaskTable[C]) Authorize(
	task Task,
	rowID string,
	mode Mode,
	args []string,
) (TaskSpec[C], ArgumentPolicy, error) {
	for _, spec := range t.Tasks {
		if spec.ID != rowID {
			continue
		}
		policy, granted := spec.Access[mode]
		if !granted {
			return TaskSpec[C]{}, "",
				fmt.Errorf("task %q is not authorized in %s mode %q", task.ID, t.Noun, mode)
		}
		if policy == ArgumentsRejected && len(args) != 0 {
			return TaskSpec[C]{}, "", fmt.Errorf("task %q does not accept arguments", task.ID)
		}
		return spec, policy, nil
	}
	return TaskSpec[C]{}, "", fmt.Errorf("task %q has an unsupported %s command", task.ID, t.Noun)
}
