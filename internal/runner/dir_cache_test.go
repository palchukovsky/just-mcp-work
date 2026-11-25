// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"errors"
	"os"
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

func TestDirCacheEntryDoesNotHoldMapMutexDuringScan(t *testing.T) {
	cache, root, info := fullDirCache(t)
	cachedDir := filepath.Join(root, "0")
	cached := cache.Entry(cachedDir)
	startDirCacheScan(
		t,
		cache,
		filepath.Join(root, "new"),
		func(string) (os.FileInfo, error) {
			return info, nil
		},
	)
	if !cache.mutex.TryLock() {
		t.Fatal("cache map mutex is held during the Lstat scan")
	}
	cache.mutex.Unlock()
	if got := cache.Entry(cachedDir); got != cached {
		t.Fatal("cache hit during the Lstat scan returned a different entry")
	}
}

func TestDirCacheEntryReturnsKeyCreatedDuringScan(t *testing.T) {
	cache, root, _ := fullDirCache(t)
	newDir := filepath.Join(root, "new")
	resume, result := startDirCacheScan(
		t,
		cache,
		newDir,
		func(string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		},
	)
	cache.mutex.Lock()
	delete(cache.entries, filepath.Join(root, "0"))
	cache.mutex.Unlock()
	created := cache.Entry(newDir)
	resume()
	if got := <-result; got != created {
		t.Fatal("scan returned a different entry for the concurrently created key")
	}
	if got := len(cache.entries); got != maxCachedProjects {
		t.Fatalf("cached projects = %d, want unchanged size %d", got, maxCachedProjects)
	}
}

func TestDirCacheEntryPreservesRecreatedStaleEntry(t *testing.T) {
	cache, root, info := fullDirCache(t)
	staleDir := filepath.Join(root, "0")
	original := cache.Entry(staleDir)
	resume, result := startDirCacheScan(
		t,
		cache,
		filepath.Join(root, "new"),
		func(dir string) (os.FileInfo, error) {
			if dir == staleDir {
				return nil, os.ErrNotExist
			}
			return info, nil
		},
	)
	cache.entry(filepath.Join(root, "other"), func(string) (os.FileInfo, error) {
		return info, nil
	})
	recreated := cache.Entry(staleDir)
	if recreated == original {
		t.Fatal("concurrent whole-map clear did not replace the stale entry")
	}
	resume()
	<-result
	if got := cache.entries[staleDir]; got != recreated {
		t.Fatal("scan deleted the recreated stale entry")
	}
	if got := len(cache.entries); got != 3 {
		t.Fatalf("cached projects = %d, want 3", got)
	}
}

func TestDirCacheEntryConcurrentFillsStayBounded(t *testing.T) {
	cache, root, info := fullDirCache(t)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for worker := range 8 {
		workers.Go(func() {
			<-start
			for index := range maxCachedProjects / 4 {
				dir := filepath.Join(root, strconv.Itoa(worker), strconv.Itoa(index))
				cache.entry(dir, func(string) (os.FileInfo, error) {
					return info, nil
				})
			}
		})
	}
	close(start)
	workers.Wait()
	if got := len(cache.entries); got > maxCachedProjects {
		t.Fatalf("cached projects = %d, want at most %d", got, maxCachedProjects)
	}
}

func TestDirCacheEntryConcurrentScansShareStaleEntry(t *testing.T) {
	cache, root, info := fullDirCache(t)
	staleDir := filepath.Join(root, "0")
	lstat := func(dir string) (os.FileInfo, error) {
		if dir == staleDir {
			return nil, os.ErrNotExist
		}
		return info, nil
	}
	firstDir := filepath.Join(root, "first")
	secondDir := filepath.Join(root, "second")
	resumeFirst, firstResult := startDirCacheScan(t, cache, firstDir, lstat)
	resumeSecond, secondResult := startDirCacheScan(t, cache, secondDir, lstat)

	resumeFirst()
	firstEntry := <-firstResult
	if got := len(cache.entries); got > maxCachedProjects {
		t.Fatalf("cached projects after first scan = %d, want at most %d", got, maxCachedProjects)
	}
	if cache.entries[firstDir] != firstEntry {
		t.Fatal("first scan returned an entry not stored for its key")
	}

	resumeSecond()
	secondEntry := <-secondResult
	if got := len(cache.entries); got > maxCachedProjects {
		t.Fatalf("cached projects after second scan = %d, want at most %d", got, maxCachedProjects)
	}
	if cache.entries[secondDir] != secondEntry {
		t.Fatal("second scan returned an entry not stored for its key")
	}
}

func fullDirCache(t *testing.T) (*DirCache[string], string, os.FileInfo) {
	t.Helper()
	var cache DirCache[string]
	root := t.TempDir()
	info, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	for index := range maxCachedProjects {
		cache.Entry(filepath.Join(root, strconv.Itoa(index)))
	}
	return &cache, root, info
}

func startDirCacheScan(
	t *testing.T,
	cache *DirCache[string],
	dir string,
	lstat func(string) (os.FileInfo, error),
) (func(), <-chan *DirCacheEntry[string]) {
	t.Helper()
	entered := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan struct{})
	result := make(chan *DirCacheEntry[string], 1)
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(func() {
		release()
		<-done
	})
	var first sync.Once
	go func() {
		defer close(done)
		result <- cache.entry(dir, func(cachedDir string) (os.FileInfo, error) {
			first.Do(func() {
				close(entered)
				<-resume
			})
			return lstat(cachedDir)
		})
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatal("scan did not call lstat")
	}
	return release, result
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
