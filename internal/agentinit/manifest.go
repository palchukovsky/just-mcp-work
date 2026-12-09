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
	"slices"
	"strings"

	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/version"
)

const (
	manifestSchemaVersion = 2
	manifestFile          = ".just-mcp-work/managed.json"
	guideFile             = ".just-mcp-work/guide.txt"
	retiredGuideFile      = ".just-mcp-work/guide.md"

	manifestKindAgentInstructions = "agent-instructions"
	manifestKindAgentGuide        = "agent-guide"
	manifestKindCodexConfig       = "codex-config"
	manifestKindMCPConfig         = "mcp-config"
	manifestKindClaudeSettings    = "claude-settings"
	manifestKindGrokConfig        = "grok-config"
	manifestKindAntigravityConfig = "antigravity-config"
	manifestKindCursorConfig      = "cursor-config"
	manifestKindCursorPermissions = "cursor-permissions"
)

//nolint:govet // Keep manifest metadata before surfaces in the stable JSON document.
type managedManifest struct {
	SchemaVersion int    `json:"schema_version"`
	Release       string `json:"release"`
	BetaTest      bool   `json:"beta_test,omitempty"`
	// An omitted InstructionsPointer predates this field and means the full managed
	// block, the only form earlier releases wrote.
	InstructionsPointer bool `json:"instructions_pointer,omitempty"`
	// AIFamilies lists the declared families, one per generated configuration,
	// and names at least one. A manifest without a usable list, including one
	// written before the list replaced the single ai_family, is not recognized:
	// serve refuses it and init chooses the families again.
	AIFamilies aiprofile.Selection `json:"ai_families"`
	// In enabled shell mode, an omitted ShellPermission predates this field and
	// means ask. Disabled shell mode records no shell permission.
	ShellPermission string `json:"shell_permission,omitempty"`
	// An absent AgentInstructions means workspace: every release before this
	// field wrote agent instructions to the workspace scope by construction.
	AgentInstructions     *agentInstructions `json:"agent_instructions,omitempty"`
	AntigravityServerName *string            `json:"antigravity_server_name,omitempty"`
	Surfaces              []manifestSurface  `json:"surfaces"`
}

// supportedManifestSchema names every schema this binary reads, independently of
// the one it writes. Version 1 predates recorded native identity; version 2
// requires it even after the corresponding MCP surface has been intentionally
// removed.
func supportedManifestSchema(schema int) bool {
	return schema == 1 || schema == 2
}

//nolint:govet // Field order follows the stable on-disk schema.
type agentInstructions struct {
	Target string   `json:"target"`
	Agents []string `json:"agents"`
	// SHA256 is the digest of the instruction block this release generates. A
	// machine target writes that block outside the workspace and therefore
	// outside Surfaces, so this is the only record that catches a release
	// changing it. An omitted digest predates this field and is not checked.
	SHA256 string `json:"sha256,omitempty"`
}

//nolint:govet // Field order follows the stable on-disk schema.
type manifestSurface struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256"`
	// CodexPATH is the PATH captured at init for the Codex surface; serve
	// regenerates the block with it. An omitted value means a block without
	// env.PATH, which is also what every manifest before this field recorded.
	CodexPATH *string `json:"codex_path,omitempty"`
}

// ManagedSurfaces reports the modes verified from a workspace's managed manifest.
type ManagedSurfaces struct {
	AgentGuidePath string
	BetaTest       bool
}

type manifestBlockRange func(string) (int, int, bool, error)

