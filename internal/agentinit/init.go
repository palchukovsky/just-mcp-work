// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package agentinit installs a small managed task-server instruction block.
package agentinit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/template"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"go.yaml.in/yaml/v3"
)

const (
	// serverName is the MCP server name owned by this executable. Every marker,
	// table, and permission entry below is built from it, so the name cannot
	// drift apart between the files init manages.
	serverName  = "just-mcp-work"
	beginMarker = "<!-- BEGIN " + serverName + " (managed) -->"
	endMarker   = "<!-- END " + serverName + " (managed) -->"
	mcpConfig   = ".mcp.json"
	codexConfig = ".codex/config.toml"
	codexBegin  = "# >>> " + serverName + " mcp (managed) >>>"
	codexEnd    = "# <<< " + serverName + " mcp <<<"
	codexTable  = "[mcp_servers." + serverName + "]"
	// claudeSettings holds the Claude tool permission lists.
	claudeSettings = ".claude/settings.json"
	// claudeServerRule is the Claude permission entry for this MCP server. Its
	// tool entries extend it with "__" and the tool name.
	claudeServerRule = "mcp__" + serverName
)

// Prompt returns the JMW usage guidance served as the MCP server's instructions.
// A declared profile is stated first; with no declared profile the guidance
// starts directly. A verified agent guide path lets the server use the compact
// form. When betaTest is true, it appends the beta feedback contract. The
// guidance describes the shell tools only when shell is policy.ShellEnabled; an
// empty or unknown shell mode is an error.
func Prompt(
	profile aiprofile.Profile,
	betaTest bool,
	agentGuidePath string,
	shell policy.Shell,
) (string, error) {
	source := promptText
	if agentGuidePath != "" {
		source = shortPromptText
	}
	prompt, err := shellModeText(source, shell)
	if err != nil {
		return "", err
	}
	if agentGuidePath != "" {
		prompt = fmt.Sprintf(prompt, agentGuidePath)
	}
	if betaTest {
		// This wrapper is presentation only; the managed-block text is the single contract.
		prompt += "\n\nBETA TEST FEEDBACK\n" + betaTestManagedBlockText
	}
	if !profile.Declared() {
		return prompt, nil
	}
	return fmt.Sprintf(
		profilePromptText,
		profile.Family,
		profile.ID,
		profile.Version,
		profile.Transport,
	) + "\n\n" + prompt, nil
}

// shellModeText renders one of the generated texts below for a shell mode. A
// text marks each part that belongs to the shell tools as {{if .Shell}}...{{end}},
// and gives the wording a shared sentence takes without them after {{else}}.
// policy.ShellEnabled therefore yields the text exactly as written around the
// markers, and policy.ShellDisabled the same text without its shell parts. An
// empty or unknown mode is refused: the shell mode has no default.
func shellModeText(text string, shell policy.Shell) (string, error) {
	mode, err := policy.ParseShell(string(shell))
	if err != nil {
		return "", fmt.Errorf("validate shell mode: %w", err)
	}
	parsed, err := template.New("generated text").Parse(text)
	if err != nil {
		return "", fmt.Errorf("parse generated text: %w", err)
	}
	data := struct{ Shell bool }{Shell: mode == policy.ShellEnabled}
	var rendered strings.Builder
	if executeErr := parsed.Execute(&rendered, data); executeErr != nil {
		return "", fmt.Errorf("render generated text: %w", executeErr)
	}
	return rendered.String(), nil
}

const profilePromptText = `AI PROFILE
family: %s
profile_id: %s
profile_version: %s
transport: %s`

// shortPromptText, promptText, and managedBlockText are shellModeText sources:
// their {{if .Shell}} parts describe the shell tools and are dropped when the
// workspace policy disables them.
//
//nolint:lll // Raw template lines preserve generated instruction text byte-for-byte.
const shortPromptText = `JMW is this workspace's task runner; it saves context budget.

Use it where you will likely not read the output: build, test, lint, format, check/verify, other long or noisy runs, and the logs of a failed one. Run everything else directly.

For a task, use list_tasks with a project_path from list_projects, then run_task or start_task. Trust a green receipt; do not fetch logs of a successful run. On failure, read stdout_tail/stderr_tail, then the logs at the receipt's paths. Status: running is normal and nothing reports completion: call wait_run; never launch the task twice.

A task may be absent because the operator withheld it through a runner mode; never recreate or run it through {{if .Shell}}run_shell_command, start_shell_command, or another{{else}}a{{end}} shell path. Pass the same rule to sub-agents and other executors.

Reference: list_tasks filters, pagination, tail_bytes semantics, {{if .Shell}}receipt fields, and shell-tool details{{else}}and receipt fields{{end}} are in "%s"; read it when working with tasks.`

//nolint:lll // Raw template lines preserve generated instruction text byte-for-byte.
const promptText = `This workspace exposes its runnable project tasks through just-mcp-work (JMW).

JMW exists to save tokens, not to wrap every command. It saves them only where
the output is likely to stay unread; output you read anyway costs more through
JMW than from a direct command.

USE JMW WHEN
- You only need to know whether something worked - build, test, lint, format,
  check/verify gates, and other long or noisy runs. The receipt carries status
  and exit code, and the end of the output when the run failed.
- A run failed and you look for the reason in its logs.
- The command is long or should not block: start_task returns a run_id as soon as
  the process has started, wait_run and get_run_status follow it, stop_run ends
  it.
- You delegate. Give sub-agents, workflow stages, and other executors the same
  rule, so a delegated build does not pour a full log into their context either.

RUN EVERYTHING ELSE DIRECTLY
- Short commands, and any whose output is the answer: ls, --version, a small
  script, git diff, search results, source excerpts, generated reports, or
  anything the user asked to see in full. Through JMW you pay for the same text
  and a receipt on top.

SPEND AS FEW TOKENS AS THE WORK ALLOWS
- On success, trust the receipt. status: ok is the answer; do not fetch logs to
  double-check a green run unless the current task needs that output.
- On failure, start with stdout_tail and stderr_tail. When they do not explain
  the failure, search the complete log with your own tools: stdout_path and
  stderr_path name it. Where you cannot open those files, use search_run_logs
  before paging get_run_logs.
- Leave tail_bytes out: the default already sends output only where it matters.
  Set it when you want more, or 0 when you want none.
- List a project's tasks once. Task IDs stay valid; ask by names, not for the
  whole catalog again.
- A receipt with status: running and a run_id is normal, not a failure: follow it
  with wait_run or get_run_status, and never launch the same task twice.

REFERENCE

Discovery
- list_projects: path is a subtree of the server root (default .); max_depth
  defaults to 1 and -1 is unlimited; include_hidden defaults false; runners
  filters project runners. Excluded paths are operator-configured. Use the
  returned rel_path, or an absolute path, as project_path for task tools.
- root in the answer is the server root. rest_of_workspace appears when that root
  is only a part of the workspace, such as the linked worktree the session
  started in: pass its value as path to list the other projects and worktrees.
  Their rel_path is absolute, and every tool takes it.
- list_tasks: names selects exact task names or IDs; name_prefix is a
  case-sensitive prefix; query is a case-insensitive substring of the task name
  or description; visibility is
  public, private, or all (default all). names, name_prefix, and query are
  mutually exclusive.
- detail: compact, the default, keeps identity and parameters and returns at most
  the first 160 runes of the first description line. detail: full adds the whole
  description, runner metadata, and run statistics; include_metadata and
  include_stats set either one apart from detail.
- Results page after filtering: limit defaults to 50 and has a maximum of 200.
  cursor is the exclusive server-emitted next_cursor from the previous page with
  unchanged inputs; when truncated is true, continue with next_cursor and
  unchanged inputs. truncated and next_cursor explicitly report continuation.

Task{{if .Shell}} and shell{{end}} execution
{{if .Shell}}- task_timeout_ms on run_task, start_task, run_shell_command, and
  start_shell_command overrides the execution timeout for that run only.{{else}}- task_timeout_ms on run_task and start_task overrides the execution timeout
  for that run only.{{end}}
  Omitted or null inherits --timeout / JMW_TIMEOUT (15 minutes by default) for
  every one of them; the tool descriptions name the limit in force, get_run
  marks it with task_timeout_default, and the message of a run it stopped says
  so. 0 disables it; positive integers are milliseconds. Negative
  values and durations exceeding 9223372036854 ms are rejected before creating a
  run. max_wait_ms controls response waiting separately and never extends this
  limit.
- Prefer a discovered task over a hand-written command, and do not edit build
  files unless asked. run_task waits for the run, start_task begins
  asynchronously. Arguments are positional; declared task parameters reject
  name=value forms, but a variadic one (kind plus or star) takes KEY=value items.
  Prefer start_task for long check/verify gates.
- A receipt with status: running and run_id is normal: the synchronous call
  stopped waiting and the run goes on. Follow run_id with wait_run or
  get_run_status, never launch the task again.
- Every tool that starts, follows, or stops a run answers with the same receipt.
  Finished: run_id, status, exit_code, duration_ms, and cwd, the directory the
  run worked in, which tells you which checkout it tested; message appears only
  when there is more to say. Running: run_id, status, and, except from a start
  tool, duration_ms and last_output_age_ms, how long the run has been silent. A
  field that is absent has nothing to report. Everything else recorded about the
  run - arguments, times, limits, the effective write_scope, process state - is
  in get_run.
- max_wait_ms bounds how long one call waits for its run, counted from the call's
  arrival: 110000 is the longest, and -1 or a larger value means the longest too.
  Clients abandon longer calls. 0 answers as soon as the process has started:
  every launch first finds and checks its task, and one that takes the whole
  110 seconds for that ends as spawn_error. Omitted, it is 110000 for wait_run
  and --sync-deadline / JMW_SYNC_DEADLINE (one minute by default) elsewhere.
- Nothing notifies you when a background run finishes: call wait_run before you
  end your turn, and again while it answers running. A call your client gave up
  on does not stop its run: find the run_id with list_runs and wait for it;
  stop_run ends it.
{{if .Shell}}- env on run_task and start_task sets variables for that run, an object such as
  {"JAVA_HOME": "/opt/jdk"}; they win over the environment the server was started
  with, which the run otherwise gets. It is refused unless the operator let shell
  commands run without a confirmation (init --shell-permission allow). get_run
  lists the names as env_names and never the values, but what a task prints is in
  its log. A shell command sets its own variables in its text.
- run_shell_command and start_shell_command are only for long or noisy ad-hoc
  commands outside discovered or withheld tasks. A task may be absent because the
  operator withheld it through a runner mode. Never recreate or run such a task
  through a shell path.
- They run $SHELL -c (cmd.exe on Windows) with the environment the server was
  started with. That is not your interactive shell: its aliases and functions
  are absent, and so are tools your client defines only there, such as an rg
  function; "command -v rg" inside the run tells what it has.{{else}}- A task may be absent because the operator withheld it through a runner
  mode. Never recreate or run such a task through a shell path.{{end}}
{{if .Shell}}- define_shell_block registers either shell text in command or an executable and
  fixed arguments in argv under a block_id. argv blocks bypass the shell. Exactly
  one of command and block_id selects what run_shell_command or
  start_shell_command runs; working_directory must not accompany block_id.
- arguments is accepted only with an argv block_id and carries the full argv of
  that run, starting with the argv the block fixed; omit it to run the block's
  argv as defined. Each value reaches an ordinary executable without quoting,
  splitting, expansion, or other shell handling; a Windows batch target - a .bat
  or .cmd file, cmd.exe, msiexec - parses the command line by its own rules.
- working_directory is relative to the server root or absolute inside the
  workspace, and defaults to the server root.
{{end}}
Run data
{{if .Shell}}- write_scope on run_task, start_task, run_shell_command, and
  start_shell_command restricts a run's writes to listed paths relative to
  the root of the Git checkout the run works in, a linked worktree included, or
  to the server root outside any checkout; omitted leaves it unrestricted, empty
  errors; JMW adds the temp directory and, for agent tasks, the agent state
  directory; get_run returns the effective list as write_scope; macOS only,
  elsewhere scoped runs are refused.{{else}}- write_scope on run_task and start_task restricts a run's writes to listed
  paths relative to the root of the Git checkout the run works in, a linked
  worktree included, or to the server root outside any checkout; omitted leaves
  it unrestricted, empty errors; JMW adds the temp directory and, for agent
  tasks, the agent state directory; get_run returns the effective list as
  write_scope; macOS only, elsewhere scoped runs are refused.{{end}}
- tail_bytes is how much of each stream's end a receipt carries, the same on
  every tool that takes it: 1..65536 sends that much, 0 sends none. Omitted, it
  sends 4096 for a failed run and nothing for a successful or a running one{{if .Shell}},
  except that a successful shell command shows its whole output when both streams
  together hold at most 512 bytes{{end}}.
- On a finished run, stdout_bytes or stderr_bytes is present exactly when that
  stream has output the receipt does not show, and is the size of the whole
  stream; without it you have all of the output. A failed run then also names
  that stream's complete log in stdout_path or stderr_path, and names no path for
  a stream it shows whole. While a run is going on, a missing size says nothing:
  the receipt names one only next to the output you asked for with tail_bytes.
{{if .Shell}}- run_shell_command stdout_format: json parses stdout up to 65536 bytes into
  stdout_json after a run that reached the end of its output, status ok or
  nonzero. Parse, size, or log-read failures set stdout_json_error; a run that
  ended cancelled, timeout, or spawn_error is not parsed and stdout_json_error
  names that status; a running receipt carries neither field. Parsed stdout is
  not repeated as stdout_tail unless you set tail_bytes; a failed run names the
  log of that text in stdout_path.
- The MCP output schema carries every number as a float64, so JMW withholds
  stdout_json when a JSON integer outside 2^53 would reach you with different
  digits, and stdout_json_error names that number's path; use get_run_logs for
  the exact digits.
{{end}}- Runs and their logs live in the user's home, outside the workspace, until the
  retention time passes. A run_id works on any of the user's servers, whichever
  worktree recorded the run; list_runs shows only this server's runs.
- get_run returns everything recorded about a run: ok and completed give the
  verdict, live describes the process of an unfinished one, and stdout_path and
  stderr_path are the absolute paths of the complete logs, for your own tools.
  The files do not change once the run has finished.
- search_run_logs returns bounded matches whose
  offsets go straight to get_run_logs. get_run_logs reads stdout or stderr by raw
  byte offset (default 0), with a default limit of 65536 bytes and a maximum of
  1048576 bytes, as utf8 (default) or base64.
- wait_run does not stop the run when the wait expires; timeout_ms is a
  deprecated alias of its max_wait_ms. stop_run only stops a run owned by this
  server. list_runs is newest first, shows the first 8 arguments of a run, each
  cut to 160 runes, counts the rest in args_omitted, and pages with limit 20 by
  default (maximum 200) and next_cursor.
- version_status checks the installed version against the latest stable release.`

