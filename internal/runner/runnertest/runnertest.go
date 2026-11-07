// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package runnertest holds test-only helpers that assemble runner sets
// without a persisted policy. Production code must not import it: a registry
// built here enables every runner in its declared default mode, bypassing the
// policy file. The check-semgrep gate enforces that boundary.
package runnertest

import "github.com/palchukovsky/just-mcp-work/internal/runner"

// NewRegistry resolves declared defaults through the validated catalog
// boundary. It accepts registrations, never raw runners.
func NewRegistry(registrations ...runner.Registration) (*runner.Registry, error) {
	catalog, err := runner.NewCatalog(registrations...)
	if err != nil {
		return nil, err //nolint:wrapcheck // The catalog error already names the registration.
	}
	return catalog.Resolve(nil) //nolint:wrapcheck // The resolve error already names the runner.
}

// StaticRegistration registers candidate under name with a factory that
// returns it for every mode. The name is explicit so a typed-nil candidate is
// never asked for it; Resolve rejects such a candidate, and one whose Name
// differs from name.
func StaticRegistration(
	name string,
	candidate runner.Runner,
	permissions runner.PermissionDeclaration,
) runner.Registration {
	return runner.NewRegistration(
		name,
		permissions,
		func(runner.Mode) (runner.Runner, error) { return candidate, nil },
	)
}
