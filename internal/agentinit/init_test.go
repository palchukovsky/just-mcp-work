// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package agentinit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
)

func TestApplyPersistsShell(t *testing.T) {
	for _, shell := range []policy.Shell{policy.ShellEnabled, policy.ShellDisabled} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dry-run=%t", shell, dryRun), func(t *testing.T) {
				dir := t.TempDir()
				result, err := Apply(Options{
					Dir:                dir,
					Shell:              shell,
					InstructionsTarget: InstructionsTargetWorkspace,
					Agents:             []string{"codex"},
					AIFamilies:         testAIFamilies(),
					RunnerModes:        testRunnerModes(t),
					DryRun:             dryRun,
				})
				if err != nil {
					t.Fatal(err)
				}
				if dryRun {
					diff := strings.Join(result.Diffs, "\n")
					if !strings.Contains(diff, `"shell": "`+string(shell)+`"`) {
						t.Fatalf("policy diff does not carry shell %q", shell)
					}
					entries, readErr := os.ReadDir(dir)
					if readErr != nil || len(entries) != 0 {
						t.Fatalf("dry run wrote workspace entries %v, error = %v", entries, readErr)
					}
					return
				}
				loaded, err := policy.Load(dir)
				if err != nil || loaded.Shell != shell {
					t.Fatalf("saved shell = %q, error = %v, want %q", loaded.Shell, err, shell)
				}
			})
		}
	}
}

func TestApplyRejectsInvalidShell(t *testing.T) {
	for _, shell := range []policy.Shell{"", "unknown"} {
		t.Run(fmt.Sprintf("shell=%q", shell), func(t *testing.T) {
			dir := t.TempDir()
			_, err := Apply(Options{Dir: dir, Shell: shell})
			if err == nil || !strings.Contains(err.Error(), "Options.Shell") ||
				!strings.Contains(err.Error(), "enabled, disabled") {
				t.Fatalf("Apply() error = %v, want Options.Shell and both allowed values", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("refused Apply() wrote workspace entries %v, error = %v", entries, err)
			}
		})
	}
}

func testRunnerModes(t *testing.T) runner.ValidatedSelections {
	t.Helper()
	catalog, err := runner.NewCatalog()
	if err != nil {
		t.Fatal(err)
	}
	selections, err := catalog.CanonicalSelections(nil)
	if err != nil {
		t.Fatal(err)
	}
	return selections
}

// testAIFamilies is the selection init offers by default, so a fixture that
// does not exercise the AI families generates what a new workspace would.
func testAIFamilies() aiprofile.Selection {
	return aiprofile.Selection{aiprofile.FamilyCodex, aiprofile.FamilyClaude}
}

// testClaudeManagedTools returns the managed Claude permission entries of the
// enabled shell mode, the only one with a shell permission.
func testClaudeManagedTools(
	t *testing.T,
	shell ShellPermission,
) ClaudeToolPermissions {
	t.Helper()
	managed, err := ClaudeManagedTools(policy.ShellEnabled, shell)
	if err != nil {
		t.Fatal(err)
	}
	return managed
}

// claudeSettingsAllow returns the entries init writes to the Claude allow list:
// the tools, then the rules that let Claude read run logs by their paths on every
// platform the settings file may reach.
func claudeSettingsAllow(tools []string) []string {
	return append(
		slices.Clone(tools),
		"Read(~/.local/state/just-mcp-work/**)",
		"Read(~/AppData/Local/just-mcp-work/**)",
	)
}

func validatedTestRunnerModes(
	t *testing.T,
	overrides []runner.Selection,
) runner.ValidatedSelections {
	t.Helper()
	unusedFactory := func(runner.Mode) (runner.Runner, error) {
		return nil, errors.New("test factory must not be called")
	}
	catalog, err := runner.NewCatalog(
		runner.NewRegistration(
			"just",
			runner.UnreviewedPermissions("Test", "Runs test tasks."),
			unusedFactory,
		),
		runner.NewRegistration(
			"go",
			runner.UnreviewedPermissions("Test", "Runs test tasks."),
			unusedFactory,
		),
	)
	if err != nil {
		t.Fatal(err)
	}
	selections, err := catalog.CanonicalSelections(overrides)
	if err != nil {
		t.Fatal(err)
	}
	return selections
}

func TestApplyIsIdempotentAndPreservesExistingContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	if err := os.WriteFile(path, []byte("# Existing\n\nKeep this.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	first, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{
		path,
		resolvedTestPath(t, filepath.Join(dir, guideFile)),
		resolvedTestPath(t, filepath.Join(dir, manifestFile)),
		policy.Path(dir),
	}
	if !slices.Equal(first.Paths, wantPaths) {
		t.Fatalf("first result paths = %#v", first.Paths)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	afterFirst, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterFirst), "# Existing\n\nKeep this.") ||
		strings.Count(string(afterFirst), beginMarker) != 1 {
		t.Fatalf("unexpected managed file:\n%s", afterFirst)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("idempotent apply changed paths: %#v", second.Paths)
	}
}

func TestApplyWritesAgentGuide(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		before    string
		lineBreak string
	}{
		{name: "new LF guide", lineBreak: "\n"},
		{
			name:      "existing CRLF guide",
			before:    "outdated\r\n",
			lineBreak: "\r\n",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, guideFile)
			if testCase.before != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(
					path,
					[]byte(testCase.before),
					0o600,
				); err != nil {
					t.Fatal(err)
				}
			}
			result, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				Dir:                dir, Agents: []string{"cursor"}, RunnerModes: testRunnerModes(t),
				AIFamilies: testAIFamilies(),
			})
			if err != nil {
				t.Fatal(err)
			}
			resolvedPath := resolvedTestPath(t, path)
			if !containsPath(result.Paths, resolvedPath) {
				t.Fatalf("Apply() paths = %#v, want agent guide %s", result.Paths, resolvedPath)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			guide := mustShellModeText(t, promptText, policy.ShellEnabled)
			want := strings.ReplaceAll(guide, "\n", testCase.lineBreak) + testCase.lineBreak
			if string(data) != want {
				t.Fatalf("agent guide = %q, want promptText plus one trailing line break", data)
			}
			if testCase.before == "" {
				manifestPath := filepath.Join(dir, manifestFile)
				assertSameFileMode(t, path, policy.Path(dir))
				assertFileMode(t, manifestPath, 0o600)
				assertCreatedDirMode(t, filepath.Dir(manifestPath), 0o750)
			}
		})
	}

	t.Run("dry run", func(t *testing.T) {
		dir := t.TempDir()
		resolvedDirectory, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(resolvedDirectory, guideFile)
		result, err := Apply(Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			Dir:                dir, Agents: []string{"windsurf"}, DryRun: true,
			AIFamilies:  testAIFamilies(),
			RunnerModes: testRunnerModes(t),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !containsPath(result.Paths, path) {
			t.Fatalf("dry-run paths = %#v, want agent guide %s", result.Paths, path)
		}
		firstLine, _, _ := strings.Cut(mustShellModeText(t, promptText, policy.ShellEnabled), "\n")
		if !strings.Contains(resultDiffForPath(t, result, path), "+"+firstLine) {
			t.Fatal("dry-run diff does not contain the agent guide")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dry run wrote agent guide: %v", err)
		}
	})
}

func TestApplyMigratesRetiredAgentGuide(t *testing.T) {
	dir := t.TempDir()
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	legacyContent := []byte(mustShellModeText(t, promptText, policy.ShellEnabled) + "\n")
	recordRetiredAgentGuide(t, dir, legacyContent)

	managedSurfaces, err := VerifyManagedSurfaces(dir, policy.ShellEnabled)
	if err != nil {
		t.Fatalf("VerifyManagedSurfaces() rejected retired guide manifest: %v", err)
	}
	if managedSurfaces.AgentGuidePath != "" {
		t.Fatalf("retired guide enabled short prompt at %q", managedSurfaces.AgentGuidePath)
	}

	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	retiredPath := resolvedTestPath(t, filepath.Join(dir, retiredGuideFile))
	if !containsPath(result.Paths, retiredPath) {
		t.Fatalf("Apply() paths = %#v, want retired guide %s", result.Paths, retiredPath)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, retiredGuideFile)); !os.IsNotExist(statErr) {
		t.Fatalf("retired guide still exists after migration: %v", statErr)
	}
	data, err := os.ReadFile(filepath.Join(dir, guideFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != mustShellModeText(t, promptText, policy.ShellEnabled)+"\n" {
		t.Fatalf("new guide = %q, want current prompt", data)
	}
	manifest, _ := readManagedManifest(t, dir)
	for _, surface := range manifest.Surfaces {
		if surface.Path == retiredGuideFile {
			t.Fatalf("manifest still records retired guide: %#v", surface)
		}
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("second Apply() changed paths: %#v", second.Paths)
	}
}

// TestRetiredAgentGuideRefusesStaleContentUntilInitMigrates walks the sequence an
// operator actually meets after an upgrade: the manifest records the retired
// guide with text an older release generated, the current binary generates
// different text, serve refuses, and the init that refusal prescribes performs
// the migration and leaves verification clean.
func TestRetiredAgentGuideRefusesStaleContentUntilInitMigrates(t *testing.T) {
	dir := t.TempDir()
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	recordRetiredAgentGuide(t, dir, []byte("stale generated guide\n"))

	_, err := VerifyManagedSurfaces(dir, policy.ShellEnabled)
	retiredPath := resolvedTestPath(t, filepath.Join(dir, retiredGuideFile))
	if err == nil ||
		!strings.Contains(err.Error(), "generated configuration changed") ||
		!strings.Contains(err.Error(), retiredPath) {
		t.Fatalf("VerifyManagedSurfaces() error = %v, want stale retired guide refusal", err)
	}

	if _, err = Apply(options); err != nil {
		t.Fatalf("Apply() did not migrate a stale retired guide: %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(dir, retiredGuideFile)); !os.IsNotExist(statErr) {
		t.Fatalf("stale retired guide survived the migration: %v", statErr)
	}
	// #nosec G304 -- the guide is created in this test's temporary directory.
	data, readErr := os.ReadFile(filepath.Join(dir, guideFile))
	wantGuide := mustShellModeText(t, promptText, policy.ShellEnabled) + "\n"
	if readErr != nil || string(data) != wantGuide {
		t.Fatalf("migrated guide = %q, %v, want the current prompt", data, readErr)
	}
	managedSurfaces, err := VerifyManagedSurfaces(dir, policy.ShellEnabled)
	if err != nil {
		t.Fatalf("VerifyManagedSurfaces() rejected the migrated workspace: %v", err)
	}
	if want := resolvedTestPath(
		t,
		filepath.Join(dir, guideFile),
	); managedSurfaces.AgentGuidePath != want {
		t.Fatalf("AgentGuidePath = %q, want %q", managedSurfaces.AgentGuidePath, want)
	}
}

func TestApplyPreservesUnrecordedRetiredAgentGuide(t *testing.T) {
	dir := t.TempDir()
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, retiredGuideFile)
	before := []byte("operator file\n")
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("unrecorded retired guide changed: %q", after)
	}
}

//nolint:gocyclo // Keep the symlink setup and every no-write assertion in one regression.
func TestApplyRejectsRetiredGuideCollisionThroughScopedDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stateDirectory := filepath.Join(dir, "state")
	if err = os.Mkdir(stateDirectory, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("state", filepath.Join(dir, ".just-mcp-work")); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err = Apply(options); err != nil {
		t.Fatal(err)
	}
	legacyContent := []byte("legacy generated guide\n")
	recordRetiredAgentGuide(t, dir, legacyContent)
	manifestPath := filepath.Join(stateDirectory, "managed.json")
	manifestBefore, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(dir, "AGENTS.md")
	if err = os.Remove(agentPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.FromSlash(retiredGuideFile), agentPath); err != nil {
		t.Fatal(err)
	}

	_, err = Apply(options)
	retiredPath := filepath.Join(stateDirectory, "guide.md")
	wantError := fmt.Sprintf(
		"managed surfaces %q and %q resolve to the same path %s",
		"AGENTS.md",
		retiredGuideFile,
		retiredPath,
	)
	if err == nil || err.Error() != wantError {
		t.Fatalf("Apply() error = %v, want %q", err, wantError)
	}
	retiredAfter, readErr := os.ReadFile(retiredPath)
	if readErr != nil || !bytes.Equal(retiredAfter, legacyContent) {
		t.Fatalf("retired guide changed before collision refusal: %q, %v", retiredAfter, readErr)
	}
	manifestAfter, readErr := os.ReadFile(manifestPath)
	if readErr != nil || !bytes.Equal(manifestAfter, manifestBefore) {
		t.Fatalf("manifest changed before collision refusal: %q, %v", manifestAfter, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(stateDirectory, "guide.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("new guide was written before collision refusal: %v", statErr)
	}
}

//nolint:gocyclo // Keep the chained-symlink setup and preservation assertions together.
func TestApplyRejectsRetiredGuideFileSymlinkBeforeWriting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err = Apply(options); err != nil {
		t.Fatal(err)
	}
	legacyContent := []byte("legacy generated guide\n")
	recordRetiredAgentGuide(t, dir, legacyContent)
	retiredPath := filepath.Join(dir, retiredGuideFile)
	sharedPath := filepath.Join(dir, "shared-guide")
	if err = os.WriteFile(sharedPath, legacyContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(retiredPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("../shared-guide", retiredPath); err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(dir, "AGENTS.md")
	if err = os.Remove(agentPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.FromSlash(retiredGuideFile), agentPath); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, manifestFile)
	manifestBefore, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Apply(options)
	wantError := fmt.Sprintf("retired agent guide %s is not a regular file", retiredPath)
	if err == nil || err.Error() != wantError {
		t.Fatalf("Apply() error = %v, want %q", err, wantError)
	}
	sharedAfter, readErr := os.ReadFile(sharedPath)
	if readErr != nil || !bytes.Equal(sharedAfter, legacyContent) {
		t.Fatalf("shared guide target changed before refusal: %q, %v", sharedAfter, readErr)
	}
	manifestAfter, readErr := os.ReadFile(manifestPath)
	if readErr != nil || !bytes.Equal(manifestAfter, manifestBefore) {
		t.Fatalf("manifest changed before refusal: %q, %v", manifestAfter, readErr)
	}
	if info, statErr := os.Lstat(retiredPath); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("retired guide symlink changed: %#v, %v", info, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, guideFile)); !os.IsNotExist(statErr) {
		t.Fatalf("new guide was written before refusal: %v", statErr)
	}
}

func recordRetiredAgentGuide(t *testing.T, dir string, content []byte) {
	t.Helper()
	manifest, _ := readManagedManifest(t, dir)
	found := false
	for index := range manifest.Surfaces {
		if manifest.Surfaces[index].Kind != manifestKindAgentGuide {
			continue
		}
		manifest.Surfaces[index] = newManifestSurface(
			retiredGuideFile,
			manifestKindAgentGuide,
			content,
		)
		found = true
		break
	}
	if !found {
		t.Fatal("managed manifest has no agent guide")
	}
	retiredPath := filepath.Join(dir, retiredGuideFile)
	if err := os.WriteFile(retiredPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, guideFile)); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(dir, manifestFile), manifest)
}

// TestApplyCodexConfigRoundTripPreservesTerminatedForeignContent covers the
// managed block init appends to a foreign Codex config and later removes again:
// the document has to come back byte for byte with either line ending.
func TestApplyCodexConfigRoundTripPreservesTerminatedForeignContent(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		lineBreak string
	}{
		{name: "LF", lineBreak: "\n"},
		{name: "CRLF", lineBreak: "\r\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, codexConfig)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			before := []byte("# Existing" + testCase.lineBreak + testCase.lineBreak +
				`title = "keep"` + testCase.lineBreak)
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}
			modes := testRunnerModes(t)
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true, RunnerModes: modes,
				AIFamilies: testAIFamilies(),
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: false, RunnerModes: modes,
				AIFamilies: testAIFamilies(),
			}); err != nil {
				t.Fatal(err)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(after, before) {
				t.Fatalf("Codex config round trip = %q, want %q", after, before)
			}
		})
	}
}

func TestApplyBetaTestSelectsTheManagedBlock(t *testing.T) {
	for _, testCase := range []struct {
		name                string
		betaTest            bool
		pointerInstructions bool
		wantFullCount       int
		wantPointerCount    int
	}{
		{name: "full beta", betaTest: true, wantFullCount: 1, wantPointerCount: 1},
		{name: "full plain"},
		{name: "pointer beta", betaTest: true, pointerInstructions: true, wantPointerCount: 1},
		{name: "pointer plain", pointerInstructions: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := Apply(Options{
				Shell:               policy.ShellEnabled,
				InstructionsTarget:  InstructionsTargetWorkspace,
				ShellPermission:     ShellPermissionAsk,
				Dir:                 dir,
				Agents:              []string{"codex"},
				BetaTest:            testCase.betaTest,
				PointerInstructions: testCase.pointerInstructions,
				AIFamilies:          testAIFamilies(),
				RunnerModes:         testRunnerModes(t),
			}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
			if err != nil {
				t.Fatal(err)
			}
			if count := strings.Count(
				string(data),
				betaTestManagedBlockText,
			); count != testCase.wantFullCount {
				t.Fatalf("full beta paragraph count = %d, want %d", count, testCase.wantFullCount)
			}
			if count := strings.Count(
				string(data),
				betaTestPointerBlockText,
			); count != testCase.wantPointerCount {
				t.Fatalf("beta pointer count = %d, want %d", count, testCase.wantPointerCount)
			}
			pointerBlock := mustCanonicalBlock(t, testCase.betaTest, true, policy.ShellEnabled)
			if testCase.pointerInstructions && !strings.Contains(string(data), pointerBlock) {
				t.Fatalf("pointer apply did not write the canonical pointer block:\n%s", data)
			}
		})
	}
}

func TestPromptWithBetaTestCarriesTheBetaContract(t *testing.T) {
	for _, shell := range testShellModes() {
		betaPrompt := mustPrompt(t, aiprofile.Profile{}, true, "", shell)
		if !strings.Contains(betaPrompt, betaTestManagedBlockText) {
			t.Fatalf("Prompt with betaTest true omitted the beta contract in shell mode %s", shell)
		}
	}
}

func TestApplyBetaTestAndPlainModesAreIdempotent(t *testing.T) {
	for _, testCase := range []struct {
		name                string
		betaTest            bool
		pointerInstructions bool
	}{
		{name: "full beta", betaTest: true},
		{name: "full plain"},
		{name: "pointer beta", betaTest: true, pointerInstructions: true},
		{name: "pointer plain", pointerInstructions: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			options := Options{
				Shell:               policy.ShellEnabled,
				InstructionsTarget:  InstructionsTargetWorkspace,
				ShellPermission:     ShellPermissionAsk,
				Dir:                 dir,
				Agents:              []string{"claude", "codex"},
				BetaTest:            testCase.betaTest,
				PointerInstructions: testCase.pointerInstructions,
				AIFamilies:          testAIFamilies(),
				RunnerModes:         testRunnerModes(t),
			}
			first, err := Apply(options)
			if err != nil {
				t.Fatal(err)
			}
			before := make(map[string][]byte, len(first.Paths))
			for _, path := range first.Paths {
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				before[path] = data
			}
			second, err := Apply(options)
			if err != nil {
				t.Fatal(err)
			}
			if len(second.Paths) != 0 {
				t.Fatalf("second apply changed paths: %#v", second.Paths)
			}
			for path, want := range before {
				got, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("second apply changed %s", path)
				}
			}
			if count := strings.Count(
				string(before[filepath.Join(dir, "AGENTS.md")]),
				betaTestManagedBlockText,
			); count > 1 {
				t.Fatalf("beta paragraph count = %d, want at most one", count)
			}
		})
	}
}

func TestApplySwitchesBetaTestBlockCleanly(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		initial    bool
		targetMode bool
	}{
		{name: "plain to beta", targetMode: true},
		{name: "beta to plain", initial: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			fresh := t.TempDir()
			initial := Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"codex"},
				BetaTest:           testCase.initial,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			}
			if _, err := Apply(initial); err != nil {
				t.Fatal(err)
			}
			initial.Dir = fresh
			initial.BetaTest = testCase.targetMode
			if _, err := Apply(initial); err != nil {
				t.Fatal(err)
			}
			initial.Dir = dir
			if _, err := Apply(initial); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "AGENTS.md"))
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join(fresh, "AGENTS.md"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("switched block differs from fresh target block:\n%s", got)
			}
		})
	}
}

func TestApplyBetaTestPreservesOperatorTextOutsideManagedBlocks(t *testing.T) {
	dir := t.TempDir()
	targets := []struct {
		agent  string
		path   string
		header string
	}{
		{agent: "claude", path: "CLAUDE.md", header: "# Workspace instructions\n\n"},
		{agent: "codex", path: "AGENTS.md", header: "# Workspace instructions\n\n"},
		{
			agent: "cursor",
			path:  ".cursor/rules/just-mcp-work.mdc",
			header: "---\ndescription: Use workspace tasks through just-mcp-work\n" +
				"alwaysApply: true\n---\n\n",
		},
	}
	want := make(map[string][]byte, len(targets))
	for _, target := range targets {
		path := filepath.Join(dir, target.path)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		prefix := target.header + "Operator text before the managed block for " + target.agent + ".\n\n"
		suffix := "\nOperator text after the managed block for " + target.agent + ".\n"
		if err := os.WriteFile(
			path,
			[]byte(prefix+mustCanonicalBlock(t, false, false, policy.ShellEnabled)+suffix),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
		block := mustCanonicalBlock(t, true, false, policy.ShellEnabled)
		want[path] = []byte(prefix + block + suffix)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude", "codex", "cursor"},
		BetaTest:           true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsNo,
	}); err != nil {
		t.Fatal(err)
	}
	for path, expected := range want {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(data, expected) {
			t.Fatalf(
				"beta apply changed operator text outside managed markers in %s\ngot:  %q\nwant: %q",
				path,
				data,
				expected,
			)
		}
	}
}

func TestApplyBetaTestPreservesForeignConfigurations(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(dir, mcpConfig),
		[]byte(`{"mcpServers":{"foreign":{"command":"keep"}}}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexPath, []byte("# foreign Codex configuration\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(dir, claudeSettings)
	if err := os.MkdirAll(filepath.Dir(claudePath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudePath, []byte(`{"foreign":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude", "codex"},
		BetaTest:           true,
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsYes,
	}); err != nil {
		t.Fatal(err)
	}
	for path, foreign := range map[string]string{
		filepath.Join(dir, mcpConfig): `"foreign"`,
		codexPath:                     "# foreign Codex configuration",
		claudePath:                    `"foreign"`,
	} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), foreign) {
			t.Fatalf("%s lost foreign content %q", path, foreign)
		}
	}
}

// TestApplyCodexConfigCleanupKeepsLegacyTextValid covers a foreign file that had
// no final line break before init appended its managed block. Both states are
// identical after the append, so cleanup leaves valid text with one final line
// break instead of guessing the missing one back.
func TestApplyCodexConfigCleanupKeepsLegacyTextValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`title = "keep"`), 0o600); err != nil {
		t.Fatal(err)
	}
	modes := testRunnerModes(t)
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: false, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != "title = \"keep\"\n" {
		t.Fatalf("legacy Codex cleanup = %q, want valid terminated text", after)
	}
}

