// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/runner-locks.yml. Parsed, never compiled.
package fixture

import "sync"

type runnerState struct {
	// ruleid: runner-context-free-lock
	mutex sync.Mutex
	// ruleid: runner-context-free-lock
	readMutex sync.RWMutex
	// ruleid: runner-context-free-lock
	pointer *sync.Mutex
}

type embeddedLock struct {
	// ruleid: runner-context-free-lock
	sync.Mutex
}

// ruleid: runner-context-free-lock
type lockAlias = sync.RWMutex

// ruleid: runner-context-free-lock
var mutex sync.Mutex

// ruleid: runner-context-free-lock
var readMutex sync.RWMutex

// ruleid: runner-context-free-lock
var pointer *sync.Mutex

// ruleid: runner-context-free-lock
var initialized sync.Mutex = sync.Mutex{}

func locks() {
	// ruleid: runner-context-free-lock
	mutex := sync.Mutex{}
	// ruleid: runner-context-free-lock
	readMutex := &sync.RWMutex{}
	// ruleid: runner-context-free-lock
	allocated := new(sync.Mutex)
}

type DirCache[V any] struct {
	entries map[string]*DirCacheEntry[V]
	// ok: runner-context-free-lock
	mutex sync.Mutex
}

type DirCache[V any] struct {
	entries map[string]*DirCacheEntry[V]
	// ok: runner-context-free-lock
	mutex sync.Mutex
	// ruleid: runner-context-free-lock
	extra sync.RWMutex
}

type DirCache[V any] struct {
	// ruleid: runner-context-free-lock
	mutex sync.RWMutex
}

type contextAwareState struct {
	// ok: runner-context-free-lock
	admission chan struct{}
}