//nolint:gocyclo // Keep the pre-write mode-change refusal beside the manifest it validates.
func planManifest(
	scope string,
	planned []plannedEdit,
	surfaces []manifestSurface,
	instructionDestinations map[string]string,
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
	shellPermission ShellPermission,
	families aiprofile.Selection,
	selected map[string]struct{},
	instructionsTarget InstructionsTarget,
	antigravityServerName string,
) ([]plannedEdit, []string, error) {
	path, err := findScopedConfig(
		scope,
		scopedConfig{relative: manifestFile, name: "managed manifest", lower: "managed manifest"},
	)
	if err != nil {
		return nil, nil, err
	}
	// The recorded document is read from the manifest's own resolved path, so a
	// path that resolves onto a surface this init already plans to write would
	// have that surface read as a manifest. Report the collision before reading
	// it, exactly as the complete plan reports one.
	if collisionErr := validateManifestPath(planned, path); collisionErr != nil {
		return nil, nil, collisionErr
	}
	before, beforeExists, err := readOptionalFile(path)
	if err != nil {
		return nil, nil, err
	}
	permissionAgents := []struct {
		kind  string
		agent string
	}{
		{kind: manifestKindClaudeSettings, agent: "claude"},
		{kind: manifestKindCursorPermissions, agent: "cursor"},
	}
	var edits []plannedEdit
	var notes []string
	recordedShellPermission := ""
	for _, surface := range surfaces {
		if surface.Kind == manifestKindClaudeSettings ||
			surface.Kind == manifestKindCodexConfig ||
			surface.Kind == manifestKindCursorPermissions {
			recordedShellPermission = string(shellPermission)
			break
		}
	}
	if beforeExists {
		// The carried permission surfaces and the two mode-change refusals below all
		// read the recorded document, so a document this binary cannot decode
		// stops init instead of silently planning without them.
		recorded, decodeErr := decodeManagedManifest(path, before)
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		if supportedManifestSchema(recorded.SchemaVersion) {
			for _, surface := range recorded.Surfaces {
				for _, config := range nativeMCPConfigs() {
					if _, isSelected := selected[config.agent]; !isSelected &&
						surface.Kind == config.kind {
						// An unselected Antigravity keeps its recorded name: only a
						// selected one takes --antigravity-server-name.
						expected, generationErr := generatedNativeMCPSurface(
							config.kind,
							scope,
							families,
							antigravityServerName,
						)
						if generationErr != nil {
							return nil, nil, generationErr
						}
						if expected.SHA256 != surface.SHA256 {
							return nil, nil, fmt.Errorf(
								"cannot preserve %s outside --agents: its generated profile changed; "+
									"re-run with --agents %s",
								config.path,
								strings.Join(append(selectedInstructionAgentNames(selected), config.agent), ","),
							)
						}
						surfaces = append(surfaces, surface)
					}
				}
			}
			recordedTarget, targetErr := recordedInstructionsTarget(recorded)
			if targetErr != nil {
				return nil, nil, fmt.Errorf(
					"read instructions target from managed manifest %s: %w",
					path,
					targetErr,
				)
			}
			for _, recordedSurface := range recorded.Surfaces {
				if recordedSurface.Kind != manifestKindAgentInstructions {
					continue
				}
				for _, named := range agentTargets() {
					if _, isSelected := selected[named.name]; isSelected ||
						!surfacePathMatchesTarget(recordedSurface.Path, named.target.path) {
						continue
					}
					surfaces = append(surfaces, recordedSurface)
					break
				}
			}
			retiredGuideEdit, hasRetiredGuideEdit, retiredGuideErr := planRetiredAgentGuide(
				scope,
				recorded.Surfaces,
			)
			if retiredGuideErr != nil {
				return nil, nil, retiredGuideErr
			}
			if hasRetiredGuideEdit {
				edits = append(edits, retiredGuideEdit)
			}
			betaTestChanged := recorded.BetaTest != betaTest
			pointerInstructionsChanged :=
				recorded.InstructionsPointer != pointerInstructions
			// The manifest records no shell mode, so a carried block counts as
			// generated under the other one only when it is exactly that block.
			otherShellDigest, digestErr := otherShellInstructionBlockDigest(recorded, shell)
			if digestErr != nil {
				return nil, nil, digestErr
			}
			blockModeChanged := betaTestChanged || pointerInstructionsChanged
			var missingPaths []string
			missingAgents := make(map[string]struct{})
			shellChanged := false
			for _, surface := range recorded.Surfaces {
				if surface.Kind != manifestKindAgentInstructions {
					continue
				}
				for _, named := range agentTargets() {
					if !surfacePathMatchesTarget(surface.Path, named.target.path) {
						continue
					}
					surfaceShellChanged := otherShellDigest != "" &&
						surface.SHA256 == otherShellDigest
					if _, ok := selected[named.name]; !ok &&
						(blockModeChanged || surfaceShellChanged) &&
						!slices.Contains(missingPaths, surface.Path) {
						missingPaths = append(missingPaths, surface.Path)
						missingAgents[named.name] = struct{}{}
						shellChanged = shellChanged || surfaceShellChanged
					}
					break
				}
			}
			// A machine target records one digest for every file it wrote outside
			// the workspace, so that digest stands for each of them.
			machineShellChanged := otherShellDigest != "" &&
				recorded.AgentInstructions != nil &&
				recorded.AgentInstructions.SHA256 == otherShellDigest
			if recordedTarget == InstructionsTargetMachine &&
				(blockModeChanged || machineShellChanged) {
				machinePaths, machineAgents, machineErr :=
					recordedMachineInstructionsOutsideSelection(recorded, selected)
				if machineErr != nil {
					return nil, nil, machineErr
				}
				missingPaths = append(missingPaths, machinePaths...)
				for name := range machineAgents {
					missingAgents[name] = struct{}{}
				}
				shellChanged = shellChanged || (machineShellChanged && len(machinePaths) > 0)
			}
			if len(missingPaths) > 0 {
				selectedNames := selectedInstructionAgentNames(selected)
				requiredNames := make([]string, 0, len(selectedNames)+len(missingAgents))
				for _, named := range agentTargets() {
					_, isSelected := selected[named.name]
					_, isMissing := missingAgents[named.name]
					if isSelected || isMissing {
						requiredNames = append(requiredNames, named.name)
					}
				}
				var changedModes []string
				if betaTestChanged {
					changedModes = append(changedModes, "beta-test")
				}
				if pointerInstructionsChanged {
					changedModes = append(changedModes, "instruction-block")
				}
				if shellChanged {
					changedModes = append(changedModes, "shell")
				}
				changedMode := changedModes[0] + " mode"
				if count := len(changedModes); count > 1 {
					lastSeparator := " and "
					if count > 2 {
						lastSeparator = ", and "
					}
					changedMode = strings.Join(changedModes[:count-1], ", ") +
						lastSeparator + changedModes[count-1] + " modes"
				}
				return nil, nil, fmt.Errorf(
					"cannot change %s with --agents %s: managed "+
						"agent-instruction files outside the selection: %s; "+
						"re-run with --agents %s",
					changedMode,
					strings.Join(selectedNames, ","),
					strings.Join(missingPaths, ", "),
					strings.Join(requiredNames, ","),
				)
			}
			changedPermissionPaths := make(map[string]string)
			for _, config := range permissionAgents {
				if _, isSelected := selected[config.agent]; isSelected {
					continue
				}
				var carriedSurface *manifestSurface
				for index := range recorded.Surfaces {
					if recorded.Surfaces[index].Kind == config.kind {
						carriedSurface = &recorded.Surfaces[index]
						break
					}
				}
				if carriedSurface != nil {
					otherShellDigest, otherDigestErr := otherShellPermissionDigest(
						scope,
						path,
						recorded,
						shell,
						families,
						*carriedSurface,
						antigravityServerName,
					)
					if otherDigestErr != nil {
						return nil, nil, otherDigestErr
					}
					if otherShellDigest != "" && carriedSurface.SHA256 == otherShellDigest {
						changedPermissionPaths[config.agent] = carriedSurface.Path
					}
					surfaces = append(surfaces, *carriedSurface)
					// The disabled shell mode has no shell permission to record.
					if shell == policy.ShellEnabled && recordedShellPermission == "" {
						recordedShellPermission = recorded.ShellPermission
						if recordedShellPermission == "" {
							recordedShellPermission = string(ShellPermissionAsk)
						}
					}
				}
			}
			existingShellPermission := ShellPermission(recorded.ShellPermission)
			if existingShellPermission == "" {
				existingShellPermission = ShellPermissionAsk
			}
			permissionShellChanged := len(changedPermissionPaths) > 0
			permissionChanged := recordedShellPermission != "" &&
				existingShellPermission != ShellPermission(recordedShellPermission)
			if permissionShellChanged || permissionChanged {
				var missingPaths []string
				missingAgents := make(map[string]struct{})
				for _, config := range permissionAgents {
					if _, isSelected := selected[config.agent]; isSelected {
						continue
					}
					changedPath, modeChanged := changedPermissionPaths[config.agent]
					for _, recordedSurface := range recorded.Surfaces {
						if recordedSurface.Kind != config.kind ||
							(!permissionChanged && (!modeChanged || recordedSurface.Path != changedPath)) {
							continue
						}
						if !slices.Contains(missingPaths, recordedSurface.Path) {
							missingPaths = append(missingPaths, recordedSurface.Path)
						}
						missingAgents[config.agent] = struct{}{}
					}
				}
				if len(missingPaths) > 0 {
					selectedNames := selectedInstructionAgentNames(selected)
					requiredNames := make([]string, 0, len(selectedNames)+len(missingAgents))
					for _, named := range agentTargets() {
						_, isSelected := selected[named.name]
						_, isMissing := missingAgents[named.name]
						if isSelected || isMissing {
							requiredNames = append(requiredNames, named.name)
						}
					}
					// A carried surface of the other shell mode differs in more than the
					// permission, so the mode is what the selection cannot carry.
					changed := "shell permission"
					if permissionShellChanged {
						changed = "shell mode"
					}
					return nil, nil, fmt.Errorf(
						"cannot change %s with --agents %s: managed permission "+
							"files outside the selection: %s; re-run with --agents %s",
						changed,
						strings.Join(selectedNames, ","),
						strings.Join(missingPaths, ", "),
						strings.Join(requiredNames, ","),
					)
				}
			}
			destinationEdits, destinationNotes, destinationErr :=
				planChangedInstructionDestinations(
					scope,
					instructionDestinations,
					recorded,
					recordedTarget,
					instructionsTarget,
					selected,
				)
			if destinationErr != nil {
				return nil, nil, destinationErr
			}
			edits = append(edits, destinationEdits...)
			notes = append(notes, destinationNotes...)
		}
	}
	blockDigest, err := instructionBlockDigest(betaTest, pointerInstructions, shell)
	if err != nil {
		return nil, nil, err
	}
	after, err := json.MarshalIndent(
		managedManifest{
			SchemaVersion:         manifestSchemaVersion,
			Release:               version.Current().Display(),
			BetaTest:              betaTest,
			InstructionsPointer:   pointerInstructions,
			AIFamilies:            families,
			AntigravityServerName: &antigravityServerName,
			ShellPermission:       recordedShellPermission,
			AgentInstructions: &agentInstructions{
				Target: string(instructionsTarget),
				Agents: selectedInstructionAgentNames(selected),
				SHA256: blockDigest,
			},
			Surfaces: surfaces,
		},
		"",
		"  ",
	)
	if err != nil {
		return nil, nil, fmt.Errorf("encode managed manifest: %w", err)
	}
	after = append(after, '\n')
	edits = appendEdit(
		edits,
		// The manifest can record the captured PATH, so it is created private
		// like the Codex config that carries the same value.
		newEdit(manifestFile, path, before, after, 0o600, beforeExists, false),
	)
	return edits, notes, nil
}