// TestApplyBroadToNarrowSelectionKeepsDeselectedManagedFiles pins the rule that
// an agent missing from the selection is left alone: the block an earlier run
// wrote stays in its instruction file, the Claude settings keep their managed
// entries, and neither surface appears in the result. The opt-out case carries
// its own weight: the selection gate sits in Apply, ahead of the permission
// check inside planClaudeSettings, so a reordering of the two would re-open
// cleanup on a deselected claude while the default case stayed green.
func TestApplyBroadToNarrowSelectionKeepsDeselectedManagedFiles(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		permissions ClaudePermissions
	}{
		{name: "default ask", permissions: ClaudePermissionsAsk},
		{name: "opted out", permissions: ClaudePermissionsNo},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			all := []string{"claude", "codex", "cursor", "copilot", "windsurf", "grok", "antigravity"}
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: all, RunnerModes: testRunnerModes(t),
				AIFamilies:        testAIFamilies(),
				ClaudePermissions: ClaudePermissionsYes,
			}); err != nil {
				t.Fatal(err)
			}
			settings := claudeSettingsPath(t, dir)
			// #nosec G304 -- settings is created in this test's temporary directory.
			settingsBefore, err := os.ReadFile(settings)
			if err != nil {
				t.Fatal(err)
			}
			result, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{"codex"}, RunnerModes: testRunnerModes(t),
				AIFamilies:        testAIFamilies(),
				ClaudePermissions: testCase.permissions,
			})
			if err != nil {
				t.Fatal(err)
			}
			manifestPath := resolvedTestPath(t, filepath.Join(dir, manifestFile))
			if len(result.Paths) != 1 || result.Paths[0] != manifestPath {
				t.Fatalf("narrow selection paths = %#v, want only %s", result.Paths, manifestPath)
			}
			for _, named := range agentTargets() {
				path := filepath.Join(dir, named.target.path)
				// #nosec G304 -- path is created in this test's temporary directory.
				data, readErr := os.ReadFile(path)
				block := mustCanonicalBlock(t, false, false, policy.ShellEnabled)
				if readErr != nil || !strings.Contains(string(data), block) {
					t.Fatalf("%s instructions = %q, %v", named.name, data, readErr)
				}
			}
			// #nosec G304 -- settings is created in this test's temporary directory.
			settingsAfter, err := os.ReadFile(settings)
			if err != nil || !slices.Equal(settingsAfter, settingsBefore) {
				t.Fatalf("deselected Claude settings changed: %q, %v", settingsAfter, err)
			}
		})
	}
}

func TestApplyModeChangeRejectsDeselectedManagedInstructions(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		initial    bool
		targetMode bool
	}{
		{name: "plain to beta", targetMode: true},
		{name: "beta to plain", initial: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			first, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"claude", "codex", "cursor"},
				BetaTest:           testCase.initial,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			})
			if err != nil {
				t.Fatal(err)
			}
			before := make(map[string][]byte, len(first.Paths))
			for _, path := range first.Paths {
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				before[path] = data
			}

			_, err = Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"codex"},
				BetaTest:           testCase.targetMode,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			})
			if err == nil {
				t.Fatal("narrow mode-changing Apply() error = nil")
			}
			for _, want := range []string{
				"--agents codex",
				"CLAUDE.md",
				".cursor/rules/just-mcp-work.mdc",
				"--agents claude,codex,cursor",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("mode-change refusal does not contain %q: %v", want, err)
				}
			}
			for path, want := range before {
				got, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("refused mode change modified %s", path)
				}
			}
		})
	}
}

func TestApplyReportsAliasedInstructionDestinationOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	root := t.TempDir()
	project := filepath.Join(root, "project")
	shared := filepath.Join(root, "shared.md")
	writeTestFile(t, policy.Path(root), []byte("{}\n"))
	writeTestFile(t, shared, []byte("# Shared instructions\n"))
	if err := os.Mkdir(project, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		if err := os.Symlink(filepath.Join("..", "shared.md"), filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}
	result, err := Apply(instructionTargetTestOptions(
		t,
		project,
		InstructionsTargetProject,
		[]string{"claude", "codex"},
	))
	if err != nil {
		t.Fatal(err)
	}
	destination := resolvedTestPath(t, shared)
	count := 0
	for _, path := range result.OutsideDir {
		if path == destination {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("OutsideDir lists %s %d times, want once: %v", destination, count, result.OutsideDir)
	}
}

// TestApplyKeepsAliasedInstructionOfDeselectedAgent covers two agent targets
// that resolve to one document, the way a workspace can symlink AGENTS.md and
// CLAUDE.md to a single shared contract. Selecting one of the two agents has to
// leave that document with its managed block: nothing may plan a removal for
// the other agent that would undo the selected agent's own write.
func TestApplyKeepsAliasedInstructionOfDeselectedAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	for _, selected := range []string{"claude", "codex"} {
		t.Run(selected, func(t *testing.T) {
			dir := t.TempDir()
			sharedDirectory := filepath.Join(dir, "tools", "agents")
			if err := os.MkdirAll(sharedDirectory, 0o750); err != nil {
				t.Fatal(err)
			}
			shared := filepath.Join(sharedDirectory, "AGENTS.md")
			foreign := "# Workspace contract\n\nKeep this line.\n"
			if err := os.WriteFile(shared, []byte(foreign), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
				if err := os.Symlink(
					filepath.Join("tools", "agents", "AGENTS.md"),
					filepath.Join(dir, name),
				); err != nil {
					t.Fatal(err)
				}
			}
			modes := testRunnerModes(t)
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{"claude", "codex"}, RunnerModes: modes,
				AIFamilies:        testAIFamilies(),
				ClaudePermissions: ClaudePermissionsNo,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{selected}, RunnerModes: modes,
				AIFamilies:        testAIFamilies(),
				ClaudePermissions: ClaudePermissionsNo,
			}); err != nil {
				t.Fatal(err)
			}
			// #nosec G304 -- shared is created in this test's temporary directory.
			after, err := os.ReadFile(shared)
			if err != nil {
				t.Fatal(err)
			}
			block := mustCanonicalBlock(t, false, false, policy.ShellEnabled)
			if !strings.Contains(string(after), block) {
				t.Fatalf("narrow selection destroyed the aliased managed block:\n%s", after)
			}
			if strings.Count(string(after), beginMarker) != 1 {
				t.Fatalf("aliased targets duplicated the managed block:\n%s", after)
			}
			if !strings.HasPrefix(string(after), foreign) {
				t.Fatalf("aliased targets lost the foreign contract:\n%s", after)
			}
			for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
				assertFileSymlink(t, filepath.Join(dir, name))
			}
		})
	}
}

func TestApplyRejectsAliasedAgentInstructionsWithDifferentContent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(dir, "shared-instructions")
	if writeErr := os.WriteFile(shared, nil, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	for _, relativePath := range []string{"AGENTS.md", ".cursor/rules/just-mcp-work.mdc"} {
		path := filepath.Join(dir, filepath.FromSlash(relativePath))
		if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		if linkErr := os.Symlink(shared, path); linkErr != nil {
			t.Fatal(linkErr)
		}
	}

	_, err = Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex", "cursor"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	wantError := fmt.Sprintf(
		"managed surfaces %q and %q resolve to the same path %s",
		"AGENTS.md",
		".cursor/rules/just-mcp-work.mdc",
		shared,
	)
	if err == nil || err.Error() != wantError {
		t.Fatalf("Apply() error = %v, want %q", err, wantError)
	}
	data, readErr := os.ReadFile(shared)
	if readErr != nil || len(data) != 0 {
		t.Fatalf("shared agent target changed before collision refusal: %q, %v", data, readErr)
	}
}

func TestApplyWriteMCPConfigFalseRemovesManagedConfigs(t *testing.T) {
	dir := t.TempDir()
	modes := testRunnerModes(t)
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: false, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{mcpConfig, codexConfig} {
		path := filepath.Join(dir, relative)
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("stale config %s still exists: %v", path, statErr)
		}
		expected := path
		if relative == codexConfig {
			expected = resolvedTestPath(t, path)
		}
		if !containsPath(result.Paths, expected) {
			t.Fatalf("result paths = %#v, missing removed %s", result.Paths, path)
		}
	}
}

func TestApplyCleanupPreservesForeignConfigContent(t *testing.T) {
	dir := t.TempDir()
	modes := testRunnerModes(t)
	mcpPath := filepath.Join(dir, mcpConfig)
	mcpBefore := "{\n  \"foreign\": {\"keep\": true},\n  \"mcpServers\": {\n" +
		"    \"other\": {\"command\": \"keep\"}\n  }\n}\n"
	if err := os.WriteFile(mcpPath, []byte(mcpBefore), 0o600); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codexPath, []byte("# keep exactly\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: false, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- paths are created in this test's temporary directory.
	mcpAfter, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, foreign := range []string{`"foreign": {"keep": true}`, `"other": {"command": "keep"}`} {
		if !strings.Contains(string(mcpAfter), foreign) {
			t.Fatalf("MCP cleanup lost %q:\n%s", foreign, mcpAfter)
		}
	}
	// #nosec G304 -- paths are created in this test's temporary directory.
	codexAfter, err := os.ReadFile(codexPath)
	if err != nil || string(codexAfter) != "# keep exactly\n" {
		t.Fatalf("Codex cleanup changed foreign bytes: %q, %v", codexAfter, err)
	}
}

func TestApplyClaudePermissionNoAndDeclineRemoveManagedPermissions(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		confirm     func(ShellPermission, string, string) (bool, error)
		permissions ClaudePermissions
		shell       ShellPermission
	}{
		{
			name:        "no after changing shell choice",
			permissions: ClaudePermissionsNo,
			shell:       ShellPermissionAsk,
		},
		{
			name:        "declined after changing shell choice",
			permissions: ClaudePermissionsAsk,
			shell:       ShellPermissionAsk,
			confirm: func(ShellPermission, string, string) (bool, error) {
				return false, nil
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			modes := testRunnerModes(t)
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAllow,
				Dir:                dir, Agents: []string{"claude"}, RunnerModes: modes,
				AIFamilies:        testAIFamilies(),
				WriteMCPConfig:    true,
				ClaudePermissions: ClaudePermissionsYes,
			}); err != nil {
				t.Fatal(err)
			}
			result, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    testCase.shell,
				Dir:                dir,
				Agents:             []string{"claude"},
				WriteMCPConfig:     true,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        modes,
				ClaudePermissions:  testCase.permissions,
				Confirm:            testCase.confirm,
			})
			if err != nil {
				t.Fatal(err)
			}
			path := claudeSettingsPath(t, dir)
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("managed Claude settings still exist: %v", statErr)
			}
			if !containsPath(result.Paths, path) {
				t.Fatalf("result paths = %#v, missing %s", result.Paths, path)
			}
		})
	}
}

func TestApplyClaudePermissionCleanupSweepsEveryListAndKeepsForeignEntries(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, claudeSettings)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	settings := `{
  "foreign": true,
  "permissions": {
    "allow": ["foreign-allow", "mcp__just-mcp-work"],
    "ask": ["mcp__just-mcp-work__retired"],
    "deny": ["foreign-deny", "mcp__just-mcp-work__old"]
  }
}
`
	if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsNo,
	}); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "mcp__just-mcp-work") {
		t.Fatalf("managed Claude permission survived cleanup:\n%s", text)
	}
	for _, foreign := range []string{"foreign-allow", "foreign-deny", `"foreign": true`} {
		if !strings.Contains(text, foreign) {
			t.Fatalf("foreign Claude setting %q was lost:\n%s", foreign, text)
		}
	}
}

func TestApplyClaudeCleanupKeepsForeignEmptyPermissionKeys(t *testing.T) {
	for _, foreignKey := range []string{"deny", "custom"} {
		t.Run(foreignKey, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, claudeSettings)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			before := `{"permissions":{"allow":["mcp__just-mcp-work"],"` +
				foreignKey + `":[]}}` + "\n"
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"claude"},
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
				ClaudePermissions:  ClaudePermissionsNo,
			}); err != nil {
				t.Fatal(err)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := `{"permissions":{"allow":[],"` + foreignKey + `":[]}}` + "\n"
			if string(after) != want {
				t.Fatalf("Claude cleanup = %q, want %q", after, want)
			}
		})
	}
}

func TestRemoveCodexConfigPreservesMiddleForeignBoundary(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		lineBreak string
	}{
		{name: "LF", lineBreak: "\n"},
		{name: "CRLF", lineBreak: "\r\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			block := strings.Join(
				[]string{
					codexBegin,
					codexTable,
					`command = "just-mcp-work"`,
					codexEnd,
				},
				testCase.lineBreak,
			)
			before := `title = "keep"` + testCase.lineBreak + block +
				testCase.lineBreak + `[other]` + testCase.lineBreak +
				`enabled = true` + testCase.lineBreak
			want := `title = "keep"` + testCase.lineBreak + `[other]` +
				testCase.lineBreak + `enabled = true` + testCase.lineBreak
			after, remove, err := removeCodexConfig([]byte(before))
			if err != nil {
				t.Fatal(err)
			}
			if remove || string(after) != want {
				t.Fatalf("Codex cleanup = %q, remove %t, want %q", after, remove, want)
			}
			var parsed struct {
				Title string
				Other struct {
					Enabled bool
				}
			}
			if _, err := toml.Decode(string(after), &parsed); err != nil {
				t.Fatalf("cleaned Codex config is invalid TOML: %v\n%s", err, after)
			}
			if parsed.Title != "keep" || !parsed.Other.Enabled {
				t.Fatalf("cleaned foreign Codex values = %#v", parsed)
			}
		})
	}
}

func TestRemoveCodexConfigRefusesOperatorTextAfterBlock(t *testing.T) {
	block := strings.Join(
		[]string{codexBegin, codexTable, `command = "just-mcp-work"`, codexEnd},
		"\n",
	)
	key := `token = "s3cret"`
	for _, testCase := range []struct {
		name   string
		before string
		// refusedLine is the line the error names; 0 means removal goes ahead.
		refusedLine int
	}{
		{name: "key", before: block + "\n" + key + "\n", refusedLine: 5},
		{
			name:        "key after comment and blank line",
			before:      block + "\n# note\n\n" + key + "\n",
			refusedLine: 7,
		},
		{
			name:        "CRLF",
			before:      strings.ReplaceAll(block, "\n", "\r\n") + "\r\n" + key + "\r\n",
			refusedLine: 5,
		},
		{
			name:        "end marker tail",
			before:      block + " [other] " + key + "\n" + key + "\n",
			refusedLine: 4,
		},
		{
			name:        "non-breaking space after end marker",
			before:      block + "\u00a0\n[other]\n",
			refusedLine: 4,
		},
		{
			name:        "key the preceding table also holds",
			before:      "[other]\n" + `token = "keep"` + "\n" + block + "\n" + key + "\n",
			refusedLine: 7,
		},
		{
			name:   "array table after comment and blank line",
			before: block + "\n# note\n\n[[other]]\n" + key + "\n",
		},
		{name: "blank end marker tail", before: block + " \t\n[other]\n" + key + "\n"},
		{name: "comment end marker tail", before: block + " # note\n[other]\n" + key + "\n"},
		{name: "end of file", before: `title = "keep"` + "\n" + block},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, _, err := removeCodexConfig([]byte(testCase.before))
			if testCase.refusedLine == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			want := fmt.Sprintf("line %d ", testCase.refusedLine)
			if err == nil || !strings.Contains(err.Error(), want) ||
				strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("removeCodexConfig() error = %v, want %q without the value", err, want)
			}
		})
	}
}

func TestApplyCleanupRefusesOperatorKeyAfterManagedTOMLBlock(t *testing.T) {
	for _, testCase := range []struct {
		agent     string
		path      string
		errorPath string
	}{
		{agent: "codex", path: codexConfig, errorPath: filepath.FromSlash(codexConfig)},
		{agent: "grok", path: ".grok/config.toml", errorPath: ".grok/config.toml"},
	} {
		t.Run(testCase.agent, func(t *testing.T) {
			root := t.TempDir()
			options := nativeTestOptions(t, root, testCase.agent)
			if _, err := Apply(options); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, testCase.path)
			before := append(readTestFile(t, path), []byte(`token = "s3cret"`+"\n")...)
			writeTestFile(t, path, before)

			options.WriteMCPConfig = false
			_, err := Apply(options)
			want := fmt.Sprintf("line %d after", bytes.Count(before, []byte("\n")))
			if err == nil || !strings.Contains(err.Error(), testCase.errorPath) ||
				!strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "s3cret") {
				t.Fatalf("Apply() error = %v, want %s and %q without the value",
					err, testCase.errorPath, want)
			}
			if after := readTestFile(t, path); !bytes.Equal(after, before) {
				t.Fatalf("refused cleanup changed %s:\n%s", testCase.path, after)
			}
		})
	}
}

func TestApplyDryRunPlansCleanupWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	modes := testRunnerModes(t)
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude", "codex", "cursor", "copilot", "windsurf"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        modes,
		ClaudePermissions:  ClaudePermissionsYes,
	}); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		filepath.Join(dir, "CLAUDE.md"),
		filepath.Join(dir, "AGENTS.md"),
		filepath.Join(dir, ".cursor/rules/just-mcp-work.mdc"),
		filepath.Join(dir, ".github/copilot-instructions.md"),
		filepath.Join(dir, ".windsurfrules"),
		filepath.Join(dir, mcpConfig),
		filepath.Join(dir, codexConfig),
		filepath.Join(dir, claudeSettings),
		resolvedTestPath(t, filepath.Join(dir, guideFile)),
		policy.Path(dir),
		resolvedTestPath(t, filepath.Join(dir, manifestFile)),
	}
	before := make(map[string][]byte, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = data
	}
	confirmed := false
	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude", "codex"},
		DryRun:             true,
		WriteMCPConfig:     false,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        modes,
		ClaudePermissions:  ClaudePermissionsAsk,
		Confirm: func(ShellPermission, string, string) (bool, error) {
			confirmed = true
			return true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if confirmed {
		t.Fatal("dry run asked for confirmation")
	}
	if !strings.Contains(strings.Join(result.Diffs, "\n"), "+++ /dev/null") {
		t.Fatalf("dry-run diffs do not report deletions: %#v", result.Diffs)
	}
	for path, want := range before {
		data, readErr := os.ReadFile(path)
		if readErr != nil || !slices.Equal(data, want) {
			t.Fatalf("dry run changed %s: %v", path, readErr)
		}
	}
}

func TestApplyDryRunDistinguishesEmptyExistingFromMissingAgentFile(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		exists bool
	}{
		{name: "existing empty", exists: true},
		{name: "missing"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "AGENTS.md")
			if testCase.exists {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{"codex"}, DryRun: true,
				AIFamilies:  testAIFamilies(),
				RunnerModes: testRunnerModes(t),
			})
			if err != nil {
				t.Fatal(err)
			}
			diff := resultDiffForPath(t, result, path)
			beforePath := "/dev/null"
			if testCase.exists {
				beforePath = path
			}
			wantPrefix := "--- " + beforePath + "\n+++ " + path + "\n"
			if !strings.HasPrefix(diff, wantPrefix) {
				t.Fatalf("agent diff = %q, want prefix %q", diff, wantPrefix)
			}
			info, statErr := os.Stat(path)
			if testCase.exists {
				if statErr != nil || info.Size() != 0 {
					t.Fatalf("dry run changed existing empty file: %v, %#v", statErr, info)
				}
			} else if !os.IsNotExist(statErr) {
				t.Fatalf("dry run created missing file: %v", statErr)
			}
		})
	}
}

func TestApplyPreflightsEverySurfaceBeforeWriting(t *testing.T) {
	dir := t.TempDir()
	agentPath := filepath.Join(dir, "AGENTS.md")
	want := []byte("# Existing\n")
	if err := os.WriteFile(agentPath, want, 0o600); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(dir, claudeSettings)
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"claude", "codex"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	})
	if err == nil || !strings.Contains(err.Error(), "decode existing .claude/settings.json") {
		t.Fatalf("Apply error = %v, want malformed later target", err)
	}
	data, readErr := os.ReadFile(agentPath)
	if readErr != nil || !slices.Equal(data, want) {
		t.Fatalf("agent file changed before preflight completed: %q, %v", data, readErr)
	}
	if _, statErr := os.Stat(policy.Path(dir)); !os.IsNotExist(statErr) {
		t.Fatalf("policy was written before preflight completed: %v", statErr)
	}
}

func TestApplyReportsPolicyAfterManagedConfigurations(t *testing.T) {
	dir := t.TempDir()
	result, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"claude"},
			WriteMCPConfig:     true,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			ClaudePermissions:  ClaudePermissionsYes,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(dir, "CLAUDE.md"),
		filepath.Join(dir, mcpConfig),
		resolvedTestPath(t, filepath.Join(dir, codexConfig)),
		resolvedTestPath(t, filepath.Join(dir, claudeSettings)),
		resolvedTestPath(t, filepath.Join(dir, guideFile)),
		resolvedTestPath(t, filepath.Join(dir, manifestFile)),
		policy.Path(dir),
	}
	if !slices.Equal(result.Paths, want) {
		t.Fatalf("Apply() paths = %#v, want %#v", result.Paths, want)
	}
}

func TestApplyWriteFailureLeavesPreviousPolicyUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file write permissions are not enforced consistently on Windows")
	}
	dir := t.TempDir()
	previous := validatedTestRunnerModes(
		t,
		[]runner.Selection{
			{Name: "just", Mode: runner.ModeAll},
			{Name: "go", Mode: runner.ModeDisabled},
		},
	)
	if err := policy.Save(dir, previous, policy.Exclusions{}, policy.ShellEnabled); err != nil {
		t.Fatal(err)
	}
	policyPath := policy.Path(dir)
	before, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(dir, "AGENTS.md")
	if writeErr := os.WriteFile(agentPath, []byte("# Existing\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if chmodErr := os.Chmod(agentPath, 0o444); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	t.Cleanup(func() {
		if chmodErr := os.Chmod(agentPath, 0o600); chmodErr != nil {
			t.Errorf("restore agent instruction permissions: %v", chmodErr)
		}
	})
	widened := validatedTestRunnerModes(
		t,
		[]runner.Selection{
			{Name: "just", Mode: runner.ModeAll},
			{Name: "go", Mode: runner.ModeAll},
		},
	)
	_, err = Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        widened,
	})
	if err == nil || !strings.Contains(err.Error(), agentPath) {
		t.Fatalf("Apply() error = %v, want write failure for %s", err, agentPath)
	}
	after, readErr := os.ReadFile(policyPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !slices.Equal(after, before) {
		t.Fatalf("policy changed after an earlier write failed: before %q, after %q", before, after)
	}
}

func TestApplyEditsCountsOriginalPlanPrefix(t *testing.T) {
	for failAt := 1; failAt <= 5; failAt++ {
		t.Run(fmt.Sprintf("prefix=%d", failAt), func(t *testing.T) {
			root := t.TempDir()
			removed := filepath.Join(root, "removed")
			blocker := filepath.Join(root, "not-a-directory")
			writeTestFile(t, removed, []byte("old"))
			writeTestFile(t, blocker, []byte("blocker"))
			callbackErr := errors.New("apply callback failed")
			edits := []plannedEdit{
				{},
				{path: filepath.Join(root, "first"), changed: true, after: []byte("new"), mode: 0o600},
				{path: removed, changed: true, remove: true},
				{path: filepath.Join(root, "callback"), changed: true, apply: func() error {
					if failAt == 3 {
						return callbackErr
					}
					return nil
				}},
				{path: filepath.Join(root, "last"), changed: true, after: []byte("new"), mode: 0o600},
			}
			switch failAt {
			case 1, 4:
				edits[failAt].path = filepath.Join(blocker, "child")
			case 2:
				edits[failAt].path = filepath.Join(root, "absent")
			}
			applied, err := applyEdits(edits)
			if applied != failAt || (err != nil) != (failAt < len(edits)) {
				t.Fatalf("applied prefix = %d, %v, want %d", applied, err, failAt)
			}
			if failAt == 3 && !errors.Is(err, callbackErr) {
				t.Errorf("callback error = %v, want original error", err)
			}
			if failAt > 2 {
				if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("completed deletion missing from prefix: %v", err)
				}
			}
		})
	}
}

func TestApplyReturnsCompletedPrefixOnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file write permissions are not enforced consistently on Windows")
	}
	root := resolvedTestPath(t, t.TempDir())
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o750); err != nil {
		t.Fatal(err)
	}
	anchor := filepath.Join(root, ".mcp.json")
	config := filepath.Join(root, ".codex", "config.toml")
	writeTestFile(t, anchor, []byte("{}\n"))
	writeTestFile(t, policy.Path(root), []byte("{}\n"))
	writeTestFile(t, config, []byte("# Operator config\n"))
	if err := os.Chmod(config, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(config, 0o600); err != nil {
			t.Error(err)
		}
	})
	options := instructionTargetTestOptions(t, project, InstructionsTargetProject, []string{"codex"})
	options.WriteMCPConfig = true
	result, err := Apply(options)
	if err == nil || !strings.Contains(err.Error(), config) {
		t.Fatalf("Apply = %v, want config write error", err)
	}
	if string(readTestFile(t, anchor)) == "{}\n" {
		t.Fatal("ancestor MCP config was not written before failure")
	}
	if !result.ScopeAboveDir || result.Scope != root ||
		!slices.Equal(result.OutsideDir, []string{anchor}) {
		t.Errorf("partial outside-dir result = %#v, want ancestor MCP config only", result)
	}
	if len(result.Paths) != 2 || !containsPath(result.Paths, anchor) ||
		containsPath(result.Paths, config) || len(result.Diffs) != len(result.Paths) {
		t.Errorf("partial edits = %#v, want instructions and ancestor MCP config", result)
	}
}