// pointerBlockText is the pointer form of the managed block: the opening
// sentence of managedBlockText and nothing else. It is what an agent file needs
// when the client also delivers the server's instructions, which carry the rest.
const (
	pointerBlockText = `This workspace uses just-mcp-work (JMW) for its runnable tasks; the JMW MCP
server itself carries the full usage rules.`
)

// managedBlockText is the instruction block written into the agent files. It
// carries the same contract as promptText in a form an agent can read before
// the server is attached, so the two must not drift apart, in either shell
// mode. It extends pointerBlockText rather than repeating it, so both forms have
// one source.
const managedBlockText = pointerBlockText + ` Core rule: JMW is there to save
tokens, so use it where you will likely not read the output: build, test, lint,
format, and check/verify gates, other long or noisy runs, and the logs of a
failed run. Run everything else directly. Run a task with list_tasks ->
run_task/start_task and trust its receipt instead of re-reading the log of a
successful run; set tail_bytes in the same call only when you need its output.
When the tail of a failed run does not explain the failure, search the complete
log at the path the receipt names, or with search_run_logs. Pass the same rule
on to sub-agents and other executors. A task may be absent because the operator
withheld it through a runner mode; never recreate or run such a task through
{{if .Shell}}run_shell_command, start_shell_command, or another shell path. The shell tools
are for long or noisy ad-hoc commands outside the discovered or withheld task
surfaces.{{else}}a shell path.{{end}}`

const betaTestPointerBlockText = `This workspace beta-tests just-mcp-work (JMW) itself.`

const betaTestManagedBlockText = betaTestPointerBlockText + ` Report any JMW bug, friction,
missing capability, or improvement that would help you work better. Include the
relevant tool call, command, or error. Keep the report separate from your findings
about the project. Tell the user and stop there - do not open issues and do not
send the report anywhere.`

// ClaudePermissions selects how init treats the Claude tool permission lists.
type ClaudePermissions string

const (
	// ClaudePermissionsAsk confirms the pending change on the console.
	ClaudePermissionsAsk ClaudePermissions = "ask"
	// ClaudePermissionsYes writes the change without a confirmation.
	ClaudePermissionsYes ClaudePermissions = "yes"
	// ClaudePermissionsNo removes this server's entries without adding them back.
	ClaudePermissionsNo ClaudePermissions = "no"
)

// ParseClaudePermissions resolves the command-line value of the Claude
// permission mode. An empty value selects the console confirmation.
func ParseClaudePermissions(value string) (ClaudePermissions, error) {
	switch mode := ClaudePermissions(strings.ToLower(strings.TrimSpace(value))); mode {
	case "", ClaudePermissionsAsk:
		return ClaudePermissionsAsk, nil
	case ClaudePermissionsYes, ClaudePermissionsNo:
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported Claude permission mode %q: use ask, yes, or no", value)
	}
}

// ShellPermission selects whether the free-form shell command tools need client
// approval.
type ShellPermission string

const (
	// ShellPermissionAsk keeps the shell tools behind a client confirmation.
	ShellPermissionAsk ShellPermission = "ask"
	// ShellPermissionAllow lets the shell tools run without a client confirmation.
	ShellPermissionAllow ShellPermission = "allow"
)

// ParseShellPermission resolves a shell permission choice.
func ParseShellPermission(value string) (ShellPermission, error) {
	switch permission := ShellPermission(strings.ToLower(strings.TrimSpace(value))); permission {
	case ShellPermissionAllow, ShellPermissionAsk:
		return permission, nil
	default:
		return "", fmt.Errorf("unsupported shell permission %q: use allow or ask", value)
	}
}

// InstructionsTarget selects where agent instruction files are managed.
type InstructionsTarget string

const (
	InstructionsTargetProject   InstructionsTarget = "project"
	InstructionsTargetWorkspace InstructionsTarget = "workspace"
	InstructionsTargetMachine   InstructionsTarget = "machine"
)

// ParseInstructionsTarget resolves an agent-instruction destination choice.
func ParseInstructionsTarget(value string) (InstructionsTarget, error) {
	switch target := InstructionsTarget(strings.ToLower(strings.TrimSpace(value))); target {
	case InstructionsTargetProject, InstructionsTargetWorkspace, InstructionsTargetMachine:
		return target, nil
	default:
		return "", fmt.Errorf(
			"unsupported instructions target %q: use project, workspace, or machine",
			value,
		)
	}
}

// InstructionsDirectory resolves the directory selected for agent instructions.
func InstructionsDirectory(
	scope string,
	dir string,
	target InstructionsTarget,
) (string, error) {
	switch target {
	case InstructionsTargetWorkspace:
		return filepath.Clean(scope), nil
	case InstructionsTargetProject:
		project, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("resolve project instruction directory: %w", err)
		}
		relative, err := filepath.Rel(scope, project)
		if err != nil {
			return "", fmt.Errorf(
				"resolve project instruction directory %s against workspace scope %s: %w",
				project,
				scope,
				err,
			)
		}
		if relative == ".." ||
			strings.HasPrefix(relative, ".."+string(filepath.Separator)) ||
			filepath.IsAbs(relative) {
			return "", fmt.Errorf(
				"project instruction directory %s is outside workspace scope %s; "+
					"use --instructions-target workspace or --new-scope",
				project,
				scope,
			)
		}
		return filepath.Clean(project), nil
	case InstructionsTargetMachine:
		return machineInstructionsHome()
	default:
		return "", fmt.Errorf("unsupported instructions target %q", target)
	}
}

// ClaudeToolPrefix is the Claude permission entry prefix of this server's tools.
const ClaudeToolPrefix = claudeServerRule + "__"

// ClaudeToolPermissions holds the managed Claude permission entries of this MCP
// server. Allow lists the tools that may run unattended; Ask lists the tools that
// carry or execute free-form command text and therefore stay behind a Claude
// confirmation.
type ClaudeToolPermissions struct {
	Allow []string
	Ask   []string
}

// ClaudeManagedTools returns the managed Claude permission entries for a shell
// mode. The enabled mode places the shell tools by permission: ask puts them in
// Ask, allow puts them in Allow beside the task tools. The disabled mode offers
// no shell tools, so it returns the task tools alone and takes no permission.
// An empty or unknown mode, an enabled mode without allow or ask, and a
// disabled mode with any permission are refused. The tool names must stay in
// sync with the tools the MCP server registers.
func ClaudeManagedTools(
	shell policy.Shell,
	permission ShellPermission,
) (ClaudeToolPermissions, error) {
	mode, err := policy.ParseShell(string(shell))
	if err != nil {
		return ClaudeToolPermissions{}, fmt.Errorf("validate shell mode: %w", err)
	}
	managed := ClaudeToolPermissions{
		Allow: claudeToolRules(
			"run_task",
			"start_task",
			"wait_run",
			"get_run_status",
			"get_run",
			"get_run_logs",
			"search_run_logs",
			"list_runs",
			"stop_run",
			"list_projects",
			"list_tasks",
			"version_status",
		),
	}
	if mode == policy.ShellDisabled {
		if permission != "" {
			return ClaudeToolPermissions{}, fmt.Errorf(
				"unsupported ShellPermission %q: the disabled shell mode has no shell permission",
				permission,
			)
		}
		return managed, nil
	}
	shellRules := claudeToolRules(
		"define_shell_block",
		"run_shell_command",
		"start_shell_command",
	)
	switch permission {
	case ShellPermissionAsk:
		managed.Ask = shellRules
	case ShellPermissionAllow:
		managed.Allow = append(managed.Allow, shellRules...)
	default:
		return ClaudeToolPermissions{}, fmt.Errorf(
			"unsupported ShellPermission %q: use allow or ask",
			permission,
		)
	}
	return managed, nil
}

func claudeToolRules(tools ...string) []string {
	rules := make([]string, 0, len(tools))
	for _, tool := range tools {
		rules = append(rules, ClaudeToolPrefix+tool)
	}
	return rules
}

// Options controls agent instruction injection.
//
//nolint:govet // Field order follows the documented option grouping.
type Options struct {
	Dir string
	// NewScope creates or updates the policy at the implicit root of Dir.
	NewScope bool
	Agents   []string
	BetaTest bool
	// PointerInstructions writes the managed instruction block as a pointer to the
	// server's instructions instead of the full contract. The zero value writes the
	// full contract, which is the only form earlier releases wrote.
	PointerInstructions bool
	DryRun              bool
	WriteMCPConfig      bool
	// AntigravityServerName selects the native entry. Empty preserves the recorded
	// identity, or uses just-mcp-work for a new workspace.
	AntigravityServerName string
	// InstructionsTarget selects the directory family that receives agent
	// instruction files. An empty value is invalid.
	InstructionsTarget InstructionsTarget
	// AIFamilies selects the presentation profiles carried by generated managed
	// server arguments and names at least one family. Each family reaches the
	// configurations its clients read; a configuration whose family is not
	// selected carries no profile.
	AIFamilies aiprofile.Selection
	// RunnerModes is the complete, catalog-ordered runner selection persisted in
	// the workspace policy file.
	RunnerModes runner.ValidatedSelections
	// Exclude holds the directories project discovery skips, persisted in the
	// workspace policy file beside RunnerModes. Its zero value records none.
	Exclude policy.Exclusions
	// Shell selects the shell mode persisted in the workspace policy. It is required.
	Shell policy.Shell
	// ClaudePermissions selects how the Claude permission lists are treated. The
	// zero value asks through Confirm.
	ClaudePermissions ClaudePermissions
	// ShellPermission selects whether the shell tools need client approval. The
	// zero value is resolved through AskShellPermission when a permission surface is planned.
	// Only the enabled shell mode has one: with ShellDisabled it must stay empty.
	ShellPermission ShellPermission
	// AskShellPermission resolves a pending shell permission choice. It receives the
	// offered value and whether it is current, and is called only in the enabled shell
	// mode when ShellPermission is unset and a permission surface is planned. A nil
	// AskShellPermission is an error in that case.
	AskShellPermission func(offer ShellPermission, current bool) (ShellPermission, error)
	// Confirm approves a pending Claude permission change. It receives the target
	// shell permission (empty in the disabled shell mode), path, and planned diff, and
	// is called only in the ask mode.
	// A nil Confirm declines the managed permissions and leaves only the cleanup plan.
	Confirm func(shellPermission ShellPermission, path string, diff string) (bool, error)
}