func validateManifestPath(planned []plannedEdit, path string) error {
	pending := make([]plannedEdit, 0, len(planned)+1)
	pending = append(pending, planned...)
	pending = append(pending, plannedEdit{surface: manifestFile, collisionPath: path})
	return validatePlannedEditPaths(pending)
}

func recordedInstructionsTarget(manifest managedManifest) (InstructionsTarget, error) {
	if manifest.AgentInstructions == nil {
		return InstructionsTargetWorkspace, nil
	}
	return ParseInstructionsTarget(manifest.AgentInstructions.Target)
}

func selectedInstructionAgentNames(selected map[string]struct{}) []string {
	names := make([]string, 0, len(selected))
	for _, named := range agentTargets() {
		if _, ok := selected[named.name]; ok {
			names = append(names, named.name)
		}
	}
	return names
}

func surfacePathMatchesTarget(surfacePath string, targetPath string) bool {
	targetPath = filepath.ToSlash(targetPath)
	return surfacePath == targetPath || strings.HasSuffix(surfacePath, "/"+targetPath)
}

func recordedMachineInstructionsOutsideSelection(
	recorded managedManifest,
	selected map[string]struct{},
) ([]string, map[string]struct{}, error) {
	paths := make([]string, 0)
	agents := make(map[string]struct{})
	if recorded.AgentInstructions == nil {
		return paths, agents, nil
	}
	needsHome := false
	for _, named := range agentTargets() {
		if _, isSelected := selected[named.name]; isSelected ||
			!slices.Contains(recorded.AgentInstructions.Agents, named.name) ||
			named.machinePath == "" {
			continue
		}
		needsHome = true
		break
	}
	if !needsHome {
		return paths, agents, nil
	}
	home, err := machineInstructionsHome()
	if err != nil {
		return nil, nil, err
	}
	for _, named := range agentTargets() {
		if _, isSelected := selected[named.name]; isSelected ||
			!slices.Contains(recorded.AgentInstructions.Agents, named.name) ||
			named.machinePath == "" {
			continue
		}
		paths = append(
			paths,
			filepath.Clean(filepath.Join(home, filepath.FromSlash(named.machinePath))),
		)
		agents[named.name] = struct{}{}
	}
	return paths, agents, nil
}

//nolint:gocyclo // Machine advisories and scoped cleanup share one destination comparison.
func planChangedInstructionDestinations(
	scope string,
	currentDestinations map[string]string,
	recorded managedManifest,
	recordedTarget InstructionsTarget,
	instructionsTarget InstructionsTarget,
	selected map[string]struct{},
) ([]plannedEdit, []string, error) {
	if recordedTarget == InstructionsTargetMachine &&
		instructionsTarget != InstructionsTargetMachine {
		// A machine file is shared by every workspace on the machine. One workspace
		// must not delete a block that another workspace still relies on.
		notes := make([]string, 0, len(selected))
		home := ""
		for _, named := range agentTargets() {
			if _, ok := selected[named.name]; !ok ||
				named.machinePath == "" ||
				recorded.AgentInstructions == nil ||
				!slices.Contains(recorded.AgentInstructions.Agents, named.name) {
				continue
			}
			if home == "" {
				var err error
				home, err = machineInstructionsHome()
				if err != nil {
					return nil, nil, err
				}
			}
			path := filepath.Clean(filepath.Join(home, filepath.FromSlash(named.machinePath)))
			// #nosec G304 -- this fixed machine path is read only to report stale ownership.
			content, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf(
					"read previous machine agent instruction %s: %w",
					path,
					err,
				)
			}
			if strings.Contains(string(content), beginMarker) {
				notes = append(
					notes,
					fmt.Sprintf(
						"Managed agent-instruction block in %s is now stale and has to be removed by hand.",
						path,
					),
				)
			}
		}
		return nil, notes, nil
	}
	if recordedTarget == InstructionsTargetMachine {
		return nil, nil, nil
	}

	unselectedDestinations := make(map[string]map[string]struct{})
	for _, surface := range recorded.Surfaces {
		if surface.Kind != manifestKindAgentInstructions {
			continue
		}
		for _, named := range agentTargets() {
			if _, isSelected := selected[named.name]; isSelected ||
				!surfacePathMatchesTarget(surface.Path, named.target.path) {
				continue
			}
			recordedInstruction := target{path: filepath.FromSlash(surface.Path)}
			_, collisionPath, err := findAgentInstruction(scope, recordedInstruction)
			if err != nil {
				return nil, nil, err
			}
			collisionPath = filepath.Clean(collisionPath)
			if unselectedDestinations[collisionPath] == nil {
				unselectedDestinations[collisionPath] = make(map[string]struct{})
			}
			unselectedDestinations[collisionPath][named.name] = struct{}{}
			break
		}
	}

	edits := make([]plannedEdit, 0)
	for _, named := range agentTargets() {
		if _, ok := selected[named.name]; !ok {
			continue
		}
		currentDestination := filepath.Clean(currentDestinations[named.name])
		for _, surface := range recorded.Surfaces {
			if surface.Kind != manifestKindAgentInstructions ||
				!surfacePathMatchesTarget(surface.Path, named.target.path) {
				continue
			}
			recordedInstruction := target{path: filepath.FromSlash(surface.Path)}
			path, collisionPath, err := findAgentInstruction(scope, recordedInstruction)
			if err != nil {
				return nil, nil, err
			}
			collisionPath = filepath.Clean(collisionPath)
			if collisionPath == currentDestination {
				continue
			}
			if sharedAgents := unselectedDestinations[collisionPath]; len(sharedAgents) > 0 {
				selectedNames := selectedInstructionAgentNames(selected)
				requiredNames := make([]string, 0, len(selectedNames)+len(sharedAgents))
				for _, targetAgent := range agentTargets() {
					_, isSelected := selected[targetAgent.name]
					_, isShared := sharedAgents[targetAgent.name]
					if isSelected || isShared {
						requiredNames = append(requiredNames, targetAgent.name)
					}
				}
				return nil, nil, fmt.Errorf(
					"cannot change instructions target with --agents %s: previous "+
						"agent-instruction destination %s is shared with agents outside "+
						"the selection; re-run with --agents %s",
					strings.Join(selectedNames, ","),
					collisionPath,
					strings.Join(requiredNames, ","),
				)
			}
			before, exists, err := readOptionalFile(path)
			if err != nil {
				return nil, nil, err
			}
			if !exists {
				continue
			}
			after, found, err := removeManagedBlock(before)
			if err != nil {
				return nil, nil, fmt.Errorf(
					"remove previous managed block from %s: %w",
					path,
					err,
				)
			}
			if !found {
				continue
			}
			edit := newEdit(surface.Path, path, before, after, 0o644, true, false)
			edit.agentInstructions = true
			edit.collisionPath = collisionPath
			edits = appendEdit(edits, edit)
		}
	}
	return edits, nil, nil
}

