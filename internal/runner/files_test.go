// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestFileProbeReleasesAdmissionAfterLatePanic(t *testing.T) {
	probe := runner.NewFileProbe[bool]()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := probe.Do(ctx, func() (bool, error) {
			close(entered)
			<-release
			panic("test probe")
		})
		done <- err
	}()
	<-entered
	cancel()
	err := <-done
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled probe returned %v", err)
	}
	value, err := probe.Do(t.Context(), func() (bool, error) { return true, nil })
	if err != nil || !value {
		t.Fatalf("next probe returned %t, %v", value, err)
	}
}

func TestFindRegularFileReturnsFirstMatch(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"second", "third"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path, err := runner.FindRegularFile(dir, "first", "second", "third")
	if err != nil {
		t.Fatalf("FindRegularFile: %v", err)
	}
	if want := filepath.Join(dir, "second"); path != want {
		t.Fatalf("FindRegularFile = %q, want %q", path, want)
	}
}

func TestFindRegularFileSkipsNonRegularCandidates(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "first"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "target"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(dir, "second")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path, err := runner.FindRegularFile(dir, "first", "second", "target")
	if err != nil {
		t.Fatalf("FindRegularFile: %v", err)
	}
	if want := filepath.Join(dir, "target"); path != want {
		t.Fatalf("FindRegularFile = %q, want %q", path, want)
	}
}

func TestFindRegularFileReportsMissingFile(t *testing.T) {
	_, err := runner.FindRegularFile(t.TempDir(), "absent")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("FindRegularFile error = %v, want os.ErrNotExist", err)
	}
}