// Result lists changed or would-change files.
type Result struct {
	Scope string
	Paths []string
	Diffs []string
	Notes []string
	// OutsideDir lists resolved destinations of changes outside the requested directory
	// when the resolved scope lies outside it (ScopeAboveDir is set).
	OutsideDir []string
	// ScopeAboveDir reports whether the canonical scope is outside the requested directory.
	ScopeAboveDir bool
}

type plannedEdit struct {
	apply               func() error
	surface             string
	path                string
	collisionPath       string
	before              []byte
	after               []byte
	mode                os.FileMode
	changed             bool
	beforeExists        bool
	remove              bool
	machineInstructions bool
	// agentInstructions permits one intentional alias only when both writes are identical.
	agentInstructions bool
}

// Apply makes the current invocation authoritative for every workspace-local
// surface owned by JMW. All paths and contents are planned before the first
// write, so a malformed later target cannot leave an earlier one updated.
// On a write failure, Apply returns the Result for edits already applied together
// with the error. Those edits are not rolled back.
func Apply(options Options) (Result, error) {
	options, err := validateOptions(options)
	if err != nil {
		return Result{}, err
	}
	paths, err := resolveScope(options.Dir, options.NewScope)
	if err != nil {
		return Result{}, err
	}
	scope := paths.scope
	agents := SelectedAgents(options.Agents)
	selected, err := SelectedAgentSet(agents, options.AntigravityServerName)
	if err != nil {
		return Result{}, err
	}
	resolvedShellPermission, shellPermissionErr := resolveShellPermission(scope, agents, options)
	if shellPermissionErr != nil {
		return Result{}, shellPermissionErr
	}
	options.ShellPermission = resolvedShellPermission
	policyEdit, err := planPolicy(scope, options.RunnerModes, options.Exclude, options.Shell)
	if err != nil {
		return Result{}, err
	}
	agentEdits, surfaces, instructionDestinations, err := planAgentInstructions(
		scope,
		selected,
		options,
	)
	if err != nil {
		return Result{}, err
	}
	recorded, previousAntigravityName, antigravityName, err := resolveAntigravityIdentity(
		scope,
		agentEdits,
		options.AntigravityServerName,
	)
	if err != nil {
		return Result{}, err
	}
	options.AntigravityServerName = antigravityName
	edits := append([]plannedEdit(nil), agentEdits...)
	workspaceEdits, workspaceSurfaces, err := planWorkspaceConfiguration(
		scope,
		selected,
		options,
		recorded,
		previousAntigravityName,
	)
	if err != nil {
		return Result{}, err
	}
	edits = append(edits, workspaceEdits...)
	surfaces = append(surfaces, workspaceSurfaces...)
	manifestEdits, notes, err := planManifest(
		scope,
		edits,
		surfaces,
		instructionDestinations,
		options.BetaTest,
		options.PointerInstructions,
		options.Shell,
		options.ShellPermission,
		options.AIFamilies,
		selected,
		options.InstructionsTarget,
		options.AntigravityServerName,
	)
	if err != nil {
		return Result{}, err
	}
	edits = append(edits, manifestEdits...)
	// Publish policy last. If another write fails, an absent policy keeps serve from
	// starting and an existing policy keeps its previous modes, so init cannot widen access.
	edits = appendEdit(edits, policyEdit)
	if err := validatePlannedEditPaths(edits); err != nil {
		return Result{}, err
	}
	var applyErr error
	if !options.DryRun {
		var applied int
		applied, applyErr = applyEdits(edits)
		edits = edits[:applied]
	}
	result := resultForEdits(edits)
	result.Scope = scope
	result.Notes = paths.notes
	result.Notes = append(result.Notes, notes...)
	recordOutsideDir(&result, paths.canonicalDir, paths.canonicalScope, edits)
	return result, applyErr
}

func recordOutsideDir(result *Result, canonicalDir, canonicalScope string, edits []plannedEdit) {
	result.ScopeAboveDir = canonicalScope != canonicalDir
	if !result.ScopeAboveDir {
		return
	}
	for _, edit := range edits {
		path := edit.collisionPath
		if edit.changed && validateWithinScope(canonicalDir, path) != nil &&
			!slices.Contains(result.OutsideDir, path) {
			result.OutsideDir = append(result.OutsideDir, path)
		}
	}
}

func validateOptions(options Options) (Options, error) {
	shell, err := policy.ParseShell(string(options.Shell))
	if err != nil {
		return Options{}, fmt.Errorf("validate Options.Shell: %w", err)
	}
	options.Shell = shell
	if shell == policy.ShellDisabled && options.ShellPermission != "" {
		return Options{}, fmt.Errorf(
			"validate Options.ShellPermission: the disabled shell mode has no shell permission, "+
				"got %q",
			options.ShellPermission,
		)
	}
	instructionsTarget, err := ParseInstructionsTarget(string(options.InstructionsTarget))
	if err != nil {
		return Options{}, fmt.Errorf("validate Options.InstructionsTarget: %w", err)
	}
	options.InstructionsTarget = instructionsTarget
	if _, selectionsErr := options.RunnerModes.Selections(); selectionsErr != nil {
		return Options{}, fmt.Errorf("validate runner selections: %w", selectionsErr)
	}
	families, err := options.AIFamilies.Canonical()
	if err != nil {
		return Options{}, fmt.Errorf("validate AI families: %w", err)
	}
	options.AIFamilies = families
	return options, nil
}

// SelectedAgentSet validates agent targets and an optional Antigravity identity.
func SelectedAgentSet(agents []string, antigravityServerName string) (map[string]struct{}, error) {
	selected := make(map[string]struct{}, len(agents))
	for _, agent := range agents {
		if _, ok := agentTarget(agent); !ok {
			return nil, fmt.Errorf("unsupported agent %q", agent)
		}
		selected[agent] = struct{}{}
	}
	if _, ok := selected["antigravity"]; !ok && antigravityServerName != "" {
		return nil, fmt.Errorf("--antigravity-server-name requires --agents antigravity")
	}
	if antigravityServerName != "" {
		if err := ValidateAntigravityServerName(antigravityServerName); err != nil {
			return nil, err
		}
	}
	return selected, nil
}

func resolveShellPermission(
	scope string,
	agents []string,
	options Options,
) (ShellPermission, error) {
	// The disabled shell mode offers no shell tools, so it has no permission to
	// resolve; Apply has already refused one given with it.
	if options.Shell == policy.ShellDisabled {
		return "", nil
	}
	shellPermission := options.ShellPermission
	if shellPermission == "" {
		if !PlansShellPermission(agents, options.ClaudePermissions, options.WriteMCPConfig) {
			return "", nil
		}
		if options.AskShellPermission == nil {
			return "", errors.New(
				"Options.AskShellPermission is required when Options.ShellPermission is unset",
			)
		}
		offer, current, offerErr := OfferShellPermission(scope, agents)
		if offerErr != nil {
			return "", offerErr
		}
		selectedPermission, askErr := options.AskShellPermission(offer, current)
		if askErr != nil {
			return "", fmt.Errorf("ask shell permission: %w", askErr)
		}
		shellPermission = selectedPermission
	}
	parsedPermission, parseErr := ParseShellPermission(string(shellPermission))
	if parseErr != nil {
		return "", fmt.Errorf("validate Options.ShellPermission: %w", parseErr)
	}
	return parsedPermission, nil
}

// OfferShellPermission returns the shell permission to propose when none is
// given: the one the manifest recorded, otherwise, when claude is among the
// agents, the one its settings express, otherwise ask. The flag reports
// whether the offer is a current choice rather than the default.
func OfferShellPermission(scope string, agents []string) (ShellPermission, bool, error) {
	current, found, err := ReadRecordedShellPermission(scope)
	if err != nil {
		return "", false, fmt.Errorf("read recorded shell permission: %w", err)
	}
	if !found && slices.Contains(agents, "claude") {
		current, found, err = CurrentShellPermission(scope)
		if err != nil {
			return "", false, fmt.Errorf("read current shell permission: %w", err)
		}
	}
	if !found {
		return ShellPermissionAsk, false, nil
	}
	return current, true, nil
}

// DefaultAgents returns the ordered client selection offered by init.
func DefaultAgents() []string {
	return []string{"claude", "codex", "cursor", "antigravity"}
}

// SelectedAgents returns the agents Apply writes for: the named ones trimmed,
// lower-cased, deduplicated, and sorted, or the default clients when
// none are named. A caller deciding what Apply will plan uses the same list.
func SelectedAgents(agents []string) []string {
	if len(agents) == 0 {
		agents = DefaultAgents()
	}
	return unique(agents)
}

// PlansShellPermission reports whether Apply will plan a permission surface.
func PlansShellPermission(
	agents []string,
	permissions ClaudePermissions,
	writeMCPConfig bool,
) bool {
	return writeMCPConfig ||
		(permissions != ClaudePermissionsNo &&
			slices.Contains(agents, "claude"))
}

func planWorkspaceConfiguration(
	scope string,
	selected map[string]struct{},
	options Options,
	recorded managedManifest,
	previousAntigravityName string,
) ([]plannedEdit, []manifestSurface, error) {
	edits := make([]plannedEdit, 0, 4)
	surfaces := make([]manifestSurface, 0, 4)
	mcpEdit, mcpSurface, err := planMCPConfig(scope, options)
	if err != nil {
		return nil, nil, err
	}
	edits = appendEdit(edits, mcpEdit)
	surfaces = appendManifestSurface(surfaces, mcpSurface)
	codexEdit, codexSurface, err := planCodexConfig(scope, options)
	if err != nil {
		return nil, nil, err
	}
	edits = appendEdit(edits, codexEdit)
	surfaces = appendManifestSurface(surfaces, codexSurface)
	nativeEdits, nativeSurfaces, err := planNativeMCPConfigs(
		scope,
		selected,
		options,
		recorded,
		previousAntigravityName,
	)
	if err != nil {
		return nil, nil, err
	}
	edits = append(edits, nativeEdits...)
	surfaces = append(surfaces, nativeSurfaces...)
	if _, cursorSelected := selected["cursor"]; cursorSelected {
		cursorEdit, cursorSurface, cursorErr := planCursorPermissions(scope, options)
		if cursorErr != nil {
			return nil, nil, cursorErr
		}
		edits = appendEdit(edits, cursorEdit)
		surfaces = appendManifestSurface(surfaces, cursorSurface)
	}
	// The Claude settings file belongs to the claude agent, so an invocation that
	// does not select claude plans nothing for it, whatever ClaudePermissions says.
	if _, claudeSelected := selected["claude"]; claudeSelected {
		claudeEdit, claudeSurface, claudeErr := planClaudeSettings(scope, options)
		if claudeErr != nil {
			return nil, nil, claudeErr
		}
		edits = appendEdit(edits, claudeEdit)
		surfaces = appendManifestSurface(surfaces, claudeSurface)
	}
	guideEdit, guideSurface, err := planAgentGuide(scope, options.Shell)
	if err != nil {
		return nil, nil, err
	}
	edits = appendEdit(edits, guideEdit)
	surfaces = append(surfaces, guideSurface)
	return edits, surfaces, nil
}

