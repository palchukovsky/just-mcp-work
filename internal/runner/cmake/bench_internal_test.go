// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package cmake

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

// benchNinjaManifest renders a build.ninja body of edges build edges in the
// shape CMake generates: per target one compile edge and one link edge, each
// followed by indented variable lines, and a final phony all edge that lists
// every target across continuation lines.
func benchNinjaManifest(edges int) string {
	targets := edges / 2
	var manifest strings.Builder
	manifest.WriteString("ninja_required_version = 1.8\n\n")
	for i := range targets {
		fmt.Fprintf(&manifest,
			"build CMakeFiles/t%[1]d.dir/src/t%[1]d.cpp.o: CXX_COMPILER__t%[1]d_ ../src/t%[1]d.cpp"+
				" || cmake_object_order_depends_target_t%[1]d\n"+
				"  DEFINES = -DNDEBUG\n"+
				"  DEP_FILE = CMakeFiles/t%[1]d.dir/src/t%[1]d.cpp.o.d\n"+
				"  FLAGS = -O2 -std=c++20\n"+
				"  INCLUDES = -I../include\n"+
				"  OBJECT_DIR = CMakeFiles/t%[1]d.dir\n\n"+
				"build t%[1]d: CXX_EXECUTABLE_LINKER__t%[1]d_ CMakeFiles/t%[1]d.dir/src/t%[1]d.cpp.o\n"+
				"  FLAGS = -O2\n"+
				"  LINK_LIBRARIES = -lm\n"+
				"  OBJECT_DIR = CMakeFiles/t%[1]d.dir\n\n",
			i,
		)
	}
	manifest.WriteString("build all: phony")
	for i := range targets {
		fmt.Fprintf(&manifest, " $\n    t%d", i)
	}
	manifest.WriteString("\n")
	return manifest.String()
}

// BenchmarkParseBuildTargets measures the build.ninja scan that target-task
// rediscovery runs on every launch, at two project sizes.
func BenchmarkParseBuildTargets(b *testing.B) {
	for _, edges := range []int{1_000, 20_000} {
		b.Run(fmt.Sprintf("edges_%d", edges), func(b *testing.B) {
			manifest := benchNinjaManifest(edges)
			ctx := context.Background()
			b.SetBytes(int64(len(manifest)))
			b.ReportAllocs()
			for b.Loop() {
				targets, err := parseBuildTargets(ctx, strings.NewReader(manifest))
				if err != nil {
					b.Fatal(err)
				}
				if len(targets) == 0 {
					b.Fatal("parseBuildTargets found no targets")
				}
			}
		})
	}
}

// BenchmarkBuildCommandTarget measures launch-time rediscovery of a configured Ninja target.
func BenchmarkBuildCommandTarget(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("fake cmake executable requires a POSIX shell")
	}
	for _, edges := range []int{1_000, 20_000} {
		b.Run(fmt.Sprintf("edges_%d", edges), func(b *testing.B) {
			dir := b.TempDir()
			buildDir := filepath.Join(dir, "build", "Debug")
			if err := os.MkdirAll(buildDir, 0o750); err != nil {
				b.Fatal(err)
			}
			cache := cacheSourceEntry + dir + "\n" + cacheGeneratorEntry + ninjaGenerator + "\n"
			for name, contents := range map[string]string{
				cmakeCacheName:     cache,
				ninjaBuildFileName: benchNinjaManifest(edges),
			} {
				if err := os.WriteFile(filepath.Join(buildDir, name), []byte(contents), 0o600); err != nil {
					b.Fatal(err)
				}
			}
			binary := filepath.Join(dir, "cmake")
			// #nosec G306 -- the fixed benchmark fixture must be executable.
			if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				b.Fatal(err)
			}
			candidate := New(binary)
			ctx := context.Background()
			listed, err := candidate.ListTasks(ctx, dir)
			if err != nil {
				b.Fatal(err)
			}
			const taskID = "cmake:target:build%2FDebug:t0"
			index := slices.IndexFunc(listed, func(task runner.Task) bool { return task.ID == taskID })
			if index < 0 {
				b.Fatalf("listed tasks have no %s: %d tasks", taskID, len(listed))
			}
			task := listed[index]

			b.ReportAllocs()
			for b.Loop() {
				cmd, err := candidate.BuildCommand(ctx, dir, task, nil)
				if err != nil {
					b.Fatal(err)
				}
				if cmd == nil {
					b.Fatal("BuildCommand returned no command")
				}
			}
		})
	}
}
