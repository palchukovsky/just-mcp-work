// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runnertest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// RequireCMake locates CMake and skips the test if it or a requested tool is absent.
func RequireCMake(t *testing.T, tools ...string) string {
	t.Helper()
	cmakePath, err := exec.LookPath("cmake")
	if err != nil {
		t.Skip("cmake is not installed")
	}
	if runtime.GOOS == "windows" {
		t.Setenv(
			"PATH",
			filepath.Dir(cmakePath)+string(os.PathListSeparator)+os.Getenv("PATH"),
		)
	}
	for _, binary := range tools {
		if _, lookupErr := exec.LookPath(binary); lookupErr != nil {
			t.Skipf("%s is not installed", binary)
		}
	}
	return cmakePath
}
