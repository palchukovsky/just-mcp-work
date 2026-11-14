// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
)

// BenchmarkDefineShellBlock measures the define_shell_block handler called
// directly, with no MCP session. Every call stores a new block under a fresh
// id, so the server's block map grows with b.N.
func BenchmarkDefineShellBlock(b *testing.B) {
	server := newShellTestServer(b, b.TempDir(), policy.ShellEnabled)
	ctx := context.Background()
	input := defineShellBlockInput{Command: "echo benchmark"}
	b.ReportAllocs()
	for b.Loop() {
		result, output, err := server.defineShellBlock(ctx, nil, input)
		if err != nil || result != nil || output.Error != nil {
			b.Fatalf("defineShellBlock = %#v, %#v, %v", result, output, err)
		}
	}
}

// BenchmarkRefuseShellTools measures the per-request check a disabled shell
// puts in front of every tools/call: a shell tool that is refused, and any
// other tool that passes through to the next handler.
func BenchmarkRefuseShellTools(b *testing.B) {
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return nil, nil //nolint:nilnil // The benchmark's terminal handler returns no result.
	}
	handler := refuseShellTools(next)
	cases := []struct {
		name    string
		tool    string
		wantErr bool
	}{
		{name: "shell_tool_refused", tool: runShellCommandTool, wantErr: true},
		{name: "other_tool_passed", tool: "run_task"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			request := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: tc.tool}}
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := handler(ctx, "tools/call", request); (err != nil) != tc.wantErr {
					b.Fatalf("handler error = %v, want error %t", err, tc.wantErr)
				}
			}
		})
	}
}
