<!-- release-version: v1.1.0 -->
Adds `just-mcp-work doctor` to show which policy a workspace will use and whether startup checks pass. If workspace startup is refused, MCP clients can read the reason and recovery guidance through `startup_status`. Linked Git worktrees can share the policy of their main checkout.

### Breaking changes

- `serve` and `init` now resolve workspace scope from the nearest `.just-mcp-work.json`. `.mcp.json` no longer defines that scope. Before upgrading a workspace with nested policies, run `just-mcp-work doctor --dir <workspace>` with the new binary and confirm that it selects the intended policy.
- When workspace checks refuse startup, `serve` can keep the MCP connection open with `startup_status` as its sole tool. Health checks that relied on a closed connection should treat this tool as a startup failure.