func TestApplyPlanningFailureLeavesWorkspaceUntouched(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".claude"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"claude"},
			WriteMCPConfig:     true,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			ClaudePermissions:  ClaudePermissionsYes,
		},
	)
	if err == nil {
		t.Fatal("Apply() error = nil, want Claude settings planning failure")
	}
	if _, statErr := os.Stat(policy.Path(dir)); !os.IsNotExist(statErr) {
		t.Fatalf("policy was written before planning completed: %v", statErr)
	}
}

func TestApplyReplacesMalformedPolicy(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(policy.Path(dir), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"codex"},
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		},
	); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	loaded, err := policy.Load(dir)
	if err != nil {
		t.Fatalf("Load() repaired policy error = %v", err)
	}
	if !loaded.Found {
		t.Fatal("Load() repaired policy Found = false, want true")
	}
}

func writeAgentInitWorktreeMarkers(
	t *testing.T,
	mainDir string,
	worktreeDir string,
	name string,
) {
	t.Helper()
	entryDir := filepath.Join(mainDir, ".git", "worktrees", name)
	for path, contents := range map[string]string{
		filepath.Join(mainDir, ".git", "config"): "[core]\n bare = false\n",
		filepath.Join(entryDir, "gitdir"):        filepath.Join(worktreeDir, ".git") + "\n",
		filepath.Join(worktreeDir, ".git"):       "gitdir: " + entryDir + "\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func resolvedTestPath(t *testing.T, path string) string {
	t.Helper()
	resolvedDirectory, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(resolvedDirectory, filepath.Base(path))
}

// TestPromptDescribesTheTokenSavingContract keeps the two halves of the contract
// in the served instructions: output likely to stay unread goes through JMW, and
// everything else runs directly.
func TestPromptDescribesTheTokenSavingContract(t *testing.T) {
	shared := []string{
		"just-mcp-work (JMW)",
		"save tokens",
		"only where the output is likely to stay unread",
		"USE JMW WHEN",
		"other long or noisy runs",
		"A run failed and you look for the reason in its logs",
		"RUN EVERYTHING ELSE DIRECTLY",
		"Nothing notifies you when a background run finishes",
		"does not stop its run",
		"delegate",
		"run_task",
		"status: running",
		"start_task",
		"wait_run",
		"get_run_status",
		"status: ok is the answer",
		"stdout_tail",
		"stderr_tail",
		"search the complete log with your own tools: stdout_path and stderr_path name it",
		"use search_run_logs before paging get_run_logs",
		"Leave tail_bytes out",
		"it sends 4096 for a failed run and nothing for a successful or a running one",
		"List a project's tasks once",
		"first 160 runes",
		"first description line",
		"names, name_prefix, and query are mutually exclusive",
		"limit defaults to 50 and has a maximum of 200",
		"when truncated is true, continue with next_cursor and unchanged inputs",
		"withheld it through a runner mode",
		"Never recreate or run such a task through a shell path.",
	}
	byMode := map[policy.Shell][]string{
		policy.ShellEnabled: {
			"run_shell_command",
			"define_shell_block",
			"block_id",
			"argv blocks bypass the shell",
			"arguments is accepted only with an argv block_id",
			"without quoting, splitting, expansion, or other shell handling",
			"working_directory",
			"stdout_format: json",
			"into stdout_json after a run that reached the end of its output",
			"stdout_json_error",
			"integer outside 2^53 would reach you with different digits",
			"a successful shell command shows its whole output when both streams together hold at " +
				"most 512 bytes",
			"only for long or noisy ad-hoc commands",
			"with the environment the server was started with",
			"That is not your interactive shell",
		},
		policy.ShellDisabled: {
			"nothing for a successful or a running one.",
		},
	}
	// Wanting output is a reason to run a command directly, not through JMW.
	const contradiction = "You need trailing output"
	for _, shell := range testShellModes() {
		prompt := mustPrompt(t, aiprofile.Profile{}, false, "", shell)
		flat := strings.Join(strings.Fields(prompt), " ")
		for _, expected := range append(slices.Clone(shared), byMode[shell]...) {
			if !strings.Contains(flat, expected) {
				t.Errorf("Prompt (%s) does not mention %q", shell, expected)
			}
		}
		if strings.Contains(flat, contradiction) {
			t.Errorf("Prompt (%s) sends output that will be read through JMW: %q", shell, contradiction)
		}
		for other, terms := range byMode {
			if other == shell {
				continue
			}
			for _, term := range terms {
				if strings.Contains(flat, term) {
					t.Errorf("Prompt (%s) mentions the %s-mode term %q", shell, other, term)
				}
			}
		}
	}
}

// TestManagedBlockCarriesTheSameContract keeps the block written into AGENTS.md
// and CLAUDE.md on the same rule as the served prompt, without repeating it in
// full: the block is read by agents that may not have the server attached yet.
func TestManagedBlockCarriesTheSameContract(t *testing.T) {
	byMode := map[policy.Shell][]string{
		policy.ShellEnabled: {
			"through run_shell_command, start_shell_command, or another shell path.",
			"The shell tools are for long or noisy ad-hoc commands",
		},
		policy.ShellDisabled: {
			"recreate or run such a task through a shell path.",
		},
	}
	for _, shell := range testShellModes() {
		flat := strings.Join(strings.Fields(mustShellModeText(t, managedBlockText, shell)), " ")
		for _, expected := range append([]string{
			"list_tasks -> run_task/start_task",
			"where you will likely not read the output",
			"Run everything else directly.",
			"set tail_bytes in the same call only when you need its output",
			"search the complete log at the path the receipt names, or with search_run_logs",
			"sub-agents",
			"withheld it through a runner mode",
		}, byMode[shell]...) {
			if !strings.Contains(flat, expected) {
				t.Errorf("managed block (%s) does not mention %q: %s", shell, expected, flat)
			}
		}
	}
}

func TestFullManagedBlockRemainsByteIdentical(t *testing.T) {
	const want = `This workspace uses just-mcp-work (JMW) for its runnable tasks; the JMW MCP
server itself carries the full usage rules. Core rule: JMW is there to save
tokens, so use it where you will likely not read the output: build, test, lint,
format, and check/verify gates, other long or noisy runs, and the logs of a
failed run. Run everything else directly. Run a task with list_tasks ->
run_task/start_task and trust its receipt instead of re-reading the log of a
successful run; set tail_bytes in the same call only when you need its output.
When the tail of a failed run does not explain the failure, search the complete
log at the path the receipt names, or with search_run_logs. Pass the same rule
on to sub-agents and other executors. A task may be absent because the operator
withheld it through a runner mode; never recreate or run such a task through
run_shell_command, start_shell_command, or another shell path. The shell tools
are for long or noisy ad-hoc commands outside the discovered or withheld task
surfaces.`
	if got := mustShellModeText(t, managedBlockText, policy.ShellEnabled); got != want {
		t.Fatalf("enabled managedBlockText changed bytes:\ngot:  %q\nwant: %q", got, want)
	}
	const wantBetaPointer = `This workspace beta-tests just-mcp-work (JMW) itself.`
	const wantBeta = wantBetaPointer + ` Report any JMW bug, friction,
missing capability, or improvement that would help you work better. Include the
relevant tool call, command, or error. Keep the report separate from your findings
about the project. Tell the user and stop there - do not open issues and do not
send the report anywhere.`
	if betaTestManagedBlockText != wantBeta {
		t.Fatalf(
			"betaTestManagedBlockText changed bytes:\ngot:  %q\nwant: %q",
			betaTestManagedBlockText,
			wantBeta,
		)
	}
	wantBlock := beginMarker + "\n" + want + "\n" + endMarker + "\n"
	if got := mustCanonicalBlock(t, false, false, policy.ShellEnabled); got != wantBlock {
		t.Fatalf("full canonical block changed bytes:\ngot:  %q\nwant: %q", got, wantBlock)
	}
	wantBetaBlock := beginMarker + "\n" + want + "\n\n" + wantBeta + "\n" + endMarker + "\n"
	if got := mustCanonicalBlock(t, true, false, policy.ShellEnabled); got != wantBetaBlock {
		t.Fatalf("full beta canonical block changed bytes:\ngot:  %q\nwant: %q", got, wantBetaBlock)
	}
}

func TestPointerManagedBlockIsTheFullBlockPrefix(t *testing.T) {
	const want = `This workspace uses just-mcp-work (JMW) for its runnable tasks; the JMW MCP
server itself carries the full usage rules.`
	if pointerBlockText != want {
		t.Fatalf("pointerBlockText = %q, want %q", pointerBlockText, want)
	}
	for _, shell := range testShellModes() {
		if full := mustShellModeText(t, managedBlockText, shell); !strings.HasPrefix(
			full,
			pointerBlockText+" ",
		) {
			t.Fatalf("%s managedBlockText does not extend pointerBlockText: %q", shell, full)
		}
	}
	const wantBeta = `This workspace beta-tests just-mcp-work (JMW) itself.`
	if betaTestPointerBlockText != wantBeta {
		t.Fatalf("betaTestPointerBlockText = %q, want %q", betaTestPointerBlockText, wantBeta)
	}
	if !strings.HasPrefix(betaTestManagedBlockText, betaTestPointerBlockText+" ") {
		t.Fatalf(
			"betaTestManagedBlockText does not extend betaTestPointerBlockText: %q",
			betaTestManagedBlockText,
		)
	}
	wantBlock := beginMarker + "\n" + pointerBlockText + "\n\n" +
		betaTestPointerBlockText + "\n" + endMarker + "\n"
	wantPlainBlock := beginMarker + "\n" + pointerBlockText + "\n" + endMarker + "\n"
	// The pointer form names no tool, so it is the same block in both shell modes.
	for _, shell := range testShellModes() {
		if got := mustCanonicalBlock(t, true, true, shell); got != wantBlock {
			t.Fatalf("%s pointer canonical block = %q, want %q", shell, got, wantBlock)
		}
		if got := mustCanonicalBlock(t, false, true, shell); got != wantPlainBlock {
			t.Fatalf("%s plain pointer canonical block = %q, want %q", shell, got, wantPlainBlock)
		}
	}
}

func TestBetaTestManagedBlockCarriesTheFeedbackContract(t *testing.T) {
	flat := strings.Join(strings.Fields(betaTestManagedBlockText), " ")
	for _, expected := range []string{
		"JMW bug, friction, missing capability, or improvement",
		"relevant tool call, command, or error",
		"separate from your findings about the project",
		"Tell the user and stop there",
		"do not open issues and do not send the report anywhere",
	} {
		if !strings.Contains(flat, expected) {
			t.Errorf("beta test managed block does not mention %q: %s", expected, flat)
		}
	}
}

// TestPromptAndManagedBlockShareTheContract holds the served instructions and
// the written block to one list of terms. The two texts are worded for
// different readers, so nothing but a shared check keeps them from drifting
// into two different rules.
func TestPromptAndManagedBlockShareTheContract(t *testing.T) {
	shared := []string{
		serverName + " (JMW)",
		"save tokens",
		"list_tasks",
		"run_task",
		"start_task",
		"tail_bytes",
		"search_run_logs",
		"other long or noisy runs",
		"withheld it through a runner mode",
		"shell path",
	}
	// The retired rule sent every command through JMW unless its output was huge.
	const retired = "too large for a tail"
	guidePath := filepath.Join(t.TempDir(), guideFile)
	for _, shell := range testShellModes() {
		for name, text := range map[string]string{
			"plain prompt": strings.Join(
				strings.Fields(mustPrompt(t, aiprofile.Profile{}, false, "", shell)),
				" ",
			),
			"beta prompt": strings.Join(
				strings.Fields(mustPrompt(t, aiprofile.Profile{}, true, "", shell)),
				" ",
			),
			"managed block": strings.Join(
				strings.Fields(mustShellModeText(t, managedBlockText, shell)),
				" ",
			),
		} {
			for _, expected := range shared {
				if !strings.Contains(text, expected) {
					t.Errorf("%s (%s) does not carry the shared term %q", name, shell, expected)
				}
			}
			if strings.Contains(text, retired) {
				t.Errorf("%s (%s) retains the retired rule %q", name, shell, retired)
			}
		}
		short := strings.Join(
			strings.Fields(mustPrompt(t, aiprofile.Profile{}, false, guidePath, shell)),
			" ",
		)
		for _, expected := range []string{
			"other long or noisy runs",
			"withheld it through a runner mode",
			"shell path",
		} {
			if !strings.Contains(short, expected) {
				t.Errorf("short prompt (%s) does not carry the shared term %q", shell, expected)
			}
		}
		if strings.Contains(short, retired) {
			t.Errorf("short prompt (%s) retains the retired rule %q", shell, retired)
		}
	}
}

func TestPromptSelectsBetaTestContract(t *testing.T) {
	guidePath := filepath.Join(t.TempDir(), guideFile)
	profile := mustParseAIProfile(t, "codex")
	prefix := fmt.Sprintf(
		profilePromptText,
		profile.Family,
		profile.ID,
		profile.Version,
		profile.Transport,
	) + "\n\n"
	for _, shell := range testShellModes() {
		full := mustShellModeText(t, promptText, shell)
		short := fmt.Sprintf(mustShellModeText(t, shortPromptText, shell), guidePath)
		for _, test := range []struct {
			want           string
			name           string
			agentGuidePath string
			betaTest       bool
		}{
			{name: "full", want: prefix + full},
			{
				name:           "short",
				agentGuidePath: guidePath,
				want:           prefix + short,
			},
			{
				name:     "full beta",
				betaTest: true,
				want: prefix + full + "\n\nBETA TEST FEEDBACK\n" +
					betaTestManagedBlockText,
			},
			{
				name:           "short beta",
				betaTest:       true,
				agentGuidePath: guidePath,
				want: prefix + short +
					"\n\nBETA TEST FEEDBACK\n" + betaTestManagedBlockText,
			},
		} {
			t.Run(string(shell)+"/"+test.name, func(t *testing.T) {
				if got := mustPrompt(
					t,
					profile,
					test.betaTest,
					test.agentGuidePath,
					shell,
				); got != test.want {
					t.Fatalf(
						"Prompt(%t, %q, %s) = %q, want %q",
						test.betaTest,
						test.agentGuidePath,
						shell,
						got,
						test.want,
					)
				}
			})
		}
	}
}

func TestPromptProfileSnapshotsShareTheCommonContract(t *testing.T) {
	profiles := []struct {
		profile aiprofile.Profile
		name    string
		want    string
	}{
		{
			name: "no profile",
			want: `<COMMON>`,
		},
		{
			name:    "codex",
			profile: mustParseAIProfile(t, "codex"),
			want: `AI PROFILE
family: codex
profile_id: jmw/codex
profile_version: 1
transport: mcp-stdio

<COMMON>`,
		},
		{
			name:    "claude",
			profile: mustParseAIProfile(t, "claude"),
			want: `AI PROFILE
family: claude
profile_id: jmw/claude
profile_version: 1
transport: mcp-stdio

<COMMON>`,
		},
	}

	for _, shell := range testShellModes() {
		common := mustShellModeText(t, promptText, shell)
		for _, test := range profiles {
			t.Run(string(shell)+"/"+test.name, func(t *testing.T) {
				got := mustPrompt(t, test.profile, false, "", shell)
				if count := strings.Count(got, common); count != 1 {
					t.Fatalf("common contract count = %d, want 1", count)
				}
				got = strings.Replace(got, common, "<COMMON>", 1)
				if got != test.want {
					t.Fatalf("profile snapshot = %q, want %q", got, test.want)
				}
			})
		}
	}
}

func mustParseAIProfile(t *testing.T, value string) aiprofile.Profile {
	t.Helper()
	profile, err := aiprofile.Parse(value)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func testShellModes() []policy.Shell {
	return []policy.Shell{policy.ShellEnabled, policy.ShellDisabled}
}

// testShellPermission is the shell permission a fixture gives a shell mode:
// ask for the enabled mode, and none for the disabled mode, which has no shell
// permission.
func testShellPermission(shell policy.Shell) ShellPermission {
	if shell == policy.ShellEnabled {
		return ShellPermissionAsk
	}
	return ""
}

func mustShellModeText(t *testing.T, text string, shell policy.Shell) string {
	t.Helper()
	rendered, err := shellModeText(text, shell)
	if err != nil {
		t.Fatal(err)
	}
	return rendered
}

func mustPrompt(
	t *testing.T,
	profile aiprofile.Profile,
	betaTest bool,
	agentGuidePath string,
	shell policy.Shell,
) string {
	t.Helper()
	prompt, err := Prompt(profile, betaTest, agentGuidePath, shell)
	if err != nil {
		t.Fatal(err)
	}
	return prompt
}

func mustCanonicalBlock(
	t *testing.T,
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
) string {
	t.Helper()
	block, err := canonicalBlock(betaTest, pointerInstructions, shell)
	if err != nil {
		t.Fatal(err)
	}
	return block
}

func mustInstructionBlockDigest(
	t *testing.T,
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
) string {
	t.Helper()
	digest, err := instructionBlockDigest(betaTest, pointerInstructions, shell)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

// TestEnabledTextsKeepTheirBytes pins the enabled renders. Their bytes are every
// workspace's instructions, guide and recorded digests, so a new digest here
// must come from a deliberate change of the text, never from a side effect.
func TestEnabledTextsKeepTheirBytes(t *testing.T) {
	for name, test := range map[string]struct {
		text string
		want string
	}{
		"promptText": {
			text: promptText,
			want: "689f68828c6f62e058438af17708d69def0d787872dcf49000fba019657ba0bf",
		},
		"shortPromptText": {
			text: shortPromptText,
			want: "a33b2e85888e89a6f11d6b4e1456c63a34b68976d06d9b8400f361400e32ed7a",
		},
		"managedBlockText": {
			text: managedBlockText,
			want: "5b4631be902158d2ed02019a77217f24f5263677a86bb8d1ca09a49c304ee280",
		},
		"pointerBlockText": {
			text: pointerBlockText,
			want: "c90963ddaa12aa67ef4c93d9a65113646e7c6cab7dde13c50334befd49fbaa2a",
		},
	} {
		sum := sha256.Sum256([]byte(mustShellModeText(t, test.text, policy.ShellEnabled)))
		if got := hex.EncodeToString(sum[:]); got != test.want {
			t.Errorf("enabled %s sha256 = %s, want %s", name, got, test.want)
		}
	}
}

// TestDisabledTextsDoNotDescribeTheShellTools holds every generated text a
// disabled workspace can serve or write to the rule that it names no shell tool
// and none of their parameters, while it keeps the withheld-task rule and
// wraps within the enabled text's longest line.
func TestDisabledTextsDoNotDescribeTheShellTools(t *testing.T) {
	guidePath := filepath.Join(t.TempDir(), guideFile)
	texts := map[string]struct{ enabled, disabled string }{
		"guide": {
			enabled:  mustShellModeText(t, promptText, policy.ShellEnabled),
			disabled: mustShellModeText(t, promptText, policy.ShellDisabled),
		},
	}
	for _, betaTest := range []bool{false, true} {
		for _, guide := range []string{"", guidePath} {
			for _, profile := range []aiprofile.Profile{{}, mustParseAIProfile(t, "codex")} {
				name := fmt.Sprintf(
					"prompt beta=%t short=%t profile=%t",
					betaTest,
					guide != "",
					profile.Declared(),
				)
				texts[name] = struct{ enabled, disabled string }{
					enabled:  mustPrompt(t, profile, betaTest, guide, policy.ShellEnabled),
					disabled: mustPrompt(t, profile, betaTest, guide, policy.ShellDisabled),
				}
			}
		}
		for _, pointer := range []bool{false, true} {
			name := fmt.Sprintf("block beta=%t pointer=%t", betaTest, pointer)
			texts[name] = struct{ enabled, disabled string }{
				enabled:  mustCanonicalBlock(t, betaTest, pointer, policy.ShellEnabled),
				disabled: mustCanonicalBlock(t, betaTest, pointer, policy.ShellDisabled),
			}
		}
	}
	for name, test := range texts {
		maxWidth := 0
		for line := range strings.SplitSeq(test.enabled, "\n") {
			maxWidth = max(maxWidth, len(line))
		}
		text := test.disabled
		for i, line := range strings.Split(text, "\n") {
			if len(line) > maxWidth {
				t.Errorf(
					"disabled %s line %d has %d columns, enabled maximum is %d: %s",
					name,
					i+1,
					len(line),
					maxWidth,
					line,
				)
			}
		}
		for _, forbidden := range []string{
			"define_shell_block",
			"run_shell_command",
			"start_shell_command",
			"shell_command",
			"block_id",
			"stdout_format",
			"stdout_json",
			"argv",
			"working_directory",
			"The shell tools are",
			"interactive shell",
			"shell-tool",
			"{{",
		} {
			if strings.Contains(text, forbidden) {
				t.Errorf("disabled %s names %q:\n%s", name, forbidden, text)
			}
		}
		if strings.HasPrefix(name, "block") && strings.Contains(name, "pointer=true") {
			continue
		}
		flat := strings.Join(strings.Fields(text), " ")
		for _, withheld := range []string{
			"withheld it through a runner mode",
			"through a shell path.",
		} {
			if !strings.Contains(flat, withheld) {
				t.Errorf("disabled %s lost the withheld-task rule %q:\n%s", name, withheld, text)
			}
		}
	}
}

func TestShellModeTextRefusesAModeItDoesNotKnow(t *testing.T) {
	for _, shell := range []policy.Shell{"", "on"} {
		if _, err := shellModeText(promptText, shell); err == nil ||
			!strings.Contains(err.Error(), "validate shell mode") {
			t.Errorf("shellModeText(%q) error = %v, want a shell-mode refusal", shell, err)
		}
		if _, err := Prompt(aiprofile.Profile{}, false, "", shell); err == nil {
			t.Errorf("Prompt(%q) error = nil, want a shell-mode refusal", shell)
		}
		if _, err := canonicalBlock(false, true, shell); err == nil {
			t.Errorf("canonicalBlock(pointer, %q) error = nil, want a shell-mode refusal", shell)
		}
		if _, err := instructionBlockDigest(false, false, shell); err == nil {
			t.Errorf("instructionBlockDigest(%q) error = nil, want a shell-mode refusal", shell)
		}
	}
}

// TestShortPromptCarriesTheAlwaysOnContract bounds the text every session pays
// for. A 128-byte guide path is the representative allowance; the 1200-byte
// product budget leaves 76 bytes for wording or path growth. Runtime does not
// reject longer paths.
func TestShortPromptCarriesTheAlwaysOnContract(t *testing.T) {
	const (
		maxPromptBytes       = 1200
		guidePathBudgetBytes = 128
	)
	guidePath := "/" + strings.Repeat("w", guidePathBudgetBytes-1)
	byMode := map[policy.Shell][]string{
		policy.ShellEnabled: {
			"run_shell_command, start_shell_command, or another shell path.",
			"tail_bytes semantics, receipt fields, and shell-tool details are in",
		},
		policy.ShellDisabled: {
			"never recreate or run it through a shell path.",
			"tail_bytes semantics, and receipt fields are in",
		},
	}
	for _, shell := range testShellModes() {
		// A declared profile adds its header to the text a session pays for, so the
		// budget holds for every family a generated configuration can declare.
		for _, family := range aiprofile.Declarable() {
			profile := mustParseAIProfile(t, string(family))
			profiled := mustPrompt(t, profile, false, guidePath, shell)
			if len(profiled) > maxPromptBytes {
				t.Fatalf(
					"short %s %s prompt length with a %d-byte guide path = %d, want at most %d; "+
						"shorten the wording rather than the path budget",
					shell,
					family,
					guidePathBudgetBytes,
					len(profiled),
					maxPromptBytes,
				)
			}
		}
		prompt := mustPrompt(t, aiprofile.Profile{}, false, guidePath, shell)
		for _, expected := range append([]string{
			"JMW is this workspace's task runner",
			"saves context budget",
			"list_tasks with a project_path from list_projects, then run_task or start_task.",
			"Trust a green receipt; do not fetch logs of a successful run.",
			"read stdout_tail/stderr_tail, then the logs at the receipt's paths.",
			"Use it where you will likely not read the output",
			"Run everything else directly.",
			"nothing reports completion: call wait_run; never launch the task twice.",
			"withheld it through a runner mode",
			"sub-agents and other executors.",
			guidePath,
			"read it when working with tasks.",
		}, byMode[shell]...) {
			if !strings.Contains(prompt, expected) {
				t.Errorf("short %s prompt does not mention %q: %s", shell, expected, prompt)
			}
		}
	}
}

func TestPromptKeepsWindowsGuidePathVerbatim(t *testing.T) {
	const guidePath = `C:\Users\me\ws\.just-mcp-work\guide.txt`
	prompt := mustPrompt(t, aiprofile.Profile{}, false, guidePath, policy.ShellEnabled)
	if !strings.Contains(prompt, guidePath) {
		t.Fatalf("short prompt does not contain raw Windows guide path %q: %s", guidePath, prompt)
	}
	if strings.Contains(prompt, `C:\\Users`) {
		t.Fatalf("short prompt escaped Windows guide path separators: %s", prompt)
	}
}

// TestPromptDelimitsAGuidePathContainingSpaces keeps the pointer parseable. The
// path is served raw, so only the quotes around it say where it ends; a home
// directory with a space in it is ordinary on macOS and Windows.
func TestPromptDelimitsAGuidePathContainingSpaces(t *testing.T) {
	const guidePath = "/Users/me/My Projects/app/.just-mcp-work/guide.txt"
	for _, shell := range testShellModes() {
		if prompt := mustPrompt(t, aiprofile.Profile{}, false, guidePath, shell); !strings.Contains(
			prompt,
			`"`+guidePath+`";`,
		) {
			t.Fatalf(
				"short %s prompt does not delimit a guide path containing spaces: %s",
				shell,
				prompt,
			)
		}
	}
}

func TestPromptReferenceCarriesMovedToolDetails(t *testing.T) {
	byMode := map[policy.Shell][]string{
		policy.ShellEnabled: {
			"write_scope on run_task, start_task, run_shell_command, and start_shell_command " +
				"restricts a run's writes to listed paths relative to the root of the Git checkout " +
				"the run works in, a linked worktree included, or to the server root outside any checkout;",
			"task_timeout_ms on run_task, start_task, run_shell_command, and start_shell_command overrides",
			"Task and shell execution",
			"working_directory is relative to the server root or absolute inside the workspace, " +
				"and defaults to the server root.",
			"argv blocks bypass the shell",
			"arguments is accepted only with an argv block_id",
			"carries the full argv of that run, starting with the argv the block fixed",
			"parses the command line by its own rules",
			"stdout_format: json parses stdout up to 65536 bytes",
			"ended cancelled, timeout, or spawn_error is not parsed",
			"withholds stdout_json when a JSON integer outside 2^53",
		},
		policy.ShellDisabled: {
			"write_scope on run_task and start_task restricts a run's writes to listed paths " +
				"relative to the root of the Git checkout the run works in, a linked worktree " +
				"included, or to the server root outside any checkout;",
			"task_timeout_ms on run_task and start_task overrides",
			"Task execution",
			"through a shell path. Run data",
		},
	}
	shared := []string{
		"omitted leaves it unrestricted, empty errors; JMW adds the temp directory and, " +
			"for agent tasks, the agent state directory; get_run returns the effective list as " +
			"write_scope; macOS only, elsewhere scoped runs are refused.",
		"returned rel_path, or an absolute path, as project_path for task tools",
		"pass its value as path to list the other projects and worktrees",
		"cwd, the directory the run worked in",
		"first 160 runes of the first description line",
		"detail: full adds the whole description, runner metadata, and run statistics",
		"limit defaults to 50 and has a maximum of 200",
		"exclusive server-emitted next_cursor",
		"truncated and next_cursor explicitly report continuation",
		"names, name_prefix, and query are mutually exclusive",
		"visibility is public, private, or all",
		"tail_bytes is how much of each stream's end a receipt carries, the same on every tool",
		"stdout_bytes or stderr_bytes is present exactly when that stream has output the receipt " +
			"does not show",
		"do not edit build files unless asked",
		"default limit of 65536 bytes and a maximum of 1048576 bytes",
		"search_run_logs returns bounded matches whose offsets go straight to get_run_logs.",
		"Finished: run_id, status, exit_code, duration_ms, and cwd,",
		"Running: run_id, status, and, except from a start tool, duration_ms and last_output_age_ms",
		"Everything else recorded about the run - arguments, times, limits, the effective " +
			"write_scope, process state - is in get_run.",
	}
	for _, shell := range testShellModes() {
		flat := strings.Join(strings.Fields(mustShellModeText(t, promptText, shell)), " ")
		for _, expected := range append(slices.Clone(shared), byMode[shell]...) {
			if !strings.Contains(flat, expected) {
				t.Errorf("%s prompt reference does not mention %q", shell, expected)
			}
		}
	}
}

// TestManagedMarkersCarryTheServerName pins the generated markers and the
// permission prefix to serverName, so a rename cannot reach only some of them
// and orphan the blocks a previous init wrote.
func TestManagedMarkersCarryTheServerName(t *testing.T) {
	for name, text := range map[string]string{
		"beginMarker":      beginMarker,
		"endMarker":        endMarker,
		"codexBegin":       codexBegin,
		"codexEnd":         codexEnd,
		"codexTable":       codexTable,
		"claudeServerRule": claudeServerRule,
	} {
		if !strings.Contains(text, serverName) {
			t.Errorf("%s = %q does not carry the server name %q", name, text, serverName)
		}
	}
}

func TestApplyReplacesModifiedManagedBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CLAUDE.md")
	modified := "# Existing\n\n" + beginMarker + "\nuser edit\n" + endMarker + "\n"
	if err := os.WriteFile(path, []byte(modified), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "user edit") ||
		strings.Count(string(data), mustCanonicalBlock(t, false, false, policy.ShellEnabled)) != 1 {
		t.Fatalf("managed block was not replaced:\n%s", data)
	}
}

func TestApplyUpdatesEarlierManagedPrompt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "CLAUDE.md")
	previous := beginMarker + "\nold generated wording\n" + endMarker + "\n"
	if err := os.WriteFile(path, []byte(previous), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"claude"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(result.Paths) != 4 || !containsPath(result.Paths, policy.Path(dir)) ||
		!containsPath(result.Paths, resolvedTestPath(t, filepath.Join(dir, manifestFile))) {
		t.Fatalf("updated paths = %#v", result.Paths)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != mustCanonicalBlock(t, false, false, policy.ShellEnabled) {
		t.Fatalf("managed prompt was not upgraded:\n%s", data)
	}
}

func TestApplyMergesMCPConfigWithoutClobberingOtherServers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".mcp.json")
	before := `{"project":"value","mcpServers":{"other":{"command":"other","args":["serve"]}}}`
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if decodeErr := json.Unmarshal(data, &config); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if config["project"] != "value" {
		t.Fatalf("top-level config was clobbered: %#v", config)
	}
	servers, ok := config["mcpServers"].(map[string]any)
	if !ok || servers["other"] == nil || servers["just-mcp-work"] == nil {
		t.Fatalf("merged servers = %#v", config["mcpServers"])
	}
	assertServerCommand(t, servers)
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("idempotent MCP merge changed paths: %#v", second.Paths)
	}
}