// ErrUnrecognizedAIFamilies reports a managed manifest whose AI families this
// binary cannot use: none recorded, as in a manifest written before the list
// replaced the single family, or a list that is not a valid selection.
var ErrUnrecognizedAIFamilies = errors.New("recorded AI families are not recognized")

// ErrUnrecognizedBetaTest reports a managed manifest whose beta-test mode this
// binary cannot read: a malformed manifest or one with an unsupported schema.
var ErrUnrecognizedBetaTest = errors.New("recorded beta-test mode is not recognized")

// decodeManagedManifest decodes the one document every reader of the manifest
// works from. A document this binary cannot decode is a hard error everywhere:
// neither init nor serve may act on recorded state it cannot see. Decoding does
// not judge the recorded Antigravity identity: that needs a supported schema,
// and only the readers that use the identity validate it.
func decodeManagedManifest(path string, data []byte) (managedManifest, error) {
	var manifest managedManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return managedManifest{}, fmt.Errorf("decode managed manifest %s: %w", path, err)
	}
	return manifest, nil
}

// families reports the recorded selection. A manifest that records none, as one
// written before the list replaced the single family does, and one that records
// a selection this binary cannot use are both unrecognized.
func (m managedManifest) families() (aiprofile.Selection, error) {
	if len(m.AIFamilies) == 0 {
		return nil, errors.New("no AI families are recorded")
	}
	families, err := m.AIFamilies.Canonical()
	if err != nil {
		return nil, fmt.Errorf("read AI families: %w", err)
	}
	return families, nil
}

func planRetiredAgentGuide(
	scope string,
	surfaces []manifestSurface,
) (plannedEdit, bool, error) {
	for _, surface := range surfaces {
		if surface.Kind != manifestKindAgentGuide ||
			filepath.ToSlash(surface.Path) != retiredGuideFile {
			continue
		}
		config := scopedConfig{
			relative: filepath.FromSlash(retiredGuideFile),
			name:     "retired agent guide",
			lower:    "retired agent guide",
		}
		resolvedScope, err := resolveWorkspaceScope(scope)
		if err != nil {
			return plannedEdit{}, false, err
		}
		resolvedDirectory, err := resolveScopedConfigDirectory(scope, resolvedScope, config)
		if err != nil {
			return plannedEdit{}, false, err
		}
		path := filepath.Join(resolvedDirectory, filepath.Base(config.relative))
		lexicalPath := filepath.Join(scope, config.relative)
		info, err := os.Lstat(lexicalPath)
		if os.IsNotExist(err) {
			return plannedEdit{}, false, nil
		}
		if err != nil {
			return plannedEdit{}, false, fmt.Errorf(
				"inspect retired agent guide %s: %w",
				lexicalPath,
				err,
			)
		}
		if !info.Mode().IsRegular() {
			return plannedEdit{}, false, fmt.Errorf(
				"retired agent guide %s is not a regular file",
				lexicalPath,
			)
		}
		before, exists, err := readOptionalFile(path)
		if err != nil {
			return plannedEdit{}, false, err
		}
		if !exists {
			return plannedEdit{}, false, nil
		}
		return *newEdit(retiredGuideFile, path, before, nil, 0o644, true, true), true, nil
	}
	return plannedEdit{}, false, nil
}

func blockManifestSurface(
	relativePath string,
	kind string,
	after []byte,
	blockRange manifestBlockRange,
) (manifestSurface, error) {
	fragment, found, err := managedBlockFragment(after, blockRange)
	if err != nil {
		return manifestSurface{}, err
	}
	if !found {
		return manifestSurface{}, fmt.Errorf("managed fragment missing from %s", relativePath)
	}
	return newManifestSurface(relativePath, kind, fragment), nil
}

func mcpManifestSurface(after []byte) (manifestSurface, error) {
	fragment, found, err := mcpManagedFragment(after)
	if err != nil {
		return manifestSurface{}, err
	}
	if !found {
		return manifestSurface{}, fmt.Errorf("managed server entry missing from %s", mcpConfig)
	}
	return newManifestSurface(mcpConfig, manifestKindMCPConfig, fragment), nil
}

func claudeManifestSurface(after []byte) (manifestSurface, error) {
	return claudePermissionFile().manifestSurface(after, manifestKindClaudeSettings)
}

