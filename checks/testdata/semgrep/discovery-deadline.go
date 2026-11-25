// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Fixture for checks/semgrep/discovery-deadline.yml. It is parsed by Semgrep
// and never compiled.

package fixture

import "context"

func requestContext(ctx context.Context) {
	// ok: discovery-without-deadline
	s.workspace.Discover(ctx, filter)
	// ok: discovery-without-deadline
	s.workspace.Find(ctx, path, deadline)
	// ruleid: discovery-without-deadline
	candidate.RunnerVersion(ctx)
	// ruleid: discovery-without-deadline
	candidate.BuildCommand(ctx, dir, task, args)
	// ruleid: discovery-without-deadline
	provider.BuildScopedCommand(ctx, dir, task, args)
	// ruleid: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ruleid: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
}

func backgroundContext(ctx context.Context) {
	// ok: discovery-without-deadline
	s.workspace.Discover(context.Background(), filter)
	// ok: discovery-without-deadline
	s.workspace.Find(context.Background(), path, deadline)
	// ruleid: discovery-without-deadline
	candidate.RunnerVersion(context.Background())
	// ruleid: discovery-without-deadline
	candidate.BuildCommand(context.Background(), dir, task, args)
	// ruleid: discovery-without-deadline
	provider.BuildScopedCommand(context.Background(), dir, task, args)
	// ruleid: discovery-without-deadline
	candidate.ListTasks(context.Background(), dir)
	// ruleid: discovery-without-deadline
	provider.IncludedProjectDirs(context.Background(), dir)
}

func timeoutContext(ctx context.Context) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	// ok: discovery-without-deadline
	s.workspace.Discover(ctx, filter)
	// ok: discovery-without-deadline
	s.workspace.Find(ctx, path, deadline)
	// ruleid: discovery-without-deadline
	candidate.RunnerVersion(ctx)
	// ruleid: discovery-without-deadline
	candidate.BuildCommand(ctx, dir, task, args)
	// ruleid: discovery-without-deadline
	provider.BuildScopedCommand(ctx, dir, task, args)
	// ruleid: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ruleid: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
}

func requestContextAfterBinding(ctx context.Context) {
	discoveryCtx, cancel := runner.CallContext(ctx, step, deadline)
	defer cancel()
	consumeContext(discoveryCtx)
	// ok: discovery-without-deadline
	s.workspace.Find(ctx, path, deadline)
	// ruleid: discovery-without-deadline
	candidate.RunnerVersion(ctx)
	// ruleid: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ruleid: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
}

func bindingInInnerBlock(ctx context.Context, scoped bool) {
	if scoped {
		ctx, cancel := runner.CallContext(ctx, step, deadline)
		defer cancel()
		consumeContext(ctx)
	}
	// ok: discovery-without-deadline
	s.workspace.Find(ctx, path, deadline)
	// ruleid: discovery-without-deadline
	candidate.RunnerVersion(ctx)
	// ruleid: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ruleid: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
}

func callBeforeBinding(ctx context.Context) {
	// ok: discovery-without-deadline
	s.workspace.Find(ctx, path, deadline)
	// ruleid: discovery-without-deadline
	candidate.RunnerVersion(ctx)
	// ruleid: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ruleid: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
	ctx, cancel := runner.CallContext(ctx, step, deadline)
	defer cancel()
	consumeContext(ctx)
}

func boundedDiscovery(parent context.Context) {
	ctx, cancel := runner.CallContext(parent, step, deadline)
	defer cancel()
	// ok: discovery-without-deadline
	s.workspace.Discover(ctx, filter)
	// ok: discovery-without-deadline
	s.workspace.Find(ctx, path, deadline)
	// ok: discovery-without-deadline
	candidate.RunnerVersion(ctx)
	// ok: discovery-without-deadline
	candidate.BuildCommand(ctx, dir, task, args)
	// ok: discovery-without-deadline
	provider.BuildScopedCommand(ctx, dir, task, args)
	// ok: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ok: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
}

// Documented limit: one binding shared by two calls passes the rule.
func sharedDeadlineBinding(parent context.Context) {
	ctx, cancel := runner.CallContext(parent, step, deadline)
	defer cancel()
	// ok: discovery-without-deadline
	candidate.ListTasks(ctx, dir)
	// ok: discovery-without-deadline
	provider.IncludedProjectDirs(ctx, dir)
}

func nestedBoundedDiscovery(parent context.Context, scoped bool) {
	ctx, cancel := runner.CallContext(parent, step, deadline)
	defer cancel()
	if scoped {
		// ok: discovery-without-deadline
		s.workspace.Discover(ctx, filter)
		// ok: discovery-without-deadline
		s.workspace.Find(ctx, path, deadline)
		// ok: discovery-without-deadline
		candidate.RunnerVersion(ctx)
		// ok: discovery-without-deadline
		candidate.BuildCommand(ctx, dir, task, args)
		// ok: discovery-without-deadline
		provider.BuildScopedCommand(ctx, dir, task, args)
		// ok: discovery-without-deadline
		candidate.ListTasks(ctx, dir)
		// ok: discovery-without-deadline
		provider.IncludedProjectDirs(ctx, dir)
	} else {
		// ok: discovery-without-deadline
		s.workspace.Discover(ctx, filter)
		// ok: discovery-without-deadline
		s.workspace.Find(ctx, path, deadline)
		// ok: discovery-without-deadline
		candidate.RunnerVersion(ctx)
		// ok: discovery-without-deadline
		candidate.BuildCommand(ctx, dir, task, args)
		// ok: discovery-without-deadline
		provider.BuildScopedCommand(ctx, dir, task, args)
		// ok: discovery-without-deadline
		candidate.ListTasks(ctx, dir)
		// ok: discovery-without-deadline
		provider.IncludedProjectDirs(ctx, dir)
	}
}