func TestApplyPersistsRunnerPolicyAndKeepsServerArgsMinimal(t *testing.T) {
	dir := t.TempDir()
	selections := []runner.Selection{
		{Name: "just", Mode: runner.ModeAll},
		{Name: "go", Mode: runner.ModeDisabled},
	}
	validated := validatedTestRunnerModes(t, selections)
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        validated,
	}
	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, policy.Path(dir)) {
		t.Fatalf("apply paths = %#v, want %s", result.Paths, policy.Path(dir))
	}
	loaded, err := policy.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	wantSelections, err := validated.Selections()
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.Found || !slices.Equal(loaded.Selections, wantSelections) {
		t.Fatalf("saved policy = %+v, want selections %#v", loaded, wantSelections)
	}
	assertManagedServerArgs(
		t,
		readJSONServerArgs(t, filepath.Join(dir, mcpConfig)),
		dir,
		aiprofile.FamilyClaude,
	)
	assertManagedServerArgs(
		t,
		readCodexServerArgs(t, filepath.Join(dir, codexConfig)),
		dir,
		aiprofile.FamilyCodex,
	)

	snippet, err := MCPConfigSnippet(dir, testAIFamilies())
	if err != nil {
		t.Fatal(err)
	}
	var snippetConfig struct {
		MCPServers map[string]serverEntry `json:"mcpServers"`
	}
	if decodeErr := json.Unmarshal([]byte(snippet), &snippetConfig); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	assertManagedServerArgs(
		t,
		snippetConfig.MCPServers[serverName].Args,
		dir,
		aiprofile.FamilyClaude,
	)

	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("idempotent runner policy apply changed paths: %#v", second.Paths)
	}
}

func TestApplyRejectsUnvalidatedRunnerModesBeforeWriting(t *testing.T) {
	dir := t.TempDir()
	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true,
	})
	if err == nil || !strings.Contains(err.Error(), "not validated by a catalog") {
		t.Fatalf("Apply error = %v, want unvalidated runner selection rejection", err)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("unvalidated runner modes wrote files: %#v", entries)
	}
}

// TestApplyKeepsForeignMCPConfigFormatting pins the promise that init only
// rewrites its own entry: key order, indentation width, and the exact text of
// every other value stay as the operator wrote them.
func TestApplyKeepsForeignMCPConfigFormatting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, mcpConfig)
	before := strings.Join(
		[]string{
			"{",
			`    "zeta": 1,`,
			`    "mcpServers": {`,
			`        "other": { "command": "other", "args": ["serve"] }`,
			"    },",
			`    "alpha": [1, 2]`,
			"}",
			"",
		},
		"\n",
	)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"{\n    \"zeta\": 1,\n",
		`        "other": { "command": "other", "args": ["serve"] },`,
		"\n    \"alpha\": [1, 2]\n}\n",
		"\n        \"just-mcp-work\": {\n            \"command\": ",
	} {
		if !strings.Contains(string(data), expected) {
			t.Fatalf("merged config lost %q:\n%s", expected, data)
		}
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(second.Paths, path) {
		t.Fatalf("second apply rewrote the config:\n%s", data)
	}
}

// TestApplyKeepsForeignClaudeSettingsFormatting checks the same promise for the
// Claude settings, where init also has to delete its retired entries from lists
// that belong to somebody else.
func TestApplyKeepsForeignClaudeSettingsFormatting(t *testing.T) {
	dir := t.TempDir()
	path := claudeSettingsPath(t, dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	before := strings.Join(
		[]string{
			"{",
			`    "model": "opus",`,
			`    "permissions": {`,
			`        "allow": [`,
			`            "mcp__just-mcp-work__retired_tool",`,
			`            "Bash(git status:*)"`,
			"        ],",
			`        "deny": ["Bash(rm:*)"]`,
			"    },",
			`    "env": { "JMW": "1" }`,
			"}",
			"",
		},
		"\n",
	)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"claude"}, RunnerModes: testRunnerModes(t),
		AIFamilies:        testAIFamilies(),
		ClaudePermissions: ClaudePermissionsYes,
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"{\n    \"model\": \"opus\",\n",
		"\n            \"Bash(git status:*)\",\n            \"mcp__just-mcp-work__run_task\",",
		`        "deny": ["Bash(rm:*)"],`,
		"\n    \"env\": { \"JMW\": \"1\" }\n}\n",
	} {
		if !strings.Contains(string(data), expected) {
			t.Fatalf("merged settings lost %q:\n%s", expected, data)
		}
	}
	if strings.Contains(string(data), "retired_tool") {
		t.Fatalf("retired entry survived:\n%s", data)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(second.Paths, path) {
		t.Fatalf("second apply rewrote the settings:\n%s", data)
	}
}

// TestApplyKeepsCRLFLineEndings checks that every file init edits keeps the
// line ending it is written with, so a workspace checked out with CRLF does not
// end up with two endings mixed in one file.
func TestApplyKeepsCRLFLineEndings(t *testing.T) {
	dir := t.TempDir()
	settings := claudeSettingsPath(t, dir)
	files := map[string]string{
		filepath.Join(dir, "CLAUDE.md"): "# Notes\r\n",
		filepath.Join(dir, "AGENTS.md"): "# Notes\r\n",
		filepath.Join(dir, codexConfig): "# notes\r\n",
		filepath.Join(dir, mcpConfig):   " \r\n",
		settings: "{\r\n  \"permissions\": {\r\n" +
			"    \"allow\": [\r\n    ]\r\n  }\r\n}\r\n",
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude", "codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsYes,
	}
	first, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Paths) != len(files)+3 || !containsPath(first.Paths, policy.Path(dir)) ||
		!containsPath(first.Paths, resolvedTestPath(t, filepath.Join(dir, manifestFile))) {
		t.Fatalf("apply changed %v, want all files, policy, and manifest", first.Paths)
	}
	for path := range files {
		// #nosec G304 -- path is created in this test's temporary directory.
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		text := string(data)
		if strings.Count(text, "\n") != strings.Count(text, "\r\n") {
			t.Fatalf("%s mixes line endings:\n%q", path, text)
		}
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("second apply rewrote %v", second.Paths)
	}
}

func TestApplyPointerPreservesForeignTextAndCRLFLineEndings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	prefix := "# Operator notes\r\n\r\nbefore\r\n\r\n"
	suffix := "\r\nafter\r\n"
	beforeBlock := strings.ReplaceAll(
		mustCanonicalBlock(t, false, false, policy.ShellEnabled),
		"\n",
		"\r\n",
	)
	if err := os.WriteFile(path, []byte(prefix+beforeBlock+suffix), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:               policy.ShellEnabled,
		InstructionsTarget:  InstructionsTargetWorkspace,
		ShellPermission:     ShellPermissionAsk,
		Dir:                 dir,
		Agents:              []string{"codex"},
		BetaTest:            true,
		PointerInstructions: true,
		AIFamilies:          testAIFamilies(),
		RunnerModes:         testRunnerModes(t),
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pointerBlock := strings.ReplaceAll(
		mustCanonicalBlock(t, true, true, policy.ShellEnabled),
		"\n",
		"\r\n",
	)
	want := prefix + pointerBlock + suffix
	if string(data) != want {
		t.Fatalf("pointer apply changed foreign text or line endings:\ngot:  %q\nwant: %q", data, want)
	}
	if strings.Count(string(data), "\n") != strings.Count(string(data), "\r\n") {
		t.Fatalf("pointer instruction file mixes line endings: %q", data)
	}
}

// TestApplyRepairsLegacyLFBlocksInCRLFDocuments checks the upgrade path from
// init versions that always wrote their managed blocks with LF. The JSON
// config merged in the same run keeps the ending of its existing content.
func TestApplyRepairsLegacyLFBlocksInCRLFDocuments(t *testing.T) {
	dir := t.TempDir()
	agentsPath := filepath.Join(dir, "AGENTS.md")
	codexPath := filepath.Join(dir, codexConfig)
	mcpPath := filepath.Join(dir, mcpConfig)
	legacyCodexBlock := strings.Join(
		[]string{
			codexBegin,
			codexTable,
			`command = "stale"`,
			codexEnd,
		},
		"\n",
	)
	files := map[string]string{
		agentsPath: "# Notes\r\n\n" + mustCanonicalBlock(t, false, false, policy.ShellEnabled),
		codexPath:  "# notes\r\n\n" + legacyCodexBlock + "\n",
		mcpPath:    "{\r\n  \"mcpServers\": {}\r\n}\r\n",
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	wantPrefixes := map[string]string{
		agentsPath: "# Notes\r\n\r\n" + beginMarker + "\r\n",
		codexPath:  "# notes\r\n\r\n" + codexBegin + "\r\n",
	}
	for path := range files {
		// #nosec G304 -- path is created in this test's temporary directory.
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if strings.Count(text, "\n") != strings.Count(text, "\r\n") {
			t.Fatalf("%s still mixes line endings:\n%q", path, text)
		}
		wantPrefix, checked := wantPrefixes[path]
		if checked && !strings.HasPrefix(text, wantPrefix) {
			t.Fatalf("%s kept the legacy block boundary:\n%q", path, text)
		}
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("second apply rewrote %v", second.Paths)
	}
}

// TestApplyKeepsCodexBlockInPlace checks that a managed block an operator moved
// is refreshed where it stands instead of being appended again at the end.
func TestApplyKeepsCodexBlockInPlace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	before := strings.Join(
		[]string{
			codexBegin,
			codexTable,
			`command = "stale"`,
			codexEnd,
			"",
			"[mcp_servers.other]",
			`command = "other"`,
			"",
		},
		"\n",
	)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	assertCodexMCPConfig(t, path, dir)
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), codexBegin) {
		t.Fatalf("managed block moved away from the top:\n%s", data)
	}
	if !strings.HasSuffix(string(data), "[mcp_servers.other]\ncommand = \"other\"\n") {
		t.Fatalf("unmanaged tail was rewritten:\n%s", data)
	}
	if strings.Contains(string(data), "stale") {
		t.Fatalf("stale managed entry survived:\n%s", data)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(second.Paths, path) {
		t.Fatalf("second apply rewrote the Codex config:\n%s", data)
	}
}

func TestApplyCapturesCodexMCPPath(t *testing.T) {
	dir := t.TempDir()
	options := Options{
		Dir:                dir,
		Agents:             []string{"codex"},
		InstructionsTarget: InstructionsTargetWorkspace,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		Shell:              policy.ShellDisabled,
		WriteMCPConfig:     true,
	}
	markers := strings.Join(
		[]string{
			filepath.Join(dir, "tool bin"),
			filepath.Join(dir, codexBegin),
			filepath.Join(dir, codexEnd),
		},
		string(os.PathListSeparator),
	)
	updated := filepath.Join(dir, "updated tool bin")
	empty := ""
	// The cases share one workspace, in order: each init replaces the block the
	// previous one wrote. A nil path unsets PATH, which leaves env.PATH out.
	for _, testCase := range []struct {
		path *string
		name string
	}{
		{name: "block markers", path: &markers},
		{name: "rerun", path: &updated},
		{name: "empty", path: &empty},
		{name: "unset", path: nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Setenv("PATH", "")
			if testCase.path == nil {
				if err := os.Unsetenv("PATH"); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("PATH", *testCase.path)
			}
			if _, err := Apply(options); err != nil {
				t.Fatal(err)
			}
			var config struct {
				MCPServers map[string]struct {
					Env map[string]string
				} `toml:"mcp_servers"`
			}
			data := readTestFile(t, filepath.Join(dir, codexConfig))
			if _, err := toml.Decode(string(data), &config); err != nil {
				t.Fatal(err)
			}
			got, found := config.MCPServers[serverName].Env["PATH"]
			manifest, manifestData := readManagedManifest(t, dir)
			recorded := manifestSurfaceByPath(t, manifest.Surfaces, codexConfig).CodexPATH
			if testCase.path == nil {
				// The member is omitted, not written as null.
				if found || bytes.Contains(manifestData, []byte(`"codex_path"`)) {
					t.Fatalf(
						"unset PATH wrote env.PATH (%t) or codex_path:\n%s\n%s",
						found,
						data,
						manifestData,
					)
				}
			} else {
				want := *testCase.path
				if !found || got != want {
					t.Fatalf("Codex MCP PATH = %q (present %t), want %q", got, found, want)
				}
				if recorded == nil || *recorded != want {
					t.Fatalf("manifest codex_path is missing or not %q", want)
				}
			}
			t.Setenv("PATH", filepath.Join(dir, "client bin"))
			if _, err := VerifyManagedSurfaces(dir, policy.ShellDisabled); err != nil {
				t.Fatalf("verify with the client's PATH: %v", err)
			}
		})
	}
}

// TestVerifyManagedSurfacesRefusesCodexPATHMissingFromManifest keeps an older
// manifest honest: one without codex_path describes a block without env.PATH,
// so a block that has one is refused rather than accepted.
func TestVerifyManagedSurfacesRefusesCodexPATHMissingFromManifest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", filepath.Join(dir, "tool bin"))
	if _, err := Apply(Options{
		Dir:                dir,
		Agents:             []string{"codex"},
		InstructionsTarget: InstructionsTargetWorkspace,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		Shell:              policy.ShellDisabled,
		WriteMCPConfig:     true,
	}); err != nil {
		t.Fatal(err)
	}
	manifest, _ := readManagedManifest(t, dir)
	cleared := false
	for i := range manifest.Surfaces {
		if manifest.Surfaces[i].Path == codexConfig && manifest.Surfaces[i].CodexPATH != nil {
			manifest.Surfaces[i].CodexPATH = nil
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("manifest records no Codex PATH: %#v", manifest.Surfaces)
	}
	writeJSONFile(t, filepath.Join(dir, manifestFile), manifest)
	_, err := VerifyManagedSurfaces(dir, policy.ShellDisabled)
	if err == nil ||
		!strings.Contains(err.Error(), "generated configuration changed since it was written") {
		t.Fatalf("VerifyManagedSurfaces() error = %v, want the Codex block refused", err)
	}
}

func TestApplyRejectsManagedCodexReplacementThatDuplicatesOperatorKey(t *testing.T) {
	// Each operator line after the block redefines a key the managed block
	// writes; an env table collides with the env.PATH captured from PATH.
	for _, testCase := range []struct {
		operatorLine string
		key          string
	}{
		{
			operatorLine: `default_tools_approval_mode = "approve"`,
			key:          "default_tools_approval_mode",
		},
		{
			operatorLine: `env = { FOO = "bar" }`,
			key:          "mcp_servers." + serverName + ".env",
		},
	} {
		t.Run(testCase.key, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, codexConfig)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			path = resolvedTestPath(t, path)
			before := []byte(strings.Join(
				[]string{
					codexBegin,
					codexTable,
					`command = "old"`,
					`args = []`,
					`startup_timeout_sec = 120`,
					codexEnd,
					testCase.operatorLine,
					"",
				},
				"\n",
			))
			if err := os.WriteFile(path, before, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", filepath.Join(dir, "tool bin"))

			_, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"codex"},
				WriteMCPConfig:     true,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			})
			if err == nil || !strings.Contains(err.Error(), path) ||
				!strings.Contains(err.Error(), testCase.key) {
				t.Fatalf("Apply() error = %v, want duplicate %s and %s", err, testCase.key, path)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(after, before) {
				t.Fatalf(
					"Codex config changed after rejected merge:\nbefore: %s\nafter: %s",
					before,
					after,
				)
			}
		})
	}
}

func TestApplyWritesCodexShellApprovalModes(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		shell ShellPermission
	}{
		{name: "ask", shell: ShellPermissionAsk},
		{name: "allow", shell: ShellPermissionAllow},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			assertApplyWritesCodexShellApprovalModes(t, testCase.shell)
		})
	}
}

func assertApplyWritesCodexShellApprovalModes(t *testing.T, shell ShellPermission) {
	t.Helper()
	dir := t.TempDir()
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    shell,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, codexConfig)
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertCodexShellApprovalModes(t, data, testClaudeManagedTools(t, shell))
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("second apply changed paths: %#v", second.Paths)
	}
}