// planAgentInstructions plans the managed block for the selected agents only. An
// agent the operator did not select is left alone, so init neither rewrites nor
// removes its instruction file. That also keeps two agent targets that resolve
// to one file, such as an AGENTS.md and a CLAUDE.md symlinked to the same
// document, from cancelling each other out.
func planAgentInstructions(
	scope string,
	selected map[string]struct{},
	options Options,
) ([]plannedEdit, []manifestSurface, map[string]string, error) {
	edits := make([]plannedEdit, 0, len(selected))
	surfaces := make([]manifestSurface, 0, len(selected))
	destinations := make(map[string]string, len(selected))
	instructionsDirectory, err := InstructionsDirectory(
		scope,
		options.Dir,
		options.InstructionsTarget,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	relativePrefix := ""
	if options.InstructionsTarget != InstructionsTargetMachine {
		relative, relativeErr := filepath.Rel(scope, instructionsDirectory)
		if relativeErr != nil {
			return nil, nil, nil, fmt.Errorf(
				"resolve instruction directory %s against workspace scope %s: %w",
				instructionsDirectory,
				scope,
				relativeErr,
			)
		}
		if relative != "." {
			relativePrefix = relative
		}
	}
	for _, named := range agentTargets() {
		if _, keep := selected[named.name]; !keep {
			continue
		}
		if options.InstructionsTarget == InstructionsTargetMachine {
			if named.machinePath == "" {
				return nil, nil, nil, fmt.Errorf(
					"agent %q has no machine-wide instruction path; "+
						"machine target supports claude, codex, antigravity, windsurf, and grok",
					named.name,
				)
			}
			edit, planErr := planMachineAgentInstruction(
				instructionsDirectory,
				named,
				options.BetaTest,
				options.PointerInstructions,
				options.Shell,
			)
			if planErr != nil {
				return nil, nil, nil, planErr
			}
			destinations[named.name] = edit.collisionPath
			edits = appendEdit(edits, edit)
			continue
		}

		instructionTarget := named.target
		instructionTarget.path = filepath.Join(relativePrefix, instructionTarget.path)
		path, collisionPath, findErr := findAgentInstruction(scope, instructionTarget)
		if findErr != nil {
			return nil, nil, nil, findErr
		}
		before, beforeExists, readErr := readOptionalFile(path)
		if readErr != nil {
			return nil, nil, nil, readErr
		}
		after, contentErr := agentInstructionContent(before, named, options)
		if contentErr != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", path, contentErr)
		}
		surface, surfaceErr := blockManifestSurface(
			instructionTarget.path,
			manifestKindAgentInstructions,
			after,
			managedBlockRange,
		)
		if surfaceErr != nil {
			return nil, nil, nil, fmt.Errorf("record %s: %w", path, surfaceErr)
		}
		surfaces = append(surfaces, surface)
		edit := newEdit(
			instructionTarget.path,
			path,
			before,
			after,
			0o644,
			beforeExists,
			false,
		)
		edit.agentInstructions = true
		edit.collisionPath = collisionPath
		destinations[named.name] = collisionPath
		edits = appendEdit(edits, edit)
	}
	return edits, surfaces, destinations, nil
}

func machineInstructionsHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory for machine instructions: %w", err)
	}
	if home == "" {
		return "", errors.New("resolve user home directory for machine instructions: home is empty")
	}
	absolute, err := filepath.Abs(home)
	if err != nil {
		return "", fmt.Errorf("resolve user home directory for machine instructions: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(absolute))
	if err != nil {
		return "", fmt.Errorf("resolve user home directory for machine instructions: %w", err)
	}
	return filepath.Clean(resolved), nil
}

//nolint:gocyclo // Boundary resolution and the unchanged leaf rules are one preflight.
func planMachineAgentInstruction(
	home string,
	named namedTarget,
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
) (*plannedEdit, error) {
	lexicalPath := filepath.Clean(
		filepath.Join(home, filepath.FromSlash(named.machinePath)),
	)
	resolvedParent, err := resolveWorkspaceScope(filepath.Dir(lexicalPath))
	if err != nil {
		return nil, fmt.Errorf(
			"resolve machine agent instruction parent for %s: %w",
			lexicalPath,
			err,
		)
	}
	resolvedPath := filepath.Join(resolvedParent, filepath.Base(lexicalPath))
	relative, err := filepath.Rel(home, resolvedParent)
	if err != nil {
		return nil, fmt.Errorf(
			"check machine agent instruction %s resolved as %s against home %s: %w",
			lexicalPath,
			resolvedPath,
			home,
			err,
		)
	}
	if relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(relative) {
		return nil, fmt.Errorf(
			"machine agent instruction %s resolves to %s outside resolved home %s",
			lexicalPath,
			resolvedPath,
			home,
		)
	}

	// Inspect the resolved path used by the edit, so swapping a symlinked parent
	// after planning cannot redirect the write. The package keeps its existing
	// plan-then-write split: replacing the resolved leaf after this inspection
	// remains possible to a process with write access to the operator's own home.
	info, err := os.Lstat(resolvedPath)
	beforeExists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect machine agent instruction %s: %w", resolvedPath, err)
	}
	var before []byte
	if beforeExists {
		if !info.Mode().IsRegular() {
			kind := info.Mode().String()
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				kind = "symlink"
			case info.IsDir():
				kind = "directory"
			}
			return nil, fmt.Errorf(
				"machine agent instruction %s is a %s, not a regular file",
				resolvedPath,
				kind,
			)
		}
		// #nosec G304 -- resolvedPath passed the canonical home boundary above.
		before, err = os.ReadFile(resolvedPath)
		if err != nil {
			return nil, fmt.Errorf("read machine agent instruction %s: %w", resolvedPath, err)
		}
		_, _, found, rangeErr := managedBlockRange(string(before))
		if rangeErr != nil {
			return nil, fmt.Errorf("machine agent instruction %s: %w", resolvedPath, rangeErr)
		}
		if !found {
			return nil, fmt.Errorf(
				"machine agent instruction %s has no managed block; writing the two marker "+
					"lines %q and %q by hand where the block should go makes the next init manage it",
				resolvedPath,
				beginMarker,
				endMarker,
			)
		}
	}
	after, err := managedContent(before, "", betaTest, pointerInstructions, shell)
	if err != nil {
		return nil, fmt.Errorf("machine agent instruction %s: %w", resolvedPath, err)
	}
	edit := newEdit(resolvedPath, resolvedPath, before, after, 0o644, beforeExists, false)
	edit.agentInstructions = true
	edit.machineInstructions = true
	edit.collisionPath = filepath.Clean(resolvedPath)
	return edit, nil
}

func planAgentGuide(scope string, shell policy.Shell) (*plannedEdit, manifestSurface, error) {
	path, err := findScopedConfig(
		scope,
		scopedConfig{relative: guideFile, name: "agent guide", lower: "agent guide"},
	)
	if err != nil {
		return nil, manifestSurface{}, err
	}
	before, beforeExists, err := readOptionalFile(path)
	if err != nil {
		return nil, manifestSurface{}, err
	}
	guide, err := shellModeText(promptText, shell)
	if err != nil {
		return nil, manifestSurface{}, err
	}
	after := []byte(withLineBreak(guide+"\n", documentLineBreak(before)))
	surface := newManifestSurface(guideFile, manifestKindAgentGuide, after)
	return newEdit(guideFile, path, before, after, 0o644, beforeExists, false), surface, nil
}

func planMCPConfig(
	scope string,
	options Options,
) (*plannedEdit, *manifestSurface, error) {
	path, collisionPath, err := findMCPConfig(scope)
	if err != nil {
		return nil, nil, err
	}
	before, beforeExists, err := readOptionalFile(path)
	if err != nil {
		return nil, nil, err
	}
	if options.WriteMCPConfig {
		after, mergeErr := mergeMCPConfig(
			before,
			scope,
			options.AIFamilies.ProfileFor(aiprofile.FamilyClaude),
		)
		if mergeErr != nil {
			return nil, nil, mergeErr
		}
		surface, surfaceErr := mcpManifestSurface(after)
		if surfaceErr != nil {
			return nil, nil, surfaceErr
		}
		edit := newEdit(mcpConfig, path, before, after, 0o644, beforeExists, false)
		edit.collisionPath = collisionPath
		return edit, &surface, nil
	}
	after, remove, err := removeMCPConfig(before)
	if err != nil {
		return nil, nil, err
	}
	edit := newEdit(mcpConfig, path, before, after, 0o644, beforeExists, remove)
	edit.collisionPath = collisionPath
	return edit, nil, nil
}

func planCodexConfig(scope string, options Options) (*plannedEdit, *manifestSurface, error) {
	path, err := findCodexConfig(scope)
	if err != nil {
		return nil, nil, err
	}
	before, beforeExists, err := readOptionalFile(path)
	if err != nil {
		return nil, nil, err
	}
	if options.WriteMCPConfig {
		var codexPATH *string
		if value, exists := os.LookupEnv("PATH"); exists {
			codexPATH = &value
		}
		after, mergeErr := mergeCodexConfig(
			before,
			scope,
			options.Shell,
			options.ShellPermission,
			options.AIFamilies.ProfileFor(aiprofile.FamilyCodex),
			codexPATH,
		)
		if mergeErr != nil {
			return nil, nil, fmt.Errorf("merge %s: %w", path, mergeErr)
		}
		surface, surfaceErr := blockManifestSurface(
			codexConfig,
			manifestKindCodexConfig,
			after,
			codexBlockRange,
		)
		if surfaceErr != nil {
			return nil, nil, fmt.Errorf("record %s: %w", path, surfaceErr)
		}
		surface.CodexPATH = codexPATH
		return newEdit(codexConfig, path, before, after, 0o600, beforeExists, false), &surface, nil
	}
	after, remove, err := removeCodexConfig(before)
	if err != nil {
		return nil, nil, fmt.Errorf("clean %s: %w", path, err)
	}
	remove, err = preserveScopedFileSymlink(scope, codexConfig, remove)
	if err != nil {
		return nil, nil, err
	}
	return newEdit(codexConfig, path, before, after, 0o600, beforeExists, remove), nil, nil
}

// planClaudeSettings plans the Claude permission lists of a selected claude
// agent. Its caller decides whether the agent is selected at all.
func planClaudeSettings(scope string, options Options) (*plannedEdit, *manifestSurface, error) {
	path, err := ClaudeSettingsPath(scope)
	if err != nil {
		return nil, nil, err
	}
	before, beforeExists, err := readOptionalFile(path)
	if err != nil {
		return nil, nil, err
	}
	cleaned, remove, err := removeManagedClaudeSettings(before)
	if err != nil {
		return nil, nil, fmt.Errorf("clean %s: %w", path, err)
	}
	if options.ClaudePermissions == ClaudePermissionsNo {
		remove, err = preserveScopedFileSymlink(scope, claudeSettings, remove)
		if err != nil {
			return nil, nil, err
		}
		return newEdit(claudeSettings, path, before, cleaned, 0o600, beforeExists, remove), nil, nil
	}
	after, err := mergeClaudeSettings(before, options.Shell, options.ShellPermission)
	if err != nil {
		return nil, nil, fmt.Errorf("merge %s: %w", path, err)
	}
	surface, err := claudeManifestSurface(after)
	if err != nil {
		return nil, nil, err
	}
	edit := newEdit(claudeSettings, path, before, after, 0o600, beforeExists, false)
	if options.DryRun || options.ClaudePermissions == ClaudePermissionsYes {
		return edit, &surface, nil
	}
	confirmed, err := confirmClaudePermissions(
		path,
		simpleDiff(path, before, after, beforeExists),
		options,
	)
	if err != nil {
		return nil, nil, err
	}
	if confirmed {
		return edit, &surface, nil
	}
	remove, err = preserveScopedFileSymlink(scope, claudeSettings, remove)
	if err != nil {
		return nil, nil, err
	}
	return newEdit(claudeSettings, path, before, cleaned, 0o600, beforeExists, remove), nil, nil
}

func planPolicy(
	scope string,
	selections runner.ValidatedSelections,
	exclude policy.Exclusions,
	shell policy.Shell,
) (*plannedEdit, error) {
	path := policy.Path(scope)
	resolvedScope, err := resolveWorkspaceScope(scope)
	if err != nil {
		return nil, err
	}
	before, beforeExists, err := policy.Read(scope)
	if err != nil {
		return nil, fmt.Errorf("plan workspace policy %s: %w", path, err)
	}
	after, err := policyContents(selections, exclude, shell)
	if err != nil {
		return nil, err
	}
	edit := newEdit(filepath.Base(path), path, before, after, 0o644, beforeExists, false)
	edit.collisionPath = filepath.Join(resolvedScope, filepath.Base(path))
	if edit.changed {
		edit.apply = func() error {
			if err := policy.Save(scope, selections, exclude, shell); err != nil {
				return fmt.Errorf("save workspace policy: %w", err)
			}
			return nil
		}
	}
	return edit, nil
}

func policyContents(
	selections runner.ValidatedSelections,
	exclude policy.Exclusions,
	shell policy.Shell,
) ([]byte, error) {
	data, err := policy.Encode(selections, exclude, shell)
	if err != nil {
		return nil, fmt.Errorf("render workspace policy: %w", err)
	}
	return data, nil
}

func readOptionalFile(path string) ([]byte, bool, error) {
	// #nosec G304 -- callers pass a validated workspace-local managed path.
	data, err := os.ReadFile(path)
	if err == nil {
		return data, true, nil
	}
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("read %s: %w", path, err)
}

