// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package runnertest holds test-only helpers that assemble runner sets by applying
// explicit selections over declared defaults without a persisted policy.
// Production code must not import it: registries built here bypass the policy
// file. The check-semgrep gate enforces that boundary.
package runnertest

import "github.com/palchukovsky/just-mcp-work/internal/runner"

// NewRegistry resolves declared defaults without a persisted policy through
// ResolveRegistry. It accepts registrations, never raw runners.
func NewRegistry(registrations ...runner.Registration) (*runner.Registry, error) {
	return ResolveRegistry(nil, registrations...)
}

// ResolveRegistry applies explicit selections over declared defaults through the
// validated catalog boundary without a persisted policy.
func ResolveRegistry(
	selections []runner.Selection,
	registrations ...runner.Registration,
) (*runner.Registry, error) {
	catalog, err := runner.NewCatalog(registrations...)
	if err != nil {
		return nil, err //nolint:wrapcheck // The catalog error already names the registration.
	}
	return catalog.Resolve(selections) //nolint:wrapcheck // The resolve error already names the runner.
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
