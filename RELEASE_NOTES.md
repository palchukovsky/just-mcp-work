<!-- release-version: v1.2.0 -->
Cuts what an agent spends on running tasks. A run that passed answers with its status instead of its output, and a failed one shows the end of its output and names the complete log to read. Long runs survive clients that stop waiting, and runs in linked Git worktrees use the paths, write scope and environment of their own checkout.

- Environment variables for a single `run_task` or `start_task` call, in workspaces where `init` recorded that shell commands may run without confirmation
- Package arguments for `go:test` in the default `safe` mode, so one package no longer means testing the whole module
- Access to the whole workspace, including sibling repositories, from a session opened in a linked worktree
- Support for here-documents under `write_scope`, and a message naming the refused write when a scoped command still exits with zero
- Errors that name the right parameter, task ID or runner when a call gets one wrong

### Breaking changes

- `serve` refuses to start in a workspace set up by an earlier version - run `just-mcp-work init --dir <workspace> --keep-recorded` in every workspace after upgrading, then restart your MCP clients.
- Run receipts no longer carry `ok`, `completed`, `stats`, `worktree_root`, `ai_profile`, `promoted` or the arguments of the run - read `status` and `exit_code`, and call `get_run` for the full record.
- Successful and still running tasks no longer return an output tail by default - pass `tail_bytes` when you need one.
- `list_tasks` answers in a compact form by default - pass `detail: "full"` for the previous answer.
- No call waits longer than 110 seconds, whatever `max_wait_ms` or `--sync-deadline` asks for - follow a longer run with `wait_run`.
- Cancelling a call in the client no longer stops the run it started - use `stop_run`.
- Run logs moved out of the workspace to `~/.local/state/just-mcp-work/` (`%LocalAppData%\just-mcp-work\` on Windows) - delete an old `.just-mcp-work/log/` yourself, and mount the new directory if you run in a container and want to keep logs.
- `write_scope` paths are resolved from the Git checkout the run works in, not from the workspace root - write `dir` instead of `repo/dir`.
- `serve` refuses to start when `JMW_TIMEOUT`, `JMW_SYNC_DEADLINE` or `JMW_RETENTION` is not a valid duration - write `720h`, not `30d`.