func newEdit(
	surface string,
	path string,
	before []byte,
	after []byte,
	mode os.FileMode,
	beforeExists bool,
	remove bool,
) *plannedEdit {
	return &plannedEdit{
		path:          path,
		collisionPath: path,
		changed:       !bytes.Equal(before, after) || remove,
		surface:       filepath.ToSlash(surface),
		before:        before,
		after:         after,
		mode:          mode,
		beforeExists:  beforeExists,
		remove:        remove,
	}
}

func appendEdit(edits []plannedEdit, edit *plannedEdit) []plannedEdit {
	if edit == nil {
		return edits
	}
	return append(edits, *edit)
}

func validatePlannedEditPaths(edits []plannedEdit) error {
	seen := make(map[string]plannedEdit, len(edits))
	for _, edit := range edits {
		if first, ok := seen[edit.collisionPath]; ok {
			if first.agentInstructions && edit.agentInstructions &&
				first.remove == edit.remove && bytes.Equal(first.after, edit.after) {
				continue
			}
			return fmt.Errorf(
				"managed surfaces %q and %q resolve to the same path %s",
				first.surface,
				edit.surface,
				edit.collisionPath,
			)
		}
		seen[edit.collisionPath] = edit
	}
	return nil
}

func resultForEdits(edits []plannedEdit) Result {
	result := Result{Paths: make([]string, 0, len(edits)), Diffs: make([]string, 0, len(edits))}
	for _, edit := range edits {
		if !edit.changed {
			continue
		}
		before := edit.before
		after := edit.after
		if edit.machineInstructions {
			before = managedInstructionDiffContent(before)
			after = managedInstructionDiffContent(after)
		}
		result.Paths = append(result.Paths, edit.path)
		result.Diffs = append(
			result.Diffs,
			simpleDiffWithRemoval(
				edit.path,
				before,
				after,
				edit.beforeExists,
				edit.remove,
			),
		)
	}
	return result
}

func applyEdits(edits []plannedEdit) (int, error) {
	for i, edit := range edits {
		if !edit.changed {
			continue
		}
		if edit.remove {
			if err := os.Remove(edit.path); err != nil {
				return i, fmt.Errorf("remove %s: %w", edit.path, err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(edit.path), 0o750); err != nil {
			return i, fmt.Errorf("create directory for %s: %w", edit.path, err)
		}
		if edit.apply != nil {
			if err := edit.apply(); err != nil {
				return i, fmt.Errorf("write %s: %w", edit.path, err)
			}
			continue
		}
		// #nosec G306,G703 -- every edit path was preflighted against its workspace
		// or machine-instruction boundary before this write phase began.
		if err := os.WriteFile(edit.path, edit.after, edit.mode); err != nil {
			return i, fmt.Errorf("write %s: %w", edit.path, err)
		}
	}
	return len(edits), nil
}

func confirmClaudePermissions(path string, diff string, options Options) (bool, error) {
	if options.ClaudePermissions == ClaudePermissionsYes {
		return true, nil
	}
	if options.Confirm == nil {
		return false, nil
	}
	confirmed, err := options.Confirm(options.ShellPermission, path, diff)
	if err != nil {
		return false, fmt.Errorf("confirm %s: %w", path, err)
	}
	return confirmed, nil
}

// findAgentInstruction resolves one fixed workspace-local instruction target.
func findAgentInstruction(dir string, target target) (string, string, error) {
	resolved, err := findScopedConfig(
		dir,
		scopedConfig{
			relative: target.path,
			name:     "agent instruction",
			lower:    "agent instruction",
		},
	)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(dir, target.path), resolved, nil
}

// findMCPConfig resolves the workspace-local .mcp.json only.
func findMCPConfig(dir string) (string, string, error) {
	path := filepath.Join(dir, mcpConfig)
	resolvedScope, err := resolveWorkspaceScope(dir)
	if err != nil {
		return "", "", err
	}
	collisionPath := filepath.Join(resolvedScope, mcpConfig)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return path, collisionPath, nil
	}
	if err != nil {
		return "", "", fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("mcp config %s is not a regular file", path)
	}
	return path, collisionPath, nil
}

// scopedConfig describes an agent configuration file that must stay inside the
// workspace scope. Go error strings start in lower case, so a message that opens
// with the label needs its own form.
type scopedConfig struct {
	relative string
	name     string
	lower    string
}

func findCodexConfig(scope string) (string, error) {
	return findScopedConfig(
		scope,
		scopedConfig{relative: codexConfig, name: "Codex config", lower: "codex config"},
	)
}

// ClaudeSettingsPath returns the workspace Claude settings file init manages,
// resolved the way Apply resolves it, so a question about it names the file
// Apply writes.
func ClaudeSettingsPath(scope string) (string, error) {
	return findScopedConfig(
		scope,
		scopedConfig{relative: claudeSettings, name: "Claude settings", lower: "claude settings"},
	)
}

// CurrentShellPermission reports the shell permission currently expressed by
// the workspace Claude settings, read against the shell rules of the enabled
// shell mode, the only ones an init writes. The two legacy shell rules must
// appear in exactly one list and agree. define_shell_block may be absent from
// pre-upgrade settings, but when present it must agree with them; partial,
// split, or contradictory placements are unrecorded.
func CurrentShellPermission(scope string) (ShellPermission, bool, error) {
	path, err := ClaudeSettingsPath(scope)
	if err != nil {
		return "", false, err
	}
	data, exists, err := readOptionalFile(path)
	if err != nil {
		return "", false, fmt.Errorf("read current shell permission from %s: %w", path, err)
	}
	lists, found, listsErr := currentClaudePermissionLists(data, exists, path)
	if listsErr != nil {
		return "", false, listsErr
	}
	if !found {
		return ShellPermissionAsk, false, nil
	}
	managed, err := ClaudeManagedTools(policy.ShellEnabled, ShellPermissionAsk)
	if err != nil {
		return "", false, fmt.Errorf("derive managed shell rules: %w", err)
	}
	optionalRule := ClaudeToolPrefix + "define_shell_block"
	var current ShellPermission
	for _, rule := range managed.Ask {
		inAllow := slices.Contains(lists["allow"], rule)
		inAsk := slices.Contains(lists["ask"], rule)
		if rule == optionalRule && !inAllow && !inAsk {
			continue
		}
		if inAllow == inAsk {
			return ShellPermissionAsk, false, nil
		}
		placement := ShellPermissionAsk
		if inAllow {
			placement = ShellPermissionAllow
		}
		if current != "" && placement != current {
			return ShellPermissionAsk, false, nil
		}
		current = placement
	}
	return current, true, nil
}

func currentClaudePermissionLists(
	data []byte,
	exists bool,
	path string,
) (map[string][]string, bool, error) {
	if !exists || len(bytes.TrimSpace(data)) == 0 {
		return nil, false, nil
	}
	root, err := decodeJSONObject(data, claudeSettings)
	if err != nil {
		return nil, false, fmt.Errorf("read current shell permission from %s: %w", path, err)
	}
	members, err := jsonObjectMembers(data, root)
	if err != nil {
		return nil, false, fmt.Errorf("read current shell permission from %s: %w", path, err)
	}
	permissions, found := jsonFindMember(members, "permissions")
	if !found || isJSONNull(data, permissions.value) {
		return nil, false, nil
	}
	if data[permissions.value.start] != '{' {
		return nil, false, fmt.Errorf(
			"read current shell permission from %s: permissions is not an object",
			path,
		)
	}
	lists, err := decodeClaudePermissionLists(data, permissions.value, path)
	if err != nil {
		return nil, false, err
	}
	return lists, true, nil
}

func decodeClaudePermissionLists(
	data []byte,
	permissions jsonSpan,
	path string,
) (map[string][]string, error) {
	permissionMembers, err := jsonObjectMembers(data, permissions)
	if err != nil {
		return nil, fmt.Errorf("read current shell permission from %s: %w", path, err)
	}
	keys := claudePermissionListKeys()
	lists := make(map[string][]string, len(keys))
	for _, key := range keys {
		member, memberFound := jsonFindMember(permissionMembers, key)
		if !memberFound || isJSONNull(data, member.value) {
			continue
		}
		if data[member.value.start] != '[' {
			return nil, fmt.Errorf(
				"read current shell permission from %s: permissions.%s is not a list",
				path,
				key,
			)
		}
		elements, elementsErr := jsonArrayElements(data, member.value)
		if elementsErr != nil {
			return nil, fmt.Errorf("read current shell permission from %s: %w", path, elementsErr)
		}
		for _, element := range elements {
			var entry string
			if decodeErr := json.Unmarshal(data[element.start:element.end], &entry); decodeErr != nil {
				return nil, fmt.Errorf(
					"read current shell permission from %s: permissions.%s: %w",
					path,
					key,
					decodeErr,
				)
			}
			lists[key] = append(lists[key], entry)
		}
	}
	return lists, nil
}

func findScopedConfig(scope string, config scopedConfig) (string, error) {
	resolvedScope, err := resolveWorkspaceScope(scope)
	if err != nil {
		return "", err
	}
	resolvedDirectory, err := resolveScopedConfigDirectory(scope, resolvedScope, config)
	if err != nil {
		return "", err
	}
	return resolveScopedConfigFile(scope, resolvedScope, resolvedDirectory, config)
}

// preserveScopedFileSymlink converts a planned deletion into a truncation when
// the fixed lexical file itself is a symlink. A symlink in a parent directory
// does not match, so directory-symlink cleanup keeps its existing behavior.
func preserveScopedFileSymlink(
	scope string,
	relative string,
	remove bool,
) (bool, error) {
	if !remove {
		return false, nil
	}
	path := filepath.Join(scope, relative)
	info, err := os.Lstat(path)
	if err != nil {
		return false, fmt.Errorf("inspect scoped config %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, nil
	}
	return true, nil
}

func resolveWorkspaceScope(scope string) (string, error) {
	var missing []string
	for current := scope; ; current = filepath.Dir(current) {
		_, err := os.Lstat(current)
		if err == nil {
			resolved, resolveErr := filepath.EvalSymlinks(current)
			if resolveErr != nil {
				return "", fmt.Errorf("resolve workspace scope %s: %w", scope, resolveErr)
			}
			for _, component := range slices.Backward(missing) {
				resolved = filepath.Join(resolved, component)
			}
			return resolved, nil
		}
		if !os.IsNotExist(err) || filepath.Dir(current) == current {
			return "", fmt.Errorf("resolve workspace scope %s: %w", scope, err)
		}
		missing = append(missing, filepath.Base(current))
	}
}

func resolveScopedConfigDirectory(
	scope string,
	resolvedScope string,
	config scopedConfig,
) (string, error) {
	directory := filepath.Join(scope, filepath.Dir(config.relative))
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		resolvedDirectory, resolveErr := resolveWorkspaceScope(directory)
		if resolveErr != nil {
			return "", fmt.Errorf("resolve %s directory: %w", config.name, resolveErr)
		}
		if scopeErr := validateWithinScope(resolvedScope, resolvedDirectory); scopeErr != nil {
			return "", fmt.Errorf("resolve %s directory: %w", config.name, scopeErr)
		}
		return resolvedDirectory, nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s directory %s: %w", config.name, directory, err)
	}
	if !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
		// Windows directory junctions are reported by Lstat as irregular files.
		// Follow the path once before rejecting it so junction-backed workspace
		// configuration, such as the installer fallback, remains usable.
		resolvedInfo, statErr := os.Stat(directory)
		if statErr != nil || !resolvedInfo.IsDir() {
			return "", fmt.Errorf("%s directory %s is not a directory", config.lower, directory)
		}
	}
	resolvedDirectory, err := resolveWithinScope(resolvedScope, directory)
	if err != nil {
		return "", fmt.Errorf("resolve %s directory: %w", config.name, err)
	}
	resolvedInfo, err := os.Stat(resolvedDirectory)
	if err != nil {
		return "", fmt.Errorf("inspect resolved %s directory %s: %w", config.name, directory, err)
	}
	if !resolvedInfo.IsDir() {
		return "", fmt.Errorf("%s directory %s is not a directory", config.lower, directory)
	}
	return resolvedDirectory, nil
}

