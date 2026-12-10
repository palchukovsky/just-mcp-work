# Set up a workspace

`just-mcp-work init` prepares one workspace. Run it there once:

```console
just-mcp-work init
```

It writes the managed instruction block for the selected agents, the MCP
configuration their clients read, the runner policy, and the generated agent
guide. Every question below has a flag that answers it in a scripted run, and
a later run can [keep the recorded answers](#keeping-recorded-answers) instead;
`init --help` and `serve --help` list the agent targets and the server options.

The default client selection is `claude,codex,cursor,antigravity`.
Grok remains available when included explicitly in `--agents`.
Grok Build uses `grok`, Antigravity CLI uses `agy`, and Cursor Agent uses
`cursor-agent`, Cursor's compatibility alias. JMW does not use `agent` for Cursor
because another vendor can install an executable with that name.
The `agent:cursor` task uses `--trust --force` for headless coding: it enables
edits and commands without confirmation, subject to configured deny rules.
The fixed task surface does not sandbox the agent; use `write_scope` to enforce
JMW's outer write boundary on macOS.
`init` writes Grok's instructions to its supported `AGENT.md` filename and
Antigravity's instructions to `GEMINI.md`. Their native MCP configurations are
`.grok/config.toml` and `.agents/mcp_config.json`; the Antigravity entry's name
is `just-mcp-work` unless `--antigravity-server-name` chooses another, which
later runs keep, `--keep-recorded` included (see
[the agent guide](agent-guide.md)). Cursor uses
`.cursor/rules/just-mcp-work.mdc` with `alwaysApply: true`, and its native MCP
configuration is `.cursor/mcp.json`. Cursor CLI's workspace tool grants are
managed `allow` entries in `.cursor/cli.json`. These configurations are
managed only when their client is selected, follow `--write-mcp-config`, and
preserve unrelated settings. Deselected clients keep their managed files,
including manifest verification of their MCP entry.
An existing rule with JMW's original generated header is upgraded to always
apply. Custom front matter is preserved and must already contain a top-level
`alwaysApply: true`; otherwise `init` refuses before writing.

## Run a workspace in Docker

Build the image from the repository root with `docker build -t just-mcp-work .`.
Starting it with `docker run --rm -i just-mcp-work` serves an example workspace
with a `just:hello` recipe over stdio. The image includes Just and GNU Make.
Tasks run inside the container and use the tools installed there.

For your own workspace, bind its directory to `/workspace`. JMW needs write
access for setup and outputs. Run logs stay in the container, under
`/var/lib/jmw/.local/state/just-mcp-work`, and go away with it unless you mount
a volume there. In a new workspace on macOS or Linux, run the following from the
directory you want to share:

```sh
docker run --rm -it --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$PWD,dst=/workspace" just-mcp-work \
  init --dir /workspace --write-mcp-config=false
```

Choose the agents and runner modes for that workspace. The flag leaves MCP
launch configuration to your client. On a previously initialized workspace
it removes managed native MCP entries, so use a separate checkout to keep a
native setup. Then configure your client's stdio command to launch:

```sh
docker run --rm -i --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=$PWD,dst=/workspace" just-mcp-work \
  serve --root /workspace
```

In a client's argument array, supply the absolute host directory and numeric
user and group IDs directly. Append `--ai` and your client family if desired.

## How `init` asks

When both standard input and standard error are a terminal with cursor control,
`init` shows every question at once as one form: the arrow keys move and change
answers, the space bar toggles, and nothing is written until the `Apply` row is
confirmed; `q` or `Esc` closes the form without writing. Under the form, the
focused question explains what it decides and lists its answers, the chosen
one with what it does and what it risks; `?` explains every answer. Each answer
starts as the recorded or default one, so pressing Enter through the form
answers what an empty answer to each question would. After the form closes,
the chosen answers stay in the terminal as plain lines.

Anywhere else `init` asks the same questions one at a time as text, answered
by typing: when input is piped or redirected, in a terminal that reports
`TERM=dumb`, in the classic Windows console window, and in Git Bash's mintty.
In the last three it first names a terminal that shows the form - Windows
Terminal on Windows. On Windows the form runs in a terminal that hosts the
console through a pseudo console, such as Windows Terminal or the VS Code
terminal.

## Keeping recorded answers

A later `init` offers the answers an earlier one recorded, marked `current`.
Pass `--keep-recorded` to take every one of them without asking, in the form
and on the console alike: `init` then asks only what nothing recorded, such as
a runner registered since. A flag still answers its own question over the
recorded answer. A recorded answer `init` cannot use - a runner policy that
does not parse, a runner mode or AI families this release does not recognize -
is asked again rather than replaced by the default, and one another flag rules
out, such as the `machine` target with a Cursor or Copilot agent, stops `init`
before it writes. So does a policy file `init` cannot read at all.

The Claude Code permissions answer is never recorded: with `claude` among the
agents, a scripted run passes `--claude-permissions yes` or `no`. Without it,
`init` asks, and input that ends first answers `no`, which removes the JMW
entries from `.claude/settings.json`. Input that ends before any other
question is answered stops `init` and names the flag that answers it, with or
without `--keep-recorded`.

## Where the instruction block goes

`init` asks where to put its managed instruction block: `project` means the
directory named by `--dir`, `workspace` means the resolved workspace scope, and
`machine` means the agent's machine-wide file. Pass
`--instructions-target project|workspace|machine` to answer without a prompt.
`workspace` is the default and the previous behavior; a later run offers the
target recorded by the previous `init`.

The machine target supports Claude Code (`~/.claude/CLAUDE.md`), Codex
(`~/.codex/AGENTS.md`), Grok (`~/.grok/AGENTS.md`), Antigravity
(`~/.gemini/GEMINI.md`), and Windsurf
(`~/.codeium/windsurf/memories/global_rules.md`). The default `--agents
claude,codex,cursor,antigravity` is therefore not valid with `machine`:
select only supported agents, for example `--agents claude,codex,antigravity,grok`.
The CLI checks
this immediately after the target is selected, before asking its later
questions, and never silently drops an agent.

The home and each machine file's parent directory are resolved before planning.
The resolved parent must remain inside the resolved home; a dotfiles link that
stays there works, while an escaping link is refused with both its lexical and
resolved paths. The leaf itself must be a regular file, not a symlink. A
missing leaf is created with the managed block; an existing regular file has
only the block between its markers replaced and is refused when the markers
are absent or malformed. Machine files are outside the workspace: `serve`
neither verifies nor repairs them, and notices only a release that would write
a different block. In `--dry-run`, their diff contains only the managed block,
never personal text around it. `.mcp.json`,
`.codex/config.toml`, `.grok/config.toml`, `.agents/mcp_config.json`, `.cursor/mcp.json`,
`.cursor/cli.json`, `.claude/settings.json`, `.just-mcp-work/`, and the runner
policy remain at the workspace scope for every target.

## How much the instruction block says

By default each selected agent instruction file carries the full managed
contract. Pass `--instructions-pointer` to write only its opening sentence,
which points at the MCP server's instructions. Choosing the shorter block
asserts that every selected client actually delivers those instructions to the
model; `init` cannot detect whether a client does.

The choice is recorded in the managed manifest, so a later `init` without the
flag keeps it. Pass `--instructions-pointer=true` or
`--instructions-pointer=false` to change it; in a fresh workspace, omitting the
flag selects the full block. On downgrade, an older `init` ignores the unknown
field and rewrites the full block, while an older `serve` reports that the
generated configuration changed since it was written.

## What `init` manages

Each invocation is authoritative inside the workspace scope resolved from
`--dir`, for the surfaces it manages. Inside a linked Git worktree, `init`
first normalises `--dir` to the worktree root, so a policy in a worktree
subdirectory is not found by `init --dir <worktree>/sub`. The scope is the
nearest directory, from that start upward, that holds a regular
`.just-mcp-work.json`; `serve` finds its
policy the same way from its served root, and `.mcp.json` plays no part. Inside
a linked Git worktree the search runs up to the worktree root, then continues
from the main checkout upward, so a policy kept beside the main checkout serves
all of its worktrees. The first match wins, and a `.just-mcp-work.json` that is
a symlink or a directory stops the search with an error. When no policy is
found, `init` creates one at the main checkout of a linked worktree, and
otherwise at `--dir`. A linked worktree of a bare repository has no main
checkout, so `init` there needs `--new-scope`. Pass `--new-scope` to create a
policy at `--dir` (at the worktree root when `--dir` is inside a linked
worktree) instead of using the one the search found; `init` then names the
policy the new one shadows. `--new-scope` still searches past the new location
to name that policy, so a broken spot there - a `.just-mcp-work.json` that is a
symlink or a directory, or a main checkout whose Git configuration `init`
refuses - stops it with that error; repair that spot and run it again.
When the resolved scope is outside `--dir`, `init` and `init --dry-run`
report the workspace root and every file they write or would write outside
`--dir` on stderr.
A client registration without `--root`, such as one user-level entry
`just-mcp-work serve`, serves the directory the session starts in (the linked
worktree root inside a worktree) and finds the policy by the search above.
That lets one policy beside the main checkout serve all its worktrees. Such a
server also reaches everything below the directory that holds the policy, by
absolute path: a session in a worktree of one repository can list and run the
projects of the others. Entries written by `init` pin `serve --root <scope>`,
serve that scope and reach nothing beyond it.

It adds the canonical instruction block
for the selected agents - Claude Code, Codex, Cursor, Grok, Antigravity CLI,
Copilot, and Windsurf -
and never reads the contents of or changes the instruction file of an agent
that is not selected. Its recorded surface remains in the manifest so
`serve` continues verifying it and a later run that reselects the agent can
clean an old destination. `.claude/settings.json` is touched only when
`claude` is one of the selected agents, and then follows the permission answer.
Cursor CLI's `.cursor/cli.json` is read and edited only when `cursor` is
selected. It follows `--write-mcp-config`: true replaces JMW entries in
`permissions.allow`; false removes them. Other entries, keys and formatting
are preserved outside that
list. Cursor CLI requires a `deny` list, so a write creates it empty when it is
absent. If `deny` is present and non-null, `init` refuses it before any write
unless it is a list; otherwise `deny` is never edited or included in the managed
hash, including JMW deny entries: Cursor CLI gives those restrictions precedence
over `allow`. An empty `deny` does not keep the file on cleanup.
`.mcp.json` and `.codex/config.toml` follow `--write-mcp-config` rather than
`--agents`: they are rewritten when it is true and stripped of their JMW
entries when it is false, whether or not `codex` was selected. Two selected
agent targets that resolve to one document are accepted only when both edits
produce identical content; otherwise `init` refuses before writing and names
both surfaces and their shared path. A deselected aliased target remains
untouched. If moving a selected agent would remove a block from a path also
recorded for an unselected agent, `init` refuses and gives the `--agents` value
that makes the move safe.

When `PATH` is set, the managed Codex entry sets `env.PATH` to the value `init`
runs with, so Codex Desktop launches JMW with the tool paths available during
setup. Codex applies it over its own `PATH` for every client that reads the
entry - Desktop, the CLI and the IDE extension alike - so JMW keeps that
setup-time `PATH` until `init` runs again; rerun it after your tool paths
change. The value is machine-specific and is also recorded in
`.just-mcp-work/managed.json`, so keep that file and `.codex/config.toml`
local. While the entry carries `env.PATH`, an `env` table or an `env.PATH` key
of your own for the `just-mcp-work` server conflicts with it, and `init` refuses
to merge until you remove it.

It also writes `.just-mcp-work/guide.txt`, a generated reference for agents
working with JMW. Once `serve` verifies it, the short MCP instructions point to
its absolute path; without a verified guide, they contain the full reference.

A file left holding nothing but JMW state is removed, which can happen to
`.mcp.json`, `.codex/config.toml`, `.grok/config.toml`,
`.agents/mcp_config.json`, `.cursor/mcp.json`, `.cursor/cli.json`, and
`.claude/settings.json`. For the Codex, Grok,
Antigravity, Cursor, and Claude configs, a safe in-workspace file symlink is retained
with its target as an empty configuration instead of deleting the target.
Cleaning `.codex/config.toml` or `.grok/config.toml` refuses, naming the line,
when a key of your own follows the managed block, or when text other than a
comment follows its end marker on the same line. The block holds the
`just-mcp-work` server's table header, so removing it would move such a key
into the table before it, or to the top level when no table comes before, and
would turn that text into TOML. Delete such a key with its whole value or move
it under a table header, delete such text, and run `init` again.
Instruction files
are never removed: an agent dropped from `--agents` keeps the block an earlier
run wrote for it and goes on obeying it, so delete that block by hand once the
agent should stop. A selected agent is different when its target changes: its
previous project or workspace file loses the managed block but remains. A
previous machine file is reported and left alone because it can be shared by
other workspaces on that machine; the advisory is limited to agents this
workspace's manifest says it wrote.

Every target this invocation manages is planned before any of them is written,
so a failure on a later target cannot leave an earlier one already changed.
Existing foreign entries and text are edited in place without broad
reformatting: their content, ordering, formatting, and line endings are
preserved. When removing an appended managed block, `init` also removes its
separator from a newline-terminated foreign file; a legacy file that had no
final newline is kept as valid text with one final line break because the
previous state is no longer distinguishable. `init` stops when it cannot edit a
target safely or finds a hand-written Codex entry for this server; it tells you
what to fix instead of taking the entry over. It never searches for instruction
or agent configuration targets above the resolved workspace scope.

## Runner modes

Every runner must register a permission declaration before it can enter the
runtime catalog. `init` asks about every declared runner; Go, just, Make,
CMake, Docker, and the agent runner default to `safe`. Pass the
repeatable `init --runner-mode <name>=<mode>` option to answer selected runner
questions non-interactively. `init` writes the complete canonical selection to
`.just-mcp-work.json` in the workspace scope root. The
questions name each runner after its tool - Golang, just, GNU Make, CMake,
Docker, and AI agent for `go`, `just`, `make`, `cmake`, `docker`, and `agent` -
and say what it runs; `--runner-mode` and the policy file use the short names.

[SECURITY.md](../SECURITY.md) describes what each mode exposes and what it does
not restrict. To change the selection, run `init`, not `serve --runner-mode`.

## Skipped directories

Project discovery always skips `.git` and `.just-mcp-work`; everything else it
skips is the workspace's own choice. `init` asks which directories that is:

- `none` - nothing else.
- `recommended` - the recommended directories found in this workspace.
- `custom` - only the directories you list.
- `both` - the recommended ones and your list.

`init` recommends a directory by name when it usually holds build output,
fetched or vendored dependencies, or a CI checkout - `build`, `builds`,
`_build`, `out`, `dist`, `distr`, `target`, `obj`, `_deps`, `node_modules`,
`vendor`, `external`, `third_party`, `thirdparty`, `3rdparty`, `venv` - and
only when such a directory exists in the workspace. Hidden directories and
the inside of a match are not searched, and a directory you may not read is
skipped with a notice naming it. Without any, `recommended` and `both` are
not offered. The question names what was found and where.

Your list is typed as comma-separated entries. A plain name skips every
directory so named anywhere in the workspace. An entry with a slash or a glob
character, such as `tools/*/out`, is matched against the whole path from the
workspace root, one path segment per `*`, so `cmake-build-*` skips only
top-level directories; it keeps that meaning when `serve --root` names a
subdirectory of the workspace. In the form, Enter on the list row starts
typing it, pasted lines become entries, and Enter again keeps it; `Esc` drops
the edit.

`init` writes the answer to `.just-mcp-work.json` as the recommended names it
took and your list, and a later run offers both again. A recorded recommended
name stays while its directory is absent - build output comes and goes - and a
name found since joins the recommended answer, which the question says. The
offer is `none` in a workspace that has none recorded. Pass `--exclude-mode
none|recommended|custom|both` and, with `custom` or `both`,
`--exclude <entry>,...` to answer non-interactively; `none` and `custom` skip
the search for recommendations. A policy written before this question existed
skips nothing beyond `.git` and `.just-mcp-work` until `init` runs again.
`serve --exclude` adds entries for one server on top of the policy, matched
from the directory `serve` runs on and, for the rest of the workspace a server
without `--root` reaches, from the directory that holds the policy.

## AI families

`init` also asks which AI families the managed server should declare. The
question lists its choices with numbers, and the form names the clients
below each family. These are client integration groups, not model providers:
an editor's selected model does not change which configuration it reads.
The answer names as many as the
workspace needs, by number or by name, separated by commas or spaces.
`codex`, `claude`, `antigravity`, and `cursor` are offered in a workspace that has
none
recorded. Each family is declared in its clients' configurations: `codex` in
`.codex/config.toml`, `claude` in `.mcp.json` for Claude Code and
`.grok/config.toml` for a selected Grok client, `antigravity` in
`.agents/mcp_config.json` for a selected Antigravity CLI client, and `cursor` in
`.cursor/mcp.json` for a selected Cursor client. There is no
separate Grok family. A configuration whose family was not
selected declares none. GitHub Copilot and Windsurf have no family:
`init` writes only their instruction files, not an MCP configuration. Later
runs offer the families stored by the previous `init`; when the recorded ones
are not recognized, as after an upgrade
from a release that stored a single family, `init` says so and asks again.
Until that `init` rewrites the manifest, `serve` refuses to start on it. Pass
`--ai claude,antigravity`, for example, to answer the question without a prompt.
The selection is recorded in the managed manifest. Generated arguments always
include `serve --root <dir>` and add `--ai codex|claude|antigravity|cursor` when
that
configuration's family is declared. The profile is caller-declared presentation
and provenance; it does not change runner modes, task visibility, shell mode,
shell permission, or write access.

If changing the families would change a recorded Cursor, Grok, or Antigravity MCP
entry outside the current `--agents` selection, `init` refuses before writing
and names the client selection needed to update it. Rerun with that selection
to keep the native configuration and its manifest consistent.

## Shell mode

`init` asks "Should JMW offer shell tools to your AI agents?" Pass
`--shell enabled|disabled` to answer without a prompt. It records the mode as
`"shell": "enabled"` or `"shell": "disabled"` in `.just-mcp-work.json` beside
the runner selections. Enabled offers the three shell tools and, together with
the [shell permission](#shell-tool-permission) `allow`, lets a task run get its
own environment variables through `env`; disabled removes the tools from the
server's tool list and generated instructions, and refuses `env`. See
[SECURITY.md](../SECURITY.md#shell-escape-hatch) for the boundary.

A later `init` offers the recorded mode as `current`; `--keep-recorded` keeps
it. A policy written before this member has no current answer, so `init` asks
the shell question. With `--keep-recorded`, every other recorded answer,
including the shell permission, is still kept; only the shell question is
asked when all the other answers are recorded.

A mode change with a narrower `--agents` selection is refused if managed
instruction files whose blocks differ between the modes, recorded Claude
settings, or recorded Cursor CLI permissions remain outside that selection under
the other mode. Full instruction blocks differ; pointer blocks are the same in
both modes and do not trigger this refusal. Cursor CLI permissions recorded
with `allow` differ between the modes, because the disabled mode drops the
three shell tools from the allow list. Those recorded with `ask` are the same
list in both modes and do not trigger it. The refusal names the files and the
selection needed; rerun with that `--agents` value.

After `init`, restart the server: `serve` reads the mode only at startup.
Hand-editing the member so it disagrees with the generated surfaces makes
`serve` refuse and ask for `init` again.

## Shell tool permission

Only in enabled mode, `init` asks whether the shell tools may run without a
client confirmation. Disabled mode skips this question, records no shell
permission in `.just-mcp-work/managed.json`, and writes no shell rules to the
managed client permissions.

`ask` is the answer offered in a workspace that has none recorded; a later
`init` offers the recorded one instead. The answer goes to
`.claude/settings.json`, the managed block in `.codex/config.toml`, and
`permissions.allow` in `.cursor/cli.json` when they are managed. Cursor CLI
entries use `Mcp(just-mcp-work:<tool>)`. With `allow`, the three shell tools
are in Cursor CLI's allow list; with `ask`, they are absent, so Cursor CLI
prompts. Cursor CLI's `deny` list
is only created empty when absent, never otherwise touched.
Pass `--shell-permission allow|ask` to answer it up front in a scripted run.

The Claude Code allow list also gets two rules, whatever the answer, so that
Claude Code opens a log by the path `get_run` returns without asking:
`Read(~/.local/state/just-mcp-work/**)` for macOS and Linux and
`Read(~/AppData/Local/just-mcp-work/**)` for Windows. A Windows user who moved
the local application data directory adds a rule for the new place by hand. To
keep Claude Code out of the logs, or to have it ask, put either rule in
`permissions.deny` or `permissions.ask`: `init` then leaves it there and adds
neither to the allow list. `serve` does not check these two rules.

The answer is also recorded as `shell_permission` in
`.just-mcp-work/managed.json`, and `serve` reads it from there. The twelve task
tools are always allowed, so no client confirms the `env` of a task run; the
server therefore refuses `env` unless the recorded answer is `allow`. To accept
it, run `init --shell-permission allow` and restart the server. An `init` that
writes none of the three client files does not ask: it records the answer only
when `--shell-permission` gives one.

Changing this answer with a narrower `--agents` selection requires selecting
`claude` for recorded Claude settings and `cursor` for recorded Cursor CLI
permissions outside that selection. Machine instruction files do not block the
change because their bytes do not depend on the shell permission.

`--shell-permission` with disabled mode is refused before anything is written.
With `--shell disabled` or a disabled shell answer, typed or kept by
`--keep-recorded`, the error is
`--shell-permission cannot be used with the disabled shell mode: that mode has
no shell permission to set`.

## Beta-test mode

`init` asks whether the workspace takes part in the JMW beta test; pass
`--beta-test` or `--beta-test=false` to answer it in a scripted run. Taking
part records beta-test mode, so the selected agents and every client
connecting to the JMW server receive beta feedback guidance. With
`--instructions-pointer`, the instruction files carry the opening sentence of
that guidance as a pointer to the server's instructions rather than its full
text.

A later `init` offers the recorded answer, so accepting it keeps the workspace
in or out of the beta test, and answering the other way changes it. `init`
reads every recorded answer before its first question, so a manifest that
cannot be read - malformed, or of an unsupported schema - stops it there
unless `--ai` answers the AI families; with `--ai`, the beta question says the
recorded mode cannot be used and offers `no`, and a malformed manifest is
still refused when `init` plans its writes. Input that ends before the question
is answered stops `init` before it writes. The separate `init-beta-test`
command of earlier releases is gone; `init --beta-test` replaces it.

## After an update

With a valid workspace policy, an update does not require `init` on its own.
At startup, `serve` checks every surface recorded in the workspace against
what the installed binary would generate now, so a release that changes none
of them starts without any further step. When a release does change one,
`serve` refuses to start and names that file; the refusal, not the update,
is what asks for `init`. A workspace initialized before the managed manifest
existed has no record to check against, so run `init` there once to gain one.
A machine instruction file is not a recorded surface, so `serve` never reads
it; the manifest records the digest of the block instead, and a release that
would write a different block is refused the same way.

A policy without the `shell` member is refused separately at startup. Run
`just-mcp-work init --keep-recorded --shell enabled` to keep shell tools
available, or use `--shell disabled` instead to switch them off.

Add only the choices `--keep-recorded` does not keep, using the values the
workspace uses now:

- `--agents`: otherwise it selects `claude,codex,cursor,antigravity`.
- `--write-mcp-config`: otherwise it is true.
- `--claude-permissions` when `claude` is selected; see
  [Keeping recorded answers](#keeping-recorded-answers).
- `--dir` when it names the workspace; otherwise it uses the current directory.

Apart from the shell choice above, do not repeat flags that answer recorded
questions; see [Keeping recorded answers](#keeping-recorded-answers).

## When `serve` cannot start

Every refusal named above - no policy, an unreadable policy, a policy without
`shell`, changed managed surfaces, an invalid runner selection, a failure to set
up discovery, the run store or the server - leaves `serve` running in refusal
mode instead of exiting. It answers the MCP handshake with instructions that
carry the reason, the served root, the directories searched for
`.just-mcp-work.json`, the policy found, if any, and the command that fixes it.
The command is printed only when every path in it uses letters, digits, spaces
and `/ . _ - ~ : + @ , =` (plus `\` on Windows, not at the end); otherwise the
fix reads `none safe to print` and the path appears only in quotes above it.
Its only tool is `startup_status`, which returns the same facts and the version;
no task, shell or run tool is offered and nothing executes. After the fix,
restart the MCP session. `serve` also writes the refusal to
`startup-error.json` in the state directory of the served root, which `doctor`
prints, and leaves nothing in the root itself. A command-line usage error, such
as the retired `serve --runner-mode`, exits as before.

`just-mcp-work doctor [--dir <path>]` prints the same search trace for an
implicit start in `--dir` (the current directory by default; `JMW_ROOT` is
ignored), names the state directory that `serve` would use for it, and ends with
a verdict. Exit status 0 means `pre-start checks passed`; 1 means `refused`,
with the refusal above. It does not create the run store or construct the
server, and says so.