func (file permissionFile) manifestSurface(after []byte, kind string) (manifestSurface, error) {
	fragment, _, err := file.managedFragment(after)
	if err != nil {
		return manifestSurface{}, err
	}
	return newManifestSurface(file.path, kind, fragment), nil
}

func managedClaudeEntries(entries []string) []string {
	return claudePermissionFile().managedEntries(entries)
}

func (file permissionFile) managedEntries(entries []string) []string {
	managed := make([]string, 0, len(entries))
	for _, entry := range entries {
		if file.owns(entry) {
			managed = append(managed, entry)
		}
	}
	return managed
}

func newManifestSurface(relativePath string, kind string, fragment []byte) manifestSurface {
	return manifestSurface{
		Path:   filepath.ToSlash(relativePath),
		Kind:   kind,
		SHA256: managedFragmentDigest(fragment),
	}
}

// managedFragmentDigest hashes a managed fragment the way every recorded
// surface is hashed, so a fragment recorded outside Surfaces stays comparable
// with one recorded inside it.
func managedFragmentDigest(fragment []byte) string {
	normalized := bytes.ReplaceAll(fragment, []byte("\r\n"), []byte("\n"))
	normalized = bytes.TrimSuffix(normalized, []byte("\n"))
	digest := sha256.Sum256(normalized)
	return hex.EncodeToString(digest[:])
}

// instructionBlockDigest hashes the instruction block this binary generates.
// The block is the same for every agent and every target: the per-agent header
// sits outside the markers and is not part of the managed fragment.
func instructionBlockDigest(
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
) (string, error) {
	block, err := canonicalBlock(betaTest, pointerInstructions, shell)
	if err != nil {
		return "", err
	}
	return managedFragmentDigest([]byte(block)), nil
}

func otherShellMode(shell policy.Shell) (policy.Shell, error) {
	switch shell {
	case policy.ShellEnabled:
		return policy.ShellDisabled, nil
	case policy.ShellDisabled:
		return policy.ShellEnabled, nil
	default:
		return "", fmt.Errorf("unsupported shell mode %q", shell)
	}
}

// recordedEnabledShellPermission reads the permission for an enabled shell mode.
// Manifests that predate the field used ask.
func recordedEnabledShellPermission(value string) (ShellPermission, error) {
	if value == "" {
		return ShellPermissionAsk, nil
	}
	return ParseShellPermission(value)
}

// otherShellInstructionBlockDigest hashes the instruction block the recorded
// beta-test and instruction-block modes generate under the shell mode other
// than shell. It returns "" when both shell modes generate the same block (the
// pointer form): such a carried block is right in either mode, so it never
// holds back a shell-mode change.
func otherShellInstructionBlockDigest(
	recorded managedManifest,
	shell policy.Shell,
) (string, error) {
	return otherShellModeDigest(shell, func(mode policy.Shell) (string, error) {
		return instructionBlockDigest(recorded.BetaTest, recorded.InstructionsPointer, mode)
	})
}

// otherShellModeDigest returns the other mode's digest only when it differs.
func otherShellModeDigest(
	shell policy.Shell,
	digest func(policy.Shell) (string, error),
) (string, error) {
	other, err := otherShellMode(shell)
	if err != nil {
		return "", fmt.Errorf("validate shell mode: %w", err)
	}
	otherDigest, err := digest(other)
	if err != nil {
		return "", err
	}
	currentDigest, err := digest(shell)
	if err != nil {
		return "", err
	}
	if otherDigest == currentDigest {
		return "", nil
	}
	return otherDigest, nil
}

// otherShellPermissionDigest hashes the managed permission fragment (Claude
// settings or Cursor permissions) this binary generates for surface under the
// shell mode other than shell: under the enabled mode with the recorded shell
// permission, an omitted one meaning ask as managedManifest documents, and
// under the disabled mode with none. It is empty when both modes generate the
// same fragment, as Cursor's allow-only list does when the shell tool is only
// asked for, so such a carried surface never counts as changed.
func otherShellPermissionDigest(
	scope string,
	manifestPath string,
	recorded managedManifest,
	shell policy.Shell,
	families aiprofile.Selection,
	surface manifestSurface,
	antigravityServerName string,
) (string, error) {
	enabledPermission, permissionErr := recordedEnabledShellPermission(recorded.ShellPermission)
	return otherShellModeDigest(shell, func(mode policy.Shell) (string, error) {
		if permissionErr != nil {
			return "", fmt.Errorf(
				"read shell permission from managed manifest %s: %w",
				manifestPath,
				permissionErr,
			)
		}
		var permission ShellPermission
		if mode == policy.ShellEnabled {
			permission = enabledPermission
		}
		generated, generationErr := generatedManifestSurface(
			scope,
			recorded.BetaTest,
			recorded.InstructionsPointer,
			mode,
			permission,
			families,
			surface,
			antigravityServerName,
		)
		if generationErr != nil {
			return "", generationErr
		}
		return generated.SHA256, nil
	})
}

func appendManifestSurface(
	surfaces []manifestSurface,
	surface *manifestSurface,
) []manifestSurface {
	if surface == nil {
		return surfaces
	}
	return append(surfaces, *surface)
}

func managedBlockFragment(
	content []byte,
	blockRange manifestBlockRange,
) ([]byte, bool, error) {
	start, end, found, err := blockRange(string(content))
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	return content[start:end], true, nil
}

func mcpManagedFragment(content []byte) ([]byte, bool, error) {
	return namedMCPManagedFragment(content, serverName)
}

func namedMCPManagedFragment(content []byte, name string) ([]byte, bool, error) {
	var document struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(content, &document); err != nil {
		return nil, false, fmt.Errorf("decode managed %s entry: %w", mcpConfig, err)
	}
	raw, found := document.MCPServers[name]
	if !found {
		return nil, false, nil
	}
	var entry any
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, true, fmt.Errorf("decode managed server entry in %s: %w", mcpConfig, err)
	}
	if name != serverName {
		entry = map[string]any{name: entry}
	}
	fragment, err := json.Marshal(entry)
	if err != nil {
		return nil, true, fmt.Errorf("encode managed server entry in %s: %w", mcpConfig, err)
	}
	return fragment, true, nil
}

func claudeManagedFragment(content []byte) ([]byte, bool, error) {
	return claudePermissionFile().managedFragment(content)
}