func resolveScopedConfigFile(
	scope string,
	resolvedScope string,
	resolvedDirectory string,
	config scopedConfig,
) (string, error) {
	path := filepath.Join(scope, config.relative)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return filepath.Join(resolvedDirectory, filepath.Base(config.relative)), nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s %s: %w", config.name, path, err)
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return "", fmt.Errorf("%s %s is not a regular file", config.lower, path)
	}
	// Resolve the directory before appending the file name. On Windows,
	// EvalSymlinks can fail for a file addressed through a directory junction,
	// even though the file is present in the junction target.
	resolvedPath, err := resolveWithinScope(
		resolvedScope,
		filepath.Join(resolvedDirectory, filepath.Base(config.relative)),
	)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", config.name, err)
	}
	resolvedInfo, err := os.Stat(resolvedPath)
	if err != nil {
		return "", fmt.Errorf("inspect resolved %s %s: %w", config.name, path, err)
	}
	if !resolvedInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%s %s is not a regular file", config.lower, path)
	}
	return resolvedPath, nil
}

func resolveWithinScope(scope string, path string) (string, error) {
	resolved, err := resolvePath(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	if err := validateWithinScope(scope, resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func validateWithinScope(scope string, resolved string) error {
	relative, err := filepath.Rel(scope, resolved)
	if err != nil {
		return fmt.Errorf("check %s against workspace scope: %w", resolved, err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(relative) {
		return fmt.Errorf("%s resolves outside workspace scope %s", resolved, scope)
	}
	return nil
}

func resolvePath(path string) (string, error) {
	link, err := os.Readlink(path)
	if err == nil {
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(path), link)
		}
		resolved, resolveErr := filepath.EvalSymlinks(link)
		if resolveErr != nil {
			return "", fmt.Errorf("resolve %s: %w", link, resolveErr)
		}
		return resolved, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	return resolved, nil
}

// MCPConfigSnippet is a ready-to-paste local MCP configuration for scopeRoot.
// It carries the Claude profile when that family is declared, because .mcp.json
// is the configuration a Claude client reads.
func MCPConfigSnippet(scopeRoot string, families aiprofile.Selection) (string, error) {
	if scopeRoot == "" {
		return "", fmt.Errorf("MCP config scope root is required")
	}
	families, err := families.Canonical()
	if err != nil {
		return "", fmt.Errorf("validate AI families: %w", err)
	}
	data, err := mergeMCPConfig(nil, scopeRoot, families.ProfileFor(aiprofile.FamilyClaude))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

type target struct {
	path   string
	header string
}

type namedTarget struct {
	name        string
	target      target
	machinePath string
}

func agentTargets() []namedTarget {
	return []namedTarget{
		{
			name:        "claude",
			target:      target{path: "CLAUDE.md", header: "# Workspace instructions\n\n"},
			machinePath: ".claude/CLAUDE.md",
		},
		{
			name:        "codex",
			target:      target{path: "AGENTS.md", header: "# Workspace instructions\n\n"},
			machinePath: ".codex/AGENTS.md",
		},
		{
			name:        "antigravity",
			target:      target{path: "GEMINI.md", header: "# Workspace instructions\n\n"},
			machinePath: ".gemini/GEMINI.md",
		},
		{
			name: "cursor",
			target: target{
				path: ".cursor/rules/just-mcp-work.mdc",
				header: "---\ndescription: Use workspace tasks through just-mcp-work\n" +
					"alwaysApply: true\n---\n\n",
			},
		},
		{
			name:   "copilot",
			target: target{path: ".github/copilot-instructions.md", header: "# Copilot instructions\n\n"},
		},
		{
			name:        "windsurf",
			target:      target{path: ".windsurfrules", header: "# Workspace instructions\n\n"},
			machinePath: ".codeium/windsurf/memories/global_rules.md",
		},
		{
			name:        "grok",
			target:      target{path: "AGENT.md", header: "# Workspace instructions\n\n"},
			machinePath: ".grok/AGENTS.md",
		},
	}
}

func agentTarget(agent string) (target, bool) {
	for _, named := range agentTargets() {
		if named.name == agent {
			return named.target, true
		}
	}
	return target{}, false
}

func canonicalBlock(betaTest bool, pointerInstructions bool, shell policy.Shell) (string, error) {
	source := managedBlockText
	if pointerInstructions {
		source = pointerBlockText
	}
	text, err := shellModeText(source, shell)
	if err != nil {
		return "", err
	}
	block := beginMarker + "\n" + text
	if betaTest {
		betaText := betaTestManagedBlockText
		if pointerInstructions {
			betaText = betaTestPointerBlockText
		}
		block += "\n\n" + betaText
	}
	return block + "\n" + endMarker + "\n", nil
}

func agentInstructionContent(before []byte, named namedTarget, options Options) ([]byte, error) {
	if named.name == "cursor" {
		var err error
		before, err = cursorRuleMetadata(before)
		if err != nil {
			return nil, err
		}
	}
	return managedContent(
		before,
		named.target.header,
		options.BetaTest,
		options.PointerInstructions,
		options.Shell,
	)
}

func cursorRuleMetadata(before []byte) ([]byte, error) {
	const requirement = "cursor rule requires top-level alwaysApply: true in its front matter"
	if len(before) == 0 {
		return before, nil
	}
	lineBreak := documentLineBreak(before)
	legacy := withLineBreak(
		"---\ndescription: Use workspace tasks through just-mcp-work\n---\n\n",
		lineBreak,
	)
	text := string(before)
	if strings.HasPrefix(text, legacy) {
		header := strings.Replace(
			legacy,
			lineBreak+"---"+lineBreak,
			lineBreak+"alwaysApply: true"+lineBreak+"---"+lineBreak,
			1,
		)
		return []byte(header + text[len(legacy):]), nil
	}
	if strings.HasPrefix(text, "---"+lineBreak) {
		metadata, _, found := strings.Cut(text[len("---"+lineBreak):], lineBreak+"---"+lineBreak)
		if found {
			decoder := yaml.NewDecoder(strings.NewReader("---" + lineBreak + metadata))
			var fields map[string]any
			if err := decoder.Decode(&fields); err != nil {
				return nil, fmt.Errorf("%s: %w", requirement, err)
			}
			var extra any
			if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				if err != nil {
					return nil, fmt.Errorf("%s: %w", requirement, err)
				}
				return nil, fmt.Errorf("%s: expected a single YAML document", requirement)
			}
			if alwaysApply, ok := fields["alwaysApply"].(bool); ok && alwaysApply {
				return before, nil
			}
		}
	}
	return nil, errors.New(requirement)
}

func managedContent(
	before []byte,
	header string,
	betaTest bool,
	pointerInstructions bool,
	shell policy.Shell,
) ([]byte, error) {
	text := string(before)
	// The instruction file keeps the line ending it is written with, so the
	// managed block does not turn a CRLF document into a mixed one.
	lineBreak := documentLineBreak(before)
	start, end, found, err := managedBlockRange(text)
	if err != nil {
		return nil, err
	}
	canonical, err := canonicalBlock(betaTest, pointerInstructions, shell)
	if err != nil {
		return nil, err
	}
	block := withLineBreak(canonical, lineBreak)
	if found {
		prefix := normalizeTrailingLineBreak(text[:start], lineBreak)
		return []byte(prefix + block + text[end:]), nil
	}
	if text == "" {
		// A file created here has no ending of its own to keep, so the header
		// and the block go in with the bare newline they are written with.
		return []byte(header + block), nil
	}
	separator := lineBreak + lineBreak
	if strings.HasSuffix(text, "\n") {
		separator = lineBreak
	}
	return []byte(text + separator + block), nil
}

func managedBlockRange(text string) (int, int, bool, error) {
	beginCount := strings.Count(text, beginMarker)
	endCount := strings.Count(text, endMarker)
	if beginCount == 0 && endCount == 0 {
		return 0, 0, false, nil
	}
	if beginCount != 1 || endCount != 1 {
		return 0, 0, false, fmt.Errorf("managed block markers are malformed")
	}
	start := strings.Index(text, beginMarker)
	end := strings.Index(text, endMarker)
	if end < start {
		return 0, 0, false, fmt.Errorf("managed block markers are malformed")
	}
	end += len(endMarker)
	if suffix, found := trimLeadingLineBreak(text[end:]); found {
		end = len(text) - len(suffix)
	}
	return start, end, true, nil
}

func removeManagedBlock(before []byte) ([]byte, bool, error) {
	text := string(before)
	start, end, found, err := managedBlockRange(text)
	if err != nil || !found {
		return before, found, err
	}
	prefix := trimManagedSeparator(text[:start])
	suffix := text[end:]
	if prefix != "" && suffix != "" && !strings.HasSuffix(prefix, "\n") {
		prefix += documentLineBreak(before)
	}
	return []byte(prefix + suffix), true, nil
}

// serverEntry is the managed MCP server definition of this executable. The
// field order defines the order of the generated JSON keys.
type serverEntry struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func managedServerEntry(root string, profile aiprofile.Profile) (serverEntry, error) {
	executable, err := os.Executable()
	if err != nil {
		return serverEntry{}, fmt.Errorf("resolve executable: %w", err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return serverEntry{}, fmt.Errorf("make executable path absolute: %w", err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return serverEntry{}, fmt.Errorf("resolve workspace root: %w", err)
	}
	return serverEntry{Command: executable, Args: managedServerArgs(root, profile)}, nil
}

// mergeMCPConfig writes the managed server entry into the configuration text.
// Only that entry is rewritten: unrelated servers, key order, and the file's
// own formatting are left exactly as they were.
func mergeMCPConfig(
	before []byte,
	scopeRoot string,
	profile aiprofile.Profile,
) ([]byte, error) {
	return mergeNamedMCPConfig(before, scopeRoot, profile, serverName)
}

func mergeNamedMCPConfig(
	before []byte,
	scopeRoot string,
	profile aiprofile.Profile,
	name string,
) ([]byte, error) {
	entry, err := managedServerEntry(scopeRoot, profile)
	if err != nil {
		return nil, err
	}
	data := emptyJSONObject(before)
	root, err := decodeJSONObject(data, mcpConfig)
	if err != nil {
		return nil, err
	}
	members, err := jsonObjectMembers(data, root)
	if err != nil {
		return nil, fmt.Errorf("decode existing %s: %w", mcpConfig, err)
	}
	servers, found := jsonFindMember(members, "mcpServers")
	if !found || isJSONNull(data, servers.value) {
		merged, setErr := jsonSetMember(data, root, "mcpServers", map[string]any{name: entry})
		if setErr != nil {
			return nil, fmt.Errorf("update %s: %w", mcpConfig, setErr)
		}
		return merged, nil
	}
	if data[servers.value.start] != '{' {
		return nil, fmt.Errorf(
			"mcpServers in %s is not an object; init refuses to replace it, "+
				"fix or remove that entry and run init again",
			mcpConfig,
		)
	}
	merged, err := jsonSetMember(data, servers.value, name, entry)
	if err != nil {
		return nil, fmt.Errorf("update %s: %w", mcpConfig, err)
	}
	return merged, nil
}

func removeMCPConfig(before []byte) ([]byte, bool, error) {
	return removeNamedMCPConfig(before, serverName)
}

func removeNamedMCPConfig(before []byte, name string) ([]byte, bool, error) {
	if len(bytes.TrimSpace(before)) == 0 {
		return before, false, nil
	}
	root, err := decodeJSONObject(before, mcpConfig)
	if err != nil {
		return nil, false, err
	}
	members, err := jsonObjectMembers(before, root)
	if err != nil {
		return nil, false, fmt.Errorf("decode existing %s: %w", mcpConfig, err)
	}
	servers, found := jsonFindMember(members, "mcpServers")
	if !found || isJSONNull(before, servers.value) {
		return before, false, nil
	}
	if before[servers.value.start] != '{' {
		return nil, false, fmt.Errorf(
			"mcpServers in %s is not an object; init cannot identify its managed entry",
			mcpConfig,
		)
	}
	serverMembers, err := jsonObjectMembers(before, servers.value)
	if err != nil {
		return nil, false, fmt.Errorf("decode existing %s: %w", mcpConfig, err)
	}
	if _, found := jsonFindMember(serverMembers, name); !found {
		return before, false, nil
	}
	if len(members) == 1 && len(serverMembers) == 1 {
		return nil, true, nil
	}
	after, err := jsonRemoveMember(before, servers.value, name)
	if err != nil {
		return nil, false, fmt.Errorf("update %s: %w", mcpConfig, err)
	}
	return after, false, nil
}

// emptyJSONObject substitutes an empty object for a missing or blank file, so
// a created file and an edited one take the same code path.
func emptyJSONObject(before []byte) []byte {
	if len(bytes.TrimSpace(before)) == 0 {
		return []byte("{}" + documentLineBreak(before))
	}
	return before
}

// isJSONNull reports whether the span holds the null literal, which init treats
// as an unset value it may take over.
func isJSONNull(data []byte, span jsonSpan) bool {
	return string(data[span.start:span.end]) == "null"
}

// decodeJSONObject validates that data holds a JSON object and returns its span.
func decodeJSONObject(data []byte, name string) (jsonSpan, error) {
	decoded := map[string]any{}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return jsonSpan{}, fmt.Errorf("decode existing %s: %w", name, err)
	}
	span, err := jsonDocumentSpan(data)
	if err != nil {
		return jsonSpan{}, fmt.Errorf("decode existing %s: %w", name, err)
	}
	return span, nil
}

type permissionFile struct {
	owns func(string) bool
	path string
	keys []string
	// emptyLists are lists the client requires to exist: a merge creates each
	// one empty when it is absent or null and never edits it otherwise. An
	// empty one carries no permission, so cleanup does not count it as content.
	emptyLists []string
	// allowOnly are entries init owns in the allow list alone: in any other one
	// they are the operator's. The manifest does not record them.
	allowOnly     []string
	sweepAllLists bool
}

// ownsIn reports whether an entry of the permission list key is this server's.
func (file permissionFile) ownsIn(key, entry string) bool {
	return file.owns(entry) ||
		key == "allow" && slices.Contains(file.allowOnly, strings.TrimSpace(entry))
}

func claudePermissionFile() permissionFile {
	keys := claudePermissionListKeys()
	return permissionFile{
		path:          claudeSettings,
		keys:          keys[:],
		owns:          isManagedClaudeRule,
		allowOnly:     claudeLogRules(),
		sweepAllLists: true,
	}
}

// mergeClaudeSettings replaces this server's entries in all permission lists
// with the current allow and ask entries, preserving foreign text. In the
// disabled shell mode the refill carries no shell rule, so the sweep removes
// the ones an earlier enabled init wrote.
func mergeClaudeSettings(
	before []byte,
	shell policy.Shell,
	permission ShellPermission,
) ([]byte, error) {
	logRules, err := claudeLogRulesToAllow(before)
	if err != nil {
		return nil, err
	}
	refill, err := claudeRefillLists(shell, permission, logRules)
	if err != nil {
		return nil, err
	}
	return claudePermissionFile().merge(before, refill)
}

func (file permissionFile) merge(before []byte, refill []permissionList) ([]byte, error) {
	data := emptyJSONObject(before)
	root, err := decodeJSONObject(data, file.path)
	if err != nil {
		return nil, err
	}
	if validateErr := file.validate(data); validateErr != nil {
		return nil, validateErr
	}
	members, err := jsonObjectMembers(data, root)
	if err != nil {
		return nil, fmt.Errorf("decode existing %s: %w", file.path, err)
	}
	permissions, found := jsonFindMember(members, "permissions")
	if !found || isJSONNull(data, permissions.value) {
		lists := make(map[string]any, len(refill))
		for _, list := range refill {
			lists[list.key] = list.tools
		}
		for _, key := range file.emptyLists {
			lists[key] = []string{}
		}
		settings, setErr := jsonSetMember(data, root, "permissions", lists)
		if setErr != nil {
			return nil, fmt.Errorf("update %s: %w", file.path, setErr)
		}
		return settings, nil
	}
	// The owning lists lose the retired entries and gain the current ones in one
	// rewrite each. Emptying them first and refilling them afterwards would
	// destroy the layout in between and make a repeated init rewrite the file.
	owning := make([]string, 0, len(refill))
	for _, list := range refill {
		owning = append(owning, list.key)
		data, err = file.appendTools(data, list.key, list.tools)
		if err != nil {
			return nil, err
		}
	}
	data, err = file.dropManaged(data, owning)
	if err != nil {
		return nil, err
	}
	return file.createEmptyLists(data)
}

// createEmptyLists adds each required list that is absent or null as an empty
// list, leaving an existing one untouched.
func (file permissionFile) createEmptyLists(data []byte) ([]byte, error) {
	var err error
	for _, key := range file.emptyLists {
		permissions, spanErr := file.span(data)
		if spanErr != nil {
			return nil, spanErr
		}
		lists, membersErr := jsonObjectMembers(data, permissions)
		if membersErr != nil {
			return nil, fmt.Errorf("read %s: %w", file.path, membersErr)
		}
		if list, found := jsonFindMember(lists, key); found && !isJSONNull(data, list.value) {
			continue
		}
		data, err = jsonSetMember(data, permissions, key, []string{})
		if err != nil {
			return nil, fmt.Errorf("update %s: %w", file.path, err)
		}
	}
	return data, nil
}

func removeManagedClaudeSettings(before []byte) ([]byte, bool, error) {
	return claudePermissionFile().remove(before)
}

func (file permissionFile) remove(before []byte) ([]byte, bool, error) {
	if len(bytes.TrimSpace(before)) == 0 {
		return before, false, nil
	}
	root, err := decodeJSONObject(before, file.path)
	if err != nil {
		return nil, false, err
	}
	if validateErr := file.validate(before); validateErr != nil {
		return nil, false, validateErr
	}
	members, err := jsonObjectMembers(before, root)
	if err != nil {
		return nil, false, fmt.Errorf("decode existing %s: %w", file.path, err)
	}
	permissions, found := jsonFindMember(members, "permissions")
	if !found || isJSONNull(before, permissions.value) {
		return before, false, nil
	}
	if before[permissions.value.start] != '{' {
		return nil, false, fmt.Errorf(
			"permissions in %s is not an object; fix that entry and run init again",
			file.path,
		)
	}
	toolOnly, err := file.toolOnly(before, members, permissions.value)
	if err != nil {
		return nil, false, err
	}
	cleaned, err := file.dropManaged(before, nil)
	if err != nil {
		return nil, false, err
	}
	if bytes.Equal(before, cleaned) {
		return before, false, nil
	}
	if toolOnly {
		return nil, true, nil
	}
	return cleaned, false, nil
}

func (file permissionFile) toolOnly(
	data []byte,
	rootMembers []jsonMember,
	permissions jsonSpan,
) (bool, error) {
	if len(rootMembers) != 1 || rootMembers[0].key != "permissions" {
		return false, nil
	}
	members, err := jsonObjectMembers(data, permissions)
	if err != nil {
		return false, fmt.Errorf("decode existing %s: %w", file.path, err)
	}
	foundManaged := false
	keys := file.keys
	for _, member := range members {
		if data[member.value.start] != '[' {
			return false, nil
		}
		elements, elementsErr := jsonArrayElements(data, member.value)
		if elementsErr != nil {
			return false, fmt.Errorf("decode existing %s: %w", file.path, elementsErr)
		}
		if len(elements) == 0 && slices.Contains(file.emptyLists, member.key) {
			continue
		}
		if !slices.Contains(keys, member.key) {
			return false, nil
		}
		for _, element := range elements {
			var value any
			if decodeErr := json.Unmarshal(data[element.start:element.end], &value); decodeErr != nil {
				return false, fmt.Errorf("decode existing %s: %w", file.path, decodeErr)
			}
			entry, isString := value.(string)
			if !isString || !file.ownsIn(member.key, entry) {
				return false, nil
			}
			foundManaged = true
		}
	}
	return foundManaged, nil
}

// permissionList is one permission list populated by the current choice.
type permissionList struct {
	key   string
	tools []string
}

// claudePermissionListKeys is the single ordered list of permission keys used
// for validation, tool-only recognition, refill order, and sweep exclusions.
func claudePermissionListKeys() [2]string {
	return [2]string{"allow", "ask"}
}

// claudeLogRules let Claude Code read run logs with its own tools: receipts name
// their paths, and the state home lies outside every workspace. There is one for
// each place of the state home, because a shared settings file travels between
// platforms.
func claudeLogRules() []string {
	patterns := runstore.UserHomePatterns()
	rules := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		rules = append(rules, "Read("+pattern+"/**)")
	}
	return rules
}

// claudeLogRulesToAllow returns the log rules init adds to the allow list of the
// given settings file: none once the operator put one of them in deny or ask,
// whichever platform it is for.
func claudeLogRulesToAllow(settings []byte) ([]string, error) {
	data := emptyJSONObject(settings)
	if _, err := decodeJSONObject(data, claudeSettings); err != nil {
		return nil, err
	}
	var document struct {
		Permissions any `json:"permissions"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("decode existing %s: %w", claudeSettings, err)
	}
	rules := claudeLogRules()
	// A permissions value of another shape is refused by the merge itself.
	permissions, isObject := document.Permissions.(map[string]any)
	if !isObject {
		return rules, nil
	}
	for _, key := range []string{"deny", "ask"} {
		entries, isList := permissions[key].([]any)
		if isList && slices.ContainsFunc(entries, func(entry any) bool {
			text, isString := entry.(string)
			return isString && slices.Contains(rules, strings.TrimSpace(text))
		}) {
			return nil, nil
		}
	}
	return rules, nil
}

// claudeRefillLists reports only the permission lists populated by the current
// choice, with logRules after the tools of the allow list. An omitted list
// remains eligible for the sweep and is never created.
func claudeRefillLists(
	shell policy.Shell,
	permission ShellPermission,
	logRules []string,
) ([]permissionList, error) {
	managed, err := ClaudeManagedTools(shell, permission)
	if err != nil {
		return nil, err
	}
	toolsByKey := map[string][]string{
		"allow": append(managed.Allow, logRules...),
		"ask":   managed.Ask,
	}
	keys := claudePermissionListKeys()
	lists := make([]permissionList, 0, len(keys))
	for _, key := range keys {
		if tools := toolsByKey[key]; len(tools) > 0 {
			lists = append(lists, permissionList{key: key, tools: tools})
		}
	}
	return lists, nil
}

// validate rejects a settings file whose permission lists this
// server cannot edit, before any byte of it is changed.
func (file permissionFile) validate(data []byte) error {
	var settings struct {
		Permissions any `json:"permissions"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return fmt.Errorf("decode existing %s: %w", file.path, err)
	}
	if settings.Permissions == nil {
		return nil
	}
	permissions, isObject := settings.Permissions.(map[string]any)
	if !isObject {
		return fmt.Errorf(
			"permissions in %s is not an object; fix that entry and run init again",
			file.path,
		)
	}
	keys := slices.Concat(file.keys, file.emptyLists)
	for _, key := range keys {
		value, exists := permissions[key]
		if !exists || value == nil {
			continue
		}
		if _, isList := value.([]any); !isList {
			return fmt.Errorf(
				"permissions.%s in %s is not a list; fix that entry and run init again",
				key,
				file.path,
			)
		}
	}
	return nil
}

// span locates the permissions object of the settings file.
func (file permissionFile) span(data []byte) (jsonSpan, error) {
	root, err := jsonDocumentSpan(data)
	if err != nil {
		return jsonSpan{}, fmt.Errorf("read %s: %w", file.path, err)
	}
	members, err := jsonObjectMembers(data, root)
	if err != nil {
		return jsonSpan{}, fmt.Errorf("read %s: %w", file.path, err)
	}
	permissions, found := jsonFindMember(members, "permissions")
	if !found {
		return jsonSpan{}, fmt.Errorf("permissions in %s is missing", file.path)
	}
	return permissions.value, nil
}

// dropManaged removes this server's entries from eligible permission lists
// except the ones already rewritten, keeping the foreign
// entries of those lists untouched.
func (file permissionFile) dropManaged(data []byte, rewritten []string) ([]byte, error) {
	permissions, err := file.span(data)
	if err != nil {
		return nil, err
	}
	members, err := jsonObjectMembers(data, permissions)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file.path, err)
	}
	keys := make([]string, 0, len(members))
	for _, member := range members {
		if (file.sweepAllLists || slices.Contains(file.keys, member.key)) &&
			data[member.value.start] == '[' && !slices.Contains(rewritten, member.key) {
			keys = append(keys, member.key)
		}
	}
	// Every edit shifts the spans that follow it, so each list is located again.
	for _, key := range keys {
		data, err = file.editList(data, key, nil)
		if err != nil {
			return nil, err
		}
	}
	return data, nil
}

// appendTools appends the managed tools to a permission list, writing the
// list anew when the settings file has no list to append to. A null value is an
// unset list, the same way validate accepts it.
func (file permissionFile) appendTools(data []byte, key string, tools []string) ([]byte, error) {
	permissions, err := file.span(data)
	if err != nil {
		return nil, err
	}
	members, err := jsonObjectMembers(data, permissions)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file.path, err)
	}
	if member, found := jsonFindMember(members, key); !found || isJSONNull(data, member.value) {
		settings, setErr := jsonSetMember(data, permissions, key, tools)
		if setErr != nil {
			return nil, fmt.Errorf("update %s: %w", file.path, setErr)
		}
		return settings, nil
	}
	return file.editList(data, key, tools)
}

