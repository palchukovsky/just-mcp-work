// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestSplitIssues(t *testing.T) {
	cause := errors.New("runner call exceeded its deadline")
	failure := errors.New("runner failed")
	wrapped := fmt.Errorf("%w: %w", cause, failure)
	warning, got := runner.SplitIssues(wrapped)
	//nolint:errorlint // Identity proves multi-wrap formatting is preserved unchanged.
	if warning != nil || got != wrapped || strings.Contains(got.Error(), "\n") {
		t.Fatalf("multi-wrap split = (%v, %v), want unchanged one-line failure", warning, got)
	}
	warn := runner.MarkWarning(errors.New("runner warning"))
	warning, got = runner.SplitIssues(errors.Join(warn, wrapped))
	if !errors.Is(warning, warn) || errors.Is(warning, failure) ||
		!errors.Is(got, cause) || !errors.Is(got, failure) || errors.Is(got, warn) {
		t.Fatalf("mixed join split = (%v, %v), want separate warning and failure", warning, got)
	}
}

func TestMatchDiscoveredTask(t *testing.T) {
	backends := []struct {
		name                 string
		discoveredNounPhrase string
		absentNounPhrase     string
		mismatch             string
		absent               string
	}{
		{
			name:                 "just",
			discoveredNounPhrase: "just recipe",
			absentNounPhrase:     "recipe of this justfile",
			mismatch:             `task "just:build" does not match its discovered just recipe`,
			absent:               `task "just:build" is not a recipe of this justfile`,
		},
		{
			name:                 "make",
			discoveredNounPhrase: "Make target",
			absentNounPhrase:     "target of this Makefile",
			mismatch:             `task "make:build" does not match its discovered Make target`,
			absent:               `task "make:build" is not a target of this Makefile`,
		},
	}
	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			task := runner.Task{
				ID:          backend.name + ":build",
				Runner:      backend.name,
				Name:        "build",
				Description: "Build the project",
				Params:      []runner.Param{{Name: "profile", Kind: runner.ParamSingular}},
				Meta:        map[string]any{"profile": "release"},
			}
			changedDescription := task
			changedDescription.Description = "Changed description"
			changedMeta := task
			changedMeta.Meta = map[string]any{"profile": "debug"}
			other := runner.Task{ID: backend.name + ":other"}
			tests := []struct {
				name  string
				want  string
				tasks []runner.Task
			}{
				{
					name:  "identical task found",
					tasks: []runner.Task{other, task},
				},
				{
					name:  "description mismatch",
					tasks: []runner.Task{changedDescription},
					want:  backend.mismatch,
				},
				{
					name:  "metadata mismatch",
					tasks: []runner.Task{changedMeta},
					want:  backend.mismatch,
				},
				{
					name:  "ID absent",
					tasks: []runner.Task{other},
					want:  backend.absent,
				},
				{
					name:  "empty discovery",
					tasks: []runner.Task{},
					want:  backend.absent,
				},
				{
					name: "nil discovery",
					want: backend.absent,
				},
			}
			for _, test := range tests {
				t.Run(test.name, func(t *testing.T) {
					err := runner.MatchDiscoveredTask(
						task,
						test.tasks,
						backend.discoveredNounPhrase,
						backend.absentNounPhrase,
					)
					if test.want == "" {
						if err != nil {
							t.Fatalf("MatchDiscoveredTask() = %v, want nil", err)
						}
						return
					}
					if err == nil || err.Error() != test.want {
						t.Fatalf("MatchDiscoveredTask() = %v, want %q", err, test.want)
					}
				})
			}
		})
	}
}