func (file permissionFile) managedFragment(content []byte) ([]byte, bool, error) {
	var document struct {
		Permissions map[string]json.RawMessage `json:"permissions"`
	}
	if err := json.Unmarshal(content, &document); err != nil {
		return nil, false, fmt.Errorf("decode managed permissions in %s: %w", file.path, err)
	}
	managed := make(map[string][]string)
	count := 0
	for name, raw := range document.Permissions {
		if !file.sweepAllLists && !slices.Contains(file.keys, name) {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, false, fmt.Errorf(
				"decode permissions.%s in %s: %w",
				name,
				file.path,
				err,
			)
		}
		values, isList := value.([]any)
		if !isList {
			if value != nil && slices.Contains(file.keys, name) {
				return nil, false, fmt.Errorf(
					"permissions.%s in %s is not a list",
					name,
					file.path,
				)
			}
			continue
		}
		entries := make([]string, 0, len(values))
		for _, value := range values {
			entry, isString := value.(string)
			if !isString {
				return nil, false, fmt.Errorf(
					"permissions.%s in %s contains a non-string entry",
					name,
					file.path,
				)
			}
			entries = append(entries, entry)
		}
		entries = file.managedEntries(entries)
		if len(entries) == 0 {
			continue
		}
		managed[name] = entries
		count += len(entries)
	}
	fragment, err := marshalManagedPermissionFragment(managed)
	if err != nil {
		return nil, count > 0,
			fmt.Errorf("encode managed permissions in %s: %w", file.path, err)
	}
	return fragment, count > 0, nil
}

func marshalManagedPermissionFragment(permissions map[string][]string) ([]byte, error) {
	fragment, err := json.Marshal(permissions)
	if err != nil {
		return nil, fmt.Errorf("marshal managed permission entries: %w", err)
	}
	return fragment, nil
}

// ReadRecordedBetaTest reports the beta-test mode recorded in the workspace
// manifest and whether one is recorded. A missing manifest records none. A
// present malformed or schema-incompatible manifest fails with an error
// wrapping ErrUnrecognizedBetaTest, so init can ask for the mode again as in a
// new workspace; a filesystem error fails without it.
func ReadRecordedBetaTest(root string) (bool, bool, error) {
	manifestPath := filepath.Join(root, manifestFile)
	data, exists, err := readOptionalFile(manifestPath)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, false, nil
	}

	var manifest managedManifest
	if decodeErr := json.Unmarshal(data, &manifest); decodeErr != nil {
		return false, false, fmt.Errorf(
			"%w in managed manifest %s: %w",
			ErrUnrecognizedBetaTest,
			manifestPath,
			decodeErr,
		)
	}
	if !supportedManifestSchema(manifest.SchemaVersion) {
		return false, false, fmt.Errorf(
			"%w in managed manifest %s: unsupported schema version %d",
			ErrUnrecognizedBetaTest,
			manifestPath,
			manifest.SchemaVersion,
		)
	}
	return manifest.BetaTest, true, nil
}

// ReadRecordedInstructionsPointer reports the instruction-block mode recorded
// in the workspace manifest. A missing manifest reports full with known true. A
// present malformed or schema-incompatible manifest reports known false;
// filesystem errors are returned.
func ReadRecordedInstructionsPointer(root string) (bool, bool, error) {
	manifestPath := filepath.Join(root, manifestFile)
	data, exists, err := readOptionalFile(manifestPath)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, true, nil
	}

	var manifest managedManifest
	if decodeErr := json.Unmarshal(data, &manifest); decodeErr != nil ||
		!supportedManifestSchema(manifest.SchemaVersion) {
		//nolint:nilerr // Unknown mode is handled by planning an explicit or full choice.
		return false, false, nil
	}
	return manifest.InstructionsPointer, true, nil
}

// ReadRecordedShellPermission reports the shell permission recorded in the
// workspace manifest. A missing, legacy, malformed, or schema-incompatible
// manifest has no recorded choice; filesystem and invalid-choice errors are
// returned.
func ReadRecordedShellPermission(root string) (ShellPermission, bool, error) {
	manifestPath := filepath.Join(root, manifestFile)
	data, exists, err := readOptionalFile(manifestPath)
	if err != nil {
		return "", false, err
	}
	if !exists {
		return "", false, nil
	}

	var manifest managedManifest
	if decodeErr := json.Unmarshal(data, &manifest); decodeErr != nil ||
		!supportedManifestSchema(manifest.SchemaVersion) || manifest.ShellPermission == "" {
		//nolint:nilerr // No recorded choice is asked about; planManifest refuses an undecodable one.
		return "", false, nil
	}
	permission, err := ParseShellPermission(manifest.ShellPermission)
	if err != nil {
		return "", false, fmt.Errorf(
			"read shell permission from managed manifest %s: %w",
			manifestPath,
			err,
		)
	}
	return permission, true, nil
}

// ReadRecordedInstructionsTarget returns the destination chosen by a compatible
// managed manifest. Manifests written before the field existed record workspace
// by construction.
func ReadRecordedInstructionsTarget(root string) (InstructionsTarget, bool, error) {
	manifestPath := filepath.Join(root, manifestFile)
	data, exists, err := readOptionalFile(manifestPath)
	if err != nil {
		return "", false, err
	}
	if !exists {
		return "", false, nil
	}

	var manifest managedManifest
	if decodeErr := json.Unmarshal(data, &manifest); decodeErr != nil ||
		!supportedManifestSchema(manifest.SchemaVersion) {
		//nolint:nilerr // No recorded choice is offered when the manifest is not usable.
		return "", false, nil
	}
	target, err := recordedInstructionsTarget(manifest)
	if err != nil {
		return "", false, fmt.Errorf(
			"read instructions target from managed manifest %s: %w",
			manifestPath,
			err,
		)
	}
	return target, true, nil
}

// ReadRecordedAIFamilies reports the AI families recorded in the workspace
// manifest. A missing manifest has no recorded choice. A manifest whose
// families cannot be used - none recorded, as in one written before the list
// replaced the single family, or an invalid list - fails with an error wrapping
// ErrUnrecognizedAIFamilies, so init can choose them again as in a new
// workspace. A malformed or schema-incompatible manifest and a filesystem error
// fail without it.
func ReadRecordedAIFamilies(root string) (aiprofile.Selection, bool, error) {
	manifestPath := filepath.Join(root, manifestFile)
	data, exists, err := readOptionalFile(manifestPath)
	if err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, nil
	}

	manifest, err := decodeManagedManifest(manifestPath, data)
	if err != nil {
		return nil, false, err
	}
	if !supportedManifestSchema(manifest.SchemaVersion) {
		return nil, false, fmt.Errorf(
			"managed manifest %s has unsupported schema version %d",
			manifestPath,
			manifest.SchemaVersion,
		)
	}
	families, err := manifest.families()
	if err != nil {
		return nil, false, fmt.Errorf(
			"%w in managed manifest %s: %w",
			ErrUnrecognizedAIFamilies,
			manifestPath,
			err,
		)
	}
	return families, true, nil
}

