// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package cmake

import (
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

func requireCMake(t *testing.T, presetTools ...string) string {
	t.Helper()
	return runnertest.RequireCMake(t, presetTools...)
}

func RequireCMake(t *testing.T) {
	t.Helper()
	requireCMake(t, ctestBinary, cpackBinary)
}

func TaskID(t *testing.T, tasks []runner.Task, id string) runner.Task {
	t.Helper()
	return taskID(t, tasks, id)
}

func TaskIDs(tasks []runner.Task) []string {
	return taskIDs(tasks)
}

func taskIDs(tasks []runner.Task) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.ID)
	}
	return ids
}

func taskID(t *testing.T, tasks []runner.Task, id string) runner.Task {
	t.Helper()
	for _, task := range tasks {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %q not found in %#v", id, tasks)
	return runner.Task{}
}
