// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package just

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

const (
	benchTopRecipes    = 50
	benchModuleRecipes = 20
	benchModuleName    = "sub"
)

// benchRecipeJSON renders one recipe of a just JSON dump with a documented,
// grouped recipe shape: a defaulted and a variadic parameter, a group
// attribute, and every tenth recipe private. namepath is the full path just
// emits, including the module prefix.
func benchRecipeJSON(name, namepath string, index int) string {
	return fmt.Sprintf(
		`{"attributes":[{"group":"group%d"}],"doc":"Runs recipe %d.","name":%q,"namepath":%q,`+
			`"parameters":[{"default":"value","help":null,"kind":"singular","name":"first"},`+
			`{"default":null,"help":"extra values","kind":"star","name":"rest"}],"private":%t}`,
		index%5, index, name, namepath, index%10 == 9,
	)
}

// benchDumpJSON renders a just JSON dump with benchTopRecipes recipes, two
// aliases and one module of benchModuleRecipes recipes.
func benchDumpJSON() string {
	var module strings.Builder
	module.WriteString(`{"aliases":{},"groups":[],"module_path":"` + benchModuleName + `","modules":{},"recipes":{`)
	for i := range benchModuleRecipes {
		name := fmt.Sprintf("mod%02d", i)
		if i > 0 {
			module.WriteString(",")
		}
		fmt.Fprintf(&module, "%q:%s", name, benchRecipeJSON(name, benchModuleName+"::"+name, i))
	}
	module.WriteString(`},"source":"/work/sub/mod.just"}`)

	var top strings.Builder
	top.WriteString(`{"aliases":{"b":{"target":"recipe00"},"c":{"target":"recipe01"}},"groups":[],`)
	top.WriteString(`"module_path":"","modules":{"` + benchModuleName + `":` + module.String() + `},"recipes":{`)
	for i := range benchTopRecipes {
		name := fmt.Sprintf("recipe%02d", i)
		if i > 0 {
			top.WriteString(",")
		}
		fmt.Fprintf(&top, "%q:%s", name, benchRecipeJSON(name, name, i))
	}
	top.WriteString(`},"source":"/work/justfile"}`)
	return top.String()
}

// BenchmarkTasksFromDump measures the discovery steps of every ListTasks and
// BuildCommand: decoding a just dump, turning it into tasks, and matching one
// task against the discovered set.
func BenchmarkTasksFromDump(b *testing.B) {
	raw := []byte(benchDumpJSON())
	var dump justDump
	if err := json.Unmarshal(raw, &dump); err != nil {
		b.Fatal(err)
	}
	tasks, err := tasksFromDump(dump)
	if err != nil {
		b.Fatal(err)
	}
	if want := benchTopRecipes + benchModuleRecipes; len(tasks) != want {
		b.Fatalf("tasksFromDump returned %d tasks, want %d", len(tasks), want)
	}
	// The last task is a module recipe: the worst case of the linear match.
	last := tasks[len(tasks)-1]

	b.Run("decode_dump", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			var decoded justDump
			if err := json.Unmarshal(raw, &decoded); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("tasks_from_dump", func(b *testing.B) {
		b.SetBytes(int64(len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := tasksFromDump(dump); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("match_discovered_task", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := runner.MatchDiscoveredTask(last, tasks, "just recipe", "recipe of this justfile"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkBuildCommandFakeJust measures BuildCommand's per-launch validation,
// rediscovery, and version check. It spawns a POSIX shell script twice, once
// for the fixed dump and once for the version.
func BenchmarkBuildCommandFakeJust(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("fake just executable requires a POSIX shell")
	}
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "justfile"), []byte("recipe00:\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	binary := filepath.Join(dir, "just")
	script := `#!/bin/sh
if [ "$1" = --version ]; then
    printf '%s\n' 'just 1.36.0'
    exit 0
fi
cat <<'JSON'
` + benchDumpJSON() + "\nJSON\n"
	// #nosec G306 -- the fixed benchmark fixture must be executable.
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		b.Fatal(err)
	}
	candidate := newRunner(binary, runner.ModeSafe)
	ctx := context.Background()
	listed, err := candidate.ListTasks(ctx, dir)
	if err != nil {
		b.Fatal(err)
	}
	index := slices.IndexFunc(listed, func(task runner.Task) bool { return task.ID == "just:recipe00" })
	if index < 0 {
		b.Fatalf("listed tasks have no just:recipe00: %d tasks", len(listed))
	}
	task := listed[index]

	b.ReportAllocs()
	for b.Loop() {
		if _, err := candidate.BuildCommand(ctx, dir, task, nil); err != nil {
			b.Fatal(err)
		}
	}
}
