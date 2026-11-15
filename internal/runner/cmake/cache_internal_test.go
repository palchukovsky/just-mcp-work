// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package cmake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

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
	cache.Mutex.Lock()
	before := cache.Value
	cache.Mutex.Unlock()
	if len(before) == 0 {
		t.Fatal("discovery did not cache targets")
	}
	if _, err := r.BuildCommand(t.Context(), dir, task, nil); err != nil {
		t.Fatal(err)
	}
	cache.Mutex.Lock()
	defer cache.Mutex.Unlock()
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
	cache.Mutex.Lock()
	valid := cache.Valid
	fingerprint := cache.Fingerprint
	value := slices.Clone(cache.Value)
	cache.Mutex.Unlock()
	if !valid || len(value) == 0 {
		t.Fatal("discovery did not cache targets")
	}
	writePermissionFile(t, filepath.Join(buildDir, ninjaBuildFileName), "build next: phony\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := r.listBuildDirTargets(ctx, buildDir, ninjaGenerator)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "read lines:") {
		t.Fatalf("parse cancellation error=%v", err)
	}
	cache.Mutex.Lock()
	unchanged := cache.Valid && cache.Fingerprint == fingerprint && slices.Equal(cache.Value, value)
	cache.Mutex.Unlock()
	if !unchanged {
		t.Fatal("cancelled parse changed the cached entry")
	}
	targets, err := r.listBuildDirTargets(t.Context(), buildDir, ninjaGenerator)
	if err != nil || !slices.Equal(targets, []string{"next"}) {
		t.Fatalf("live retry targets=%v, error=%v", targets, err)
	}
}
