// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// parameterHints names the right parameters behind the wrong names agents send,
// mostly names another tool of this server uses for the same thing. A hint is
// given only for the parameters the called tool has; it is never an alias.
func parameterHints() map[string][]string {
	return map[string][]string{
		"argv":        {"arguments"},
		"name_filter": {"names"},
		"task":        {"task_id"},
		"timeout_ms":  {"task_timeout_ms", "max_wait_ms"},
	}
}

// toolParameters holds the parameter names of each registered tool.
type toolParameters map[string][]string

// addTool registers a tool and records its parameters for explainUnknown.
func addTool[In, Out any](
	parameters toolParameters,
	server *mcp.Server,
	tool *mcp.Tool,
	handler mcp.ToolHandlerFor[In, Out],
) {
	input := reflect.TypeFor[In]()
	names := make([]string, 0, input.NumField())
	for field := range input.Fields() {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		names = append(names, name)
	}
	parameters[tool.Name] = names
	mcp.AddTool(server, tool, handler)
}

// explainUnknown refuses a tools/call with a parameter the tool does not have.
// The SDK refuses such a call too, but names only the wrong parameter.
func (parameters toolParameters) explainUnknown(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok {
			if err := parameters.check(call.Params.Name, call.Params.Arguments); err != nil {
				return toolErrorResult(err), nil
			}
		}
		return next(ctx, method, req)
	}
}

func (parameters toolParameters) check(tool string, arguments json.RawMessage) error {
	known, registered := parameters[tool]
	var given map[string]json.RawMessage
	if err := json.Unmarshal(arguments, &given); err != nil || !registered {
		return nil //nolint:nilerr // The SDK reports malformed arguments and an unknown tool itself.
	}
	var problems []string
	for name := range given {
		if slices.Contains(known, name) {
			continue
		}
		problem := fmt.Sprintf("unknown parameter %q", name)
		var hints []string
		for _, hint := range parameterHints()[name] {
			if slices.Contains(known, hint) {
				hints = append(hints, strconv.Quote(hint))
			}
		}
		if len(hints) > 0 {
			problem += ", did you mean " + strings.Join(hints, " or ") + "?"
		}
		problems = append(problems, problem)
	}
	if len(problems) == 0 {
		return nil
	}
	slices.Sort(problems)
	accepted := "takes no parameters"
	if len(known) > 0 {
		accepted = "takes " + strings.Join(known, ", ")
	}
	return errors.New(strings.Join(problems, "; ") + "; " + tool + " " + accepted)
}
