// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"os"
	"sync"
)

// maxCachedProjects bounds the discovery cache of a long-lived server whose
// workspace outlives many project directories.
const maxCachedProjects = 512

// DirCache is a bounded per-directory discovery cache. Its zero value is ready to use.
type DirCache[V any] struct {
	entries map[string]*DirCacheEntry[V]
	// Guards only entries; never held across a runner subprocess or another caller's computation.
	// nosemgrep: runner-context-free-lock
	mutex sync.Mutex
}

// DirCacheEntry holds a cached result and its input fingerprint. Callers use Lock/Unlock
// while checking or updating the entry and computing its value, so concurrent scans
// of one directory share one computation. Each caller decides which results to cache.
type DirCacheEntry[V any] struct {
	Err         error
	Value       V
	admission   chan struct{}
	Fingerprint string
	Valid       bool
}

// Lock waits for exclusive access or ctx cancellation, returning context.Cause(ctx).
// It checks cancellation after acquiring and releases access before returning an error,
// so even an already-cancelled context cannot acquire a free entry successfully.
//
//nolint:wrapcheck // Preserve the exact cancellation cause required by Lock's contract.
func (e *DirCacheEntry[V]) Lock(ctx context.Context) error {
	select {
	case e.admission <- struct{}{}:
	case <-ctx.Done():
		return context.Cause(ctx)
	}
	if err := context.Cause(ctx); err != nil {
		e.Unlock()
		return err
	}
	return nil
}

// Unlock releases exclusive access acquired by Lock.
func (e *DirCacheEntry[V]) Unlock() {
	<-e.admission
}

// Entry returns the directory's entry, creating it if necessary.
func (c *DirCache[V]) Entry(dir string) *DirCacheEntry[V] {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]*DirCacheEntry[V])
	}
	if entry, found := c.entries[dir]; found {
		return entry
	}
	c.evictLocked()
	entry := &DirCacheEntry[V]{admission: make(chan struct{}, 1)}
	c.entries[dir] = entry
	return entry
}

// evictLocked bounds the cache. Entries of directories that disappeared go
// first; a cache that is still full afterwards is dropped as a whole, which
// costs one listing per directory and never leaks.
func (c *DirCache[V]) evictLocked() {
	if len(c.entries) < maxCachedProjects {
		return
	}
	for dir := range c.entries {
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			delete(c.entries, dir)
		}
	}
	if len(c.entries) >= maxCachedProjects {
		clear(c.entries)
	}
}