// VerifyManagedSurfaces checks that the generated workspace configuration
// recorded by the last init still matches this binary and the files on disk.
// The texts for agents are regenerated with shell, the workspace policy's shell
// mode, so a mode changed by hand after init no longer matches them; an empty
// or unknown mode is refused. The client permissions are regenerated with the
// mode as well: under the enabled mode with the recorded shell permission, and
// under the disabled mode with none, which also refuses a manifest that records
// one. It returns the verified recorded modes after
// successful verification; a missing manifest is accepted without modes, and
// every error returns an empty result.
//
//nolint:gocyclo // Each refusal stage stays explicit so its recovery message remains specific.
func VerifyManagedSurfaces(root string, shell policy.Shell) (ManagedSurfaces, error) {
	if _, err := policy.ParseShell(string(shell)); err != nil {
		return ManagedSurfaces{}, fmt.Errorf("validate shell mode: %w", err)
	}
	manifestPath := filepath.Join(root, manifestFile)
	data, exists, err := readOptionalFile(manifestPath)
	if err != nil {
		return ManagedSurfaces{}, fmt.Errorf(
			"managed manifest %s is unreadable: %w; %s",
			manifestPath,
			err,
			managedManifestRecovery(root),
		)
	}
	if !exists {
		return ManagedSurfaces{}, nil
	}

	var manifest managedManifest
	if decodeErr := json.Unmarshal(data, &manifest); decodeErr != nil {
		return ManagedSurfaces{}, fmt.Errorf(
			"managed manifest %s is unreadable: %w; %s",
			manifestPath,
			decodeErr,
			managedManifestRecovery(root),
		)
	}
	if !supportedManifestSchema(manifest.SchemaVersion) {
		if manifest.AntigravityServerName != nil {
			return ManagedSurfaces{}, unsupportedIdentityManifestError(
				manifestPath,
				manifest.SchemaVersion,
			)
		}
		description := fmt.Sprintf("has unsupported schema version %d", manifest.SchemaVersion)
		if manifest.SchemaVersion > manifestSchemaVersion {
			description = fmt.Sprintf("is too new (schema version %d)", manifest.SchemaVersion)
		}
		return ManagedSurfaces{}, fmt.Errorf(
			"managed manifest %s %s; %s",
			manifestPath,
			description,
			managedManifestRecovery(root),
		)
	}
	antigravityName, err := recordedAntigravityIdentity(manifest)
	if err != nil {
		return ManagedSurfaces{}, fmt.Errorf("managed manifest %s: %w", manifestPath, err)
	}
	families, err := manifest.families()
	if err != nil {
		return ManagedSurfaces{}, fmt.Errorf(
			"managed manifest %s is unusable: %w; %s",
			manifestPath,
			err,
			managedManifestRecovery(root),
		)
	}
	// Only the enabled shell mode has a shell permission. A manifest that records
	// one under the disabled mode was written under the enabled mode.
	var shellPermission ShellPermission
	if shell == policy.ShellDisabled && manifest.ShellPermission != "" {
		return ManagedSurfaces{}, fmt.Errorf(
			"generated configuration changed since it was written for %s "+
				"(recorded by just-mcp-work %s); %s",
			manifestPath,
			manifest.Release,
			managedManifestRecovery(root),
		)
	}
	if shell == policy.ShellEnabled {
		shellPermission, err = recordedEnabledShellPermission(manifest.ShellPermission)
		if err != nil {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed manifest %s is unusable: %w; %s",
				manifestPath,
				err,
				managedManifestRecovery(root),
			)
		}
	}

	resolvedPaths := make([]string, len(manifest.Surfaces))
	for _, recorded := range manifest.Surfaces {
		path := filepath.FromSlash(recorded.Path)
		if filepath.IsAbs(path) {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed manifest %s is unusable: managed surface path %q is absolute; %s",
				manifestPath,
				recorded.Path,
				managedManifestRecovery(root),
			)
		}
		elements := strings.FieldsFunc(
			recorded.Path,
			func(char rune) bool { return char == '/' || char == '\\' },
		)
		if slices.Contains(elements, "..") {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed manifest %s is unusable: managed surface path %q contains a .. element; %s",
				manifestPath,
				recorded.Path,
				managedManifestRecovery(root),
			)
		}
	}
	for index, recorded := range manifest.Surfaces {
		path, pathErr := findScopedConfig(
			root,
			scopedConfig{
				relative: filepath.FromSlash(recorded.Path),
				name:     "managed surface",
				lower:    "managed surface",
			},
		)
		if pathErr != nil {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed manifest %s is unusable: path %q: %w; %s",
				manifestPath,
				recorded.Path,
				pathErr,
				managedManifestRecovery(root),
			)
		}
		resolvedPaths[index] = path
	}

	for index, recorded := range manifest.Surfaces {
		generated, generationErr := generatedManifestSurface(
			root,
			manifest.BetaTest,
			manifest.InstructionsPointer,
			shell,
			shellPermission,
			families,
			recorded,
			antigravityName,
		)
		if generationErr != nil {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed manifest %s is unreadable: %w; %s",
				manifestPath,
				generationErr,
				managedManifestRecovery(root),
			)
		}
		if generated.SHA256 != recorded.SHA256 {
			return ManagedSurfaces{}, fmt.Errorf(
				"generated configuration changed since it was written for %s "+
					"(recorded by just-mcp-work %s); %s",
				resolvedPaths[index],
				manifest.Release,
				managedManifestRecovery(root),
			)
		}
	}

	// A machine target writes the instruction block outside the workspace, so
	// the loop above never sees it and the recorded digest is the only thing
	// that catches a release changing the block. Check it only when no surface
	// covers the block already, so one change never refuses twice.
	blockDigest, err := instructionBlockDigest(
		manifest.BetaTest,
		manifest.InstructionsPointer,
		shell,
	)
	if err != nil {
		return ManagedSurfaces{}, fmt.Errorf("generate agent instructions: %w", err)
	}
	if manifest.AgentInstructions != nil && manifest.AgentInstructions.SHA256 != "" &&
		!slices.ContainsFunc(manifest.Surfaces, func(surface manifestSurface) bool {
			return surface.Kind == manifestKindAgentInstructions
		}) &&
		manifest.AgentInstructions.SHA256 != blockDigest {
		return ManagedSurfaces{}, fmt.Errorf(
			"generated agent instructions changed since they were written outside this "+
				"workspace (recorded by just-mcp-work %s); %s",
			manifest.Release,
			managedManifestRecovery(root),
		)
	}

	for index, recorded := range manifest.Surfaces {
		path := resolvedPaths[index]
		content, exists, err := readOptionalFile(path)
		if err != nil {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed configuration in %s is unreadable: %w; %s",
				path,
				err,
				managedManifestRecovery(root),
			)
		}
		if !exists {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed configuration in %s is missing; %s",
				path,
				managedManifestRecovery(root),
			)
		}
		actual, found, err := manifestSurfaceFromContent(recorded, content, antigravityName)
		if err != nil {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed configuration in %s is malformed: %w; %s",
				path,
				err,
				managedManifestRecovery(root),
			)
		}
		if !found {
			return ManagedSurfaces{}, fmt.Errorf(
				"managed configuration in %s is missing; %s",
				path,
				managedManifestRecovery(root),
			)
		}
		if actual.SHA256 != recorded.SHA256 {
			ownership := "just-mcp-work owns the entries it generates in that file, " +
				"so keep your own entries separate"
			switch recorded.Kind {
			case manifestKindAgentInstructions, manifestKindCodexConfig, manifestKindGrokConfig:
				ownership = "just-mcp-work owns the text between its markers, " +
					"so keep your own text outside them"
			case manifestKindAgentGuide:
				ownership = "just-mcp-work owns that whole file, so do not edit it"
			}
			return ManagedSurfaces{}, fmt.Errorf(
				"managed configuration in %s was edited; %s; %s",
				path,
				ownership,
				managedManifestRecovery(root),
			)
		}
	}
	agentGuidePath, pathErr := verifiedAgentGuidePath(manifest.Surfaces, resolvedPaths)
	if pathErr != nil {
		return ManagedSurfaces{}, fmt.Errorf("resolve verified agent guide: %w", pathErr)
	}
	return ManagedSurfaces{
		BetaTest:       manifest.BetaTest,
		AgentGuidePath: agentGuidePath,
	}, nil
}

