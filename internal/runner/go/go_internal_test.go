// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package gorunner

import (
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestCatalogRejectsInvalidGoCommandTables(t *testing.T) {
	valid := taskSpec{
		ID:          "build",
		Name:        "build",
		Description: "Build packages.",
		Command:     []string{"build", "./..."},
		Access: map[runner.Mode]runner.ArgumentPolicy{
			runner.ModeSafe: runner.ArgumentsRejected,
			runner.ModeAll:  runner.ArgumentsRejected,
		},
	}
	tests := []struct {
		name  string
		specs []taskSpec
	}{
		{name: "empty"},
		{name: "duplicate", specs: []taskSpec{valid, valid}},
		{
			name: "packages without a place in argv",
			specs: []taskSpec{{
				ID:          "build",
				Name:        "build",
				Description: "Build.",
				Command:     []string{"build"},
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsDeclared,
					runner.ModeAll:  runner.ArgumentsDeclared,
				},
			}},
		},
		{
			name: "packages in one mode only",
			specs: []taskSpec{{
				ID:          "test",
				Name:        "test",
				Description: "Test.",
				Command:     []string{"test", allPackages},
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsDeclared,
				},
			}},
		},
		{
			name: "arbitrary mixed with safe",
			specs: []taskSpec{{
				ID:          "any",
				Name:        "any",
				Description: "Any.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
			}},
		},
		{
			name: "fixed without argv",
			specs: []taskSpec{{
				ID:          "build",
				Name:        "build",
				Description: "Build.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeAll: runner.ArgumentsRejected,
				},
			}},
		},
		{
			name: "arbitrary with fixed argv",
			specs: []taskSpec{{
				ID:          "any",
				Name:        "any",
				Description: "Any.",
				Command:     []string{"test"},
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeAll: runner.ArgumentsForwarded,
				},
			}},
		},
		{
			name: "safe without all",
			specs: []taskSpec{{
				ID:          "build",
				Name:        "build",
				Description: "Build.",
				Command:     []string{"build"},
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsRejected,
				},
			}},
		},
		{
			name: "arbitrary in safe",
			specs: []taskSpec{{
				ID:          "any",
				Name:        "any",
				Description: "Any.",
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.ModeSafe: runner.ArgumentsForwarded,
					runner.ModeAll:  runner.ArgumentsForwarded,
				},
			}},
		},
		{
			name: "invalid mode",
			specs: []taskSpec{{
				ID:          "build",
				Name:        "build",
				Description: "Build.",
				Command:     []string{"build"},
				Access: map[runner.Mode]runner.ArgumentPolicy{
					runner.Mode("invalid"): runner.ArgumentsRejected,
				},
			}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			catalog, err := runner.NewCatalog(registration("", test.specs))
			if err != nil {
				t.Fatalf("NewCatalog structural validation: %v", err)
			}
			if _, err := catalog.Resolve(nil); err == nil {
				t.Fatal("Resolve accepted an invalid Go command table")
			}
		})
	}
}
