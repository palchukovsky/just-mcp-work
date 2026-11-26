// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// FileProbe bounds a synchronous filesystem operation whose system calls cannot
// be interrupted by a Go context. Each runner owns a separate probe. An expired
// caller leaves at most one worker, which releases admission when the call returns.
type FileProbe[T any] struct {
	active chan struct{}
}

func NewFileProbe[T any]() FileProbe[T] {
	return FileProbe[T]{active: make(chan struct{}, 1)}
}

// Do waits for admission and completion under the same deadline.
//
//nolint:wrapcheck // Preserve the caller's deadline cause and the operation's error.
func (p FileProbe[T]) Do(ctx context.Context, call func() (T, error)) (T, error) {
	var zero T
	select {
	case p.active <- struct{}{}:
	case <-ctx.Done():
		return zero, context.Cause(ctx)
	}
	if cause := context.Cause(ctx); cause != nil {
		<-p.active
		return zero, cause
	}
	done := make(chan struct{})
	var value T
	var err error
	var panicValue any
	go func() {
		defer func() {
			// Preserve the MCP handler's panic boundary across this goroutine.
			panicValue = recover()
			<-p.active
			close(done)
		}()
		value, err = call()
	}()
	select {
	case <-ctx.Done():
		return zero, context.Cause(ctx)
	case <-done:
		if panicValue != nil {
			panic(panicValue)
		}
		if cause := context.Cause(ctx); cause != nil {
			return zero, cause
		}
		return value, err
	}
}

// FindRegularFile returns the path of the first regular file among names inside
// dir. Symlinks are never followed and non-regular candidates are skipped, so a
// directory without a matching regular file reports os.ErrNotExist.
func FindRegularFile(dir string, names ...string) (string, error) {
	for _, name := range names {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err == nil {
			if info.Mode().IsRegular() {
				return path, nil
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("inspect %q: %w", path, err)
		}
	}
	return "", os.ErrNotExist
}
