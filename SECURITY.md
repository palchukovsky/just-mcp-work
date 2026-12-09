# Security

`just-mcp-work` (jmw) is an MCP facade over workspace task runners. This
document describes what it does and does not protect against, so you can
decide how much to trust it in a given setup.

## What jmw executes

jmw runs tasks addressed as `<runner>:<task>` (for example, `just:build`). Just,
Make, CMake, and Docker tasks come from project recipes, targets, presets,
Dockerfiles, and Compose manifests. Go tasks are synthesized by jmw from a
fixed command table when it finds a regular `go.mod`. Agent tasks launch a CLI
coding agent with the operator's own permissions in the checkout. jmw fixes the
command shape and argument surface apart from the caller-supplied prompt that
becomes the agent's instructions. A per-launch `write_scope` can constrain
filesystem writes as described below; without one, jmw does not constrain what
the launched agent then does.

## Runner authorization

Every runner must register a permission declaration before it can enter the
runtime catalog. `init` asks for a mode from each declaration and writes the
complete selection to `.just-mcp-work.json` in the workspace scope root.
Managed MCP and Codex server arguments are `serve --root <dir>`
and carry no runner selection. A repeatable `init --runner-mode <name>=<mode>`
option answers selected questions non-interactively. `serve --runner-mode` is
retired and tells the operator to run `init`.

For automation, pass `--runner-mode <name>=<mode>` for every runner whose
question is not answered interactively, or `--keep-recorded` to keep the mode
the policy records for each runner. If input ends with a runner question
unanswered, `init` fails and names that runner and flag instead of accepting a
mode; `--keep-recorded` accepts only a usable recorded mode, never the declared
default. When an existing policy is readable, an interactive prompt offers its
current mode and labels it `current`; otherwise it offers the declared default.
If the existing policy cannot be parsed or has an unsupported current mode,
`init` prints that fallback. If the registered runner set changed, it prints
that it keeps matching current modes, uses declared defaults for new runners,
and drops unregistered runners. A successful `init` invocation makes the
complete policy authoritative.

The policy is fail-closed. A policy that omits a registered runner is rejected
at startup and names the missing runners; a truncated or hand-edited policy
cannot inherit a default. `serve` uses the nearest regular
`.just-mcp-work.json`, searching upward from its served root and, in a linked
Git worktree, then upward from the main checkout. The first policy found
applies, and a malformed or unreadable one is a refusal; the search never
continues past it. A policy without its required `shell` member is refused the
same way. Deleting a nested policy lets the search reach the next enclosing
policy, which then applies. With no policy found, `serve` enters refusal mode:
its only tool, `startup_status`, reports the reason and the fix, and no task or
shell tool exists. A policy nested in a repository therefore overrides an
enclosing workspace policy for sessions served inside that repository.

`serve --root <dir>` limits discovery, task runs and shell working directories
to `<dir>`. Without `--root` they reach the start directory (the worktree root
inside a linked worktree) and everything below the directory that holds the
policy, all of it under that one policy: a policy nested deeper does not apply
to a project reached this way from outside. The limit is on where a run starts,
not on what its process may touch.

When a runner binary is missing, the runner omits the tasks that need it and
reports a warning naming the binary; a missing agent CLI is named only to a
request that asks for its task. Attempts to run those tasks are refused before
any process starts, including if the binary disappears after listing.

The reviewed declarations provide these modes:

### Go

| Mode | Surface | Caller arguments |
| --- | --- | --- |
| `safe` (default) | Four fixed commands | Packages for `go:test` only |
| `all` | Safe plus three commands | The same, and any argv for `go:any` |
| `disabled` | No Go commands | Not applicable |

