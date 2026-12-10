// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const startupFailureName = "startup-error.json"

// StartupFailure records why serve refused to start. Root is the directory
// serve was started for.
//
//nolint:govet // Field order follows the stable on-disk record shape.
type StartupFailure struct {
	Time    time.Time         `json:"time"`
	Version string            `json:"version,omitempty"`
	Commit  string            `json:"commit,omitempty"`
	Args    []string          `json:"args"`
	Root    string            `json:"root"`
	Options map[string]string `json:"options,omitempty"`
	Error   string            `json:"error"`
	// Retention is how long serve was told to keep what it records, zero when its
	// arguments did not say. It goes into the tree's own record, not into this one.
	Retention time.Duration `json:"-"`
}

// WriteStartupFailure atomically replaces the startup failure of the tree rooted
// at root, in its state directory below home. It also records the retention, when
// it is known and the tree has none on record: the runs there belong to servers
// that did start. It writes nothing into the tree.
func WriteStartupFailure(home, root string, failure StartupFailure) error {
	data, err := json.Marshal(failure)
	if err != nil {
		return fmt.Errorf("encode startup failure: %w", err)
	}
	return inTree(func() error {
		tree, err := makeTreeDir(home, root)
		if err != nil {
			return err
		}
		if err := publishFile(filepath.Join(tree, startupFailureName), data); err != nil {
			return err
		}
		if _, err := readRetention(tree); failure.Retention <= 0 || !errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return recordRetention(tree, failure.Retention)
	})
}

// RemoveStartupFailure removes the startup failure if it exists.
func (s *Store) RemoveStartupFailure() error {
	if err := os.Remove(filepath.Join(s.stateRoot, startupFailureName)); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove startup failure: %w", err)
	}
	return nil
}
