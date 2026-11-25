// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/runner-locks.yml. Parsed, never compiled.
package fixture

import "sync"

const n = 4

// ruleid: runner-context-free-lock
var dividedArray [n / 2]sync.Mutex

// ruleid: runner-context-free-lock
var commentedArray [n /* width */ / 2]sync.Mutex

var blockCommentTag struct { /* closed */
	// Tags naming a banned token fail loudly, even after a closed block comment.
	// ruleid: runner-context-free-lock
	label string `note:"*/sync.Mutex"`
}

// ruleid: runner-context-free-lock
var afterBlockComment /* closed */ sync.Mutex

// ruleid: runner-context-free-lock
var inCommentedType map[ /* key */ string]*sync.RWMutex

// ruleid: runner-context-free-lock
var nestedCompound map[string]*struct{ inner []struct{ mu sync.RWMutex } }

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
	// Guards only entries; never held across a runner subprocess or another caller's computation.
	// ok: runner-context-free-lock
	mutex sync.Mutex // nosemgrep: runner-context-free-lock
	// ruleid: runner-context-free-lock
	extra sync.RWMutex
}

type contextAwareState struct {
	// ok: runner-context-free-lock
	admission chan struct{}
}

type precedingLineSuppression struct {
	// ok: runner-context-free-lock
	// nosemgrep: runner-context-free-lock
	mutex sync.Mutex
	// ruleid: runner-context-free-lock
	extra sync.RWMutex
}

var anonymousEmbedded struct {
	// ruleid: runner-context-free-lock
	sync.Mutex
}

var anonymousEmbeddedRW struct {
	// ruleid: runner-context-free-lock
	sync.RWMutex
}

var anonymousEmbeddedPointer struct {
	// ruleid: runner-context-free-lock
	*sync.Mutex
}

var anonymousEmbeddedRWPointer struct {
	// ruleid: runner-context-free-lock
	*sync.RWMutex
}

var anonymousNamed struct {
	// ruleid: runner-context-free-lock
	mu sync.Mutex
	// ruleid: runner-context-free-lock
	rw sync.RWMutex
	// ruleid: runner-context-free-lock
	ptr *sync.Mutex
	// ruleid: runner-context-free-lock
	rwPtr *sync.RWMutex
}

func anonymousComposite() {
	s := struct {
		// ruleid: runner-context-free-lock
		mu sync.Mutex
	}{}
	p := &struct {
		// ruleid: runner-context-free-lock
		*sync.RWMutex
	}{}
}

type nestedAnonymous struct {
	state struct {
		// ruleid: runner-context-free-lock
		mu *sync.Mutex
	}
}

var nestedComposite = []struct {
	// ruleid: runner-context-free-lock
	rw sync.RWMutex
}{{}}

// ruleid: runner-context-free-lock
var deeplyNested struct{ inner struct{ mu sync.Mutex } }

type deepState struct {
	// ruleid: runner-context-free-lock
	state struct{ inner struct{ mu sync.Mutex } }
}

type compoundFields struct {
	// ruleid: runner-context-free-lock
	locks map[string]*struct{ sync.Mutex }
	// ruleid: runner-context-free-lock
	items []struct{ mu sync.Mutex }
	// ruleid: runner-context-free-lock
	pointers map[string]*sync.Mutex
	// ruleid: runner-context-free-lock
	values []sync.Mutex
	// ruleid: runner-context-free-lock
	waiting chan *sync.Mutex
}

// ruleid: runner-context-free-lock
var sliceOfLocks []struct{ mu sync.Mutex }

// ruleid: runner-context-free-lock
var mapOfLocks map[string]*sync.Mutex

func compoundLiterals() {
	// ruleid: runner-context-free-lock
	pointers := []*struct{ sync.Mutex }{{}}
	// ruleid: runner-context-free-lock
	values := map[string]struct{ sync.Mutex }{}
	// ruleid: runner-context-free-lock
	array := [2]struct{ mu sync.Mutex }{}
	// ruleid: runner-context-free-lock
	slice := make([]struct{ sync.Mutex }, 2)
	// ruleid: runner-context-free-lock
	locks := make(map[string]*sync.Mutex)
	// ruleid: runner-context-free-lock
	channel := make(chan *sync.RWMutex, 1)
}

// ruleid: runner-context-free-lock
func lockParameter(locks map[string]*sync.Mutex) {}

// ruleid: runner-context-free-lock
func lockResult() []struct{ sync.RWMutex } { return nil }

// ruleid: runner-context-free-lock
func (s *state) lockMethod(locks chan *sync.Mutex) {}

// ruleid: runner-context-free-lock
func (s *state) lockMethodResult() (locks []sync.Mutex) { return nil }

func lockFunctionLiteral() {
	// ruleid: runner-context-free-lock
	f := func(locks []*sync.Mutex) {}
	// ruleid: runner-context-free-lock
	g := func() map[string]*sync.RWMutex { return nil }
}

// Comments, tags and strings naming a banned token fail loudly.
type bannedTypeText struct {
	metadata struct {
		// ruleid: runner-context-free-lock
		label string `note:"sync.Mutex"`
	}
	commented struct {
		// ruleid: runner-context-free-lock
		// sync.RWMutex is not a field type here.
		label string
	}
}

var tagOnly struct {
	// ruleid: runner-context-free-lock
	label string `note:"sync.Mutex"`
}

// ruleid: runner-context-free-lock
const lockName = "sync.Mutex"

// ruleid: runner-context-free-lock
func unnamedParameter(map[string]*sync.Mutex) {}

// ruleid: runner-context-free-lock
func multipleResults() (int, []sync.Mutex) { return 0, nil }

// ruleid: runner-context-free-lock
func variadicLocks(locks ...*sync.Mutex) {}

// ruleid: runner-context-free-lock
type functionType func([]sync.Mutex) chan *sync.RWMutex

// ruleid: runner-context-free-lock
type compoundAlias = map[string][]*sync.Mutex

type structAlias = struct {
	// ruleid: runner-context-free-lock
	state map[string]*struct{ sync.Mutex }
}

func otherFunctionLiterals() {
	// ruleid: runner-context-free-lock
	unnamed := func([]sync.Mutex) {}
	// ruleid: runner-context-free-lock
	variadic := func(locks ...*sync.Mutex) {}
	// ruleid: runner-context-free-lock
	namedResult := func() (locks []sync.Mutex) { return nil }
}

// Documented limits: alias use sites and comments inside selectors; the alias definition is caught.
// ok: runner-context-free-lock
var indirect lockAlias

// ok: runner-context-free-lock
var splitSelector sync. /* selector comment */ Mutex

// ruleid: runner-context-free-lock
func externalParameter(locks []*sync.Mutex)

// ruleid: runner-context-free-lock
func externalResult() map[string]*sync.RWMutex

func otherTypePositions(value any) {
	// ruleid: runner-context-free-lock
	consume(value.(sync.Mutex))
	// ruleid: runner-context-free-lock
	consume(sync.Mutex(value))
	// ruleid: runner-context-free-lock
	consume[sync.Mutex]()
	switch value.(type) {
	// ruleid: runner-context-free-lock
	case *sync.Mutex:
	}
}

// ruleid: runner-context-free-lock
type constrainedState[T interface{ sync.Mutex }] struct{}
