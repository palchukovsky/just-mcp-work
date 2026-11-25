// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/mcp-run-output.yml. It is parsed by Semgrep
// and never compiled.

package fixture

func liveRunSnapshot(run *executor.Run) executor.Result {
	// ok: mcp-live-run-snapshot
	snapshot := run.Snapshot()
	return snapshot
}

func runStatus(run *executor.Run) executor.Result {
	// ruleid: mcp-live-run-snapshot
	snapshot := run.Snapshot()
	return snapshot
}

func waitRun(ctx context.Context, run *executor.Run) executor.Result {
	// ruleid: mcp-live-run-snapshot
	result := run.Wait(ctx)
	return result
}

func waitRunAgain(ctx context.Context, run *executor.Run) (executor.Result, error) {
	var result executor.Result
	// ruleid: mcp-live-run-snapshot
	result = run.Wait(ctx)
	return result, nil
}

func waitRunReturn(ctx context.Context, run *executor.Run) (executor.Result, error) {
	// ruleid: mcp-live-run-snapshot
	return run.Wait(ctx), nil
}

func runID(run *executor.Run) string {
	// ok: mcp-live-run-snapshot
	return run.Snapshot().RunID
}

func decodeToolOutput(t *testing.T, result *mcp.CallToolResult) map[string]any {
	t.Helper()
	// ok: mcp-test-tool-output-decoder
	output, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("structured content is %T", result.StructuredContent)
	}
	return output
}

func TestDecodesInline(t *testing.T) {
	result := callTool(t)
	// ruleid: mcp-test-tool-output-decoder
	output := result.StructuredContent.(map[string]any)
	_ = output["status"]
}

func TestDecodesInlineInterface(t *testing.T) {
	result := callTool(t)
	// ruleid: mcp-test-tool-output-decoder
	output := result.StructuredContent.(map[string]interface{})
	_ = output["status"]
}

func TestSwitchesOnType(t *testing.T) {
	result := callTool(t)
	// ruleid: mcp-test-tool-output-decoder
	switch result.StructuredContent.(type) {
	case map[string]any:
	}
}

func TestUsesHelper(t *testing.T) {
	// ok: mcp-test-tool-output-decoder
	output := decodeToolOutput(t, callTool(t))
	_ = output["status"]
}