func verifiedAgentGuidePath(surfaces []manifestSurface, resolvedPaths []string) (string, error) {
	for index, surface := range surfaces {
		if surface.Kind == manifestKindAgentGuide && filepath.ToSlash(surface.Path) == guideFile {
			absolutePath, err := filepath.Abs(resolvedPaths[index])
			if err != nil {
				return "", fmt.Errorf("make %s absolute: %w", resolvedPaths[index], err)
			}
			return absolutePath, nil
		}
	}
	return "", nil
}

func generatedManifestSurface(
	root string,
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
	shellPermission ShellPermission,
	families aiprofile.Selection,
	recorded manifestSurface,
	antigravityServerName string,
) (manifestSurface, error) {
	switch recorded.Kind {
	case manifestKindAgentInstructions:
		block, err := canonicalBlock(betaTest, pointerInstructions, shell)
		if err != nil {
			return manifestSurface{}, err
		}
		return newManifestSurface(recorded.Path, recorded.Kind, []byte(block)), nil
	case manifestKindAgentGuide:
		guide, err := shellModeText(promptText, shell)
		if err != nil {
			return manifestSurface{}, err
		}
		return newManifestSurface(recorded.Path, recorded.Kind, []byte(guide+"\n")), nil
	case manifestKindGrokConfig, manifestKindAntigravityConfig, manifestKindCursorConfig:
		return generatedNativeMCPSurface(recorded.Kind, root, families, antigravityServerName)
	case manifestKindCodexConfig:
		content, err := mergeCodexConfig(
			nil,
			root,
			shell,
			shellPermission,
			families.ProfileFor(aiprofile.FamilyCodex),
			recorded.CodexPATH,
		)
		if err != nil {
			return manifestSurface{}, err
		}
		return blockManifestSurface(
			recorded.Path,
			recorded.Kind,
			content,
			codexBlockRange,
		)
	case manifestKindMCPConfig:
		content, err := mergeMCPConfig(nil, root, families.ProfileFor(aiprofile.FamilyClaude))
		if err != nil {
			return manifestSurface{}, err
		}
		fragment, found, err := mcpManagedFragment(content)
		if err != nil {
			return manifestSurface{}, err
		}
		if !found {
			return manifestSurface{}, fmt.Errorf("generated managed server entry is missing")
		}
		return newManifestSurface(recorded.Path, recorded.Kind, fragment), nil
	case manifestKindCursorPermissions:
		return generatedCursorPermissions(shell, shellPermission)
	case manifestKindClaudeSettings:
		return generatedClaudeSettingsSurface(shell, shellPermission, recorded)
	default:
		return manifestSurface{}, fmt.Errorf(
			"unknown managed surface kind %q for %s",
			recorded.Kind,
			recorded.Path,
		)
	}
}

func generatedClaudeSettingsSurface(
	shell policy.Shell,
	shellPermission ShellPermission,
	recorded manifestSurface,
) (manifestSurface, error) {
	permissions, err := ClaudeManagedTools(shell, shellPermission)
	if err != nil {
		return manifestSurface{}, err
	}
	managed := map[string][]string{"allow": permissions.Allow}
	if len(permissions.Ask) > 0 {
		managed["ask"] = permissions.Ask
	}
	fragment, err := marshalManagedPermissionFragment(managed)
	if err != nil {
		return manifestSurface{}, fmt.Errorf("encode managed permissions: %w", err)
	}
	return newManifestSurface(recorded.Path, recorded.Kind, fragment), nil
}

// manifestSurfaceFromContent reads a surface's managed fragment from its file.
// antigravityServerName selects the Antigravity entry; other kinds ignore it.
func manifestSurfaceFromContent(
	recorded manifestSurface,
	content []byte,
	antigravityServerName string,
) (manifestSurface, bool, error) {
	var (
		fragment []byte
		found    bool
		err      error
	)
	switch recorded.Kind {
	case manifestKindAgentInstructions:
		fragment, found, err = managedBlockFragment(content, managedBlockRange)
	case manifestKindAgentGuide:
		fragment, found = content, true
	case manifestKindCodexConfig, manifestKindGrokConfig:
		fragment, found, err = managedBlockFragment(content, codexBlockRange)
	case manifestKindAntigravityConfig:
		fragment, found, err = namedMCPManagedFragment(content, antigravityServerName)
	case manifestKindMCPConfig, manifestKindCursorConfig:
		fragment, found, err = mcpManagedFragment(content)
	case manifestKindClaudeSettings:
		fragment, found, err = claudeManagedFragment(content)
	case manifestKindCursorPermissions:
		fragment, found, err = cursorPermissionFile().managedFragment(content)
	default:
		return manifestSurface{}, false, fmt.Errorf(
			"unknown managed surface kind %q",
			recorded.Kind,
		)
	}
	if err != nil || !found {
		return manifestSurface{}, found, err
	}
	return newManifestSurface(recorded.Path, recorded.Kind, fragment), true, nil
}

func managedManifestRecovery(root string) string {
	return fmt.Sprintf("run just-mcp-work init --dir %q", root)
}