// assertCodexShellApprovalModes checks that the Codex config carries exactly
// one approval mode for each managed tool, in a stable order.
func assertCodexShellApprovalModes(
	t *testing.T,
	data []byte,
	managed ClaudeToolPermissions,
) {
	t.Helper()
	text := string(data)
	if strings.Contains(text, "[mcp_servers.just-mcp-work.tools.") {
		t.Fatalf("Codex tool approval uses a subtable header:\n%s", data)
	}
	startup := strings.Index(text, "startup_timeout_sec = 120")
	defaultApproval := strings.Index(text, `default_tools_approval_mode = "prompt"`)
	if startup < 0 || defaultApproval <= startup {
		t.Fatalf("Codex approval key order is wrong:\n%s", data)
	}
	var config struct {
		MCPServers map[string]struct {
			Tools map[string]struct {
				ApprovalMode string `toml:"approval_mode"`
			} `toml:"tools"`
			DefaultToolsApprovalMode string `toml:"default_tools_approval_mode"`
		} `toml:"mcp_servers"`
	}
	if _, decodeErr := toml.Decode(text, &config); decodeErr != nil {
		t.Fatalf("decode workspace Codex config: %v\n%s", decodeErr, data)
	}
	server := config.MCPServers[serverName]
	if server.DefaultToolsApprovalMode != "prompt" {
		t.Fatalf("Codex default approval = %q, want prompt", server.DefaultToolsApprovalMode)
	}
	wantModes := codexApprovalModes(managed)
	if len(server.Tools) != len(wantModes) {
		t.Fatalf("Codex tools = %#v, want %d managed tools", server.Tools, len(wantModes))
	}
	toolNames := make([]string, 0, len(wantModes))
	for tool, want := range wantModes {
		if got := server.Tools[tool].ApprovalMode; got != want {
			t.Fatalf("Codex approval for %s = %q, want %q", tool, got, want)
		}
		toolNames = append(toolNames, tool)
	}
	slices.Sort(toolNames)
	previous := defaultApproval
	for _, tool := range toolNames {
		line := `tools.` + tool + `.approval_mode = "` + wantModes[tool] + `"`
		index := strings.Index(text, line)
		if index <= previous {
			t.Fatalf("Codex tool approval order is not stable at %q:\n%s", line, data)
		}
		previous = index
	}
}

func codexApprovalModes(managed ClaudeToolPermissions) map[string]string {
	wantModes := make(map[string]string, len(managed.Allow)+len(managed.Ask))
	for _, rule := range managed.Allow {
		wantModes[strings.TrimPrefix(rule, ClaudeToolPrefix)] = "approve"
	}
	for _, rule := range managed.Ask {
		wantModes[strings.TrimPrefix(rule, ClaudeToolPrefix)] = "prompt"
	}
	return wantModes
}

func TestApplySwitchesCodexShellApprovalInsideManagedBlockOnly(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		lineBreak string
	}{
		{name: "LF", lineBreak: "\n"},
		{name: "CRLF", lineBreak: "\r\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			assertApplySwitchesCodexShellApproval(t, testCase.lineBreak)
		})
	}
}

func assertApplySwitchesCodexShellApproval(t *testing.T, lineBreak string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	prefix := strings.Join(
		[]string{"# operator prefix", "[operator.before]", `value = "before"`, "", ""},
		lineBreak,
	)
	// #nosec G703 -- path is created in this test's temporary directory.
	if err := os.WriteFile(path, []byte(prefix), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	assertCodexShellApprovalSwitch(t, path, lineBreak, &options)
}

func assertCodexShellApprovalSwitch(
	t *testing.T,
	path string,
	lineBreak string,
	options *Options,
) {
	t.Helper()
	// Add an operator key immediately after the marker. It belongs to the server
	// table because the managed block deliberately ends in that table.
	// #nosec G304 -- path is created in this test's temporary directory.
	managed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strings.Join(
		[]string{
			"# operator server extension",
			`operator_key = "keep"`,
			"",
			"[operator.after]",
			`value = "after"`,
			"",
		},
		lineBreak,
	)
	withForeign := strings.TrimSuffix(string(managed), lineBreak) + lineBreak + suffix
	// #nosec G703 -- path is created in this test's temporary directory.
	if writeErr := os.WriteFile(path, []byte(withForeign), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	same, err := Apply(*options)
	if err != nil {
		t.Fatal(err)
	}
	if len(same.Paths) != 0 {
		t.Fatalf("same-choice apply changed paths: %#v", same.Paths)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	beforeSwitch, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	options.ShellPermission = ShellPermissionAllow
	switched, err := Apply(*options)
	if err != nil {
		t.Fatal(err)
	}
	resolvedPath := resolvedTestPath(t, path)
	if !containsPath(switched.Paths, resolvedPath) {
		t.Fatalf("switched paths = %#v, want %s", switched.Paths, resolvedPath)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	afterSwitch, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertCodexShellApprovalSwitchResult(t, beforeSwitch, afterSwitch)
}

func assertCodexShellApprovalSwitchResult(t *testing.T, beforeSwitch, afterSwitch []byte) {
	t.Helper()
	if before, after := codexTextOutsideManagedBlock(t, beforeSwitch),
		codexTextOutsideManagedBlock(t, afterSwitch); before != after {
		t.Fatalf("foreign Codex text changed:\nbefore: %q\nafter:  %q", before, after)
	}
	for _, tool := range []string{"run_shell_command", "start_shell_command"} {
		line := `tools.` + tool + `.approval_mode = "approve"`
		if !bytes.Contains(afterSwitch, []byte(line)) {
			t.Fatalf("allow switch lacks %q:\n%s", line, afterSwitch)
		}
	}
	var config struct {
		MCPServers map[string]struct {
			OperatorKey string `toml:"operator_key"`
		} `toml:"mcp_servers"`
		Operator struct {
			Before struct{ Value string }
			After  struct{ Value string }
		}
	}
	if _, decodeErr := toml.Decode(string(afterSwitch), &config); decodeErr != nil {
		t.Fatalf("decode switched Codex config: %v\n%s", decodeErr, afterSwitch)
	}
	if config.MCPServers[serverName].OperatorKey != "keep" ||
		config.Operator.Before.Value != "before" || config.Operator.After.Value != "after" {
		t.Fatalf("foreign Codex values moved: %#v", config)
	}
}

func codexTextOutsideManagedBlock(t *testing.T, data []byte) string {
	t.Helper()
	text := string(data)
	start := strings.Index(text, codexBegin)
	end := strings.Index(text, codexEnd)
	if start < 0 || end < start {
		t.Fatalf("managed block missing:\n%s", data)
	}
	end += len(codexEnd)
	return text[:start] + "<managed>" + text[end:]
}

func TestApplyMergesMCPConfigAtNearestPolicy(t *testing.T) {
	workspace := t.TempDir()
	project := filepath.Join(workspace, "projects", "service")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(workspace, mcpConfig)
	writeTestFile(t, policy.Path(workspace), []byte("{}\n"))
	before := `{"mcpServers":{"other":{"command":"other"}}}`
	if err := os.WriteFile(configPath, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                project,
			Agents:             []string{"codex"},
			WriteMCPConfig:     true,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, configPath) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, configPath)
	}
	if _, statErr := os.Stat(filepath.Join(project, mcpConfig)); !os.IsNotExist(statErr) {
		t.Fatalf("child MCP config unexpectedly exists: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(project, "AGENTS.md")); !os.IsNotExist(statErr) {
		t.Fatalf("child agent instructions unexpectedly exist: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(workspace, "AGENTS.md")); statErr != nil {
		t.Fatalf("workspace agent instructions were not created: %v", statErr)
	}
	assertCodexMCPConfig(t, filepath.Join(workspace, codexConfig), workspace)
	if _, statErr := os.Stat(filepath.Join(project, codexConfig)); !os.IsNotExist(statErr) {
		t.Fatalf("child Codex config unexpectedly exists: %v", statErr)
	}

	// #nosec G304 -- configPath is created in this test's temporary directory.
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	servers, ok := config["mcpServers"].(map[string]any)
	if !ok || servers["other"] == nil || servers["just-mcp-work"] == nil {
		t.Fatalf("merged servers = %#v", servers)
	}
	assertServerCommand(t, servers)
}

//nolint:gocyclo // The end-to-end assertions cover one worktree configuration transaction.
func TestApplyKeepsManagedConfigurationInsideActiveWorktree(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(base, "main")
	worktreeDir := filepath.Join(mainDir, ".wt", "feature")
	nested := filepath.Join(worktreeDir, "nested")
	entryDir := filepath.Join(mainDir, ".git", "worktrees", "feature")
	backReference, err := filepath.Rel(entryDir, filepath.Join(worktreeDir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	gitDir, err := filepath.Rel(worktreeDir, entryDir)
	if err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		filepath.Join(mainDir, ".git", "config"): "[core]\n bare = false\n",
		filepath.Join(entryDir, "gitdir"):        backReference + "\n",
		filepath.Join(worktreeDir, ".git"):       "gitdir: " + gitDir + "\n",
	} {
		if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o750); mkdirErr != nil {
			t.Fatal(mkdirErr)
		}
		if writeErr := os.WriteFile(path, []byte(contents), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	if mkdirErr := os.MkdirAll(nested, 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	mainConfigPath := filepath.Join(mainDir, mcpConfig)
	mainConfig := []byte(`{"mcpServers":{"main":{"command":"main"}}}` + "\n")
	if writeErr := os.WriteFile(mainConfigPath, mainConfig, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}

	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                nested,
		NewScope:           true,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(worktreeDir, "AGENTS.md"),
		filepath.Join(worktreeDir, mcpConfig),
		filepath.Join(worktreeDir, codexConfig),
		policy.Path(worktreeDir),
	} {
		if !containsPath(result.Paths, path) {
			t.Fatalf("updated paths = %#v, want %s", result.Paths, path)
		}
	}
	mainAfter, err := os.ReadFile(mainConfigPath)
	if err != nil || !slices.Equal(mainAfter, mainConfig) {
		t.Fatalf("main checkout config changed: %q, %v", mainAfter, err)
	}
	wantArgs := []string{"serve", "--root", worktreeDir, "--ai", string(aiprofile.FamilyClaude)}
	if args := readJSONServerArgs(t, filepath.Join(worktreeDir, mcpConfig)); !slices.Equal(
		args,
		wantArgs,
	) {
		t.Fatalf("worktree MCP args = %#v, want %#v", args, wantArgs)
	}
	assertCodexMCPConfig(t, filepath.Join(worktreeDir, codexConfig), worktreeDir)
	if _, statErr := os.Stat(filepath.Join(nested, mcpConfig)); !os.IsNotExist(statErr) {
		t.Fatalf("nested config unexpectedly exists: %v", statErr)
	}
}

func TestApplyNestedRepositoryMarkersStopAtRepositoryBoundary(t *testing.T) {
	for _, markerKind := range []string{"directory", "file"} {
		t.Run(markerKind, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			mainDir := filepath.Join(base, "main")
			worktreeDir := filepath.Join(base, "linked")
			nestedRepo := filepath.Join(worktreeDir, "nested-repository")
			selectedDir := filepath.Join(nestedRepo, "service")
			writeAgentInitWorktreeMarkers(t, mainDir, worktreeDir, "feature")
			if mkdirErr := os.MkdirAll(selectedDir, 0o750); mkdirErr != nil {
				t.Fatal(mkdirErr)
			}
			switch markerKind {
			case "directory":
				if mkdirErr := os.Mkdir(filepath.Join(nestedRepo, ".git"), 0o750); mkdirErr != nil {
					t.Fatal(mkdirErr)
				}
			case "file":
				submoduleGitDir := filepath.Join(mainDir, ".git", "modules", "nested-repository")
				if writeErr := os.WriteFile(
					filepath.Join(nestedRepo, ".git"),
					[]byte("gitdir: "+submoduleGitDir+"\n"),
					0o600,
				); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			mainConfigPath := filepath.Join(mainDir, mcpConfig)
			mainBefore := []byte(`{"mcpServers":{"main":{"command":"main"}}}` + "\n")
			if writeErr := os.WriteFile(mainConfigPath, mainBefore, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}

			result, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                selectedDir,
				Agents:             []string{"codex"},
				WriteMCPConfig:     true,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.Scope != selectedDir ||
				!containsPath(result.Paths, filepath.Join(selectedDir, mcpConfig)) {
				t.Fatalf("result = %#v, want selected repository scope %q", result, selectedDir)
			}
			mainAfter, err := os.ReadFile(mainConfigPath)
			if err != nil || !slices.Equal(mainAfter, mainBefore) {
				t.Fatalf("main checkout config changed: %q, %v", mainAfter, err)
			}
		})
	}
}

func TestApplyCreatesMCPConfigInWorkspaceWhenNoneExists(t *testing.T) {
	dir := t.TempDir()
	result, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"codex"},
			WriteMCPConfig:     true,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, mcpConfig)
	if !containsPath(result.Paths, path) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, path)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	servers, ok := config["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("MCP servers = %#v", config["mcpServers"])
	}
	assertServerCommand(t, servers)
	codexPath := filepath.Join(dir, codexConfig)
	assertCodexMCPConfig(t, codexPath, dir)
	assertFileMode(t, codexPath, 0o600)
}

func TestApplySupportsMissingStandaloneWorkspace(t *testing.T) {
	tests := []struct {
		name   string
		dryRun bool
	}{
		{name: "write"},
		{name: "dry run", dryRun: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			resolvedBase, err := filepath.EvalSymlinks(base)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(base, "missing", "workspace")
			result, err := Apply(
				Options{
					Shell:              policy.ShellEnabled,
					InstructionsTarget: InstructionsTargetWorkspace,
					ShellPermission:    ShellPermissionAsk,
					Dir:                dir,
					Agents:             []string{"codex"},
					DryRun:             test.dryRun,
					WriteMCPConfig:     true,
					AIFamilies:         testAIFamilies(),
					RunnerModes:        testRunnerModes(t),
				},
			)
			if err != nil {
				t.Fatal(err)
			}

			expectedPaths := []string{
				filepath.Join(dir, "AGENTS.md"),
				filepath.Join(dir, mcpConfig),
				filepath.Join(resolvedBase, "missing", "workspace", codexConfig),
				policy.Path(dir),
			}
			for _, path := range expectedPaths {
				if !containsPath(result.Paths, path) {
					t.Fatalf("updated paths = %#v, want %s", result.Paths, path)
				}
			}
			if test.dryRun {
				if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
					t.Fatalf("dry-run workspace stat error = %v, want not exist", statErr)
				}
				return
			}
			assertCodexMCPConfig(t, filepath.Join(dir, codexConfig), dir)
		})
	}
}

func TestApplyMergesWorkspaceCodexMCPConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	before := "[mcp_servers.other]\ncommand = \"other\"\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	}); err != nil {
		t.Fatal(err)
	}
	assertCodexMCPConfig(t, path, dir)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "[mcp_servers.other]") {
		t.Fatalf("unmanaged Codex server was removed:\n%s", data)
	}
}

func TestApplyRejectsUnmanagedCodexServerWithoutChangingFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	before := strings.Join(
		[]string{
			"[mcp_servers.other]",
			"command = \"other\"",
			"",
			"[mcp_servers . \"just-mcp-work\"] # configured manually",
			"command = \"just-mcp-work\"",
			"",
		},
		"\n",
	)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err == nil || !strings.Contains(err.Error(), "unmanaged "+codexTable) {
		t.Fatalf("Apply error = %v, want an unmanaged Codex server error", err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != before {
		t.Fatalf("Codex config changed after rejected merge:\n%s", data)
	}
	for _, unexpected := range []string{"AGENTS.md", mcpConfig} {
		if _, statErr := os.Stat(filepath.Join(dir, unexpected)); !os.IsNotExist(statErr) {
			t.Fatalf("%s was changed before the Codex config rejection: %v", unexpected, statErr)
		}
	}
}

func TestApplyDisableRejectsUnmanagedCodexServerWithoutPartialChanges(t *testing.T) {
	dir := t.TempDir()
	agentPath := filepath.Join(dir, "AGENTS.md")
	agentBefore := []byte("# Existing\n")
	if err := os.WriteFile(agentPath, agentBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	mcpPath := filepath.Join(dir, mcpConfig)
	mcpBefore, err := mergeMCPConfig(nil, ".", testAIFamilies().ProfileFor(aiprofile.FamilyClaude))
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(mcpPath, mcpBefore, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	codexPath := filepath.Join(dir, codexConfig)
	if mkdirErr := os.MkdirAll(filepath.Dir(codexPath), 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	codexBefore := []byte(
		"[mcp_servers.just-mcp-work]\ncommand = \"just-mcp-work\"\n",
	)
	if writeErr := os.WriteFile(codexPath, codexBefore, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}

	_, err = Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: false,
		AIFamilies:  testAIFamilies(),
		RunnerModes: testRunnerModes(t),
	})
	if err == nil || !strings.Contains(err.Error(), "unmanaged "+codexTable) {
		t.Fatalf("Apply error = %v, want an unmanaged Codex server error", err)
	}
	for path, want := range map[string][]byte{
		agentPath: agentBefore,
		mcpPath:   mcpBefore,
		codexPath: codexBefore,
	} {
		// #nosec G304 -- paths are created in this test's temporary directory.
		got, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s changed before the Codex rejection:\n%s", path, got)
		}
	}
}

func TestApplyRejectsInlineCodexServerWithoutChangingFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	before := strings.Join(
		[]string{
			"[mcp_servers]",
			"just-mcp-work = { command = \"just-mcp-work\", args = [] }",
			"",
		},
		"\n",
	)
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err == nil || !strings.Contains(err.Error(), "unmanaged "+codexTable) {
		t.Fatalf("Apply error = %v, want an unmanaged Codex server error", err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != before {
		t.Fatalf("Codex config changed after rejected merge:\n%s", data)
	}
	for _, unexpected := range []string{"AGENTS.md", mcpConfig} {
		if _, statErr := os.Stat(filepath.Join(dir, unexpected)); !os.IsNotExist(statErr) {
			t.Fatalf("%s was changed before the Codex config rejection: %v", unexpected, statErr)
		}
	}
}

func TestApplyUpdatesSafeSymlinkedCodexConfigDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir := t.TempDir()
	targetDirectory := filepath.Join(dir, "shared", "codex")
	if err := os.MkdirAll(targetDirectory, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDirectory, "config.toml")
	before := "[mcp_servers.other]\ncommand = \"other\"\n"
	if err := os.WriteFile(target, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(
		filepath.Join("shared", "codex"),
		filepath.Join(dir, filepath.Dir(codexConfig)),
	); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, resolvedTarget) {
		t.Fatalf("updated paths = %#v, want resolved target %s", result.Paths, resolvedTarget)
	}
	assertCodexMCPConfig(t, target, dir)
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "[mcp_servers.other]") {
		t.Fatalf("unmanaged Codex server was removed:\n%s", data)
	}
}

func TestApplyUpdatesSafeSymlinkedCodexConfigFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "shared-config.toml")
	before := []byte("[mcp_servers.other]\ncommand = \"other\"\n")
	if err := os.WriteFile(target, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if linkErr := os.Symlink(filepath.Join("..", filepath.Base(target)), path); linkErr != nil {
		t.Fatal(linkErr)
	}

	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, resolvedTarget) {
		t.Fatalf("updated paths = %#v, want resolved target %s", result.Paths, resolvedTarget)
	}
	assertCodexMCPConfig(t, target, dir)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Codex config link was replaced: mode = %s", info.Mode())
	}
}

func TestApplyDisablePreservesSafeSymlinkedCodexConfigFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, codexConfig)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "shared-codex-config.toml")
	managed, err := mergeCodexConfig(
		nil,
		dir,
		policy.ShellEnabled,
		ShellPermissionAsk,
		testAIFamilies().ProfileFor(aiprofile.FamilyCodex),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(target, managed, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if linkErr := os.Symlink(filepath.Join("..", filepath.Base(target)), path); linkErr != nil {
		t.Fatal(linkErr)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	modes := testRunnerModes(t)
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}
	dryRunOptions := options
	dryRunOptions.DryRun = true
	dryRun, err := Apply(dryRunOptions)
	if err != nil {
		t.Fatal(err)
	}
	assertTruncationDiff(t, dryRun, resolvedTarget)
	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	assertTruncationDiff(t, result, resolvedTarget)
	assertFileSymlink(t, path)
	// #nosec G304 -- target is created in this test's temporary directory.
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Fatalf("Codex symlink target kept managed content:\n%s", after)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true, RunnerModes: modes,
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	assertFileSymlink(t, path)
	assertCodexMCPConfig(t, target, dir)
}

// TestApplyClaudePermissionNoPreservesSafeSymlinkedClaudeSettingsFile checks the
// opt-out cleanup of a settings file the workspace exposes as a symlink: the
// managed entries go through the link and the link itself stays in place.
func TestApplyClaudePermissionNoPreservesSafeSymlinkedClaudeSettingsFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, claudeSettings)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "shared-claude-settings.json")
	managed, err := mergeClaudeSettings(nil, policy.ShellEnabled, ShellPermissionAsk)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(target, managed, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	if linkErr := os.Symlink(filepath.Join("..", filepath.Base(target)), path); linkErr != nil {
		t.Fatal(linkErr)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	modes := testRunnerModes(t)
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        modes,
		ClaudePermissions:  ClaudePermissionsNo,
	}
	dryRunOptions := options
	dryRunOptions.DryRun = true
	dryRun, err := Apply(dryRunOptions)
	if err != nil {
		t.Fatal(err)
	}
	assertTruncationDiff(t, dryRun, resolvedTarget)
	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	assertTruncationDiff(t, result, resolvedTarget)
	assertFileSymlink(t, path)
	// #nosec G304 -- target is created in this test's temporary directory.
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Fatalf("Claude symlink target kept managed content:\n%s", after)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        modes,
		ClaudePermissions:  ClaudePermissionsYes,
	}); err != nil {
		t.Fatal(err)
	}
	assertFileSymlink(t, path)
	allow, ask := readClaudePermissions(t, target)
	managedTools := testClaudeManagedTools(t, ShellPermissionAsk)
	if !slices.Equal(allow, claudeSettingsAllow(managedTools.Allow)) ||
		!slices.Equal(ask, managedTools.Ask) {
		t.Fatalf("restored Claude permissions allow = %#v, ask = %#v", allow, ask)
	}
}

func TestApplyRejectsEscapingCodexConfigSymlinkWithoutChanges(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir := t.TempDir()
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(dir, filepath.Dir(codexConfig))); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err == nil || !strings.Contains(err.Error(), "resolves outside workspace scope") {
		t.Fatalf("Apply error = %v, want an escaping Codex directory error", err)
	}
	if _, statErr := os.Stat(filepath.Join(target, "config.toml")); !os.IsNotExist(statErr) {
		t.Fatalf("escaping symlink target was unexpectedly changed: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "AGENTS.md")); !os.IsNotExist(statErr) {
		t.Fatalf("agent instructions changed before the Codex path rejection: %v", statErr)
	}
}

func TestApplyRejectsEscapingAgentGuideSymlinkBeforeWriting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "guide.md")
	before := []byte("outside content\n")
	if err := os.WriteFile(outside, before, 0o600); err != nil {
		t.Fatal(err)
	}
	guidePath := filepath.Join(dir, guideFile)
	if err := os.MkdirAll(filepath.Dir(guidePath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, guidePath); err != nil {
		t.Fatal(err)
	}

	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		Dir:                dir, Agents: []string{"codex"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	})
	if err == nil || !strings.Contains(err.Error(), "resolves outside workspace scope") {
		t.Fatalf("Apply error = %v, want an escaping agent guide error", err)
	}
	// #nosec G304 -- outside is created in this test's temporary directory.
	after, readErr := os.ReadFile(outside)
	if readErr != nil || !bytes.Equal(after, before) {
		t.Fatalf("escaping guide target changed before preflight completed: %q, %v", after, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "AGENTS.md")); !os.IsNotExist(statErr) {
		t.Fatalf("agent instructions changed before the guide path rejection: %v", statErr)
	}
	if _, statErr := os.Stat(policy.Path(dir)); !os.IsNotExist(statErr) {
		t.Fatalf("policy changed before the guide path rejection: %v", statErr)
	}
}

//nolint:gocyclo // Both collision surfaces share one complete no-write regression.
func TestApplyRejectsManagedSurfacePathCollisionBeforeWriting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	for _, collisionSurface := range []string{guideFile, manifestFile} {
		t.Run(collisionSurface, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			agentPath := filepath.Join(dir, "AGENTS.md")
			if writeErr := os.WriteFile(agentPath, nil, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			collisionPath := filepath.Join(dir, filepath.FromSlash(collisionSurface))
			if mkdirErr := os.MkdirAll(filepath.Dir(collisionPath), 0o750); mkdirErr != nil {
				t.Fatal(mkdirErr)
			}
			if linkErr := os.Symlink("../AGENTS.md", collisionPath); linkErr != nil {
				t.Fatal(linkErr)
			}

			_, err = Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"codex"},
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			})
			wantError := fmt.Sprintf(
				"managed surfaces %q and %q resolve to the same path %s",
				"AGENTS.md",
				collisionSurface,
				agentPath,
			)
			if err == nil || err.Error() != wantError {
				t.Fatalf("Apply() error = %v, want %q", err, wantError)
			}
			data, readErr := os.ReadFile(agentPath)
			if readErr != nil || len(data) != 0 {
				t.Fatalf("AGENTS.md changed before collision refusal: %q, %v", data, readErr)
			}
			if info, statErr := os.Lstat(collisionPath); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("collision symlink changed: %#v, %v", info, statErr)
			}
			if _, statErr := os.Stat(policy.Path(dir)); !os.IsNotExist(statErr) {
				t.Fatalf("policy was written before collision refusal: %v", statErr)
			}
			for _, untouched := range []string{guideFile, manifestFile} {
				if untouched == collisionSurface {
					continue
				}
				if _, statErr := os.Stat(filepath.Join(dir, untouched)); !os.IsNotExist(statErr) {
					t.Fatalf("%s was written before collision refusal: %v", untouched, statErr)
				}
			}
		})
	}
}

