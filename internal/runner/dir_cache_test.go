// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// TestProjectCacheStaysBounded keeps a long-lived server from growing one cache
// entry per project directory it ever saw.
func TestProjectCacheStaysBounded(t *testing.T) {
	var cache DirCache[string]
	root := t.TempDir()
	for index := range maxCachedProjects + 1 {
		cache.Entry(filepath.Join(root, "absent", strconv.Itoa(index)))
	}
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	if len(cache.entries) > maxCachedProjects {
		t.Fatalf("cached projects = %d, want at most %d", len(cache.entries), maxCachedProjects)
	}
}

func TestDirCacheLockCancelledWaiter(t *testing.T) {
	var cache DirCache[string]
	entry := cache.Entry(t.TempDir())
	if err := entry.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer entry.Unlock()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	cause := errors.New("discovery abandoned")
	done := make(chan error, 1)
	go func() { done <- entry.Lock(ctx) }()
	cancel(cause)
	select {
	case err := <-done:
		if !errors.Is(err, cause) {
			t.Fatalf("cache wait = %v, want cancellation cause %v", err, cause)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("cancelled cache waiter did not return while entry was held")
	}
}

func TestDirCacheLockDeadlineCause(t *testing.T) {
	var cache DirCache[string]
	entry := cache.Entry(t.TempDir())
	if err := entry.Lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer entry.Unlock()
	cause := errors.New("discovery exceeded its deadline")
	ctx, cancel := context.WithTimeoutCause(t.Context(), 10*time.Millisecond, cause)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- entry.Lock(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, cause) {
			t.Fatalf("cache wait = %v, want deadline cause %v", err, cause)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expired cache waiter did not return while entry was held")
	}
}

func TestDirCacheLockAlreadyCancelled(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var cache DirCache[string]
		entry := cache.Entry(root)
		cause := errors.New("step already cancelled")
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(cause)
		// Exercise both ready select cases: cancellation must also win after admission.
		for range 128 {
			if err := entry.Lock(ctx); !errors.Is(err, cause) {
				if err == nil {
					entry.Unlock()
				}
				t.Fatalf("cancelled free-entry lock = %v, want %v", err, cause)
			}
			live, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
			err := entry.Lock(live)
			stop()
			if err != nil {
				t.Fatalf("cancelled lock left entry occupied: %v", err)
			}
			entry.Unlock()
		}
	})
}

func TestDirCacheLockSerializesComputation(t *testing.T) {
	var cache DirCache[int]
	entry := cache.Entry(t.TempDir())
	var workers sync.WaitGroup
	for range 32 {
		workers.Go(func() {
			if err := entry.Lock(t.Context()); err != nil {
				t.Error(err)
				return
			}
			defer entry.Unlock()
			if !entry.Valid {
				runtime.Gosched()
				entry.Value++
				entry.Valid = true
			}
		})
	}
	workers.Wait()
	if entry.Value != 1 {
		t.Fatalf("cache computations = %d, want 1", entry.Value)
	}
}