// editList rewrites one permission list in place.
func (file permissionFile) editList(data []byte, key string, add []string) ([]byte, error) {
	permissions, err := file.span(data)
	if err != nil {
		return nil, err
	}
	members, err := jsonObjectMembers(data, permissions)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file.path, err)
	}
	member, found := jsonFindMember(members, key)
	if !found {
		return nil, fmt.Errorf("permissions.%s in %s is missing", key, file.path)
	}
	if data[member.value.start] != '[' {
		return nil, fmt.Errorf(
			"permissions.%s in %s is not a list; fix that entry and run init again",
			key,
			file.path,
		)
	}
	owns := func(entry string) bool { return file.ownsIn(key, entry) }
	edited, err := jsonRewriteStringList(data, member.value, owns, add)
	if err != nil {
		return nil, fmt.Errorf("update permissions.%s in %s: %w", key, file.path, err)
	}
	return edited, nil
}

// isManagedClaudeRule reports whether the permission entry addresses this MCP
// server. Another server whose name only starts with the same text is kept.
func isManagedClaudeRule(entry string) bool {
	entry = strings.TrimSpace(entry)
	return entry == claudeServerRule || strings.HasPrefix(entry, claudeServerRule+"__")
}

func mergeCodexConfig(
	before []byte,
	root string,
	shell policy.Shell,
	shellPermission ShellPermission,
	profile aiprofile.Profile,
	pathEnv *string,
) ([]byte, error) {
	settings, err := codexApprovalLines(shell, shellPermission)
	if err != nil {
		return nil, err
	}
	if pathEnv != nil {
		value, encodeErr := tomlString(*pathEnv)
		if encodeErr != nil {
			return nil, fmt.Errorf(
				"encode Codex MCP PATH: %w; correct PATH, or unset it to leave env.PATH out, "+
					"and run init again",
				encodeErr,
			)
		}
		settings = append(settings, "env.PATH = "+value)
	}
	return mergeTOMLMCPConfig(before, root, profile, settings)
}