func TestApplyRejectsReverseManagedSurfacePathCollisionBeforeWriting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	for _, collisionSurface := range []string{guideFile, manifestFile} {
		t.Run(collisionSurface, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			collisionPath := filepath.Join(dir, filepath.FromSlash(collisionSurface))
			if mkdirErr := os.MkdirAll(filepath.Dir(collisionPath), 0o750); mkdirErr != nil {
				t.Fatal(mkdirErr)
			}
			if writeErr := os.WriteFile(collisionPath, nil, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			agentPath := filepath.Join(dir, "AGENTS.md")
			if linkErr := os.Symlink(filepath.FromSlash(collisionSurface), agentPath); linkErr != nil {
				t.Fatal(linkErr)
			}

			_, err = Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir,
				Agents:             []string{"codex"},
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
			})
			wantError := fmt.Sprintf(
				"managed surfaces %q and %q resolve to the same path %s",
				"AGENTS.md",
				collisionSurface,
				collisionPath,
			)
			if err == nil || err.Error() != wantError {
				t.Fatalf("Apply() error = %v, want %q", err, wantError)
			}
			data, readErr := os.ReadFile(collisionPath)
			if readErr != nil || len(data) != 0 {
				t.Fatalf("collision target changed before refusal: %q, %v", data, readErr)
			}
			if info, statErr := os.Lstat(agentPath); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("agent symlink changed: %#v, %v", info, statErr)
			}
			if _, statErr := os.Stat(policy.Path(dir)); !os.IsNotExist(statErr) {
				t.Fatalf("policy was written before collision refusal: %v", statErr)
			}
		})
	}
}

func TestApplyRejectsCollisionWithUnchangedManagedSurface(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agentPath := filepath.Join(dir, "AGENTS.md")
	before := []byte(mustCanonicalBlock(t, false, false, policy.ShellEnabled))
	if writeErr := os.WriteFile(agentPath, before, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	guidePath := filepath.Join(dir, filepath.FromSlash(guideFile))
	if mkdirErr := os.MkdirAll(filepath.Dir(guidePath), 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	if linkErr := os.Symlink("../AGENTS.md", guidePath); linkErr != nil {
		t.Fatal(linkErr)
	}

	_, err = Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	wantError := fmt.Sprintf(
		"managed surfaces %q and %q resolve to the same path %s",
		"AGENTS.md",
		guideFile,
		agentPath,
	)
	if err == nil || err.Error() != wantError {
		t.Fatalf("Apply() error = %v, want %q", err, wantError)
	}
	after, readErr := os.ReadFile(agentPath)
	if readErr != nil || !bytes.Equal(after, before) {
		t.Fatalf("unchanged managed surface was overwritten: %q, %v", after, readErr)
	}
}

func TestApplyRejectsPolicyCollisionThroughSymlinkedWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	realScope := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(realScope, 0o750); err != nil {
		t.Fatal(err)
	}
	realScope, err := filepath.EvalSymlinks(realScope)
	if err != nil {
		t.Fatal(err)
	}
	linkedScope := filepath.Join(t.TempDir(), "workspace-link")
	if linkErr := os.Symlink(realScope, linkedScope); linkErr != nil {
		t.Fatal(linkErr)
	}
	modes := testRunnerModes(t)
	if saveErr := policy.Save(
		realScope,
		modes,
		policy.Exclusions{},
		policy.ShellEnabled,
	); saveErr != nil {
		t.Fatal(saveErr)
	}
	policyPath := policy.Path(realScope)
	before, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatal(err)
	}
	if linkErr := os.Symlink(
		filepath.Base(policyPath),
		filepath.Join(realScope, "AGENTS.md"),
	); linkErr != nil {
		t.Fatal(linkErr)
	}

	_, err = Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                linkedScope,
		Agents:             []string{"codex"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        modes,
	})
	wantError := fmt.Sprintf(
		"managed surfaces %q and %q resolve to the same path %s",
		"AGENTS.md",
		filepath.Base(policyPath),
		policyPath,
	)
	if err == nil || err.Error() != wantError {
		t.Fatalf("Apply() error = %v, want %q", err, wantError)
	}
	after, readErr := os.ReadFile(policyPath)
	if readErr != nil || !bytes.Equal(after, before) {
		t.Fatalf("policy changed before collision refusal: %q, %v", after, readErr)
	}
}

func TestApplyRejectsInvalidCodexConfigSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	tests := []struct {
		name      string
		link      string
		prepare   func(t *testing.T, dir string)
		wantError string
	}{
		{
			name:      "broken",
			link:      "missing-config.toml",
			wantError: "resolve Codex config",
		},
		{
			name:      "loop",
			link:      "config.toml",
			wantError: "resolve Codex config",
		},
		{
			name: "non-regular target",
			link: "config-directory",
			prepare: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Mkdir(filepath.Join(dir, "config-directory"), 0o750); err != nil {
					t.Fatal(err)
				}
			},
			wantError: "not a regular file",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			directory := filepath.Join(dir, filepath.Dir(codexConfig))
			if err := os.Mkdir(directory, 0o750); err != nil {
				t.Fatal(err)
			}
			if test.prepare != nil {
				test.prepare(t, directory)
			}
			if err := os.Symlink(test.link, filepath.Join(dir, codexConfig)); err != nil {
				t.Fatal(err)
			}

			_, err := Apply(
				Options{
					Shell:              policy.ShellEnabled,
					InstructionsTarget: InstructionsTargetWorkspace,
					ShellPermission:    ShellPermissionAsk,
					Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true,
					AIFamilies:  testAIFamilies(),
					RunnerModes: testRunnerModes(t),
				},
			)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Apply error = %v, want error containing %q", err, test.wantError)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "AGENTS.md")); !os.IsNotExist(statErr) {
				t.Fatalf("agent instructions changed before the Codex path rejection: %v", statErr)
			}
		})
	}
}

func TestApplyRejectsNonRegularNearestMCPConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, mcpConfig)
	if err := os.Mkdir(path, 0o750); err != nil {
		t.Fatal(err)
	}
	_, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"codex"},
			WriteMCPConfig:     true,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		},
	)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("Apply error = %v, want a non-regular file error", err)
	}
}

func TestApplyKeepsAgentInstructionsWithinResolvedScope(t *testing.T) {
	workspace := t.TempDir()
	project := filepath.Join(workspace, "projects", "service")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workspace, "AGENTS.md")
	if err := os.WriteFile(path, []byte("# Existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                project, Agents: []string{"codex"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	})
	if err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(project, "AGENTS.md")
	if !containsPath(result.Paths, localPath) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, localPath)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	ancestor, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(ancestor) != "# Existing\n" {
		t.Fatalf("ancestor agent instructions changed:\n%s", ancestor)
	}
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), mustCanonicalBlock(t, false, false, policy.ShellEnabled)) {
		t.Fatalf("agent instructions do not contain the managed block:\n%s", data)
	}
}

func TestApplyDoesNotSearchAboveResolvedWorkspaceScope(t *testing.T) {
	ancestor := t.TempDir()
	workspace := filepath.Join(ancestor, "workspace")
	project := filepath.Join(workspace, "project")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	ancestorPath := filepath.Join(ancestor, "AGENTS.md")
	ancestorBefore := []byte("# Shared ancestor\n")
	if err := os.WriteFile(ancestorPath, ancestorBefore, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policy.Path(workspace), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                project, Agents: []string{"codex"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	}); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- paths are created in this test's temporary directory.
	ancestorAfter, err := os.ReadFile(ancestorPath)
	if err != nil || !slices.Equal(ancestorAfter, ancestorBefore) {
		t.Fatalf("ancestor target changed: %q, %v", ancestorAfter, err)
	}
	workspaceData, err := os.ReadFile(filepath.Join(workspace, "AGENTS.md"))
	workspaceBlock := mustCanonicalBlock(t, false, false, policy.ShellEnabled)
	if err != nil || !strings.Contains(string(workspaceData), workspaceBlock) {
		t.Fatalf("workspace target = %q, %v", workspaceData, err)
	}
}

func TestApplyUpdatesSafeSymlinkedAgentInstruction(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	workspace := t.TempDir()
	instructionsDir := filepath.Join(workspace, "instructions")
	if err := os.Mkdir(instructionsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(instructionsDir, "AGENTS.md")
	if err := os.WriteFile(target, []byte("# Existing\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workspace, "AGENTS.md")
	if err := os.Symlink(filepath.Join("instructions", "AGENTS.md"), path); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(workspace, "projects", "service")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policy.Path(workspace), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                project, Agents: []string{"codex"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, path) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, path)
	}
	// #nosec G304 -- target is created in this test's temporary directory.
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), mustCanonicalBlock(t, false, false, policy.ShellEnabled)) {
		t.Fatalf("symlink target does not contain the managed block:\n%s", data)
	}
}

func assertTruncationDiff(t *testing.T, result Result, path string) {
	t.Helper()
	diff := resultDiffForPath(t, result, path)
	if strings.Contains(diff, "\n+++ /dev/null\n") {
		t.Fatalf("result falsely reports symlink deletion: %s", diff)
	}
}

func assertFileSymlink(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("file symlink was replaced: mode = %s", info.Mode())
	}
}

// TestApplyDisableKeepsSafeCodexConfigDirectorySymlink covers a JMW-only file
// that lives below a directory symlink: the file goes, the operator's symlink
// stays. preserveScopedFileSymlink only rescues the file itself, so a parent
// directory symlink must not turn the deletion into a truncation.
func TestApplyDisableKeepsSafeCodexConfigDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	workspace := t.TempDir()
	targetDirectory := filepath.Join(workspace, "shared", "codex")
	if err := os.MkdirAll(targetDirectory, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDirectory, filepath.Base(codexConfig))
	managed, err := mergeCodexConfig(
		nil,
		workspace,
		policy.ShellEnabled,
		ShellPermissionAsk,
		testAIFamilies().ProfileFor(aiprofile.FamilyCodex),
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(target, managed, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	link := filepath.Join(workspace, filepath.Dir(codexConfig))
	if linkErr := os.Symlink(filepath.Join("shared", "codex"), link); linkErr != nil {
		t.Fatal(linkErr)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	result, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                workspace, Agents: []string{"codex"}, RunnerModes: testRunnerModes(t),
		AIFamilies: testAIFamilies(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, resolvedTarget) {
		t.Fatalf("updated paths = %#v, want removed %s", result.Paths, resolvedTarget)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Codex config directory symlink was replaced: mode = %s", info.Mode())
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("JMW-only target below directory symlink still exists: %v", statErr)
	}
}

func TestMCPConfigSnippetUsesAbsoluteExecutablePath(t *testing.T) {
	if _, err := MCPConfigSnippet("", testAIFamilies()); err == nil ||
		!strings.Contains(err.Error(), "scope root is required") {
		t.Fatalf("empty MCP scope error = %v", err)
	}
	snippet, err := MCPConfigSnippet(t.TempDir(), testAIFamilies())
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(snippet), &config); err != nil {
		t.Fatal(err)
	}
	servers, ok := config["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("MCP servers = %#v", config["mcpServers"])
	}
	assertServerCommand(t, servers)
}

func assertServerCommand(t *testing.T, servers map[string]any) {
	t.Helper()
	server, ok := servers["just-mcp-work"].(map[string]any)
	if !ok {
		t.Fatalf("just-mcp-work server = %#v", servers["just-mcp-work"])
	}
	command, ok := server["command"].(string)
	if !ok || !filepath.IsAbs(command) {
		t.Fatalf("server command = %#v, want an absolute path", server["command"])
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		t.Fatal(err)
	}
	if command != executable {
		t.Fatalf("server command = %q, want %q", command, executable)
	}
}

func readJSONServerArgs(t *testing.T, path string) []string {
	t.Helper()
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]serverEntry `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	return config.MCPServers[serverName].Args
}

func readCodexServerArgs(t *testing.T, path string) []string {
	t.Helper()
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]struct {
			Args []string
		} `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(data), &config); err != nil {
		t.Fatal(err)
	}
	return config.MCPServers[serverName].Args
}

// assertManagedServerArgs checks the arguments of a configuration read by the
// client of family: the fixtures apply testAIFamilies, so it declares family
// and still carries no runner selection.
func assertManagedServerArgs(
	t *testing.T,
	args []string,
	root string,
	family aiprofile.Family,
) {
	t.Helper()
	want := []string{"serve", "--root", root, "--ai", string(family)}
	if !slices.Equal(args, want) {
		t.Fatalf("server args = %#v, want %#v", args, want)
	}
}

func TestTOMLStringRoundTrips(t *testing.T) {
	for _, value := range []string{
		`C:\Users\runneradmin\just-mcp-work.exe`,
		// JSON leaves DEL raw, and TOML forbids it.
		"tool\x7fbin",
	} {
		encoded, err := tomlString(value)
		if err != nil {
			t.Fatal(err)
		}
		if strings.ContainsRune(encoded, 0x7f) {
			t.Fatalf("encoded value %q keeps a raw DEL", encoded)
		}
		var config struct {
			Command string
		}
		if _, err := toml.Decode("command = "+encoded, &config); err != nil {
			t.Fatalf("decode %s: %v", encoded, err)
		}
		if config.Command != value {
			t.Fatalf("command = %q, want %q", config.Command, value)
		}
	}
}

func TestTOMLStringRefusesInvalidUTF8(t *testing.T) {
	if encoded, err := tomlString("tool\xffbin"); err == nil {
		t.Fatalf("tomlString(invalid UTF-8) = %q, want an error", encoded)
	}
}

