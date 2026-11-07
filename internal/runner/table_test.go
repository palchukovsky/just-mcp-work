// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func fixtureTaskTable() runner.TaskTable[[]string] {
	return runner.TaskTable[[]string]{
		Runner:  "fixture",
		Noun:    "Fixture",
		Title:   "Fixture commands",
		Summary: "Runs fixture tasks.",
		Default: runner.ModeSafe,
		Choices: []runner.PermissionChoice{
			{Mode: runner.ModeSafe, Label: "Safe", Description: "Fixed tasks.", Warning: "Safe risk."},
			{Mode: runner.ModeAll, Label: "All", Description: "All tasks.", Warning: "All risk."},
			{Mode: runner.ModeDisabled, Label: "Disabled", Description: "No tasks."},
		},
		Policies: []runner.ArgumentPolicy{
			runner.ArgumentsRejected,
			runner.ArgumentsDeclared,
			runner.ArgumentsForwarded,
		},
		Tasks: []runner.TaskSpec[[]string]{
			{
				ID:          "fixed",
				Name:        "fixed task",
				Description: "Runs a fixed command.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsRejected,
				},
				Command: []string{"build", "./..."},
			},
			{
				ID:          "declared",
				Name:        "declared task class",
				Description: "Runs a command with declared parameters.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsDeclared,
					runner.ModeAll:  runner.ArgumentsDeclared,
				},
				Command: []string{"run"},
			},
			{
				ID:          "any",
				Name:        "any",
				Description: "Runs arbitrary arguments.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeAll: runner.ArgumentsForwarded,
				},
			},
		},
	}
}

func TestTaskTableValidate(t *testing.T) {
	tests := []struct {
		name   string
		change func(*runner.TaskTable[[]string])
		want   string
	}{
		{name: "valid"},
		{
			name:   "empty table",
			change: func(table *runner.TaskTable[[]string]) { table.Tasks = nil },
			want:   "fixture command table must not be empty",
		},
		{
			name:   "missing runner",
			change: func(table *runner.TaskTable[[]string]) { table.Runner = "" },
			want:   "task table has no runner name",
		},
		{
			name:   "missing noun",
			change: func(table *runner.TaskTable[[]string]) { table.Noun = "" },
			want:   "fixture task table has no noun",
		},
		{
			name:   "missing policies",
			change: func(table *runner.TaskTable[[]string]) { table.Policies = nil },
			want:   "fixture task table has no argument policies",
		},
		{
			name: "invalid supported policy",
			change: func(table *runner.TaskTable[[]string]) {
				table.Policies = append(table.Policies, runner.ArgumentPolicy("invalid"))
			},
			want: `fixture task table has invalid argument policy "invalid"`,
		},
		{
			name: "unsupported policy",
			change: func(table *runner.TaskTable[[]string]) {
				table.Policies = []runner.ArgumentPolicy{
					runner.ArgumentsDeclared,
					runner.ArgumentsForwarded,
				}
			},
			want: `fixture task "fixed" has unsupported argument policy "rejected"`,
		},
		{
			name:   "missing ID",
			change: func(table *runner.TaskTable[[]string]) { table.Tasks[0].ID = "" },
			want:   "fixture task row 0 has no ID",
		},
		{
			name:   "missing name",
			change: func(table *runner.TaskTable[[]string]) { table.Tasks[0].Name = "" },
			want:   `fixture task "fixed" has no name`,
		},
		{
			name:   "missing description",
			change: func(table *runner.TaskTable[[]string]) { table.Tasks[0].Description = "" },
			want:   `fixture task "fixed" has no description`,
		},
		{
			name: "duplicate ID",
			change: func(table *runner.TaskTable[[]string]) {
				table.Tasks = append(table.Tasks, table.Tasks[0])
			},
			want: `fixture command table contains duplicate task "fixed"`,
		},
		{
			name:   "missing access",
			change: func(table *runner.TaskTable[[]string]) { table.Tasks[0].Access = nil },
			want:   `fixture task "fixed" has no modes`,
		},
		{
			name: "invalid mode",
			change: func(table *runner.TaskTable[[]string]) {
				table.Tasks[0].Access[runner.Mode("invalid")] = runner.ArgumentsRejected
			},
			want: `fixture task "fixed" has invalid mode "invalid"`,
		},
		{
			name: "disabled access",
			change: func(table *runner.TaskTable[[]string]) {
				table.Tasks[0].Access[runner.ModeDisabled] = runner.ArgumentsRejected
			},
			want: `fixture task "fixed" has invalid mode "disabled"`,
		},
		{
			name: "undeclared mode",
			change: func(table *runner.TaskTable[[]string]) {
				table.Choices = table.Choices[1:]
			},
			want: `fixture task "fixed" has undeclared mode "safe"`,
		},
		{
			name: "invalid policy",
			change: func(table *runner.TaskTable[[]string]) {
				table.Tasks[0].Access[runner.ModeSafe] = runner.ArgumentPolicy("invalid")
			},
			want: `fixture task "fixed" has unsupported argument policy "invalid"`,
		},
		{
			name: "forwarded in safe",
			change: func(table *runner.TaskTable[[]string]) {
				table.Tasks[0].Access[runner.ModeSafe] = runner.ArgumentsForwarded
			},
			want: `fixture task "fixed" forwards arguments outside all mode`,
		},
		{
			name: "safe without all",
			change: func(table *runner.TaskTable[[]string]) {
				delete(table.Tasks[0].Access, runner.ModeAll)
			},
			want: `safe Fixture task "fixed" must also be available in all mode`,
		},
		{
			name: "safe only table",
			change: func(table *runner.TaskTable[[]string]) {
				table.Choices = table.Choices[:1]
				table.Tasks = table.Tasks[:2]
				for index := range table.Tasks {
					delete(table.Tasks[index].Access, runner.ModeAll)
				}
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			table := fixtureTaskTable()
			if test.change != nil {
				test.change(&table)
			}
			err := table.Validate()
			if test.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != test.want {
				t.Fatalf("Validate() = %v, want %q", err, test.want)
			}
		})
	}
}

