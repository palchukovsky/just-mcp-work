// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package cmake

import (
	"context"
	"fmt"
	"strings"
	"testing"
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