func assertCodexMCPConfig(t *testing.T, path, root string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]struct {
			Command           string
			Args              []string
			StartupTimeoutSec int `toml:"startup_timeout_sec"`
		} `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(data), &config); err != nil {
		t.Fatalf("decode workspace Codex config: %v", err)
	}
	server, found := config.MCPServers["just-mcp-work"]
	// Fixtures apply testAIFamilies, so the Codex configuration declares codex.
	wantArgs := []string{"serve", "--root", root, "--ai", string(aiprofile.FamilyCodex)}
	if !found || server.Command == "" ||
		!slices.Equal(server.Args, wantArgs) ||
		server.StartupTimeoutSec != 120 {
		t.Fatalf("invalid workspace Codex config:\n%s", data)
	}
}

func assertFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o, want %o", path, got, want)
	}
}

func assertSameFileMode(t *testing.T, path, referencePath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(referencePath)
	if err != nil {
		t.Fatal(err)
	}
	assertFileMode(t, path, info.Mode().Perm())
}

// assertCreatedDirMode asserts that path has the mode a directory created with
// perm gets under this process's umask.
func assertCreatedDirMode(t *testing.T, path string, perm os.FileMode) {
	t.Helper()
	reference := filepath.Join(t.TempDir(), "reference")
	if err := os.Mkdir(reference, perm); err != nil {
		t.Fatal(err)
	}
	assertSameFileMode(t, path, reference)
}

func containsPath(paths []string, want string) bool {
	return slices.Contains(paths, want)
}

func resultDiffForPath(t *testing.T, result Result, path string) string {
	t.Helper()
	if len(result.Paths) != len(result.Diffs) {
		t.Fatalf("result paths and diffs differ in length: %#v, %#v", result.Paths, result.Diffs)
	}
	for index, candidate := range result.Paths {
		if candidate == path {
			return result.Diffs[index]
		}
	}
	t.Fatalf("result paths = %#v, want %s", result.Paths, path)
	return ""
}

func TestApplyWritesClaudePermissionsWhenAccepted(t *testing.T) {
	dir := t.TempDir()
	path := claudeSettingsPath(t, dir)
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             []string{"claude"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsYes,
	}
	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, path) {
		t.Fatalf("result paths = %#v", result.Paths)
	}
	assertFileMode(t, path, 0o600)
	allow, ask := readClaudePermissions(t, path)
	managed := testClaudeManagedTools(t, ShellPermissionAsk)
	if !slices.Equal(allow, claudeSettingsAllow(managed.Allow)) || !slices.Equal(ask, managed.Ask) {
		t.Fatalf("permissions allow = %#v, ask = %#v", allow, ask)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(second.Paths, path) {
		t.Fatalf("idempotent apply changed the Claude settings: %#v", second.Paths)
	}
}

func TestApplyPlacesShellToolsInSelectedClaudeList(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		shell ShellPermission
	}{
		{name: "ask", shell: ShellPermissionAsk},
		{name: "allow", shell: ShellPermissionAllow},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := claudeSettingsPath(t, dir)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			before := "{\n" +
				"  \"model\": \"opus\",\n" +
				"  \"permissions\": {\n" +
				"    \"allow\": [\"foreign-allow\", \"mcp__just-mcp-work__retired\"],\n" +
				"    \"ask\": [\"foreign-ask\", \"mcp__just-mcp-work\"],\n" +
				"    \"deny\": [\"foreign-deny\", \"mcp__just-mcp-work__old\"]\n" +
				"  },\n" +
				"  \"env\": { \"KEEP\": \"exact\" }\n" +
				"}\n"
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    testCase.shell,
				Dir:                dir,
				Agents:             []string{"claude"},
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
				ClaudePermissions:  ClaudePermissionsYes,
			}); err != nil {
				t.Fatal(err)
			}
			allow, ask := readClaudePermissions(t, path)
			managed := testClaudeManagedTools(t, testCase.shell)
			if want := append(
				[]string{"foreign-allow"},
				claudeSettingsAllow(managed.Allow)...,
			); !slices.Equal(allow, want) {
				t.Fatalf("shell permission %s wrote allow = %#v, want %#v", testCase.shell, allow, want)
			}
			if want := append([]string{"foreign-ask"}, managed.Ask...); !slices.Equal(ask, want) {
				t.Fatalf("shell permission %s wrote ask = %#v, want %#v", testCase.shell, ask, want)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			assertContainsEvery(t, string(data),
				`"model": "opus"`,
				`"env": { "KEEP": "exact" }`,
				`"deny": ["foreign-deny"]`,
			)
		})
	}
}

// TestApplyDisabledShellKeepsForeignClaudeEntries sweeps the shell rules an
// enabled run wrote out of Claude settings when the shell mode turns disabled,
// and nothing the operator owns: foreign allow and ask entries, the deny list
// and the non-permission keys stay as they were.
func TestApplyDisabledShellKeepsForeignClaudeEntries(t *testing.T) {
	for _, permission := range []ShellPermission{ShellPermissionAsk, ShellPermissionAllow} {
		t.Run(string(permission), func(t *testing.T) {
			dir := t.TempDir()
			path := claudeSettingsPath(t, dir)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			before := "{\n" +
				"  \"model\": \"opus\",\n" +
				"  \"permissions\": {\n" +
				"    \"allow\": [\"foreign-allow\"],\n" +
				"    \"ask\": [\"foreign-ask\"],\n" +
				"    \"deny\": [\"foreign-deny\", \"foreign-deny-two\"]\n" +
				"  },\n" +
				"  \"env\": { \"KEEP\": \"exact\" }\n" +
				"}\n"
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			options := Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    permission,
				Dir:                dir,
				Agents:             []string{"claude"},
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
				ClaudePermissions:  ClaudePermissionsYes,
			}
			if _, err := Apply(options); err != nil {
				t.Fatal(err)
			}
			enabledAllow, enabledAsk := readClaudePermissions(t, path)
			shellRules := claudeToolRules("define_shell_block", "run_shell_command", "start_shell_command")
			for _, rule := range shellRules {
				if !slices.Contains(enabledAllow, rule) && !slices.Contains(enabledAsk, rule) {
					t.Fatalf(
						"enabled run wrote no %s rule: allow = %#v, ask = %#v",
						rule,
						enabledAllow,
						enabledAsk,
					)
				}
			}

			options.Shell = policy.ShellDisabled
			options.ShellPermission = ""
			if _, err := Apply(options); err != nil {
				t.Fatal(err)
			}
			allow, ask := readClaudePermissions(t, path)
			disabled, err := ClaudeManagedTools(policy.ShellDisabled, "")
			if err != nil {
				t.Fatal(err)
			}
			if want := append(
				[]string{"foreign-allow"},
				claudeSettingsAllow(disabled.Allow)...,
			); !slices.Equal(allow, want) {
				t.Fatalf("disabled run left allow = %#v, want %#v", allow, want)
			}
			if want := []string{"foreign-ask"}; !slices.Equal(ask, want) {
				t.Fatalf("disabled run left ask = %#v, want %#v", ask, want)
			}
			for _, rule := range shellRules {
				if slices.Contains(allow, rule) || slices.Contains(ask, rule) {
					t.Fatalf("disabled run kept the shell rule %s: allow = %#v, ask = %#v", rule, allow, ask)
				}
			}
			assertContainsEvery(t, string(readTestFile(t, path)),
				`"model": "opus"`,
				`"env": { "KEEP": "exact" }`,
				`"deny": ["foreign-deny", "foreign-deny-two"]`,
			)
		})
	}
}

func assertContainsEvery(t *testing.T, data string, wanted ...string) {
	t.Helper()
	for _, want := range wanted {
		if !strings.Contains(data, want) {
			t.Fatalf("lost foreign bytes %q:\n%s", want, data)
		}
	}
}

func TestApplyOmitsEmptyOwnedListAndMovesShellToolsOnRerun(t *testing.T) {
	dir := t.TempDir()
	path := claudeSettingsPath(t, dir)
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAllow,
		Dir:                dir,
		Agents:             []string{"claude"},
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsYes,
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	allow, ask := readClaudePermissions(t, path)
	allowManaged := testClaudeManagedTools(t, ShellPermissionAllow)
	if !slices.Equal(allow, claudeSettingsAllow(allowManaged.Allow)) || len(ask) != 0 {
		t.Fatalf("allow choice wrote allow = %#v, ask = %#v", allow, ask)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(second.Paths, path) {
		t.Fatalf("idempotent allow apply changed the Claude settings: %#v", second.Paths)
	}
	var settings map[string]any
	readJSONFile(t, path, &settings)
	permissions, ok := settings["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("permissions = %#v, want object", settings["permissions"])
	}
	if _, exists := permissions["ask"]; exists {
		t.Fatalf("allow choice created an ask list: %#v", permissions["ask"])
	}

	options.ShellPermission = ShellPermissionAsk
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	allow, ask = readClaudePermissions(t, path)
	askManaged := testClaudeManagedTools(t, ShellPermissionAsk)
	if !slices.Equal(allow, claudeSettingsAllow(askManaged.Allow)) ||
		!slices.Equal(ask, askManaged.Ask) {
		t.Fatalf("rerun with ask wrote allow = %#v, ask = %#v", allow, ask)
	}
	for _, shellRule := range allowManaged.Allow[len(askManaged.Allow):] {
		if slices.Contains(allow, shellRule) || !slices.Contains(ask, shellRule) {
			t.Fatalf("shell rule %q was not moved cleanly: allow = %#v, ask = %#v", shellRule, allow, ask)
		}
	}
}

func TestApplyReplacesEveryManagedClaudeEntry(t *testing.T) {
	dir := t.TempDir()
	settings := claudeSettingsPath(t, dir)
	if err := os.MkdirAll(filepath.Dir(settings), 0o750); err != nil {
		t.Fatal(err)
	}
	before := `{
	  "model": "opus",
	  "permissions": {
	    "allow": ["Bash(git status:*)", "mcp__just-mcp-work__retired_tool"],
	    "ask": ["mcp__just-mcp-work", "Bash(git add:*)"],
	    "deny": ["mcp__just-mcp-work__run_shell_command", "mcp__just-mcp-work-other__keep"]
	  }
	}`
	if err := os.WriteFile(settings, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"claude"},
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			ClaudePermissions:  ClaudePermissionsYes,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, settings) {
		t.Fatalf("result paths = %#v", result.Paths)
	}
	// #nosec G304 -- settings is created in this test's temporary directory.
	data, err := os.ReadFile(settings)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if decodeErr := json.Unmarshal(data, &config); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if config["model"] != "opus" {
		t.Fatalf("unrelated settings were clobbered: %#v", config)
	}
	permissions, ok := config["permissions"].(map[string]any)
	if !ok {
		t.Fatalf("permissions = %#v", config["permissions"])
	}
	allow := stringList(t, permissions["allow"])
	ask := stringList(t, permissions["ask"])
	deny := stringList(t, permissions["deny"])
	managed := testClaudeManagedTools(t, ShellPermissionAsk)
	if !slices.Equal(
		allow,
		append([]string{"Bash(git status:*)"}, claudeSettingsAllow(managed.Allow)...),
	) {
		t.Fatalf("allow = %#v", allow)
	}
	if !slices.Equal(ask, append([]string{"Bash(git add:*)"}, managed.Ask...)) {
		t.Fatalf("ask = %#v", ask)
	}
	if !slices.Equal(deny, []string{"mcp__just-mcp-work-other__keep"}) {
		t.Fatalf("deny = %#v", deny)
	}
	if strings.Contains(string(data), "retired_tool") {
		t.Fatalf("unknown managed entry survived:\n%s", data)
	}
}

// TestOperatorsAnswerAboutRunLogsStands moves one log rule out of the allow list
// init wrote: serve accepts that, a later init repeats it, and cleanup keeps it.
func TestOperatorsAnswerAboutRunLogsStands(t *testing.T) {
	managed := testClaudeManagedTools(t, ShellPermissionAsk)
	for _, list := range []string{"deny", "ask"} {
		for _, rule := range claudeSettingsAllow(nil) {
			t.Run(list+" "+rule, func(t *testing.T) {
				dir := t.TempDir()
				path := claudeSettingsPath(t, dir)
				options := Options{
					Shell:              policy.ShellEnabled,
					InstructionsTarget: InstructionsTargetWorkspace,
					ShellPermission:    ShellPermissionAsk,
					Dir:                dir,
					Agents:             []string{"claude"},
					AIFamilies:         testAIFamilies(),
					RunnerModes:        testRunnerModes(t),
					ClaudePermissions:  ClaudePermissionsYes,
				}
				if _, err := Apply(options); err != nil {
					t.Fatal(err)
				}
				lists := map[string][]string{
					"allow": slices.DeleteFunc(
						claudeSettingsAllow(managed.Allow),
						func(entry string) bool { return entry == rule },
					),
					"ask": managed.Ask,
				}
				lists[list] = append([]string{rule}, lists[list]...)
				writeJSONFile(t, path, map[string]any{"permissions": lists})
				if _, err := VerifyManagedSurfaces(dir, policy.ShellEnabled); err != nil {
					t.Errorf("serve refuses the operator's answer: %v", err)
				}

				if _, err := Apply(options); err != nil {
					t.Fatal(err)
				}
				lists["allow"] = managed.Allow
				if got := claudePermissionLists(t, path); !reflect.DeepEqual(got, lists) {
					t.Errorf("permissions after init = %v, want %v", got, lists)
				}
				if _, err := VerifyManagedSurfaces(dir, policy.ShellEnabled); err != nil {
					t.Errorf("serve refuses what init wrote: %v", err)
				}

				options.ClaudePermissions = ClaudePermissionsNo
				if _, err := Apply(options); err != nil {
					t.Fatal(err)
				}
				if got := claudePermissionLists(t, path); !slices.Equal(got[list], []string{rule}) {
					t.Errorf("permissions after cleanup = %v, want %s in %s", got, rule, list)
				}
			})
		}
	}
}

func claudePermissionLists(t *testing.T, path string) map[string][]string {
	t.Helper()
	var settings struct {
		Permissions map[string][]string `json:"permissions"`
	}
	if err := json.Unmarshal(readTestFile(t, path), &settings); err != nil {
		t.Fatal(err)
	}
	return settings.Permissions
}

func TestApplySkipsClaudePermissionsWithoutApproval(t *testing.T) {
	for _, testCase := range []struct {
		options Options
		name    string
	}{
		{name: "declined", options: Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			ClaudePermissions:  ClaudePermissionsAsk,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			Confirm: func(ShellPermission, string, string) (bool, error) {
				return false, nil
			},
		}},
		{name: "no confirmation available", options: Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			ClaudePermissions:  ClaudePermissionsAsk,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		}},
		{name: "opted out", options: Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			ClaudePermissions:  ClaudePermissionsNo,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		}},
		{name: "claude not selected", options: Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Agents:             []string{"codex"},
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			ClaudePermissions:  ClaudePermissionsYes,
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			options := testCase.options
			options.Dir = dir
			if options.Agents == nil {
				options.Agents = []string{"claude"}
			}
			result, err := Apply(options)
			if err != nil {
				t.Fatal(err)
			}
			path := claudeSettingsPath(t, dir)
			if containsPath(result.Paths, path) {
				t.Fatalf("result reports an unwritten path: %#v", result.Paths)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("Claude settings were written: %v", statErr)
			}
		})
	}
}

func TestApplyReportsClaudePermissionsDiffWithoutAskingOnDryRun(t *testing.T) {
	dir := t.TempDir()
	confirmed := false
	result, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"claude"},
			DryRun:             true,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			Confirm: func(ShellPermission, string, string) (bool, error) {
				confirmed = true
				return true, nil
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if confirmed {
		t.Fatal("dry run asked for a confirmation")
	}
	path := claudeSettingsPath(t, dir)
	if !containsPath(result.Paths, path) {
		t.Fatalf("result paths = %#v", result.Paths)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("dry run wrote the Claude settings: %v", statErr)
	}
	if !strings.Contains(strings.Join(result.Diffs, "\n"), ClaudeToolPrefix+"run_task") {
		t.Fatalf("diffs do not describe the managed tools: %#v", result.Diffs)
	}
}

func TestApplyRejectsInvalidClaudePermissionLists(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		settings  string
		wantError string
	}{
		{
			name:      "permissions is not an object",
			settings:  `{"permissions": []}`,
			wantError: "is not an object",
		},
		{
			name:      "allow is not a list",
			settings:  `{"permissions": {"allow": "all"}}`,
			wantError: "permissions.allow",
		},
		{
			name:      "invalid JSON",
			settings:  "{",
			wantError: "decode existing",
		},
		{
			name:      "duplicate key",
			settings:  `{"permissions": {"allow": []}, "permissions": {"ask": []}}`,
			wantError: "occurs more than once",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := claudeSettingsPath(t, dir)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			path = resolvedTestPath(t, path)
			if err := os.WriteFile(path, []byte(testCase.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Apply(
				Options{
					Shell:              policy.ShellEnabled,
					InstructionsTarget: InstructionsTargetWorkspace,
					ShellPermission:    ShellPermissionAsk,
					Dir:                dir,
					Agents:             []string{"claude"},
					AIFamilies:         testAIFamilies(),
					RunnerModes:        testRunnerModes(t),
					ClaudePermissions:  ClaudePermissionsYes,
				},
			)
			if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Fatalf("Apply error = %v, want %q", err, testCase.wantError)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(data) != testCase.settings {
				t.Fatalf("rejected settings were changed:\n%s", data)
			}
		})
	}
}

// TestApplyWritesClaudePermissionsOverNullLists covers the settings file that
// spells an unset permission list as null. validateClaudePermissions accepts
// that spelling, so the edit has to write the list rather than reject it.
func TestApplyWritesClaudePermissionsOverNullLists(t *testing.T) {
	dir := t.TempDir()
	path := claudeSettingsPath(t, dir)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	settings := "{\n  \"permissions\": {\n    \"allow\": null,\n    \"ask\": null\n  }\n}\n"
	if err := os.WriteFile(path, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	options := Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir, Agents: []string{"claude"}, RunnerModes: testRunnerModes(t),
		AIFamilies:        testAIFamilies(),
		ClaudePermissions: ClaudePermissionsYes,
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	allow, ask := readClaudePermissions(t, path)
	managed := testClaudeManagedTools(t, ShellPermissionAsk)
	if !slices.Equal(allow, claudeSettingsAllow(managed.Allow)) || !slices.Equal(ask, managed.Ask) {
		t.Fatalf("allow = %#v, ask = %#v", allow, ask)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if containsPath(second.Paths, path) {
		t.Fatal("second apply rewrote the settings")
	}
}

// TestApplyRejectsUnusableMCPConfig keeps init from editing a configuration it
// cannot merge into, and from touching the file it refused.
func TestApplyRejectsUnusableMCPConfig(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		config    string
		wantError string
	}{
		{
			name:      "mcpServers is not an object",
			config:    `{"mcpServers": "everything"}`,
			wantError: "mcpServers in .mcp.json is not an object",
		},
		{
			name:      "duplicate key",
			config:    `{"mcpServers": {}, "mcpServers": {}}`,
			wantError: `object key "mcpServers" occurs more than once`,
		},
		{
			name:      "duplicate server key",
			config:    `{"mcpServers": {"other": {}, "other": {}}}`,
			wantError: `object key "other" occurs more than once`,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, mcpConfig)
			if err := os.WriteFile(path, []byte(testCase.config), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    ShellPermissionAsk,
				Dir:                dir, Agents: []string{"codex"}, WriteMCPConfig: true,
				AIFamilies:  testAIFamilies(),
				RunnerModes: testRunnerModes(t),
			})
			if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Fatalf("Apply error = %v, want %q", err, testCase.wantError)
			}
			// #nosec G304 -- path is created in this test's temporary directory.
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(data) != testCase.config {
				t.Fatalf("rejected config was changed:\n%s", data)
			}
		})
	}
}

func TestApplyReportsClaudePermissionConfirmationFailure(t *testing.T) {
	dir := t.TempDir()
	_, err := Apply(
		Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    ShellPermissionAsk,
			Dir:                dir,
			Agents:             []string{"claude"},
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
			Confirm: func(ShellPermission, string, string) (bool, error) {
				return false, os.ErrClosed
			},
		},
	)
	if err == nil || !strings.Contains(err.Error(), "confirm") {
		t.Fatalf("Apply error = %v", err)
	}
}

func TestParseClaudePermissions(t *testing.T) {
	for _, testCase := range []struct {
		value string
		want  ClaudePermissions
	}{
		{value: "", want: ClaudePermissionsAsk},
		{value: "ask", want: ClaudePermissionsAsk},
		{value: " YES ", want: ClaudePermissionsYes},
		{value: "No", want: ClaudePermissionsNo},
	} {
		got, err := ParseClaudePermissions(testCase.value)
		if err != nil || got != testCase.want {
			t.Fatalf("ParseClaudePermissions(%q) = %q, %v", testCase.value, got, err)
		}
	}
	if _, err := ParseClaudePermissions("maybe"); err == nil {
		t.Fatal("ParseClaudePermissions accepted an unsupported mode")
	}
}

func TestParseShellPermission(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		value     string
		want      ShellPermission
		wantError bool
	}{
		{name: "allow", value: "allow", want: ShellPermissionAllow},
		{name: "ask", value: "ask", want: ShellPermissionAsk},
		{name: "case and whitespace", value: "  AlLoW\t", want: ShellPermissionAllow},
		{name: "empty", wantError: true},
		{name: "unknown", value: "maybe", wantError: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := ParseShellPermission(testCase.value)
			if (err != nil) != testCase.wantError || got != testCase.want {
				t.Fatalf(
					"ParseShellPermission(%q) = %q, %v; want %q, error %t",
					testCase.value,
					got,
					err,
					testCase.want,
					testCase.wantError,
				)
			}
		})
	}
}

func TestClaudeManagedToolsPlacesShellRulesWithoutChangingTheUnion(t *testing.T) {
	ask := testClaudeManagedTools(t, ShellPermissionAsk)
	allow := testClaudeManagedTools(t, ShellPermissionAllow)
	shellRules := claudeToolRules(
		"define_shell_block",
		"run_shell_command",
		"start_shell_command",
	)
	if !slices.Equal(ask.Ask, shellRules) {
		t.Fatalf("ask choice shell rules = %#v, want %#v", ask.Ask, shellRules)
	}
	if len(allow.Ask) != 0 {
		t.Fatalf("allow choice ask rules = %#v, want empty", allow.Ask)
	}
	if !slices.Equal(allow.Allow[len(allow.Allow)-len(shellRules):], shellRules) {
		t.Fatalf("allow choice does not end with shell rules: %#v", allow.Allow)
	}
	if !slices.Equal(
		slices.Concat(ask.Allow, ask.Ask),
		slices.Concat(allow.Allow, allow.Ask),
	) {
		t.Fatalf("managed rule union differs: ask = %#v, allow = %#v", ask, allow)
	}
	if _, err := ClaudeManagedTools(policy.ShellEnabled, ""); err == nil {
		t.Fatal("ClaudeManagedTools accepted an empty shell permission")
	}
}

// TestClaudeManagedToolsDisabledShellKeepsOnlyTheTaskTools pins the disabled
// mode to the task tools of the enabled one: the server registers no shell tool
// there, so no client permission may name one.
func TestClaudeManagedToolsDisabledShellKeepsOnlyTheTaskTools(t *testing.T) {
	disabled, err := ClaudeManagedTools(policy.ShellDisabled, "")
	if err != nil {
		t.Fatal(err)
	}
	ask := testClaudeManagedTools(t, ShellPermissionAsk)
	if !slices.Equal(disabled.Allow, ask.Allow) {
		t.Fatalf("disabled allow = %#v, want the task tools %#v", disabled.Allow, ask.Allow)
	}
	if len(disabled.Ask) != 0 {
		t.Fatalf("disabled ask = %#v, want empty", disabled.Ask)
	}
	for _, rule := range disabled.Allow {
		if strings.Contains(rule, "shell") {
			t.Fatalf("disabled allow carries the shell rule %q: %#v", rule, disabled.Allow)
		}
	}
}

func TestClaudeManagedToolsRefusesAPermissionTheModeCannotPlace(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		shell      policy.Shell
		permission ShellPermission
		want       string
	}{
		{
			name:       "disabled with allow",
			shell:      policy.ShellDisabled,
			permission: ShellPermissionAllow,
			want:       "disabled shell mode has no shell permission",
		},
		{
			name:       "disabled with ask",
			shell:      policy.ShellDisabled,
			permission: ShellPermissionAsk,
			want:       "disabled shell mode has no shell permission",
		},
		{
			name:  "enabled without a permission",
			shell: policy.ShellEnabled,
			want:  "use allow or ask",
		},
		{
			name:       "enabled with an unknown permission",
			shell:      policy.ShellEnabled,
			permission: "sometimes",
			want:       "use allow or ask",
		},
		{name: "empty mode", permission: ShellPermissionAsk, want: "enabled, disabled"},
		{name: "empty mode without a permission", want: "enabled, disabled"},
		{
			name:       "unknown mode",
			shell:      "sometimes",
			permission: ShellPermissionAsk,
			want:       "enabled, disabled",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			managed, err := ClaudeManagedTools(testCase.shell, testCase.permission)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf(
					"ClaudeManagedTools(%q, %q) = %#v, %v; want an error with %q",
					testCase.shell,
					testCase.permission,
					managed,
					err,
					testCase.want,
				)
			}
		})
	}
}

func TestApplyDisabledShellWritesNoShellPermissions(t *testing.T) {
	dir := t.TempDir()
	options := Options{
		Shell:              policy.ShellDisabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		Dir:                dir,
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsYes,
		AskShellPermission: func(ShellPermission, bool) (ShellPermission, error) {
			t.Fatal("disabled shell mode asked for a shell permission")
			return "", nil
		},
	}
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	assertNoShellPermissions(t, dir)
	wantGuide := mustShellModeText(t, promptText, policy.ShellDisabled) + "\n"
	if gotGuide := string(readTestFile(t, filepath.Join(dir, guideFile))); gotGuide != wantGuide {
		t.Fatalf("disabled agent guide = %q, want the disabled-mode guide text %q", gotGuide, wantGuide)
	}
	var settings struct {
		Permissions map[string]json.RawMessage `json:"permissions"`
	}
	settingsData := readTestFile(t, claudeSettingsPath(t, dir))
	if err := json.Unmarshal(settingsData, &settings); err != nil {
		t.Fatal(err)
	}
	if _, hasAsk := settings.Permissions["ask"]; hasAsk {
		t.Fatalf("disabled Claude settings carry an ask list:\n%s", settingsData)
	}
	second, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Paths) != 0 {
		t.Fatalf("second disabled Apply() changed paths: %#v", second.Paths)
	}
}

// TestApplyDisabledShellRemovesEarlierShellPermissions switches an enabled
// workspace to the disabled shell mode with every agent selected: the shell rules
// and approval lines the enabled run wrote must not survive the switch.
func TestApplyDisabledShellRemovesEarlierShellPermissions(t *testing.T) {
	for _, permission := range []ShellPermission{ShellPermissionAsk, ShellPermissionAllow} {
		t.Run(string(permission), func(t *testing.T) {
			dir := t.TempDir()
			modes := testRunnerModes(t)
			if _, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    permission,
				Dir:                dir,
				WriteMCPConfig:     true,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        modes,
				ClaudePermissions:  ClaudePermissionsYes,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := Apply(Options{
				Shell:              policy.ShellDisabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				Dir:                dir,
				WriteMCPConfig:     true,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        modes,
				ClaudePermissions:  ClaudePermissionsYes,
			}); err != nil {
				t.Fatalf("disabled Apply() error = %v, want nil", err)
			}
			assertNoShellPermissions(t, dir)
		})
	}
}

// assertNoShellPermissions checks the generated permission surfaces of a disabled
// shell mode: Claude and Cursor allow no shell tool, Codex approves only task
// tools, and the managed manifest records no shell permission.
func assertNoShellPermissions(t *testing.T, dir string) {
	t.Helper()
	disabled, err := ClaudeManagedTools(policy.ShellDisabled, "")
	if err != nil {
		t.Fatal(err)
	}
	allow, ask := readClaudePermissions(t, claudeSettingsPath(t, dir))
	if want := claudeSettingsAllow(disabled.Allow); !slices.Equal(allow, want) {
		t.Fatalf("disabled Claude allow = %#v, want the task tools %#v", allow, want)
	}
	if len(ask) != 0 {
		t.Fatalf("disabled Claude ask = %#v, want empty", ask)
	}
	for _, rule := range allow {
		if strings.Contains(rule, "shell") {
			t.Fatalf("disabled Claude allow carries the shell rule %q: %#v", rule, allow)
		}
	}
	codexData := readTestFile(t, filepath.Join(dir, codexConfig))
	assertCodexShellApprovalModes(t, codexData, disabled)
	cursorAllow := cursorAllowEntries(t, cursorPermissionsContent(t, dir))
	for _, tool := range []string{
		"define_shell_block",
		"run_shell_command",
		"start_shell_command",
	} {
		if strings.Contains(string(codexData), "tools."+tool+".") {
			t.Fatalf("disabled Codex config carries the shell tool %s:\n%s", tool, codexData)
		}
		if rule := "Mcp(" + serverName + ":" + tool + ")"; slices.Contains(cursorAllow, rule) {
			t.Fatalf("disabled Cursor allow carries the shell rule %q", rule)
		}
	}
	manifest, manifestData := readManagedManifest(t, dir)
	if manifest.ShellPermission != "" ||
		strings.Contains(string(manifestData), "shell_permission") {
		t.Fatalf("disabled managed manifest records a shell permission:\n%s", manifestData)
	}
}

func TestApplyRefusesShellPermissionInDisabledModeBeforeWriting(t *testing.T) {
	for _, permission := range []ShellPermission{ShellPermissionAsk, ShellPermissionAllow} {
		t.Run(string(permission), func(t *testing.T) {
			dir := t.TempDir()
			_, err := Apply(Options{
				Shell:              policy.ShellDisabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				ShellPermission:    permission,
				Dir:                dir,
				WriteMCPConfig:     true,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
				ClaudePermissions:  ClaudePermissionsYes,
			})
			want := "validate Options.ShellPermission: the disabled shell mode has no " +
				"shell permission, got \"" + string(permission) + "\""
			if err == nil || err.Error() != want {
				t.Fatalf("Apply() error = %v, want %q", err, want)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("refused disabled Apply() wrote %d entries", len(entries))
			}
		})
	}
}

func TestApplyRejectsInvalidShellPermission(t *testing.T) {
	for _, shellPermission := range []ShellPermission{"sometimes"} {
		_, err := Apply(Options{
			Shell:              policy.ShellEnabled,
			InstructionsTarget: InstructionsTargetWorkspace,
			ShellPermission:    shellPermission,
			AIFamilies:         testAIFamilies(),
			RunnerModes:        testRunnerModes(t),
		})
		if err == nil || !strings.Contains(err.Error(), "Options.ShellPermission") {
			t.Fatalf(
				"Apply(%q) error = %v, want Options.ShellPermission validation",
				shellPermission,
				err,
			)
		}
	}
}

func TestApplyAllowsUnsetShellPermissionWithoutClaudeSettingsSurface(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		permissions ClaudePermissions
		agents      []string
	}{
		{name: "codex only", agents: []string{"codex"}},
		{
			name:        "Claude permissions removed",
			agents:      []string{"claude"},
			permissions: ClaudePermissionsNo,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				Dir:                t.TempDir(),
				Agents:             testCase.agents,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
				ClaudePermissions:  testCase.permissions,
			})
			if err != nil {
				t.Fatalf("Apply() error = %v, want nil", err)
			}
		})
	}
}

func TestApplyRequiresShellPermissionCallbackWhenChoiceIsUnset(t *testing.T) {
	dir := t.TempDir()
	_, err := Apply(Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: InstructionsTargetWorkspace,
		Dir:                dir,
		Agents:             []string{"codex"},
		WriteMCPConfig:     true,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
	})
	if err == nil || !strings.Contains(err.Error(), "Options.AskShellPermission") {
		t.Fatalf("Apply() error = %v, want missing Options.AskShellPermission", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "AGENTS.md")); !os.IsNotExist(statErr) {
		t.Fatalf("missing shell permission callback wrote AGENTS.md: %v", statErr)
	}
}

func TestApplyResolvesShellPermissionAfterNormalizingAgents(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		wantOffer   ShellPermission
		agents      []string
		current     bool
		wantCurrent bool
	}{
		{
			name:      "mixed-case Claude uses default",
			agents:    []string{" Claude "},
			wantOffer: ShellPermissionAsk,
		},
		{
			name:        "empty selection uses current Claude placement",
			current:     true,
			wantCurrent: true,
			wantOffer:   ShellPermissionAllow,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			if testCase.current {
				path := filepath.Join(dir, claudeSettings)
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatal(err)
				}
				managed := testClaudeManagedTools(t, ShellPermissionAllow)
				settings, err := json.Marshal(map[string]any{
					"permissions": map[string]any{"allow": managed.Allow},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, settings, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			asked := 0
			_, err := Apply(Options{
				Shell:              policy.ShellEnabled,
				InstructionsTarget: InstructionsTargetWorkspace,
				Dir:                dir,
				Agents:             testCase.agents,
				AIFamilies:         testAIFamilies(),
				RunnerModes:        testRunnerModes(t),
				ClaudePermissions:  ClaudePermissionsYes,
				AskShellPermission: func(
					offer ShellPermission,
					current bool,
				) (ShellPermission, error) {
					asked++
					if offer != testCase.wantOffer || current != testCase.wantCurrent {
						t.Fatalf(
							"shell offer = %q, %t; want %q, %t",
							offer,
							current,
							testCase.wantOffer,
							testCase.wantCurrent,
						)
					}
					return offer, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if asked != 1 {
				t.Fatalf("shell permission callback calls = %d, want 1", asked)
			}
		})
	}
}

func TestValidateMergedCodexConfigRejectsMissingServerTable(t *testing.T) {
	_, err := validateMergedCodexConfig("approval_policy = \"on-request\"\n")
	if err == nil || !strings.Contains(err.Error(), codexTable) {
		t.Fatalf("validateMergedCodexConfig() error = %v, want missing %s", err, codexTable)
	}
}

func TestCurrentShellPermission(t *testing.T) {
	defineRule := ClaudeToolPrefix + "define_shell_block"
	runRule := ClaudeToolPrefix + "run_shell_command"
	startRule := ClaudeToolPrefix + "start_shell_command"
	for _, testCase := range []struct {
		name     string
		settings string
		want     ShellPermission
		exists   bool
		found    bool
	}{
		{name: "no file", want: ShellPermissionAsk},
		{
			name: "allow",
			settings: `{"permissions":{"allow":["` + defineRule + `","` + runRule +
				`","` + startRule + `"],"ask":[]}}`,
			exists: true,
			want:   ShellPermissionAllow,
			found:  true,
		},
		{
			name: "ask",
			settings: `{"permissions":{"allow":[],"ask":["` + defineRule + `","` +
				runRule + `","` + startRule + `"]}}`,
			exists: true,
			want:   ShellPermissionAsk,
			found:  true,
		},
		{
			name:     "legacy allow",
			settings: `{"permissions":{"allow":["` + runRule + `","` + startRule + `"],"ask":[]}}`,
			exists:   true,
			want:     ShellPermissionAllow,
			found:    true,
		},
		{
			name: "define rule split from legacy rules",
			settings: `{"permissions":{"allow":["` + runRule + `","` + startRule +
				`"],"ask":["` + defineRule + `"]}}`,
			exists: true,
			want:   ShellPermissionAsk,
		},
		{
			name: "contradictory",
			settings: `{"permissions":{"allow":["` + runRule + `","` + startRule +
				`"],"ask":["` + runRule + `","` + startRule + `"]}}`,
			exists: true,
			want:   ShellPermissionAsk,
		},
		{
			name:     "partial",
			settings: `{"permissions":{"allow":[],"ask":["` + runRule + `"]}}`,
			exists:   true,
			want:     ShellPermissionAsk,
		},
		{
			name: "split",
			settings: `{"permissions":{"allow":["` + runRule + `"],"ask":["` +
				startRule + `"]}}`,
			exists: true,
			want:   ShellPermissionAsk,
		},
		{
			name:     "absent from both",
			settings: `{"permissions":{"allow":["foreign"],"ask":[]}}`,
			exists:   true,
			want:     ShellPermissionAsk,
		},
		{name: "empty file", exists: true, want: ShellPermissionAsk},
		{name: "whitespace file", settings: " \n\t", exists: true, want: ShellPermissionAsk},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			if testCase.exists {
				path := filepath.Join(dir, claudeSettings)
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(testCase.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, found, err := CurrentShellPermission(dir)
			if err != nil || got != testCase.want || found != testCase.found {
				t.Fatalf(
					"CurrentShellPermission() = (%q, %t, %v), want (%q, %t, nil)",
					got,
					found,
					err,
					testCase.want,
					testCase.found,
				)
			}
		})
	}
}