func mergeTOMLMCPConfig(
	before []byte,
	root string,
	profile aiprofile.Profile,
	settings []string,
) ([]byte, error) {
	if _, _, _, err := codexBlockRange(string(before)); err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable: %w", err)
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return nil, fmt.Errorf("make executable path absolute: %w", err)
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root: %w", err)
	}
	executableValue, err := tomlString(executable)
	if err != nil {
		return nil, fmt.Errorf("encode executable path: %w", err)
	}
	argsValue, err := tomlStringArray(managedServerArgs(root, profile))
	if err != nil {
		return nil, fmt.Errorf("encode server arguments: %w", err)
	}
	// The config keeps the line ending it is written with, the same way the
	// instruction files and the JSON configs do.
	lineBreak := documentLineBreak(before)
	blockLines := []string{
		codexBegin,
		codexTable,
		"command = " + executableValue,
		"args = " + argsValue,
		"startup_timeout_sec = 120",
	}
	blockLines = append(blockLines, settings...)
	blockLines = append(blockLines, codexEnd)
	block := strings.Join(blockLines, lineBreak)
	text := string(before)
	// An existing managed block is replaced where it stands, so the operator's
	// own ordering and spacing around it survive.
	if start := strings.Index(text, codexBegin); start >= 0 {
		end := strings.Index(text[start:], codexEnd)
		if end < 0 {
			return nil, fmt.Errorf("managed Codex MCP block markers are malformed")
		}
		end += start + len(codexEnd)
		if err := rejectUnmanagedCodexServer(text[:start] + text[end:]); err != nil {
			return nil, err
		}
		prefix := normalizeTrailingLineBreak(text[:start], lineBreak)
		suffix := text[end:]
		if rest, found := trimLeadingLineBreak(suffix); found {
			suffix = lineBreak + rest
		}
		return validateMergedCodexConfig(prefix + block + suffix)
	}
	if err := rejectUnmanagedCodexServer(text); err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		text = ""
	} else {
		text = strings.TrimRight(text, "\r\n") + lineBreak + lineBreak
	}
	return validateMergedCodexConfig(text + block + lineBreak)
}

func managedToolNames(rules []string) []string {
	tools := make([]string, 0, len(rules))
	for _, rule := range rules {
		tools = append(tools, strings.TrimPrefix(rule, ClaudeToolPrefix))
	}
	return tools
}

// codexApprovalLines derives the Codex approval modes from the managed Claude
// permissions, so the disabled shell mode carries no line for a shell tool.
func codexApprovalLines(
	shell policy.Shell,
	shellPermission ShellPermission,
) ([]string, error) {
	managedTools, err := ClaudeManagedTools(shell, shellPermission)
	if err != nil {
		return nil, err
	}
	approvalLines := []string{`default_tools_approval_mode = "prompt"`}
	for _, tool := range managedToolNames(managedTools.Allow) {
		approvalLines = append(
			approvalLines,
			`tools.`+tool+`.approval_mode = "approve"`,
		)
	}
	for _, tool := range managedToolNames(managedTools.Ask) {
		approvalLines = append(
			approvalLines,
			`tools.`+tool+`.approval_mode = "prompt"`,
		)
	}
	sort.Strings(approvalLines[1:])
	return approvalLines, nil
}

func validateMergedCodexConfig(text string) ([]byte, error) {
	containsServer, err := containsCodexServerTable(text)
	if err != nil {
		return nil, fmt.Errorf("validate merged Codex config: %w", err)
	}
	if !containsServer {
		return nil, fmt.Errorf(
			"validate merged Codex config: managed server table %s is missing",
			codexTable,
		)
	}
	return []byte(text), nil
}

func removeCodexConfig(before []byte) ([]byte, bool, error) {
	text := string(before)
	start, end, found, err := codexBlockRange(text)
	if err != nil {
		return before, false, err
	}
	if !found {
		if rejectErr := rejectUnmanagedCodexServer(text); rejectErr != nil {
			return nil, false, rejectErr
		}
		return before, false, nil
	}
	if rejectErr := rejectOperatorTextAfterCodexBlock(text); rejectErr != nil {
		return nil, false, rejectErr
	}
	if rejectErr := rejectUnmanagedCodexServer(text[:start] + text[end:]); rejectErr != nil {
		return nil, false, rejectErr
	}
	if start == 0 && end == len(text) {
		return nil, true, nil
	}
	prefix := trimManagedSeparator(text[:start])
	suffix := text[end:]
	if prefix != "" && suffix != "" && !strings.HasSuffix(prefix, "\n") {
		prefix += documentLineBreak(before)
	}
	return []byte(prefix + suffix), false, nil
}

func codexBlockRange(text string) (int, int, bool, error) {
	beginCount := strings.Count(text, codexBegin)
	endCount := strings.Count(text, codexEnd)
	if beginCount == 0 && endCount == 0 {
		return 0, 0, false, nil
	}
	if beginCount != 1 || endCount != 1 {
		return 0, 0, false, fmt.Errorf("managed Codex MCP block markers are malformed")
	}
	start := strings.Index(text, codexBegin)
	end := strings.Index(text, codexEnd)
	if end < start {
		return 0, 0, false, fmt.Errorf("managed Codex MCP block markers are malformed")
	}
	end += len(codexEnd)
	if suffix, found := trimLeadingLineBreak(text[end:]); found {
		end = len(text) - len(suffix)
	}
	return start, end, true, nil
}

// rejectOperatorTextAfterCodexBlock refuses a removal that would hand the
// operator's TOML after the managed block to another table. The block holds the
// server table's header, so every key after it belongs to that table until the
// next header; the rest of the end marker's line is comment text that removal
// would make live unless it is a comment itself. The error names the line,
// never its content, which may hold a secret.
func rejectOperatorTextAfterCodexBlock(text string) error {
	// TOML whitespace is space and tab; a CRLF line keeps its \r after the cut.
	const blank = " \t\r"
	markerEnd := strings.Index(text, codexEnd) + len(codexEnd)
	line := strings.Count(text[:markerEnd], "\n") + 1
	tail, rest, _ := strings.Cut(text[markerEnd:], "\n")
	if tail = strings.Trim(tail, blank); tail != "" && !strings.HasPrefix(tail, "#") {
		return fmt.Errorf(
			"line %d holds text after the managed MCP block end marker, which removing "+
				"the block would turn into TOML; delete that text, then run init again",
			line,
		)
	}
	for rest != "" {
		var current string
		current, rest, _ = strings.Cut(rest, "\n")
		line++
		current = strings.Trim(current, blank)
		if current == "" || strings.HasPrefix(current, "#") {
			continue
		}
		if strings.HasPrefix(current, "[") {
			return nil
		}
		return fmt.Errorf(
			"line %d after the managed MCP block belongs to its %s table, and removing "+
				"the block would move it to another table; delete that key with its whole "+
				"value or move it under a table header, then run init again",
			line,
			codexTable,
		)
	}
	return nil
}

// rejectUnmanagedCodexServer refuses to take over a manually configured server
// entry instead of silently replacing it.
func rejectUnmanagedCodexServer(text string) error {
	containsServer, err := containsCodexServerTable(text)
	if err != nil {
		return fmt.Errorf("decode Codex config: %w", err)
	}
	if containsServer {
		return fmt.Errorf(
			"unmanaged %s table already exists; remove it before running init",
			codexTable,
		)
	}
	return nil
}

func containsCodexServerTable(text string) (bool, error) {
	config := map[string]any{}
	metadata, err := toml.Decode(text, &config)
	if err != nil {
		return false, fmt.Errorf("decode TOML: %w", err)
	}
	return metadata.IsDefined("mcp_servers", "just-mcp-work"), nil
}

// tomlString encodes value as a TOML basic string. Every escape json.Marshal
// writes is also a TOML escape, and its HTML escaping of < and > keeps the
// managed block markers out of every encoded value. DEL, which JSON leaves raw
// and TOML forbids, is escaped here; invalid UTF-8, which json.Marshal would
// silently replace, is refused.
func tomlString(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", errors.New("not valid UTF-8")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("marshal TOML string: %w", err)
	}
	return strings.ReplaceAll(string(encoded), "\x7f", `\u007f`), nil
}

func tomlStringArray(values []string) (string, error) {
	encoded := make([]string, 0, len(values))
	for _, value := range values {
		item, err := tomlString(value)
		if err != nil {
			return "", err
		}
		encoded = append(encoded, item)
	}
	return "[" + strings.Join(encoded, ", ") + "]", nil
}

// AIFamilyClients names a family and the clients that use it.
func AIFamilyClients(family aiprofile.Family) (name string, clients string, found bool) {
	var descriptions []string
	switch family {
	case aiprofile.FamilyClaude:
		name = "Claude"
		descriptions = append(descriptions, "Claude Code")
	case aiprofile.FamilyCodex:
		name = "Codex"
		descriptions = append(descriptions, "Codex")
	case aiprofile.FamilyAntigravity:
		name = "Antigravity"
	case aiprofile.FamilyCursor:
		name = "Cursor"
	default:
		return "", "", false
	}
	for _, config := range nativeMCPConfigs() {
		if config.family == family {
			descriptions = append(descriptions, config.name)
		}
	}
	return name, strings.Join(descriptions, ", "), len(descriptions) > 0
}

func managedServerArgs(root string, profile aiprofile.Profile) []string {
	args := []string{"serve", "--root", root}
	if profile.Declared() {
		args = append(args, "--ai", string(profile.Family))
	}
	return args
}

func unique(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, exists := seen[value]; !exists {
			seen[value] = struct{}{}
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func simpleDiff(path string, before, after []byte, beforeExists bool) string {
	return simpleDiffWithRemoval(path, before, after, beforeExists, false)
}

func managedInstructionDiffContent(content []byte) []byte {
	fragment, found, err := managedBlockFragment(content, managedBlockRange)
	if err != nil || !found {
		return nil
	}
	return fragment
}

func simpleDiffWithRemoval(
	path string,
	before []byte,
	after []byte,
	beforeExists bool,
	remove bool,
) string {
	beforePath := path
	afterPath := path
	if !beforeExists {
		beforePath = "/dev/null"
	}
	if remove {
		afterPath = "/dev/null"
	}
	return "--- " +
		beforePath +
		"\n+++ " + afterPath +
		"\n-" + strings.ReplaceAll(string(before), "\n", "\n-") +
		"\n+" + strings.ReplaceAll(string(after), "\n", "\n+")
}
