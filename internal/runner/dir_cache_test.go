// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"path/filepath"
	"strconv"
	"testing"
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
