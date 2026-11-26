// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package cmake

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestNinjaBuildFileSizeLimit(t *testing.T) {
	requireCMake(t)
	dir := t.TempDir()
	writePermissionFile(t, filepath.Join(dir, cmakeListsName), "project(cache_fixture NONE)\n")
	writeInternalBuildTree(t, dir, ninjaGenerator)
	r := New("")
	task := permissionTask(t, r, dir, "cmake:target:build%2FDebug:app")
	buildPath := filepath.Join(dir, "build", "Debug", ninjaBuildFileName)
	if err := os.Truncate(buildPath, maxNinjaBuildFileSize+4096); err != nil {
		t.Fatal(err)
	}
	limitText := strconv.Itoa(maxNinjaBuildFileSize) + "-byte limit"
	t.Run("discovery", func(t *testing.T) {
		tasks, err := r.ListTasks(t.Context(), dir)
		warning, failure := runner.SplitIssues(err)
		if warning == nil || failure != nil ||
			!strings.Contains(warning.Error(), limitText) ||
			!strings.Contains(warning.Error(), strconv.Quote(buildPath)) ||
			!strings.Contains(warning.Error(), strconv.Itoa(maxNinjaBuildFileSize+4096)) {
			t.Fatalf("oversize discovery warning=%v, failure=%v", warning, failure)
		}
		for _, task := range tasks {
			if strings.HasPrefix(task.ID, "cmake:target:") {
				t.Fatalf("oversize discovery returned target %q", task.ID)
			}
		}
	})
	t.Run("launch", func(t *testing.T) {
		cmd, err := r.BuildCommand(t.Context(), dir, task, nil)
		if cmd != nil || err == nil || !strings.Contains(err.Error(), limitText) {
			t.Fatalf("oversize launch cmd=%v, error=%v", cmd, err)
		}
	})
}

func TestNinjaCacheInvalidatesSameSizeAndTimeRewrite(t *testing.T) {
	requireCMake(t)
	dir := t.TempDir()
	writePermissionFile(t, filepath.Join(dir, cmakeListsName), "project(cache_fixture NONE)\n")
	writeInternalBuildTree(t, dir, ninjaGenerator)
	r := New("")
	task := permissionTask(t, r, dir, "cmake:target:build%2FDebug:app")
	buildPath := filepath.Join(dir, "build", "Debug", ninjaBuildFileName)
	info, err := os.Stat(buildPath)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(buildPath)
	if err != nil {
		t.Fatal(err)
	}
	writePermissionFile(t, buildPath, strings.Replace(string(contents), "app:", "new:", 1))
	if timeErr := os.Chtimes(buildPath, info.ModTime(), info.ModTime()); timeErr != nil {
		t.Fatal(timeErr)
	}
	updated, err := os.Stat(buildPath)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Size() != info.Size() || !updated.ModTime().Equal(info.ModTime()) {
		t.Fatal("rewrite did not preserve size and modification time")
	}
	cmd, err := r.BuildCommand(t.Context(), dir, task, nil)
	if cmd != nil || err == nil || !strings.Contains(err.Error(), "no longer discoverable") {
		t.Fatalf("removed target launch cmd=%v, error=%v", cmd, err)
	}
}

func TestNinjaCacheReusesParsedTargetsAtLaunch(t *testing.T) {
	requireCMake(t)
	dir := t.TempDir()
	writePermissionFile(t, filepath.Join(dir, cmakeListsName), "project(cache_fixture NONE)\n")
	writeInternalBuildTree(t, dir, ninjaGenerator)
	r := New("")
	task := permissionTask(t, r, dir, "cmake:target:build%2FDebug:app")
	cache := r.caches.Entry(filepath.Join(dir, "build", "Debug"))
	if err := cache.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := cache.Value
	cache.Unlock()
	if len(before) == 0 {
		t.Fatal("discovery did not cache targets")
	}
	if _, err := r.BuildCommand(t.Context(), dir, task, nil); err != nil {
		t.Fatal(err)
	}
	if err := cache.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer cache.Unlock()
	if !cache.Valid || len(cache.Value) == 0 || &cache.Value[0] != &before[0] {
		t.Fatal("unchanged build.ninja was reparsed at launch")
	}
}

func TestNinjaCacheKeepsEntryAfterCancelledParse(t *testing.T) {
	dir := t.TempDir()
	writeInternalBuildTree(t, dir, ninjaGenerator)
	buildDir := filepath.Join(dir, "build", "Debug")
	r := New("")
	if _, err := r.listBuildDirTargets(t.Context(), buildDir, ninjaGenerator); err != nil {
		t.Fatal(err)
	}
	cache := r.caches.Entry(buildDir)
	if err := cache.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	valid := cache.Valid
	fingerprint := cache.Fingerprint
	value := slices.Clone(cache.Value)
	cache.Unlock()
	if !valid || len(value) == 0 {
		t.Fatal("discovery did not cache targets")
	}
	writePermissionFile(t, filepath.Join(buildDir, ninjaBuildFileName), "build next: phony\n")
	// Admit the cache wait, then cancel when the parser checks the context.
	ctx := &cancelOnErrCheckContext{Context: t.Context(), cancelAt: 2}
	_, err := r.listBuildDirTargets(ctx, buildDir, ninjaGenerator)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "read lines:") {
		t.Fatalf("parse cancellation error=%v", err)
	}
	if lockErr := cache.Lock(t.Context()); lockErr != nil {
		t.Fatal(lockErr)
	}
	unchanged := cache.Valid && cache.Fingerprint == fingerprint && slices.Equal(cache.Value, value)
	cache.Unlock()
	if !unchanged {
		t.Fatal("cancelled parse changed the cached entry")
	}
	targets, err := r.listBuildDirTargets(t.Context(), buildDir, ninjaGenerator)
	if err != nil || !slices.Equal(targets, []string{"next"}) {
		t.Fatalf("live retry targets=%v, error=%v", targets, err)
	}
}

func TestNinjaCacheCancelledAdmission(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "cached"
		if held {
			name = "held"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeInternalBuildTree(t, dir, ninjaGenerator)
			buildDir := filepath.Join(dir, "build", "Debug")
			buildPath := filepath.Join(buildDir, ninjaBuildFileName)
			r := New("")
			if _, err := r.listBuildDirTargets(t.Context(), buildDir, ninjaGenerator); err != nil {
				t.Fatal(err)
			}
			cache := r.caches.Entry(buildDir)
			if held {
				if err := cache.Lock(t.Context()); err != nil {
					t.Fatal(err)
				}
				defer cache.Unlock()
			}
			// #nosec G304 -- buildPath is a fixed file in the test's temporary tree.
			file, err := os.Open(buildPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := file.Close(); closeErr != nil {
					t.Error(closeErr)
				}
			})
			cause := errors.New("Ninja discovery step cancelled")
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(cause)
			done := make(chan error, 1)
			go func() {
				_, cacheErr := cachedBuildTargets(ctx, buildPath, file, cache)
				done <- cacheErr
			}()
			select {
			case waitErr := <-done:
				if !errors.Is(waitErr, cause) ||
					!strings.Contains(waitErr.Error(), "wait for Ninja target discovery") ||
					!strings.Contains(waitErr.Error(), strconv.Quote(buildDir)) {
					t.Fatalf("Ninja cache admission = %v, want wait naming directory and cause", waitErr)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("cancelled Ninja discovery waited for held cache entry")
			}
			offset, err := file.Seek(0, io.SeekCurrent)
			if err != nil || offset != 0 {
				t.Fatalf("cancelled Ninja discovery read build file: offset=%d, error=%v", offset, err)
			}
		})
	}
}
