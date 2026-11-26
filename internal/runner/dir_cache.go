// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"maps"
	"os"
	"sync"
)

// maxCachedProjects bounds the discovery cache of a long-lived server whose
// workspace outlives many project directories.
const maxCachedProjects = 512

// DirCache is a bounded per-directory discovery cache. Its zero value is ready to use.
type DirCache[V any] struct {
	entries map[string]*DirCacheEntry[V]
	// Guards only entries; never held across a filesystem call, a runner subprocess,
	// or another caller's computation.
	// nosemgrep: runner-context-free-lock
	mutex sync.Mutex
}

// DirCacheEntry holds a cached result and its input fingerprint. Lock/Unlock serializes
// callers holding the same entry while they check, compute, or update its value.
// A caller can reuse a valid result an earlier caller stored; each caller decides
// which results to cache. After eviction, callers holding the detached entry may
// compute in parallel with callers holding a new entry for the same directory.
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
	return c.entry(dir, os.Lstat)
}

// entry evicts disappeared directories, then clears a still-full cache to stay
// within its bound. After the unlocked scan, rechecking the key finds any
// concurrently created entry. Callers holding the same entry are serialized
// by Lock/Unlock and can reuse a valid result an earlier caller stored. Targeted
// eviction matches the stale pointer so replacements survive. A whole clear drops
// replacements because the bound wins. Holders of evicted entries keep detached
// entries and may compute again in parallel with callers holding fresh entries.
func (c *DirCache[V]) entry(
	dir string,
	lstat func(string) (os.FileInfo, error),
) *DirCacheEntry[V] {
	c.mutex.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*DirCacheEntry[V])
	}
	if entry, found := c.entries[dir]; found {
		c.mutex.Unlock()
		return entry
	}
	if len(c.entries) >= maxCachedProjects {
		snapshot := maps.Clone(c.entries)
		c.mutex.Unlock()
		for cachedDir := range snapshot {
			if info, err := lstat(cachedDir); err == nil && info.IsDir() {
				delete(snapshot, cachedDir)
			}
		}
		c.mutex.Lock()
		if entry, found := c.entries[dir]; found {
			c.mutex.Unlock()
			return entry
		}
		for cachedDir, entry := range snapshot {
			if c.entries[cachedDir] == entry {
				delete(c.entries, cachedDir)
			}
		}
		if len(c.entries) >= maxCachedProjects {
			clear(c.entries)
		}
	}
	entry := &DirCacheEntry[V]{admission: make(chan struct{}, 1)}
	c.entries[dir] = entry
	c.mutex.Unlock()
	return entry
}
