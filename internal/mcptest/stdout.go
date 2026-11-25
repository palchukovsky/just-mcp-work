// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package mcptest provides test-only helpers for MCP server child processes.
package mcptest

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StdoutRecorder records an MCP child's stdout for protocol assertions.
// The zero value is ready for use.
type StdoutRecorder struct {
	data []byte
	mu   sync.Mutex
}

// Write appends data to the recorded stdout.
func (r *StdoutRecorder) Write(data []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data = append(r.data, data...)
	return len(data), nil
}

// string returns a snapshot of the recorded stdout.
func (r *StdoutRecorder) string() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.data)
}

// Reader records reads from stdout and preserves its Close method for the transport.
func (r *StdoutRecorder) Reader(stdout io.ReadCloser) io.ReadCloser {
	return struct {
		io.Reader
		io.Closer
	}{Reader: io.TeeReader(stdout, r), Closer: stdout}
}

// Wait drains the session, waits for the child, and checks its recorded stdout.
// It tolerates only os.ErrClosed from the session and returns the child process error.
func (r *StdoutRecorder) Wait(t testing.TB, session *mcp.ClientSession, command *exec.Cmd) error {
	t.Helper()
	// Wait for the client to read EOF before command.Wait closes stdout.
	sessionErr := session.Wait()
	helperErr := command.Wait()
	assertStdout(t, r.string())
	// The transport also closes stdin when the session ends.
	if sessionErr != nil && !errors.Is(sessionErr, os.ErrClosed) {
		t.Fatalf("MCP client session failed: %v", sessionErr)
	}
	return helperErr //nolint:wrapcheck // The caller reports the process error with captured stderr.
}

func assertStdout(t testing.TB, stdout string) {
	t.Helper()
	for line := range strings.SplitSeq(stdout, "\n") {
		if line == "" || line == "\r" {
			continue
		}
		var message map[string]json.RawMessage
		var version string
		if json.Unmarshal([]byte(line), &message) != nil ||
			json.Unmarshal(message["jsonrpc"], &version) != nil || version != "2.0" {
			t.Fatalf("MCP helper wrote non-JSON-RPC stdout: %q", line)
		}
	}
}