func TestTaskTableAuthorize(t *testing.T) {
	table := fixtureTaskTable()
	tests := []struct {
		name   string
		rowID  string
		mode   runner.Mode
		policy runner.ArgumentPolicy
		want   string
		args   []string
	}{
		{
			name:   "rejected nil",
			rowID:  "fixed",
			mode:   runner.ModeSafe,
			policy: runner.ArgumentsRejected,
		},
		{
			name: "rejected empty", rowID: "fixed", mode: runner.ModeAll,
			args: []string{}, policy: runner.ArgumentsRejected,
		},
		{
			name: "declared", rowID: "declared", mode: runner.ModeSafe,
			args: []string{"prompt", "model"}, policy: runner.ArgumentsDeclared,
		},
		{
			name: "declared without arguments", rowID: "declared", mode: runner.ModeAll,
			policy: runner.ArgumentsDeclared,
		},
		{
			name: "forwarded", rowID: "any", mode: runner.ModeAll,
			args: []string{"test", "-exec", "custom tool"}, policy: runner.ArgumentsForwarded,
		},
		{
			name: "forwarded without arguments", rowID: "any", mode: runner.ModeAll,
			policy: runner.ArgumentsForwarded,
		},
		{
			name: "unknown row", rowID: "missing", mode: runner.ModeSafe,
			want: `task "fixture:discovered" has an unsupported Fixture command`,
		},
		{
			name: "ungranted mode", rowID: "any", mode: runner.ModeSafe,
			want: `task "fixture:discovered" is not authorized in Fixture mode "safe"`,
		},
		{
			name: "rejected arguments", rowID: "fixed", mode: runner.ModeSafe, args: []string{""},
			want: `task "fixture:discovered" does not accept arguments`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			task := runner.Task{ID: "fixture:discovered", Runner: "fixture"}
			spec, policy, err := table.Authorize(task, test.rowID, test.mode, test.args)
			if test.want != "" {
				if err == nil || err.Error() != test.want {
					t.Fatalf("Authorize() error = %v, want %q", err, test.want)
				}
				if !reflect.DeepEqual(spec, runner.TaskSpec[[]string]{}) || policy != "" {
					t.Fatalf("Authorize() returned row %#v and policy %q on failure", spec, policy)
				}
				return
			}
			if err != nil {
				t.Fatalf("Authorize() error = %v, want nil", err)
			}
			if policy != test.policy {
				t.Fatalf("Authorize() policy = %q, want %q", policy, test.policy)
			}
			for _, want := range table.Tasks {
				if want.ID == test.rowID && !reflect.DeepEqual(spec, want) {
					t.Fatalf("Authorize() returned an incorrect row for %q", test.rowID)
				}
			}
		})
	}
}