func TestCurrentShellPermissionReportsMalformedSettings(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		settings string
	}{
		{name: "invalid JSON", settings: "{not json"},
		{
			name: "duplicate permissions key",
			settings: `{"permissions":{"allow":[]},` +
				`"permissions":{"ask":[]}}`,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, claudeSettings)
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			path = resolvedTestPath(t, path)
			if err := os.WriteFile(path, []byte(testCase.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := CurrentShellPermission(dir); err == nil ||
				!strings.Contains(err.Error(), path) {
				t.Fatalf("CurrentShellPermission error = %v, want malformed settings path", err)
			}
		})
	}
}

func TestCurrentShellPermissionReportsUnreadableSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, claudeSettings)
	if err := os.MkdirAll(path, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CurrentShellPermission(dir); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("CurrentShellPermission error = %v, want unreadable settings path", err)
	}
}

func TestClaudeManagedToolsUseTheServerPrefix(t *testing.T) {
	managed := testClaudeManagedTools(t, ShellPermissionAsk)
	seen := map[string]struct{}{}
	for _, rule := range slices.Concat(managed.Allow, managed.Ask) {
		if !strings.HasPrefix(rule, ClaudeToolPrefix) || !isManagedClaudeRule(rule) {
			t.Fatalf("managed rule %q is not addressed to this server", rule)
		}
		if _, exists := seen[rule]; exists {
			t.Fatalf("managed rule %q is listed twice", rule)
		}
		seen[rule] = struct{}{}
	}
	for _, foreign := range []string{
		"mcp__just-mcp-work-other__run_task",
		"Read(~/.local/state/other/**)",
		"Read",
	} {
		if isManagedClaudeRule(foreign) {
			t.Errorf("foreign entry %q is treated as managed", foreign)
		}
	}
}

func TestApplyProjectInstructionsStayInNestedProject(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, policy.Path(root), []byte("{}\n"))
	rootInstructions := filepath.Join(root, "CLAUDE.md")
	rootContent := []byte("shared workspace instructions\n")
	writeTestFile(t, rootInstructions, rootContent)

	result, err := Apply(instructionTargetTestOptions(
		t,
		project,
		InstructionsTargetProject,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	projectInstructions := filepath.Join(project, "CLAUDE.md")
	if !containsPath(result.Paths, projectInstructions) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, projectInstructions)
	}
	if got := readTestFile(t, rootInstructions); !bytes.Equal(got, rootContent) {
		t.Fatalf("scope-root instructions changed:\n%s", got)
	}
	if got := readTestFile(t, projectInstructions); !bytes.Contains(got, []byte(beginMarker)) {
		t.Fatalf("project instructions have no managed block:\n%s", got)
	}
}

func TestApplyWorkspaceInstructionsKeepCanonicalBytes(t *testing.T) {
	root := t.TempDir()
	result, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "CLAUDE.md")
	if !containsPath(result.Paths, path) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, path)
	}
	want, err := managedContent(
		nil,
		agentTargets()[0].target.header,
		false,
		false,
		policy.ShellEnabled,
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, path); !bytes.Equal(got, want) {
		t.Fatalf("workspace instructions:\n%s\nwant:\n%s", got, want)
	}
}

func TestApplyOmitsOutsideDirAtScopeRootWithMachineInstructions(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	result, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	machinePath := resolvedTestPath(t, filepath.Join(home, ".claude", "CLAUDE.md"))
	if !containsPath(result.Paths, machinePath) {
		t.Fatalf("updated paths = %v, want %s", result.Paths, machinePath)
	}
	if result.ScopeAboveDir || result.OutsideDir != nil {
		t.Fatalf(
			"ScopeAboveDir = %t, OutsideDir = %v, want false and nil",
			result.ScopeAboveDir,
			result.OutsideDir,
		)
	}
}

func TestApplyMachineInstructionsStayOutsideManifestSurfaces(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	result, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	machinePath := resolvedTestPath(t, filepath.Join(home, ".claude", "CLAUDE.md"))
	if !containsPath(result.Paths, machinePath) {
		t.Fatalf("updated paths = %#v, want %s", result.Paths, machinePath)
	}
	if _, statErr := os.Stat(filepath.Join(root, "CLAUDE.md")); !os.IsNotExist(statErr) {
		t.Fatalf("machine target touched workspace instructions: %v", statErr)
	}
	manifest, _ := readManagedManifest(t, root)
	if manifest.AgentInstructions == nil ||
		manifest.AgentInstructions.Target != string(InstructionsTargetMachine) ||
		!slices.Equal(manifest.AgentInstructions.Agents, []string{"claude"}) {
		t.Fatalf("recorded instructions = %#v", manifest.AgentInstructions)
	}
	for _, surface := range manifest.Surfaces {
		if surface.Kind == manifestKindAgentInstructions {
			t.Fatalf("machine instruction was recorded as a manifest surface: %#v", surface)
		}
	}
	if got := readTestFile(t, machinePath); bytes.HasPrefix(got, []byte("# Workspace instructions")) ||
		!bytes.HasPrefix(got, []byte(beginMarker)) {
		t.Fatalf("new machine instructions contain unexpected framing:\n%s", got)
	}
	if err := os.Remove(machinePath); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyManagedSurfaces(root, policy.ShellEnabled); err != nil {
		t.Fatalf("VerifyManagedSurfaces read the unrecorded machine file: %v", err)
	}
}

func TestApplyInstructionsTargetIsIdempotent(t *testing.T) {
	root := t.TempDir()
	options := instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude"},
	)
	if _, err := Apply(options); err != nil {
		t.Fatal(err)
	}
	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Paths) != 0 || len(result.Diffs) != 0 {
		t.Fatalf("repeated init changed paths %#v", result.Paths)
	}
}

func TestApplyChangedInstructionsTargetRemovesPreviousBlock(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, policy.Path(root), []byte("{}\n"))
	rootInstructions := filepath.Join(root, "CLAUDE.md")
	writeTestFile(t, rootInstructions, []byte("operator text\r\n"))
	if _, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude"},
	)); err != nil {
		t.Fatal(err)
	}
	result, err := Apply(instructionTargetTestOptions(
		t,
		project,
		InstructionsTargetProject,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(result.Paths, rootInstructions) ||
		!containsPath(result.Paths, filepath.Join(project, "CLAUDE.md")) {
		t.Fatalf("changed target paths = %#v", result.Paths)
	}
	if got := readTestFile(t, rootInstructions); !bytes.Equal(got, []byte("operator text\r\n")) {
		t.Fatalf("previous block removal changed CRLF or foreign text: %q", got)
	}
	if got := readTestFile(t, filepath.Join(project, "CLAUDE.md")); !bytes.Contains(
		got,
		[]byte(beginMarker),
	) {
		t.Fatalf("new project instructions have no managed block:\n%s", got)
	}
}

func TestApplyLeavingMachineReportsStaleBlockWithoutWritingHome(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	machineOptions := instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	)
	if _, err := Apply(machineOptions); err != nil {
		t.Fatal(err)
	}
	path := resolvedTestPath(t, filepath.Join(home, ".claude", "CLAUDE.md"))
	before := readTestFile(t, path)
	result, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notes) != 1 || !strings.Contains(result.Notes[0], path) ||
		!strings.Contains(result.Notes[0], "stale") ||
		!strings.Contains(result.Notes[0], "removed by hand") {
		t.Fatalf("stale notes = %#v", result.Notes)
	}
	if got := readTestFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("leaving machine target rewrote %s", path)
	}
}

func TestApplyMachineRefusesMarkerlessFileBeforeWriting(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	writeTestFile(t, path, []byte("personal instructions\n"))
	resolvedPath := resolvedTestPath(t, path)
	_, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	))
	if err == nil || !strings.Contains(err.Error(), resolvedPath) ||
		!strings.Contains(err.Error(), "two marker lines") {
		t.Fatalf("markerless machine file error = %v", err)
	}
	if got := readTestFile(t, path); !bytes.Equal(got, []byte("personal instructions\n")) {
		t.Fatalf("markerless machine file changed: %q", got)
	}
	if _, statErr := os.Stat(filepath.Join(root, manifestFile)); !os.IsNotExist(statErr) {
		t.Fatalf("machine preflight failure wrote manifest: %v", statErr)
	}
}

func TestApplyMachineRefusesSymlink(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	target := filepath.Join(home, "personal.md")
	writeTestFile(t, target, []byte(beginMarker+"\n"+endMarker+"\n"))
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("create symlink: %v", err)
	}
	resolvedPath := resolvedTestPath(t, path)
	_, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	))
	if err == nil || !strings.Contains(err.Error(), resolvedPath) ||
		!strings.Contains(err.Error(), "symlink") {
		t.Fatalf("machine symlink error = %v", err)
	}
}

func TestApplyMachineRefusesAgentsWithoutMachinePath(t *testing.T) {
	for _, agent := range []string{"cursor", "copilot"} {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			setTestHome(t)
			_, err := Apply(instructionTargetTestOptions(
				t,
				root,
				InstructionsTargetMachine,
				[]string{agent},
			))
			if err == nil || !strings.Contains(err.Error(), agent) ||
				!strings.Contains(err.Error(), "claude, codex, antigravity, windsurf, and grok") {
				t.Fatalf("machine %s error = %v", agent, err)
			}
		})
	}
}

func TestInstructionsDirectoryResolvesCanonicalMachineHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	actualHome := t.TempDir()
	linkRoot := t.TempDir()
	homeLink := filepath.Join(linkRoot, "home")
	if err := os.Symlink(actualHome, homeLink); err != nil {
		t.Skipf("create home symlink: %v", err)
	}
	t.Setenv("HOME", homeLink)
	t.Setenv("USERPROFILE", homeLink)

	got, err := InstructionsDirectory(
		t.TempDir(),
		t.TempDir(),
		InstructionsTargetMachine,
	)
	if err != nil {
		t.Fatal(err)
	}
	canonicalHome, err := filepath.EvalSymlinks(actualHome)
	if err != nil {
		t.Fatal(err)
	}
	if got != canonicalHome {
		t.Fatalf("machine instruction directory = %s, want canonical home %s", got, canonicalHome)
	}
}

func TestApplyMachineRefusesParentSymlinkOutsideHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	root := t.TempDir()
	home := setTestHome(t)
	outside := t.TempDir()
	parent := filepath.Join(home, ".claude")
	if err := os.Symlink(outside, parent); err != nil {
		t.Skipf("create parent symlink: %v", err)
	}
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	canonicalOutside, err := filepath.EvalSymlinks(outside)
	if err != nil {
		t.Fatal(err)
	}
	lexicalPath := filepath.Join(canonicalHome, ".claude", "CLAUDE.md")
	resolvedPath := filepath.Join(canonicalOutside, "CLAUDE.md")

	_, err = Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	))
	if err == nil || !strings.Contains(err.Error(), lexicalPath) ||
		!strings.Contains(err.Error(), resolvedPath) ||
		!strings.Contains(err.Error(), "outside resolved home") {
		t.Fatalf("escaping machine parent error = %v", err)
	}
	if _, statErr := os.Stat(resolvedPath); !os.IsNotExist(statErr) {
		t.Fatalf("escaping machine parent wrote outside home: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, manifestFile)); !os.IsNotExist(statErr) {
		t.Fatalf("machine boundary failure wrote manifest: %v", statErr)
	}
}

func TestApplyMachineUsesParentSymlinkInsideHome(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	root := t.TempDir()
	home := setTestHome(t)
	resolvedParent := filepath.Join(home, "dotfiles", "claude")
	if err := os.MkdirAll(resolvedParent, 0o750); err != nil {
		t.Fatal(err)
	}
	lexicalParent := filepath.Join(home, ".claude")
	if err := os.Symlink(resolvedParent, lexicalParent); err != nil {
		t.Skipf("create parent symlink: %v", err)
	}

	result, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	))
	if err != nil {
		t.Fatal(err)
	}
	resolvedPath := resolvedTestPath(t, filepath.Join(resolvedParent, "CLAUDE.md"))
	if !containsPath(result.Paths, resolvedPath) {
		t.Fatalf("machine paths = %#v, want resolved path %s", result.Paths, resolvedPath)
	}
	if got := readTestFile(t, resolvedPath); !bytes.Contains(got, []byte(beginMarker)) {
		t.Fatalf("resolved machine instructions have no managed block:\n%s", got)
	}
	assertFileSymlink(t, lexicalParent)
}

func TestMachineInstructionPlanPinsResolvedParentAcrossSwap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	home := t.TempDir()
	resolvedParent := filepath.Join(home, "dotfiles", "claude")
	if err := os.MkdirAll(resolvedParent, 0o750); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	lexicalParent := filepath.Join(home, ".claude")
	if err := os.Symlink(resolvedParent, lexicalParent); err != nil {
		t.Skipf("create parent symlink: %v", err)
	}
	var claude namedTarget
	for _, named := range agentTargets() {
		if named.name == "claude" {
			claude = named
			break
		}
	}
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	edit, err := planMachineAgentInstruction(
		canonicalHome,
		claude,
		false,
		false,
		policy.ShellEnabled,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lexicalParent); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, lexicalParent); err != nil {
		t.Fatal(err)
	}
	if _, err := applyEdits([]plannedEdit{*edit}); err != nil {
		t.Fatal(err)
	}
	resolvedPath := resolvedTestPath(t, filepath.Join(resolvedParent, "CLAUDE.md"))
	if got := readTestFile(t, resolvedPath); !bytes.Contains(got, []byte(beginMarker)) {
		t.Fatalf("planned resolved machine instructions have no managed block:\n%s", got)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "CLAUDE.md")); !os.IsNotExist(statErr) {
		t.Fatalf("swapped lexical parent received the planned write: %v", statErr)
	}
}

func TestApplyMachineAndPreviousWorkspaceAliasKeepOneBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	home := setTestHome(t)
	root := filepath.Join(home, "workspace")
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(home, ".claude")); err != nil {
		t.Skipf("create machine parent symlink: %v", err)
	}
	if _, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude"},
	)); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	)); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(root, "CLAUDE.md")
	content := readTestFile(t, path)
	if got := strings.Count(string(content), beginMarker); got != 1 {
		t.Fatalf("aliased machine transition left %d managed blocks in %s:\n%s", got, path, content)
	}
	manifest, _ := readManagedManifest(t, root)
	if manifest.AgentInstructions == nil ||
		manifest.AgentInstructions.Target != string(InstructionsTargetMachine) {
		t.Fatalf("recorded instructions target = %#v", manifest.AgentInstructions)
	}
}

func TestApplyMachineDryRunShowsOnlyManagedBlock(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	path := filepath.Join(home, ".claude", "CLAUDE.md")
	before := []byte("private before\n\n" +
		mustCanonicalBlock(t, false, false, policy.ShellEnabled) +
		"\nprivate after\n")
	writeTestFile(t, path, before)
	options := instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	)
	options.BetaTest = true
	options.DryRun = true

	result, err := Apply(options)
	if err != nil {
		t.Fatal(err)
	}
	resolvedPath := resolvedTestPath(t, path)
	diff := resultDiffForPath(t, result, resolvedPath)
	for _, private := range []string{"private before", "private after"} {
		if strings.Contains(diff, private) {
			t.Fatalf("machine dry-run diff exposed %q:\n%s", private, diff)
		}
	}
	if !strings.Contains(diff, beginMarker) || !strings.Contains(diff, endMarker) {
		t.Fatalf("machine dry-run diff omitted managed markers:\n%s", diff)
	}
	if got := readTestFile(t, path); !bytes.Equal(got, before) {
		t.Fatalf("machine dry-run changed personal file: %q", got)
	}
}

func TestApplyRefusesMovingAliasedInstructionOwnedByUnselectedAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires privileges on Windows")
	}
	root := t.TempDir()
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0o750); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, policy.Path(root), []byte("{}\n"))
	sharedPath := filepath.Join(root, "CLAUDE.md")
	writeTestFile(t, sharedPath, []byte("shared instructions\n"))
	if err := os.Symlink("CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
		t.Skipf("create instruction alias: %v", err)
	}
	if _, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude", "codex"},
	)); err != nil {
		t.Fatal(err)
	}
	before := readTestFile(t, sharedPath)
	sharedCollision := resolvedTestPath(t, sharedPath)
	_, manifestBefore := readManagedManifest(t, root)

	_, err := Apply(instructionTargetTestOptions(
		t,
		project,
		InstructionsTargetProject,
		[]string{"claude"},
	))
	if err == nil {
		t.Fatal("aliased instruction move error = nil")
	}
	for _, want := range []string{
		"--agents claude",
		sharedCollision,
		"--agents claude,codex",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("aliased instruction refusal does not contain %q: %v", want, err)
		}
	}
	if got := readTestFile(t, sharedPath); !bytes.Equal(got, before) {
		t.Fatalf("refused aliased move changed shared instructions:\n%s", got)
	}
	manifestAfter := readTestFile(t, filepath.Join(root, manifestFile))
	if !bytes.Equal(manifestAfter, manifestBefore) {
		t.Fatalf("refused aliased move changed manifest:\n%s", manifestAfter)
	}
	if _, statErr := os.Stat(filepath.Join(project, "CLAUDE.md")); !os.IsNotExist(statErr) {
		t.Fatalf("refused aliased move wrote project instructions: %v", statErr)
	}
}

func TestApplyLeavingMachineAdvisesOnlyRecordedAgents(t *testing.T) {
	root := t.TempDir()
	home := setTestHome(t)
	if _, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetMachine,
		[]string{"claude"},
	)); err != nil {
		t.Fatal(err)
	}
	claudePath := resolvedTestPath(t, filepath.Join(home, ".claude", "CLAUDE.md"))
	codexPath := filepath.Join(home, ".codex", "AGENTS.md")
	codexBefore := []byte(mustCanonicalBlock(t, false, false, policy.ShellEnabled))
	writeTestFile(t, codexPath, codexBefore)
	codexPath = resolvedTestPath(t, codexPath)

	result, err := Apply(instructionTargetTestOptions(
		t,
		root,
		InstructionsTargetWorkspace,
		[]string{"claude", "codex"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notes) != 1 || !strings.Contains(result.Notes[0], claudePath) {
		t.Fatalf("stale machine notes = %#v, want only %s", result.Notes, claudePath)
	}
	if strings.Contains(result.Notes[0], codexPath) {
		t.Fatalf("stale machine note named unrecorded codex path: %#v", result.Notes)
	}
	if got := readTestFile(t, codexPath); !bytes.Equal(got, codexBefore) {
		t.Fatalf("leaving machine rewrote unrecorded codex file: %q", got)
	}
}

func TestApplyRejectsEmptyInstructionsTarget(t *testing.T) {
	_, err := Apply(Options{Shell: policy.ShellEnabled})
	if err == nil || !strings.Contains(err.Error(), "Options.InstructionsTarget") ||
		!strings.Contains(err.Error(), "unsupported instructions target") {
		t.Fatalf("empty instructions target error = %v", err)
	}
}

func instructionTargetTestOptions(
	t *testing.T,
	dir string,
	target InstructionsTarget,
	agents []string,
) Options {
	t.Helper()
	return Options{
		Shell:              policy.ShellEnabled,
		InstructionsTarget: target,
		ShellPermission:    ShellPermissionAsk,
		Dir:                dir,
		Agents:             agents,
		WriteMCPConfig:     false,
		AIFamilies:         testAIFamilies(),
		RunnerModes:        testRunnerModes(t),
		ClaudePermissions:  ClaudePermissionsNo,
	}
}

func setTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	// #nosec G304 -- tests pass paths below their temporary directories.
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// claudeSettingsPath resolves the settings path the way Apply does, so a
// temporary directory behind a symlink, such as /var on macOS, still matches.
func claudeSettingsPath(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(resolved, ".claude", "settings.json")
}

func readClaudePermissions(t *testing.T, path string) ([]string, []string) {
	t.Helper()
	// #nosec G304 -- path is created in this test's temporary directory.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Ask   []string `json:"ask"`
		} `json:"permissions"`
	}
	if decodeErr := json.Unmarshal(data, &config); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	return config.Permissions.Allow, config.Permissions.Ask
}

func stringList(t *testing.T, value any) []string {
	t.Helper()
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("value %#v is not a list", value)
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		text, isText := item.(string)
		if !isText {
			t.Fatalf("list item %#v is not a string", item)
		}
		result = append(result, text)
	}
	return result
}

// TestPlanMachineAgentInstructionWritesThePointerBlock keeps the machine target
// on the same instruction-block mode as a project or workspace one: the mode
// reaches it through planAgentInstructions, and a machine file is the one
// surface serve never verifies, so a wrong block there is never reported.
func TestPlanMachineAgentInstructionWritesThePointerBlock(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var claude namedTarget
	for _, named := range agentTargets() {
		if named.name == "claude" {
			claude = named
			break
		}
	}
	edit, planErr := planMachineAgentInstruction(home, claude, true, true, policy.ShellEnabled)
	if planErr != nil {
		t.Fatal(planErr)
	}
	if _, err := applyEdits([]plannedEdit{*edit}); err != nil {
		t.Fatal(err)
	}
	got := readTestFile(t, filepath.Join(home, ".claude", "CLAUDE.md"))
	if !bytes.Contains(got, []byte(mustCanonicalBlock(t, true, true, policy.ShellEnabled))) {
		t.Fatalf("machine instructions are not the canonical pointer block:\n%s", got)
	}
	if bytes.Contains(got, []byte(mustShellModeText(t, managedBlockText, policy.ShellEnabled))) ||
		bytes.Contains(got, []byte(betaTestManagedBlockText)) {
		t.Fatalf("pointer machine instructions carry a full contract:\n%s", got)
	}
}
