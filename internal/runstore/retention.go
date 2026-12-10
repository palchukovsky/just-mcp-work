// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runstore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// retentionName is the file beside a tree's log directory that says how long the
// server of the tree keeps its runs. The server of any other tree cleans by it.
const retentionName = "retention"

// RecordRetention records how long this tree keeps its runs, now and with every
// run that finds the record gone.
func (s *Store) RecordRetention(retention time.Duration) error {
	if retention <= 0 {
		return fmt.Errorf("the retention to record must be positive, got %s", retention)
	}
	s.mu.Lock()
	s.retention = retention
	s.mu.Unlock()
	return inTree(s.restoreTree)
}

// restoreTree makes what the cleanup of another tree's server has removed after a
// whole retention without a change in this tree, or a user with the state of
// every tree.
func (s *Store) restoreTree() error {
	if err := makeStateDirs(s.home, s.stateRoot); err != nil {
		return fmt.Errorf("restore state root: %w", err)
	}
	if err := makeSafeDir(s.logRoot); err != nil {
		return fmt.Errorf("restore log root: %w", err)
	}
	s.mu.Lock()
	retention := s.retention
	s.mu.Unlock()
	if retention == 0 {
		return nil
	}
	return recordRetention(s.stateRoot, retention)
}

func recordRetention(tree string, retention time.Duration) error {
	if recorded, err := readRetention(tree); err == nil && recorded == retention {
		return nil
	}
	return publishFile(filepath.Join(tree, retentionName), []byte(retention.String()+"\n"))
}

// readRetention returns the retention recorded for a tree. A tree without one, or
// with one that is not a positive duration, is an error: how long its runs have
// to stay is then unknown.
func readRetention(tree string) (time.Duration, error) {
	path := filepath.Join(tree, retentionName)
	if _, err := safeRegularFile(path); errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("no retention is recorded for %s: %w", tree, err)
	} else if err != nil {
		return 0, fmt.Errorf("inspect the retention of %s: %w", tree, err)
	}
	// #nosec G304 -- path is a regular file of a tree below the store's own home.
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read the retention of %s: %w", tree, err)
	}
	text := strings.TrimSpace(string(data))
	retention, err := time.ParseDuration(text)
	if err != nil || retention <= 0 {
		return 0, fmt.Errorf("the retention %q recorded for %s is not a positive duration", text, tree)
	}
	return retention, nil
}
