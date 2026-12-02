# Set up Just MCP Work in Cline CLI

Install the native binary, initialize the workspace, then register its stdio
command with Cline. Run the commands from the workspace you want Cline to use.

## Install the binary

Download the archive for your platform and `checksums.txt` from the
[latest release](https://github.com/palchukovsky/just-mcp-work/releases/latest).
Verify the archive's SHA256 checksum, extract it, and put `just-mcp-work` on `PATH`
(`just-mcp-work.exe` on Windows). If you have the Go toolchain, you can also
install from source:

```console
go install github.com/palchukovsky/just-mcp-work/cmd/just-mcp-work@latest
```

Run `just-mcp-work version` to check the installation.

## Initialize the workspace

If the workspace already has a working `.just-mcp-work.json`, go straight to
registration and keep its existing permissions. For a new workspace, run
`just-mcp-work init` in a terminal to choose which tools Cline may use.

For a new standalone Go workspace, this POSIX shell example runs without
prompts. It enables the safe Go tasks, disables the other runners and shell
commands, and writes the workspace policy and project-local `AGENTS.md`.
The `codex` instruction target supplies that file. Cline gets its own MCP
entry in the next step. For a different set of runners, use the
[workspace setup guide](docs/setup.md).

```sh
just-mcp-work init --dir . --agents codex --ai codex \
  --instructions-target project --write-mcp-config=false \
  --beta-test=false --exclude-mode none --shell disabled \
  --runner-mode go=safe --runner-mode just=disabled \
  --runner-mode make=disabled --runner-mode cmake=disabled \
  --runner-mode docker=disabled --runner-mode agent=disabled
```

## Register in Cline

Check `cline config mcp` for an existing entry. If you already use the name
`just-mcp-work` for another workspace, choose a distinct name for this one.
Register the executable and the absolute workspace path with Cline CLI:

```sh
cline mcp install just-mcp-work --transport stdio --yes -- \
  "$(command -v just-mcp-work)" serve --root "$(pwd -P)"
```

In PowerShell the equivalent command is:

```powershell
cline mcp install just-mcp-work --transport stdio --yes -- `
  (Get-Command just-mcp-work).Source serve --root (Get-Location).Path
```

Run `cline config mcp` again to confirm the command and root. Start a fresh
Cline session and ask it to call the server's `list_projects` MCP tool. Then
use `list_tasks` for a project in the response to see its permitted tasks.
