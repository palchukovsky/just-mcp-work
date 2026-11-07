// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package just

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestTasksFromDumpRejectsInvalidModuleMetadata(t *testing.T) {
	_, err := tasksFromDump(justDump{
		Modules: map[string]json.RawMessage{
			"invalid": []byte("{"),
		},
		Recipes: map[string]justRecipe{
			"check": {Name: "check"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "encode just modules metadata") {
		t.Fatalf("tasksFromDump error = %v, want module metadata encoding context", err)
	}
}

func TestUnknownParameterKindIsPreservedAndWarned(t *testing.T) {
	const rawDump = `{"recipes":{
		"public":{"name":"public","parameters":[]},
		"future":{"name":"future","parameters":[{"name":"value","kind":"future"}]},
		"another":{"name":"another","parameters":[{"name":"value","kind":"another"}]}
	}}`
	var dump justDump
	if err := json.Unmarshal([]byte(rawDump), &dump); err != nil {
		t.Fatal(err)
	}
	tasks, err := tasksFromDump(dump)
	if err != nil {
		t.Fatal(err)
	}
	if got := tasks[1].Params[0].Kind; got != "future" {
		t.Fatalf("raw parameter kind = %q, want future", got)
	}
	if runtime.GOOS == "windows" {
		t.Skip("fake just executable requires a POSIX shell")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("public:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "just")
	script := "#!/bin/sh\ncat <<'JSON'\n" + rawDump + "\nJSON\n"
	// #nosec G306 -- the fixed test fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []runner.Mode{runner.ModeSafe, runner.ModeAll} {
		t.Run(string(mode), func(t *testing.T) {
			tasks, err := newRunner(binary, mode).ListTasks(context.Background(), dir)
			warning, failure := runner.SplitIssues(err)
			if warning == nil || failure != nil {
				t.Fatalf("ListTasks issues = %v, %v, want warning only", warning, failure)
			}
			for _, kind := range []string{"future", "another"} {
				if !strings.Contains(warning.Error(), "unsupported kind \""+kind+"\"") {
					t.Fatalf("warning did not include %q: %v", kind, warning)
				}
			}
			if len(tasks) != 1 || tasks[0].ID != "just:public" {
				t.Fatalf("listed tasks = %#v, want public only", tasks)
			}
		})
	}
}

func TestTaskTableIsValid(t *testing.T) {
	table := taskTable()
	if err := table.Validate(); err != nil {
		t.Fatal(err)
	}
}
