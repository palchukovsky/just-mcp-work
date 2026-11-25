// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/runner-defaults.yml. It is parsed by Semgrep and
// never compiled.

package fixture

import "github.com/palchukovsky/just-mcp-work/internal/policy"

// ruleid: runnertest-imported-by-production
import "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"

// ruleid: runnertest-imported-by-production
import tester "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"

// ruleid: runnertest-imported-by-production
import . "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"

// ruleid: runnertest-imported-by-production
import _ "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"

// ok: runnertest-imported-by-production
import "github.com/palchukovsky/just-mcp-work/internal/runner/runnertestx"

// ok: runnertest-imported-by-production
import "github.com/palchukovsky/just-mcp-work/internal/runner"

// ok: runnertest-imported-by-production
import alias "github.com/palchukovsky/just-mcp-work/internal/runner/runnertestx"

// ruleid: runnertest-imported-by-production
import (
	"fmt"
	"github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

// ruleid: runnertest-imported-by-production
import (
	"fmt"
	tester "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

// ruleid: runnertest-imported-by-production
import (
	"fmt"
	. "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

// ruleid: runnertest-imported-by-production
import (
	"fmt"
	_ "github.com/palchukovsky/just-mcp-work/internal/runner/runnertest"
)

// ok: runnertest-imported-by-production
import (
	"fmt"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	alias "github.com/palchukovsky/just-mcp-work/internal/runner/runnertestx"
)

func resolveFromPolicy(catalog *Catalog, workspacePolicy policy.Policy) (*Registry, error) {
	// ok: resolve-declared-defaults
	return catalog.Resolve(workspacePolicy.Selections)
}

func resolveNil(catalog *Catalog) (*Registry, error) {
	// ruleid: resolve-declared-defaults
	return catalog.Resolve(nil)
}

func resolveNilSlice(catalog *Catalog) (*Registry, error) {
	var none []Selection
	// ruleid: resolve-declared-defaults
	return catalog.Resolve(none)
}

func resolveEmptyLiteral(catalog *Catalog) (*Registry, error) {
	// ruleid: resolve-declared-defaults
	return catalog.Resolve([]Selection{})
}

func resolveCanonical(catalog *Catalog, selections []Selection) (*Registry, error) {
	canonical, err := catalog.CanonicalSelections(selections)
	if err != nil {
		return nil, err
	}
	// ruleid: resolve-declared-defaults
	return catalog.Resolve(canonical.Selections())
}

func resolveOtherSelections(catalog *Catalog, other Settings) (*Registry, error) {
	// ruleid: resolve-declared-defaults
	return catalog.Resolve(other.Selections)
}

func resolveChained(owner *Owner, workspacePolicy policy.Policy) (*Registry, error) {
	// ok: resolve-declared-defaults
	return owner.catalog.Resolve(workspacePolicy.Selections)
}

func resolveChainedNil(owner *Owner) (*Registry, error) {
	// ruleid: resolve-declared-defaults
	return owner.catalog.Resolve(nil)
}

func (c *Catalog) Resolve(selections []Selection) (*Registry, error) {
	// ok: registry-built-outside-resolve
	registry := &Registry{runners: make(map[string]Runner)}
	// ok: registry-built-outside-resolve
	value := Registry{}
	// ok: registry-built-outside-resolve
	pointer := new(Registry)
	// ok: registry-built-outside-resolve
	var zero Registry
	return registry, nil
}

func (cat *Catalog) ResolveWithName(selections []Selection) (*Registry, error) {
	// ruleid: registry-built-outside-resolve
	return &Registry{}, nil
}

func (o *Owner) Resolve(selections []Selection) (*Registry, error) {
	// ruleid: registry-built-outside-resolve
	return &Registry{}, nil
}

func newRegistry() *Registry {
	// ruleid: registry-built-outside-resolve
	return &Registry{runners: make(map[string]Runner)}
}

func newRegistryValue() Registry {
	// ruleid: registry-built-outside-resolve
	return Registry{}
}

func newRegistryPointer() *Registry {
	// ruleid: registry-built-outside-resolve
	return new(Registry)
}

func newRegistryVar() *Registry {
	// ruleid: registry-built-outside-resolve
	var empty Registry
	return &empty
}

func (c *Catalog) Empty() *Registry {
	// ruleid: registry-built-outside-resolve
	return &Registry{}
}

func otherLiterals() {
	// ok: registry-built-outside-resolve
	runners := Registries{}
	// ok: registry-built-outside-resolve
	pointer := new(Registrar)
}