Safe exposes fixed `go build ./...`, `go test ./...`, `go vet ./...`, and
`go mod download`. `go:test` also takes package paths in place of `./...`. Each
must start with `./`, stay below the module root, and may end in `/...`; flags,
absolute paths, `.` and `..` segments, and import paths are refused. All adds
fixed `go fmt ./...`, fixed `go mod tidy`, and `go:any`, which forwards any
non-empty Go argv exactly. Disabled does not construct the Go runner, so it
discovers and runs nothing.

Safe mode reduces the exposed command surface; it does not create an isolation
boundary. Tests execute code from the checkout, Go may invoke toolchains and
helper programs, and module download may access the network and write the
module cache. All mode also permits arbitrary Go argv. Go exec and tool hooks
can launch external programs without using a shell.

### Agent

The agent declaration has `safe` (default) and `disabled` modes; there is no
`all` mode.

| Mode | Surface | Caller arguments |
| --- | --- | --- |
| `safe` (default) | Fixed tasks | Model and effort restricted |
| `disabled` | No agent tasks | Not applicable |

Safe exposes only the fixed `agent:codex`, `agent:claude`, `agent:grok`,
`agent:antigravity` and `agent:cursor` tasks. The caller supplies the non-blank
`prompt`, arbitrary text that becomes the launched agent's instructions. Codex,
Claude and Cursor place it after literal `--`; Grok and Antigravity bind it to
`--single=<prompt>` and `--print=<prompt>`. `agent:cursor` rejects prompts with
exactly one whitespace-delimited word, including flag-shaped text: cursor-agent
may interpret it as one of its own subcommands even after `--`. Supply more than
one word; accepted prompts remain unchanged in one argv element after `--`.
Other agents accept single-word and flag-shaped prompts. On every agent task,
a non-empty `model` must start with an ASCII letter or digit and contain only
ASCII letters, digits, `.`, `_`, `-`, `@`, `[` or `]`. Empty optional values
omit their flags. Models containing `/` or `:` (provider prefixes, Bedrock ARNs,
`:0` revisions) must be set in the agent's own configuration. Models supplied
through that configuration or environment and model existence are not checked.
Invalid models return `spawn_error` before any process starts, through both
`run_task` and `start_task`, with or without `write_scope`. `effort` has a fixed
vocabulary and rejects surrounding whitespace and leading `-`; `agent:cursor`
takes no `effort`. The binary and flag skeleton are fixed, but
this is not an isolation boundary: the launched agent inherits the operator's
permissions in the checkout. `agent:cursor` always runs `cursor-agent` with
`--trust` and `--force`, so Cursor trusts the checkout without prompting and
runs every edit and command without asking for confirmation, except what
Cursor's own deny rules block. A per-launch `write_scope` can add the write
boundary described in [Write scope](#write-scope), independently of the runner
mode; that section also lists the flags a scoped launch adds to turn an agent's
own sandbox off. Disabled does not construct the agent runner, so it discovers
and runs nothing.

The allowlist excludes `cc://` and `cc+unix://`. Source from one Claude CLI
version suggests that a value with either prefix before `--` can enable
subcommand dispatch in `claude -p`; this was derived from source, not observed
in a dispatch. For Codex, Antigravity, Cursor and Grok the allowlist is input
policy, not a claim of an established exploit. It still admits words such as
`update` and `resume`: prompt safety also depends on argv boundaries and the
CLI's parsing behavior, not just the model check.

Agents use their own permission settings, subject to CLI behavior. In
`claude -p`, a project `.claude/settings.json` with a schema validation error
is silently ignored as a whole, deny rules included; other settings sources
still apply. Nothing reports this on stderr or in the output stream. JMW
passes no settings or permission flags (`--settings`, `--setting-sources`,
`--permission-mode`); Cursor's fixed `--force` behavior is described above.

### Just

| Mode | Surface | Caller arguments |
| --- | --- | --- |
| `safe` (default) | Public no-argument recipes | Rejected |
| `all` | Every recipe | Positional recipe values |
| `disabled` | No just recipes | Not applicable |

Safe lists and runs only public recipes: neither `[private]` nor `_`-named,
without `[confirm]` or `+` parameters, and with every other parameter defaulted
or `*` variadic. It rejects every caller argument.

All adds private recipes, `[confirm]` recipes, and recipes with required
parameters. Caller arguments are passed as positional values after the
recipe's namepath under `just --one`, so an argument can never run a second
recipe. just refuses `[confirm]` recipes because just-mcp-work never confirms
them.

Every run re-reads just's JSON dump and refuses a task whose metadata no longer
matches its recipe. A recipe with an unknown parameter kind is not exposed;
discovery reports a warning.

just's JSON dump does not record `[private]` on a `mod` statement. Recipes in
a private module dump as public and are classified by their own attributes and
parameters, so they can appear in safe mode.

just 1.39.0 or newer is required: the runner launches recipes with `--one` and
relies on the dump marking `[private]` recipes as private and reporting each
justfile's source path. Discovery, performed for every listing and every run,
refuses a dump without a source path, which only a just older than 1.39.0
produces. The refusal names the minimum version, so an unsupported just lists
and runs no recipe.

Runner modes are not a sandbox. A recipe runs the justfile's shell code, its
dependencies (including private recipes), and the justfile's backtick
assignments as your user. In all mode, caller values reach recipe bodies,
where `{{param}}` interpolation can turn a value into shell code.

Disabled does not construct the just runner, so it discovers and runs nothing.

### Docker

| Mode | Surface | Caller arguments |
| --- | --- | --- |
| `safe` (default) | Fixed build and Compose tasks | Rejected |
| `all` | Same tasks | Docker build or Compose options |
| `disabled` | No Docker tasks | Not applicable |

Safe exposes `docker:build`, `docker:compose:up`, `docker:compose:down`, and
one `docker:compose:up:<service>` task per discovered service when the
project's Dockerfile or Compose files provide them. Their argv after the
`docker` binary is fixed, with `<args>` empty:

```text
build --file <Dockerfile> --tag jmw/<name>-<hash>:latest <args> .
compose --file <f>... up --detach <args>
compose --file <f>... up --detach <args> <service>
compose --file <f>... --profile <p>... down <args>
```

Each `<f>` is a discovered Compose file; `down` names every discovered profile
so it also reaches services behind a profile. Safe rejects every caller
argument before a process starts.

All exposes the same tasks and forwards caller arguments at `<args>` as
`docker build` or `docker compose` options. Caller options can choose another
Dockerfile, build context, or builder, write build output to host paths,
pass host secrets and the SSH agent, allow the host network or insecure
builds, overwrite or push image tags, start extra services with a bare word,
rebuild, recreate or scale services, remove orphan containers, and delete
volumes and images with `compose down`.

Docker has no analogue of `just --one`. Safe fixes the argv; in all mode,
caller arguments stay within the one subcommand, with the extra-service
exception for bare words after `compose up`. Docker rejects its global flags
`-H`, `--context`, and `--config` after `build`; Compose rejects its global
flags `--file`, `-p`, `--project-directory`, and `--env-file` after `up` and
`down` as unknown flags. Caller arguments therefore cannot switch the Docker
connection flags or the Compose files. `docker build --builder` can pick any
configured buildx builder, which can run the build on another Docker context's
daemon or a remote BuildKit endpoint. `docker build` takes exactly one
positional build context, so an extra positional word is rejected; but a
trailing option that takes a value consumes the template's `.`, and a caller
word before it becomes the build context. The same trailing option on a
`docker:compose:up:<service>` task consumes the service name, so that service
need not start. Checked against Docker 29.2.1, Compose v5.1.0, and buildx
v0.31.1.

Before starting a process, the runner requires the task to equal exactly
the task discovery would build for its mode and service, and the build
task's image to match this project's image. Forged tasks and another
project's image are refused; the server also refuses an unknown task ID,
including one for a service no Compose file declares, before a process
starts.

A missing `docker` binary leaves no Docker tasks listed, reports a warning
naming `docker`, and causes launch to be refused before any process starts.
A missing Compose plugin also reports a tool-unavailable
warning, keeps `docker:build` listed when a Dockerfile exists, and lists no
Compose tasks.

Runner modes are not a sandbox. Docker daemon access is root-equivalent on
most hosts. In either enabled mode, the project's Dockerfile and Compose
files decide what runs: privileged containers, host bind mounts, host
network, `include:` manifests and service `env_file:` files outside the
project, builds, and pulls. Compose also takes `COMPOSE_*` settings from
jmw's environment and the project's `.env` file, which can change the
Compose project name, enable profiles, and make `compose up` remove orphan
containers; `COMPOSE_REMOVE_ORPHANS` in jmw's environment also makes
`compose down` remove one-off `compose run` and orphan containers.
`compose down` stops and removes the containers of the services the Compose
files declare, including ones started by hand, with their writable layers,
and the networks the project declares unless a remaining container still
uses them; without that setting it keeps one-off `compose run` and orphan
containers, and it keeps volumes, images, and external networks.

Disabled does not construct the Docker runner, so it discovers and runs
nothing.

### CMake

| Mode | Surface | Caller arguments |
| --- | --- | --- |
| `safe` (default) | Presets; ordinary Ninja build-tree targets | Rejected |
| `all` | Adds install and clean targets | Passed unchanged |
| `disabled` | No CMake presets or targets | Not applicable |

Safe lists and runs configure, build, test, package and workflow presets, and
the targets of configured Ninja and Ninja Multi-Config build trees except
install and clean targets. It rejects every caller argument.

All adds the `install`, `install/local`, `install/strip`, `install/parallel`
and `clean` targets, with `install` and `clean` also under a Ninja Multi-Config
`:<config>` suffix. Caller arguments are passed unchanged to `cmake`, `ctest`
and `cpack`.

Target discovery reads an existing `CMakeCache.txt` and `build.ninja`; listing
does not configure or regenerate the build tree. Treat generated build trees as
executable metadata: a selected target is passed to `cmake --build` with the
same privileges as every other task.

A preset runs as the single argument `--preset=<name>` to `cmake`,
`cmake --build`, `ctest`, `cpack` or `cmake --workflow`, so a preset name that
looks like an option stays a preset name. A target runs as
`cmake --build <build-dir> --target <target>`.

Every run re-discovers the selected task - the preset listing of its kind, or
the configured tree and its targets - and refuses a task whose ID or metadata
no longer matches what discovery reports. `cmake` is required for discovery.
When `cmake` is missing, no CMake tasks are listed. The runner looks up `ctest`
and `cpack` on `PATH` and omits presets for either missing tool. The warning
names the missing binary, and launch is refused before any process starts.

Runner modes are not a sandbox. In safe mode a preset or target runs the
project's CMake code, custom commands, tests and packaging scripts as your
user, and a preset brings its own binary directory, cache variables,
environment and targets, which can include install or a clean first build. In
all mode, caller arguments can also redefine cache entries (`-D`, including the
compiler), point CMake at other source or build trees, run CMake or CTest
scripts, select more targets or a clean first build, forward any option to the
native build tool after `--`, write logs, reports and packages anywhere, and
submit test results over the network. Install targets write to the install
prefix, by default outside the workspace; clean targets delete build outputs
and every `ADDITIONAL_CLEAN_FILES` path.

Disabled does not construct the CMake runner, so it discovers and runs nothing.

### Make

| Mode | Surface | Caller arguments |
| --- | --- | --- |
| `safe` (default) | Listed literal targets | Rejected |
| `all` | Same targets | Additional goals or variable assignments |
| `disabled` | No Make targets | Not applicable |

Safe lists the literal targets from [the safe Make subset](#the-safe-make-subset)
and runs one as `make -f <Makefile> -- <target>`. `--` ends make's options,
so a target name is never read as an option. Every caller argument is refused
before start: make reads each extra argument as another goal or a variable
assignment.

All lists the same targets and runs
`make -f <Makefile> -- <target> <arguments...>`. Caller arguments can run any
target, including ones discovery does not list, and override any variable the
Makefile does not set with `override`. Assignments such as `SHELL=`,
`MAKEFLAGS=` or `MAKEFILES=` can run arbitrary commands or read another makefile.

Every run re-reads the Makefile without evaluating it and refuses a task whose
target is no longer listed or whose metadata no longer matches discovery.
Forged task IDs and `target` metadata are refused before a process starts.

A missing `make` executable keeps Make targets out of the task list and
produces a warning naming `make`. Running one is refused before any process
starts.

Discovery skips the names listed in [the safe Make subset](#the-safe-make-subset).
Checked against GNU Make 3.81 probes and the GNU Make 4.4.1 source.

Runner modes are not a sandbox. A target runs its recipe, its prerequisites'
recipes, the Makefile's parse-time code (such as `$(shell ...)` calls, `!=`
shell assignments in GNU Make 4.0 and later, and `$(guile ...)` calls on a
make built with Guile) and any rule that remakes the Makefile as your user.
make reads jmw's environment: environment variables become make
variables, and `MAKEFLAGS`, `GNUMAKEFLAGS` (GNU Make 4.0+) and `MAKEFILES`
change how make runs, so the server environment can change what a target
executes. This is operator configuration; jmw does not filter it. make reads
the Makefile again when it starts, so it runs the file on disk at that moment.

Disabled does not construct the make runner, so it discovers and runs nothing.

### Shell escape hatch

The `define_shell_block`, `run_shell_command`, and `start_shell_command` tools
form the shell escape hatch when `.just-mcp-work.json` sets `"shell": "enabled"`.
`init` chooses this mode independently of the runner selections. The member
accepts only `"enabled"` or `"disabled"`; an empty string, `null`, a non-string,
or any other value is refused at load.

With `"shell": "disabled"`, the server does not register these three tools. A
call to any of them receives a JSON-RPC invalid-params error:
`<tool> is unavailable: the workspace policy sets "shell": "disabled"`.
The server instructions, generated guide, and managed instruction blocks do
not describe the shell tools. Claude Code settings, Codex managed approvals,
and Cursor CLI's managed allow list carry no shell rules.

`env` on `run_task` and `start_task` sets environment variables for one run. A
variable such as `PATH` or `BASH_ENV` makes a task run code its build file does
not name, so `env` is as powerful as a shell command, while a client that asks
before shell commands but not before `run_task` does not ask about it. So the
server accepts `env` only where a shell command needs no confirmation either:
the policy sets `"shell": "enabled"` and `init` recorded the
[shell permission](docs/setup.md#shell-tool-permission) `allow`. Under `ask`,
without a recorded answer, or with `"shell": "disabled"`, a call that passes
`env` is refused before a run exists. `get_run` lists the names of the
variables, so what a call changed stays visible; the values are recorded
nowhere.

The mode is fixed when `serve` starts; see [Shell mode](docs/setup.md#shell-mode).
For a policy without the member, rerun `init` with
`--keep-recorded --shell enabled|disabled`; see
[After an update](docs/setup.md#after-an-update) for the other flags to pass.

When enabled, `define_shell_block` shares the execution tools' permission
group, and a block stores either shell text in `command` or an exact `argv`,
which executes the named program directly, without a shell. Both kinds fix the
working directory at definition.

What the operator sees differs between the two calls. At definition they see the
whole stored block: the shell text, or the argv the block fixes. At run time a
shell-text block presents only its `block_id`, not the text it stands for. An
argv block run without `arguments`, or with an empty list, executes the block's
argv unchanged and, like a shell-text block, presents only its `block_id`. An
argv block run with a non-empty `arguments` carries the full argv there, which
the server requires to start with the argv the block fixed, so such a run names
the program it is about to execute. In both cases the block's own elements
cannot be replaced by the run that uses it.

Enabled tools are for ad-hoc commands outside the discovered or withheld task
surfaces. A task may be absent because its runner
mode withheld it; agents must not recreate or run that task through any of these
tools or another shell path. Runner selections do not implement a general shell
authorization policy, so grant access to the shell tools only when arbitrary
shell execution is acceptable.

The switch removes only these three JMW tools, including their argv blocks, and
`env` on the two task tools. It does not restrict the client's native shell,
child agents launched through the agent runner, or the process's OS permissions.
JMW is not a sandbox: the switch adds no command policy language, binary
allow-list, or argument parsing. Discovered tasks keep the same execution model.

## The safe Make subset

Make target discovery reads the project `GNUmakefile`, `Makefile`, or
`makefile` as text. It never asks Make to evaluate it, so nothing in the build
file runs in order to find out what could be run. That is a deliberate
boundary, not a missing feature: evaluating a Makefile to enumerate its targets
would execute build-file logic during discovery, which is a different trust
model from executing it only when a task is invoked.

The subset lists literal explicit targets, including the ones a literal
`.PHONY` rule names. Consequently:

- Pattern rules, empty names, plain `-` (the default goal would run), names
  containing `=` (a variable assignment), names starting with `~` (tilde
  expansion) or `.` (special targets; make strips a leading `./`), and the
  Makefile itself are never listed.
- A construct that cannot be read literally - `include`, conditionals,
  `define`, `$(eval)`, a custom `.RECIPEPREFIX`, or a target assembled from
  variables, functions, or wildcards - is reported as a Make discovery error
  for that project rather than as a silently shortened target list. The other
  runners of the same project keep working.

The listed set is therefore not a promise of completeness, and a Make project
whose build file leaves the subset lists nothing at all. There is no evaluated
discovery mode. If one is ever added it must be opt-in and labelled as the
different trust model it is.

A target discovery cannot see is not a target an authorization decision
withheld: no runner mode is involved, and the rule against recreating a
withheld task through a shell does not apply to it. Run it the way you run any
other command that has no task - through the shell tools or your own terminal -
and trust it exactly as much as you trust the rest of that Makefile.

## Write scope

`run_task`, `start_task`, `run_shell_command`, and `start_shell_command` accept
an optional `write_scope`: paths relative to the root of the Git checkout that
holds the run's directory, a linked worktree included, or to the server root
when no checkout holds it. That checkout may be rooted above the server root,
`--root` included: a scope can then name its other directories, and still only
narrows what the run may write without one. The scope belongs to that launch. It
may accompany a `block_id`; `define_shell_block` does not store one. Omitting it
or sending `null` preserves the unrestricted behavior and adds no field to the
run's record.

JMW rejects an empty list, an absolute or blank entry, an entry that escapes
that checkout through `..`, one whose existing prefix resolves through a symlink
outside it, or a declared path whose final component is itself a symbolic link.
A symbolic-link path must be replaced by its target in the declaration. These are
MCP errors before a run is recorded or started. JMW adds the process temporary
directory (`TMPDIR` when set, otherwise `/tmp`) to accepted scopes. For
`agent:codex` it also adds `CODEX_HOME`, or `~/.codex` when unset; for
`agent:claude` it adds `CLAUDE_CONFIG_DIR`, or `~/.claude` when unset; for
`agent:grok` it adds `GROK_HOME`, or `~/.grok` when unset; for
`agent:antigravity` it adds `~/.gemini`; for `agent:cursor` it adds
`CURSOR_CONFIG_DIR`, or `~/.cursor` when unset (on Linux and the BSDs,
`$XDG_CONFIG_HOME/cursor` when `XDG_CONFIG_HOME` is set). A temporary or agent
state path whose final component is a symbolic link is refused as
`spawn_error`. The scope is also refused if either added path contains or
equals a declared path. The effective list has symlinks resolved and contained
paths folded. It is persisted in `meta.json`, returned as `write_scope` by
`get_run`, and is exactly what the OS enforces.

These added paths come from the server's environment. When the `env` of the call
sets one of the variables above, or the `HOME` a default starts from, to a place
outside the effective paths, the run is refused as `spawn_error` with the name
of the variable: the scope is not widened to follow it. A value inside a
declared path works, `{"TMPDIR": "/path/to/checkout/build/tmp"}` with `build`
declared for example. Other variables are not checked; the kernel rejects what a
tool then writes outside the scope.

On macOS, JMW starts the run under `/usr/bin/sandbox-exec` with a profile that
denies every file write outside the effective paths, with two exceptions:

- Writes to `/dev/null`, `/dev/zero`, `/dev/stdout`, `/dev/stderr`, and numbered
  inherited descriptors under `/dev/fd/<number>`.
- Creating, writing and removing `/var/tmp/sh-thd-<number>`, where the system
  `bash` and `sh` keep every here-document whatever `TMPDIR` says. No other name
  in `/var/tmp` is writable. A scoped run can therefore also touch the
  here-document of another shell of the same user while that file exists.

The kernel rejects an out-of-scope write when it is attempted with
`Operation not permitted`, and the file is never created. Every descendant
process inherits the restriction, including a background child that detaches and
outlives its parent. Writes through an in-scope symlink to an outside target and
renames from inside to outside are also rejected.

A refused write does not change the run's status, which mirrors the exit code of
the command. When a scoped command exits zero and its stdout or stderr holds the
kernel's text, the receipt's `message` quotes the first such line. The text is
the only trace a refusal leaves, so the message has limits both ways:

- A program that swallows the error, words it differently, or sends it to a file
  or to a filter that drops the line loses the write without a message.
- A command that only prints the text, a search through logs for example, gets
  the message although nothing was refused. That is why the status stays `ok`.

On every other OS, or when `/usr/bin/sandbox-exec` is missing, a scoped run is
refused with `spawn_error` and never starts. There is no degraded mode.

macOS does not allow a sandboxed process to apply a second sandbox. Codex, Grok
and Cursor can sandbox the commands they run, so a launch with a
`write_scope` adds a flag that turns the agent's own sandbox off, leaving JMW's
profile as the only sandbox around it: `agent:codex` receives
`--sandbox danger-full-access`, `agent:grok` receives `--sandbox off`, and
`agent:cursor` receives `--sandbox disabled`. JMW adds these flags only together
with a successfully established JMW boundary, never for an unscoped launch; an
unscoped Cursor launch keeps Cursor's configured sandbox setting. Codex's other
default restrictions, including its network restriction, do not apply to the
scoped run. The `agent:claude` and `agent:antigravity` commands are unchanged.
An agent configured to apply its own macOS sandbox, such as Claude Code with its
sandbox enabled, cannot run under a JMW write scope.

The boundary deliberately does not cover these cases:

- Reads, network access, and process execution remain unrestricted. This is a
  write boundary, not isolation.
- Only the run's process tree is constrained. The calling client, its MCP
  servers, daemons such as Docker, and already-running services are outside the
  boundary. Handing work to one of them can cause writes outside the scope.
- Tool caches outside the effective list are not writable. This includes a Go
  build or module cache. A direct write to `/tmp` is writable when `TMPDIR` is
  unset, but not when `TMPDIR` names a different directory. Build, test, and
  lint gates normally run without `write_scope`.
- A hard link created before the run by a process outside the boundary can give
  an in-scope name to an outside file. The run can then change that file's
  content through the in-scope name. The scoped run cannot create such a link
  itself because linking to the outside file is refused.
- A scoped run starts through SIP-protected `/usr/bin/sandbox-exec`, so macOS
  removes `DYLD_*` variables before the task starts. Shell-tool runs through a
  SIP-protected system shell such as `/bin/sh` or `/bin/zsh` already lose them.
  A directly launched task program loses them only when the run is scoped.
- Git writes repository metadata. In a linked worktree, the main repository's
  common Git directory is outside the root of the run's checkout and therefore
  cannot be declared. Git operations that write the index or history then fail
  under a scope.
- The scope is opt-in and per call. It restrains only a caller that requests it,
  such as an orchestrator bounding the executor it launches. A caller can omit
  it, so it is not an authorization policy.

This write boundary is not a substitute for the isolation described in
[If you need real isolation](#if-you-need-real-isolation).

## What jmw does NOT do

No runner mode provides isolation. Without `write_scope`, a task or shell
command runs as a child process with the same privileges, filesystem access,
and environment as the jmw process itself. It can read and write anywhere that
process can, open network connections, and spawn further processes - whatever
the task definition, synthesized command, or command text tells it to.

A task file (justfile, Makefile, Dockerfile, Compose manifest, ...) is code.
Pointing jmw at a project is the same act as running that project's build
scripts by hand - because it is the same thing. Do not point jmw at task files
you do not trust.

Docker tasks reach the furthest. A build executes the instructions of the
project `Dockerfile`, and a Compose service runs with the bind mounts,
published ports, and privileges its manifest declares - all through the Docker
daemon, which is a privileged service on most hosts. Compose services are
started detached, so their containers outlive the run that started them until
`docker:compose:down` stops them.

Permission and approval rules configured in the calling client - agent
allow-lists, approval modes, and per-tool confirmation prompts - are
convenience and operator discipline, not a server-side security boundary. jmw
executes what it is handed; it neither knows nor relies on what the calling
agent chose to confirm or auto-approve. The one thing it reads is the shell
permission `init` recorded, and only to refuse `env` without it.
[Anthropic](https://www.anthropic.com/engineering/claude-code-auto-mode)
reports that Claude Code users approve 93% of permission prompts and names the
effect *approval fatigue*. A confirmation prompt that a human approves nine
times out of ten is not a control you should rely on.

Runner permission declarations and modes are jmw's server-side authorization
mechanism. The explicit shell tools are an escape hatch: when enabled,
`define_shell_block`, `run_shell_command`, and `start_shell_command` let the
caller carry or execute general shell command text outside runner task filtering,
and `env`, where it is accepted, lets it change what a permitted task executes.

## Lifecycle controls

Lifecycle controls are separate from runner authorization. They bound
*runaway* processes, not what a process is allowed to do:

- Every run has a timeout.
- On timeout, `stop_run`, or server shutdown, jmw terminates the whole child
  process tree. A client that cancels or abandons a call does not stop the run
  it started: stop it with `stop_run`.
- Termination is best-effort: a task that deliberately daemonizes (`setsid`,
  `nohup`, double-fork) can detach and survive reaping.

`stdout`/`stderr` are persisted to disk outside the workspace, under
`~/.local/state/just-mcp-work/` (`%LocalAppData%\just-mcp-work\` on Windows),
readable by your user alone and subject to the retention of the root they were
recorded for. Every server you run reads the runs of all your workspaces there
by `run_id` and removes the expired ones. Treat those logs as you would any
build output that may contain secrets a task echoed.

## If you need real isolation

Run jmw inside a container, devcontainer, or VM. jmw is designed to compose
with that boundary. Its optional write scope is not isolation. If a task must
not touch your host, put jmw somewhere that task cannot reach the host.

## Reporting a vulnerability

Report suspected vulnerabilities through this repository's
[private vulnerability reporting form](https://github.com/palchukovsky/just-mcp-work/security/advisories/new).
