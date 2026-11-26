// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package just

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestCollectSourcesRejectsInvalidModule(t *testing.T) {
	tests := []struct {
		name       string
		dump       string
		modulePath string
	}{
		{
			name:       "direct",
			dump:       `{"modules":{"tools":[]}}`,
			modulePath: "tools",
		},
		{
			name:       "sorted siblings",
			dump:       `{"modules":{"a":[],"b":[]}}`,
			modulePath: "a",
		},
		{
			name:       "nested",
			dump:       `{"modules":{"tools":{"module_path":"tools","modules":{"inner":[]}}}}`,
			modulePath: "tools::inner",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var dump justDump
			if err := json.Unmarshal([]byte(test.dump), &dump); err != nil {
				t.Fatal(err)
			}
			err := collectSources(dump, make(map[string]struct{}))
			want := `decode just module "` + test.modulePath + `"`
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("collectSources error = %v, want %s", err, want)
			}
			if _, ok := errors.AsType[*json.UnmarshalTypeError](err); !ok {
				t.Fatalf("collectSources error = %v, want wrapped JSON type error", err)
			}
		})
	}
}

func TestTasksFromDumpRejectsInvalidModuleMetadata(t *testing.T) {
	_, err := tasksFromDump(justDump{
		Modules: map[string]json.RawMessage{
			"invalid": []byte("{"),
		},
		Recipes: map[string]justRecipe{
			"check": {Name: "check", Namepath: "check"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "encode just modules metadata") {
		t.Fatalf("tasksFromDump error = %v, want module metadata encoding context", err)
	}
}

func TestTasksFromDumpUsesRecipeGroupAttributes(t *testing.T) {
	for _, tt := range []struct {
		name   string
		groups string
	}{
		{name: "empty", groups: `[]`},
		{name: "module", groups: `["extra","tools"]`},
		{name: "legacy_array", groups: `[{"name":"lint","recipes":["build"]}]`},
		{name: "legacy_object", groups: `{"lint":["build"]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rawDump := `{"groups":` + tt.groups + `,"recipes":{
				"build":{"name":"build","namepath":"build"},
				"check":{"name":"check","namepath":"check","attributes":[{"group":"a"},{"group":"b"}]}
			}}`
			var dump justDump
			if err := json.Unmarshal([]byte(rawDump), &dump); err != nil {
				t.Fatal(err)
			}
			tasks, err := tasksFromDump(dump)
			if err != nil {
				t.Fatal(err)
			}
			if len(tasks) != 2 {
				t.Fatalf("tasksFromDump returned %d tasks, want 2", len(tasks))
			}
			if got := tasks[0].Meta["group"]; got != "" {
				t.Errorf("build group = %#v, want empty string", got)
			}
			if got := tasks[1].Meta["group"]; got != "a" {
				t.Errorf("check group = %#v, want %q", got, "a")
			}
		})
	}
}

func TestTasksFromDumpNamepath(t *testing.T) {
	for _, tt := range []struct {
		name    string
		rawDump string
		wantID  string
		wantErr []string
	}{
		{
			name:    "missing_namepath",
			rawDump: `{"recipes":{"build":{"name":"build"}}}`,
			wantErr: []string{"has no namepath", "1.39.0"},
		},
		{
			name: "pre_1_50_module_shape",
			rawDump: `{"modules":{"sub":{"recipes":{
				"inner":{"name":"inner","namepath":"sub::inner"}
			}}},"recipes":{}}`,
			wantID: "just:sub::inner",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var dump justDump
			if err := json.Unmarshal([]byte(tt.rawDump), &dump); err != nil {
				t.Fatal(err)
			}
			tasks, err := tasksFromDump(dump)
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatalf("tasksFromDump = %v, want an error", tasks)
				}
				for _, want := range tt.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("tasksFromDump error = %v, want %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(tasks) != 1 || tasks[0].ID != tt.wantID {
				t.Fatalf("tasksFromDump = %#v, want one task %q", tasks, tt.wantID)
			}
			if got := tasks[0].Meta["namepath"]; got != "sub::inner" {
				t.Fatalf("namepath metadata = %#v, want sub::inner", got)
			}
		})
	}
}

func TestUnknownParameterKindIsPreservedAndWarned(t *testing.T) {
	const rawDump = `{"recipes":{
		"public":{"name":"public","namepath":"public","parameters":[]},
		"future":{"name":"future","namepath":"future","parameters":[{"name":"value","kind":"future"}]},
		"another":{"name":"another","namepath":"another","parameters":[{"name":"value","kind":"another"}]}
	},"source":"/work/justfile"}`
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
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("public:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	binary := fakeJust(t, rawDump)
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

func TestBuildCommandRejectsDumpWithoutSource(t *testing.T) {
	const rawDump = `{"source":"/work/justfile","recipes":{
		"public":{"name":"public","namepath":"public"}}}`
	binary := fakeJust(t, rawDump)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("public:\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tasks, err := newRunner(binary, runner.ModeSafe).ListTasks(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "just:public" {
		t.Fatalf("listed tasks = %#v, want just:public", tasks)
	}
	oldBinary := fakeJust(t, strings.Replace(rawDump, `"source":"/work/justfile",`, "", 1))
	cmd, err := newRunner(oldBinary, runner.ModeSafe).BuildCommand(ctx, dir, tasks[0], nil)
	if cmd != nil {
		t.Error("BuildCommand returned a command for a dump without source")
	}
	if err == nil {
		t.Fatal("BuildCommand error = nil, want missing source refusal")
	}
	for _, want := range []string{"has no source path", "1.39.0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("BuildCommand error = %v, want %q", err, want)
		}
	}
}

func fakeJust(tb testing.TB, rawDump string) string {
	tb.Helper()
	if runtime.GOOS == "windows" {
		tb.Skip("fake just executable requires a POSIX shell")
	}
	binary := filepath.Join(tb.TempDir(), "just")
	script := "#!/bin/sh\ncat <<'JSON'\n" + rawDump + "\nJSON\n"
	// #nosec G306 -- the fixed test fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		tb.Fatal(err)
	}
	return binary
}

func TestTaskTableIsValid(t *testing.T) {
	table := taskTable()
	if err := table.Validate(); err != nil {
		t.Fatal(err)
	}
}
