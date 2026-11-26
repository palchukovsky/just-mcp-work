// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner_test

import (
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

// BenchmarkTaskTableAuthorize measures the per-call policy check against the
// package's fixture table: the first row, the last row, and an unknown row that
// scans every row and builds the refusal.
func BenchmarkTaskTableAuthorize(b *testing.B) {
	table := fixtureTaskTable()
	cases := []struct {
		name  string
		task  runner.Task
		rowID string
		mode  runner.Mode
		args  []string
		// wantErr is checked in the loop so the compiler cannot drop the call.
		wantErr bool
	}{
		{
			name:  "first_row_granted",
			task:  runner.Task{ID: "fixture:fixed"},
			rowID: "fixed",
			mode:  runner.ModeSafe,
		},
		{
			name:  "last_row_granted",
			task:  runner.Task{ID: "fixture:any"},
			rowID: "any",
			mode:  runner.ModeAll,
			args:  []string{"--flag", "value"},
		},
		{
			name:  "unknown_row_rejected",
			task:  runner.Task{ID: "fixture:missing"},
			rowID: "missing",
			mode:  runner.ModeAll,

			wantErr: true,
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := table.Authorize(
					tc.task,
					tc.rowID,
					tc.mode,
					tc.args,
				); (err != nil) != tc.wantErr {
					b.Fatalf("Authorize error = %v, want error %t", err, tc.wantErr)
				}
			}
		})
	}
}
