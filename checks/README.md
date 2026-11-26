# Semgrep invariant gate

Project-specific checks for invariants `golangci-lint` does not cover: text
hygiene, reference isolation, swallowed errors, and runner policy bypass, for
a public repository.
Rules are worded neutrally - they read as style, security, and architecture
checks.

## Run it

```bash
just check-semgrep
```

`semgrep-test` also checks the MIT header on Go files; see [Rule tests](#rule-tests).

Any finding or Semgrep error at any level fails the gate. Errors such as a
partially parsed file, a rule parse error, an invalid config, or a timeout
name the file or rule and the error type. Rewrite constructs Semgrep cannot
parse to keep their files in the scan. The tree scan and reach probes use
`--timeout 0` so rules can finish on slow machines.

The justfile recipe `check-semgrep` runs the stdlib unit tests in
`scripts/dev_test.py` first, then the `semgrep-scan` and `semgrep-test`
subcommands of `scripts/dev.py`. It is a prerequisite of
`check-dry`, so all three steps also run as part of `check` and `verify`,
locally and in CI. If the Semgrep binary cannot start, the gate reports
`semgrep: cannot run <binary>: <OS cause>`; this differs from a non-zero exit
after Semgrep starts.

The generic rules (`text-style.yml`, `isolation.yml`, `ascii-punctuation.yml`,
`tracker-ids.yml`) carry no `paths.include`: they scan every text file Semgrep
can read across the whole tree (`.go`, `.py`, `.md`, `.yml`, `.json`,
justfiles, `.gitignore`/`.gitattributes`), not only source files.
`errors-go.yml`, `runner-defaults.yml`, `docker-test-fixtures.yml`,
`mcp-run-output.yml`, `discovery-deadline.yml` and `runner-locks.yml` are
Go-specific by `languages: [go]`; `registry-built-outside-resolve`,
`docker-test-project-fixture`, the `mcp-run-output.yml` rule,
both `discovery-deadline.yml` rules and `runner-context-free-lock` also have
include lists. Each rule's own `paths.exclude` is what narrows it, and every
exclusion is documented in the
rule file it appears in. Filters that name one repository location are
anchored with a leading `/` (the `runnertest` exclude, the `internal/runner`,
`internal/runner/docker`, `internal/mcpserver` and `internal/workspace`
includes).
The others match at any depth on purpose: `**/*_test.go`, `**/vendor/**`,
`dist`, `.tmp`, `.venv`, `CHANGELOG.md`.

## Rules (`semgrep/`)

- `text-style.yml` - invisible characters, emoji, conversational comments.
- `isolation.yml` - no `/Users/<name>`, `/home/<name>`, `/var/home/<name>`,
  `/System/Volumes/Data/Users/<name>`, `/mnt/<drive>/Users/<name>`,
  `/usr/home/<name>`, `/export/home/<name>`, `/Volumes/<volume>/Users/<name>`
  (volume ends at `/`, a line break, or a comma between quotes with optional
  whitespace)
  or Windows `<drive>:\Users\<name>` roots, bare or with subpaths.
  The WSL drive is one letter; a volume is one segment and may contain spaces.
  Matching is case-insensitive; Windows
  separators may be any nonempty run or mix of `\` and `/`.
  Names include ASCII letters, digits, `.`, `_`, `-` and non-ASCII characters.
  The POSIX root's leading `/` must not follow a letter or digit (Unicode
  included), ASCII `.` or `_`; a preceding `-` still permits a match. The
  Windows drive letter must not follow an ASCII letter or digit.
  `web/users/profile.go` and
  `https://api.github.com/users/octocat` are not matched.
  Root-relative URL paths under `/users/` or `/home/` are flagged; spell them
  another way.
  Three exact synthetic values are exempt wherever they appear, only as
  complete backtick- or double-quoted literals or entire lines. Any surrounding
  text or other value is judged by the main pattern and its left boundaries; see
  [Documented exceptions](#documented-exceptions).
- `ascii-punctuation.yml` - ASCII punctuation only, no em/en dashes.
- `tracker-ids.yml` - no private-tracker issue IDs in source or docs.
- `errors-go.yml` - `discarded-error` catches one-result and two-result all-blank
  assignments (`_ = call(...)` and `_, _ = call(...)`);
  `error-dropped-on-return` catches a checked error path that returns without
  the error.
- `runner-defaults.yml` - no runner registry built from declared defaults in
  production code: `runnertest-imported-by-production` keeps
  `internal/runner/runnertest` test-only; `resolve-declared-defaults` allows
  `Resolve` only with the `Selections` of a `policy.Policy` value;
  `registry-built-outside-resolve` allows a `Registry` to be built only inside
  `(*Catalog).Resolve` (literal, `new` or `var`), scoped by an include of
  `/internal/runner/*.go`. `resolve-declared-defaults` matches by the method
  name `Resolve` with one argument, so an unrelated API of that name needs a
  justified suppression, and it does not prove `CompleteSelections` ran first.
- `docker-test-fixtures.yml` - Docker test projects come from `dockerProject`,
  not an inline Dockerfile and Compose write; scoped by its own
  `/internal/runner/docker/*_test.go` include.
- `mcp-run-output.yml` - MCP tests decode structured tool output through one
  shared map assertion. Scoped by the `/internal/mcpserver/*_test.go` include.
- `discovery-deadline.yml` - checks for a `runner.CallContext` binding before
  runner subprocess calls in the MCP server and workspace registry, scoped to
  `/internal/mcpserver/**` and `/internal/workspace/**` with tests excluded;
  tested by `discovery-deadline.go`. Runner method names match any receiver,
  so unrelated matches and helpers receiving bounded contexts need a binding
  or justified suppression. `Discover` and `Find` pass deadlines into the
  registry and are not matched. A binding covers later calls in its block or
  nested blocks. One binding shared by two calls passes; a fresh deadline for
  each call, reassignment, shadowing, the deadline's value and expiry handling
  through `runner.AttachCause` are not checked by `discovery-without-deadline`.
  `discovery-context-reread` rejects `.Err()`, `.Done()` and `context.Cause(...)`
  reads on a context bound by `runner.CallContext` earlier in the same block
  or an enclosing block; use the expiry flag returned by `runner.AttachCause`.
  Parent context checks stay allowed. Known limits: only short declarations
  using the literal `runner.CallContext` name are bound; import/context aliases,
  reassignment and shadowing are not tracked. Helper calls receiving the context
  (such as `isExpired(callCtx)`), method values and other context methods
  (including `.Deadline()`) are not inspected. This syntactic check does not
  prove that `AttachCause` is called and its flag used.
- `runner-locks.yml` - bans every `sync.Mutex` or `sync.RWMutex` token on
  runner paths: waits must honour cancellation. Scoped to `/internal/runner/**`
  with tests excluded; comments, tags and strings naming the token fail loudly.
  The one audited `DirCache.mutex` line uses an exact `nosemgrep` suppression,
  see Documented exceptions. A new suppression needs a short rationale and review.
  Tested by `runner-locks.go`, including type assertions,
  conversions, generic arguments, constraints and type switch cases.
  Known limits: a lock type declared or aliased outside `internal/runner` and
  used here under another name, a call site with an inferred type (`mu := f()`),
  a renamed or dot import of `sync`, and a comment between `sync.` and
  `Mutex`/`RWMutex`. If `f` returns `*sync.Mutex`, the literal token in its
  declaration is caught when that declaration is in a scanned
  `internal/runner` file.

## Rule tests

`testdata/semgrep/` holds one fixture per rule file, named after it
(`runner-defaults.yml` is tested by `runner-defaults.go`). Every rule id in the
file needs at least one `ruleid:` case and one `ok:` case in its fixture.
`semgrep-test` in `scripts/dev.py` runs `semgrep --test` and fails on a rule
file without a fixture, a fixture without a rule file, a failing case, a rule
missing either kind of case, or a subdirectory or non-`.yml` file where files
are paired by stem. It also rejects a Go file without the MIT header: all
tracked Go files and untracked Go files not ignored by Git, including the
fixtures, are checked.
It needs Git and a Git work tree; files deleted from the work tree are not checked.
Fixtures are deliberate violations, so `.semgrepignore` keeps them out of the
tree scan.
The header check tests its recognition on temporary headed and headerless files.
Semgrep errors from both subcommands use the same formatter. An OS error while
listing the rules or fixtures directory stops the subcommand with
`semgrep-test: cannot read <directory>: <OS cause>`, without a partial run.
An OS error while reading a rule file adds `<file>: cannot read: <OS cause>`
on one line. That file is skipped without a Semgrep rescan, its missing-fixture
problem is kept, and the remaining files are checked.
An OS error or invalid UTF-8 while reading a fixture for the annotation check
reports `<fixture>: cannot read: <cause>` on one line, skips that pair's
annotation check and keeps checking the other pairs.
Every readable rule file is decoded as UTF-8, parsed and shape-checked before
testing: the document must be a
mapping with a `rules` list, each rule must be a mapping with a string `id`,
and `paths`, when present, must be a mapping.
Semgrep rescans the tree with each file rejected for decoding, YAML or shape
errors as its only config. The file is reported with Semgrep's full cause,
even without a fixture. If Semgrep
prints no JSON, or exits non-zero with a missing or empty `errors` list, the
cause is the last 2000 characters of its stderr, joined onto one line. If
Semgrep exits non-zero with a non-empty `errors` list, those errors are
printed in full. If the rescan exits 0 with an empty `errors` list, a YAML
loading error includes its exception type and full message on one line;
decoding and shape errors are also printed in full.
If the rescan exits 0 with a missing or non-list `errors` value in its JSON,
the gate prints `Semgrep: expected an errors list, got ...` instead.
The invalid files are skipped, and the remaining checks continue.
With no unreadable or invalid rule file, `semgrep --test --json` runs once
on the directories; otherwise it runs separately for each valid rule file
with exactly one fixture. A valid file with multiple fixtures is explicitly
reported as not tested in that mode, alongside the duplicate-fixture
problem. A failed test invocation is collected as a problem, and the
remaining checks continue.

`semgrep --test` ignores `paths.include`, `paths.exclude` and
`.semgrepignore`: the tests prove patterns, not path scope. What `semgrep-test`
adds is a reach probe: for every rule with `paths.include` it scans the tree
with that rule alone and fails when no file is scanned. It skips rule files
with configuration errors and rules already reported with engine errors.
An include-only rule over `*_test.go` reaches files only while a
`.semgrepignore` file exists (see its header). The clean tree scan provides the
only check of exclude filters.

## Documented exceptions

`no-internal-document-reference` exempts three exact synthetic values used by
`internal/agentinit/init_test.go` to test agentinit path rendering:
`C:\Users\me\ws\.just-mcp-work\guide.txt`,
`/Users/me/My Projects/app/.just-mcp-work/guide.txt` and
`C:\Users\runneradmin\just-mcp-work.exe`. The exemption applies wherever they
appear, only as a complete backtick- or double-quoted literal or an entire line
(LF or CRLF). Text around a quoted value, prefixed or suffixed values and other
paths are judged by the main pattern and its left boundaries.

All active rules must pass. `discarded-error` excludes `_ = x.Close()`: the
error of a direct Close call has nothing useful to be done with. `defer
x.Close()` is not an assignment, so the rule never sees it. Every other ignored
error needs a short rationale and an exact `nosemgrep` suppression for that
rule. This is reserved for best-effort cleanup whose failure cannot change the
operation's outcome, not for ordinary error handling.

Mixed-result assignments, such as `value, _ := call(...)` or
`value, _ = call(...)`, are not matched. All-blank assignments with three or
more results, such as `_, _, _ = call(...)`, are also not matched.

`runner-context-free-lock` has one exact `nosemgrep` suppression on
`DirCache.mutex`: the mutex guards only the entries map and is never held
across a runner subprocess or another caller's computation. The suppression
applies to that source line; a second lock in `DirCache` is still a finding.

## The approval marker

Not currently used: none of the rules here are of the "unmarked fallback"
kind that the `// fallback(approved): <reason>` marker applies to.
