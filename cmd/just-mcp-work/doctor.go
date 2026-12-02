// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/palchukovsky/just-mcp-work/internal/mcpserver"
	"github.com/palchukovsky/just-mcp-work/internal/version"
)

func doctorCommand(args []string) error {
	return doctorWithIO(args, os.Stdout, os.Stderr)
}

func doctorWithIO(args []string, output, diagnostics io.Writer) error {
	flags := flag.NewFlagSet("doctor", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	dir := flags.String("dir", ".", "directory in which to model an implicit serve start")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("parse doctor flags: %w", err)
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("doctor accepts no positional arguments")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	state, refusal := prepareStartup(serveOptions{Root: *dir}, logger, true, newServeServer)
	if refusal != nil {
		if _, err := fmt.Fprintf(
			output,
			"just-mcp-work %s pre-start checks refused.\n%sVerdict: refused\n",
			version.Current().Display(),
			refusal.Body(),
		); err != nil {
			return fmt.Errorf("write doctor refusal: %w", err)
		}
		return fmt.Errorf("doctor pre-start checks refused")
	}
	_, err := fmt.Fprintf(
		output,
		"just-mcp-work %s\n%sVerdict: pre-start checks passed\n"+
			"Not checked: run store creation, MCP server construction\n",
		version.Current().Display(),
		mcpserver.ScopeDescription(state.root, state.scope),
	)
	if err != nil {
		return fmt.Errorf("write doctor result: %w", err)
	}
	return nil
}
