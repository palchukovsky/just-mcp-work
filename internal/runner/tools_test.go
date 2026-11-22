// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner_test

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestLookupTool(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if lookupErr := runner.LookupTool(executable); lookupErr != nil {
		t.Fatalf("LookupTool for the test executable = %v", lookupErr)
	}
	t.Setenv("PATH", t.TempDir())
	const binary = "jmw-absent-tool-fixture"
	err = runner.LookupTool(binary)
	if !errors.Is(err, runner.ErrToolUnavailable) || !errors.Is(err, exec.ErrNotFound) ||
		!strings.HasPrefix(err.Error(), "find the "+binary+" binary: "+
			runner.ErrToolUnavailable.Error()+": ") {
		t.Fatalf("LookupTool(%q) = %v, want the marked lookup failure", binary, err)
	}
}

func TestMarkMissingToolReportsAnAbsentBinary(t *testing.T) {
	_, err := exec.LookPath("jmw-absent-tool-fixture")
	if err == nil {
		t.Skip("the fixture name resolves on this host")
	}
	marked := runner.MarkMissingTool("jmw-absent-tool-fixture", err)
	if !errors.Is(marked, runner.ErrToolUnavailable) {
		t.Fatalf("MarkMissingTool = %v, want ErrToolUnavailable", marked)
	}
	if !errors.Is(marked, exec.ErrNotFound) {
		t.Fatalf("MarkMissingTool = %v, want the original cause kept", marked)
	}
}

func TestMarkWarningDoesNotImplyMissingTool(t *testing.T) {
	cause := errors.New("unsupported generator")
	warning := runner.MarkWarning(cause)
	if errors.Is(warning, runner.ErrToolUnavailable) {
		t.Fatalf("MarkWarning = %v, unexpectedly matches ErrToolUnavailable", warning)
	}
	if !errors.Is(warning, cause) {
		t.Fatalf("MarkWarning = %v, want the original cause kept", warning)
	}
}

// TestMarkMissingToolKeepsOtherFailures pins the boundary of the warning: a
// tool that is installed but fails must stay a project error, or a broken
// build file would silently look like an unconfigured host.
func TestMarkMissingToolKeepsOtherFailures(t *testing.T) {
	failure := errors.New("exit status 2")
	if marked := runner.MarkMissingTool("make", failure); !errors.Is(marked, failure) {
		t.Fatalf("MarkMissingTool = %v, want the original error", marked)
	} else if errors.Is(marked, runner.ErrToolUnavailable) {
		t.Fatalf("MarkMissingTool = %v, want no ErrToolUnavailable", marked)
	}
}

func TestMarkMissingToolPassesSuccessThrough(t *testing.T) {
	if err := runner.MarkMissingTool("make", nil); err != nil {
		t.Fatalf("MarkMissingTool(nil) = %v, want nil", err)
	}
}