func TestTaskTableTaskName(t *testing.T) {
	table := fixtureTaskTable()
	for _, test := range []struct {
		name string
		task runner.Task
		want string
		err  string
	}{
		{"valid", runner.Task{Runner: "fixture", ID: "fixture:mod:download"}, "mod:download", ""},
		{"empty remainder", runner.Task{Runner: "fixture", ID: "fixture:"}, "", ""},
		{
			"foreign runner", runner.Task{Runner: "other", ID: "fixture:fixed"}, "",
			`task "fixture:fixed" does not belong to the fixture runner`,
		},
		{
			"foreign prefix", runner.Task{Runner: "fixture", ID: "other:fixed"}, "",
			`task "other:fixed" does not belong to the fixture runner`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := table.TaskName(test.task)
			if test.err != "" {
				if err == nil || err.Error() != test.err {
					t.Fatalf("TaskName() error = %v, want %q", err, test.err)
				}
			} else if err != nil {
				t.Fatalf("TaskName() error = %v, want nil", err)
			}
			if got != test.want {
				t.Fatalf("TaskName() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestTaskTableCloneIsIndependent(t *testing.T) {
	table := fixtureTaskTable()
	clone := table.Clone(slices.Clone[[]string])
	if !reflect.DeepEqual(clone, table) {
		t.Fatal("Clone() changed the table")
	}
	clone.Tasks[0].Name = "changed"
	if table.Tasks[0].Name != "fixed task" {
		t.Fatal("Clone() shares Tasks")
	}
	clone.Tasks[0].Access[runner.ModeSafe] = runner.ArgumentsDeclared
	if table.Tasks[0].Access[runner.ModeSafe] != runner.ArgumentsRejected {
		t.Fatal("Clone() shares Access")
	}
	clone.Tasks[0].Command[0] = "changed"
	if table.Tasks[0].Command[0] != "build" {
		t.Fatal("Clone() shares Command")
	}
	clone.Choices[0].Label = "changed"
	if table.Choices[0].Label != "Safe" {
		t.Fatal("Clone() shares Choices")
	}
	clone.Policies[0] = runner.ArgumentsDeclared
	if table.Policies[0] != runner.ArgumentsRejected {
		t.Fatal("Clone() shares Policies")
	}
}

func TestTaskTableGrants(t *testing.T) {
	table := fixtureTaskTable()
	for _, test := range []struct {
		name string
		row  string
		mode runner.Mode
		want bool
	}{
		{name: "granted", row: "fixed", mode: runner.ModeSafe, want: true},
		{name: "not granted", row: "any", mode: runner.ModeSafe},
		{name: "unknown row", row: "unknown", mode: runner.ModeAll},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := table.Grants(test.row, test.mode); got != test.want {
				t.Fatalf("Grants(%q, %q) = %v, want %v", test.row, test.mode, got, test.want)
			}
		})
	}
}

func TestTaskTablePermissions(t *testing.T) {
	table := fixtureTaskTable()
	want := runner.ReviewedPermissions(
		"Fixture commands",
		"Runs fixture tasks.",
		runner.ModeSafe,
		runner.PermissionChoice{
			Mode: runner.ModeSafe, Label: "Safe", Description: "Fixed tasks.", Warning: "Safe risk.",
		},
		runner.PermissionChoice{
			Mode: runner.ModeAll, Label: "All", Description: "All tasks.", Warning: "All risk.",
		},
		runner.PermissionChoice{
			Mode: runner.ModeDisabled, Label: "Disabled", Description: "No tasks.",
		},
	)
	if got := table.Permissions(); !reflect.DeepEqual(got, want) {
		t.Fatal("Permissions() did not preserve title, summary, default and choices")
	}
}
