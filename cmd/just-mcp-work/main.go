// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/mcpserver"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/questionnaire"
	"github.com/palchukovsky/just-mcp-work/internal/questionnaire/console"
	"github.com/palchukovsky/just-mcp-work/internal/questionnaire/form"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runner/builtin"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/version"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "just-mcp-work:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return printUsage(os.Stdout)
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "init":
		return initCommand(args[1:])
	case "doctor":
		return doctorCommand(args[1:])
	case "version", "--version", "-version":
		fmt.Printf("just-mcp-work %s (%s)\n", version.Current().Display(), version.Commit)
		return nil
	case "help", "--help", "-h":
		return printUsage(os.Stdout)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

// serveOptions holds the resolved serve settings. Each duration takes its value
// from the flag, then the environment variable, then the built-in default.
//
//nolint:govet // Field order follows the documented flag order.
type serveOptions struct {
	Root             string
	RootExplicit     bool
	AIProfile        aiprofile.Profile
	Timeout          time.Duration
	TimeoutUnlimited bool
	SyncDeadline     time.Duration
	Retention        time.Duration
	Exclude          []string
	HelpOnly         bool
	FlagsParsed      bool
}

func (options serveOptions) startupFailureOptions() map[string]string {
	if !options.FlagsParsed {
		return nil
	}
	result := map[string]string{
		"root_explicit":     strconv.FormatBool(options.RootExplicit),
		"timeout":           options.Timeout.String(),
		"timeout_unlimited": strconv.FormatBool(options.TimeoutUnlimited),
		"sync_deadline":     options.SyncDeadline.String(),
		"retention":         options.Retention.String(),
		"exclude":           strings.Join(options.Exclude, ","),
	}
	if options.AIProfile.ID != "" {
		result["ai_profile"] = options.AIProfile.ID
	}
	return result
}

type runnerModeFlag []runner.Selection

func (f *runnerModeFlag) String() string {
	values := make([]string, 0, len(*f))
	for _, selection := range *f {
		values = append(values, selection.Name+"="+string(selection.Mode))
	}
	return strings.Join(values, ",")
}

func (f *runnerModeFlag) Set(value string) error {
	name, mode, found := strings.Cut(value, "=")
	name = strings.TrimSpace(name)
	mode = strings.TrimSpace(mode)
	if !found || name == "" || mode == "" {
		return fmt.Errorf("runner mode must use <name>=<mode>")
	}
	*f = append(*f, runner.Selection{Name: name, Mode: runner.Mode(mode)})
	return nil
}

func parseServeOptions(args []string) (serveOptions, string, error) {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	rootFromEnvironment := os.Getenv("JMW_ROOT") != ""
	root := flags.String("root", envOr("JMW_ROOT", "."), "workspace root")
	ai := flags.String(
		"ai",
		"",
		"caller AI family: "+strings.Join(familyNames(aiprofile.Declarable()), ", "),
	)
	defaultTimeout, timeoutErr := durationEnvOr("JMW_TIMEOUT", 15*time.Minute)
	timeout := flags.Duration("timeout", defaultTimeout, "per-task timeout")
	defaultSyncDeadline, syncDeadlineErr := durationEnvOr("JMW_SYNC_DEADLINE", time.Minute)
	syncDeadline := flags.Duration(
		"sync-deadline",
		defaultSyncDeadline,
		"default synchronous wait before a run goes on in the background, at most 110s",
	)
	defaultRetention, retentionErr := durationEnvOr("JMW_RETENTION", 72*time.Hour)
	retention := flags.Duration("retention", defaultRetention, "run-log retention")
	exclude := flags.String(
		"exclude",
		"",
		"comma-separated directory names or relative glob patterns to skip",
	)
	flags.Func(
		"runner-mode",
		"retired; run just-mcp-work init to write the workspace runner policy",
		func(string) error {
			return errors.New(
				"--runner-mode is no longer accepted by serve; " +
					"the runner policy lives in the workspace policy .just-mcp-work.json; " +
					"run just-mcp-work init to write it or just-mcp-work doctor to find it",
			)
		},
	)
	flags.Usage = func() {
		//nolint:errcheck // FlagSet usage callbacks cannot return output errors.
		// nosemgrep: discarded-error
		_, _ = fmt.Fprintln(
			flags.Output(),
			"Usage: just-mcp-work serve [--root <dir>] [--ai <"+
				strings.Join(familyNames(aiprofile.Declarable()), "|")+">] "+
				"[--timeout <duration>] "+
				"[--sync-deadline <duration>] [--retention <duration>] "+
				"[--exclude <glob>,...]",
		)
		flags.PrintDefaults()
	}
	parseErr := flags.Parse(args)
	if errors.Is(parseErr, flag.ErrHelp) {
		return serveOptions{HelpOnly: true}, *root, nil
	}
	rootExplicit := rootFromEnvironment || flagWasSet(flags, "root")
	if parseErr != nil {
		return serveOptions{RootExplicit: rootExplicit}, *root,
			fmt.Errorf("parse serve flags: %w", parseErr)
	}
	if err := errors.Join(
		unlessFlagSet(flags, "timeout", timeoutErr),
		unlessFlagSet(flags, "sync-deadline", syncDeadlineErr),
		unlessFlagSet(flags, "retention", retentionErr),
	); err != nil {
		return serveOptions{RootExplicit: rootExplicit}, *root, err
	}
	options := serveOptions{
		Root:             *root,
		RootExplicit:     rootExplicit,
		Timeout:          *timeout,
		TimeoutUnlimited: *timeout == 0,
		SyncDeadline:     *syncDeadline,
		Retention:        *retention,
		Exclude:          splitCSV(*exclude),
		FlagsParsed:      true,
	}
	if flags.NArg() != 0 {
		return options, *root, fmt.Errorf("serve accepts no positional arguments")
	}
	if *timeout < 0 {
		return options, *root, fmt.Errorf("timeout must not be negative")
	}
	if *timeout > 0 && *timeout < time.Millisecond {
		return options, *root, fmt.Errorf("timeout must be zero or at least 1ms")
	}
	for _, duration := range []struct {
		flag  string
		env   string
		value time.Duration
	}{
		{flag: "sync-deadline", env: "JMW_SYNC_DEADLINE", value: options.SyncDeadline},
		{flag: "retention", env: "JMW_RETENTION", value: options.Retention},
	} {
		if duration.value <= 0 {
			source := duration.env
			if flagWasSet(flags, duration.flag) {
				source = "--" + duration.flag
			}
			return options, *root, fmt.Errorf("%s must be positive, got %s", source, duration.value)
		}
	}
	if flagWasSet(flags, "ai") {
		declaredProfile, profileErr := aiprofile.Parse(*ai)
		if profileErr != nil {
			options.AIProfile = aiprofile.Profile{}
			return options, *root, fmt.Errorf("parse --ai: %w", profileErr)
		}
		options.AIProfile = declaredProfile
	}
	return options, *root, nil
}

type startupState struct {
	store  *runstore.Store
	server *mcpserver.Server
	root   string
	scope  agentinit.ScopeTrace
}

type serverConstructor func(
	*workspace.Registry,
	*runner.Registry,
	*runstore.Store,
	mcpserver.Config,
) (*mcpserver.Server, error)

func serve(args []string) error {
	return serveWithConstructor(args, newServeServer)
}

func serveWithConstructor(args []string, construct serverConstructor) error {
	options, startupRoot, err := parseServeOptions(args)
	if err != nil {
		options.Root = startupRoot
		root, rootErr := servedRoot(options)
		writeStartupFailure(args, options, root, errors.Join(err, rootErr))
		return err
	}
	if options.HelpOnly {
		return nil
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	state, refusal := prepareStartup(options, logger, false, construct)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if refusal != nil {
		writeStartupFailure(args, options, state.root, refusal)
		logger.Error("workspace startup refused", "code", refusal.Status().Code, "error", refusal)
		return serverRunError(ctx, refusal.Run(ctx, logger))
	}
	// Stale-record removal is best-effort and must not prevent a successful startup.
	if removeErr := state.store.RemoveStartupFailure(); removeErr != nil {
		logger.Warn("could not remove stale startup failure", "error", removeErr)
	}
	return serverRunError(ctx, state.server.Run(ctx))
}

func writeStartupFailure(args []string, options serveOptions, root string, err error) {
	failure := runstore.StartupFailure{
		Time:      time.Now().UTC(),
		Version:   version.Current().Display(),
		Commit:    version.Commit,
		Args:      append([]string(nil), args...),
		Root:      root,
		Options:   options.startupFailureOptions(),
		Error:     err.Error(),
		Retention: options.Retention,
	}
	home, writeErr := runstore.UserHome()
	if writeErr == nil {
		writeErr = runstore.WriteStartupFailure(home, root, failure)
	}
	if writeErr != nil {
		fmt.Fprintln(os.Stderr, "just-mcp-work: could not write startup failure record:", writeErr)
	}
}

// prepareStartup is shared by serve and doctor. A check-only start stops before
// run store creation, the first step that writes workspace runtime state.
func prepareStartup(
	options serveOptions,
	logger *slog.Logger,
	checkOnly bool,
	construct serverConstructor,
) (startupState, *mcpserver.Refusal) {
	root, err := servedRoot(options)
	state := startupState{root: root}
	if err != nil {
		return state, mcpserver.NewRefusal(mcpserver.ScopeSearchFailed, state.root, state.scope, err)
	}
	scope, workspacePolicy, managedSurfaces, refusal := resolveWorkspaceState(root, logger)
	state.scope = scope
	if refusal != nil {
		return state, refusal
	}
	if !checkOnly {
		if options.AIProfile.Declared() {
			logger.Info(
				"AI profile selected",
				"ai_family", options.AIProfile.Family,
				"profile_id", options.AIProfile.ID,
				"profile_version", options.AIProfile.Version,
				"transport", options.AIProfile.Transport,
			)
		} else {
			logger.Info("AI profile not declared")
		}
	}
	registry, policyExcludes, err := resolveWorkspacePolicy(scope.PolicyDir, workspacePolicy)
	if err != nil {
		return state, mcpserver.NewRefusal(mcpserver.RunnerPolicyInvalid, root, scope, err)
	}
	excludes, err := discoveryExclusions(scope, policyExcludes, root, options.Exclude)
	if err != nil {
		return state, mcpserver.NewRefusal(mcpserver.DiscoverySetupFailed, root, scope, err)
	}
	workspaceRegistry, err := workspace.NewRegistry(root, registry, excludes)
	if err == nil && !options.RootExplicit {
		err = placeInPolicyDir(workspaceRegistry, scope.PolicyDir, policyExcludes, options)
	}
	if err != nil {
		return state, mcpserver.NewRefusal(
			mcpserver.DiscoverySetupFailed,
			root,
			scope,
			fmt.Errorf("create workspace registry: %w", err),
		)
	}
	if checkOnly {
		return state, nil
	}

	home, err := runstore.UserHome()
	if err == nil {
		state.store, err = runstore.NewForWorktree(
			home,
			workspaceRegistry.Root(),
			workspaceRegistry.WorktreeRoot(),
		)
	}
	if err != nil {
		return state, mcpserver.NewRefusal(
			mcpserver.RunStoreFailed,
			root,
			scope,
			fmt.Errorf("create run store: %w", err),
		)
	}
	state.server, err = construct(
		workspaceRegistry,
		registry,
		state.store,
		mcpserver.Config{
			Shell:            workspacePolicy.Shell,
			ShellPermission:  managedSurfaces.ShellPermission,
			BetaTest:         managedSurfaces.BetaTest,
			AgentGuidePath:   managedSurfaces.AgentGuidePath,
			AIProfile:        options.AIProfile,
			Timeout:          options.Timeout,
			TimeoutUnlimited: options.TimeoutUnlimited,
			SyncDeadline:     options.SyncDeadline,
			Retention:        options.Retention,
			Logger:           logger,
		},
	)
	if err != nil {
		return state, mcpserver.NewRefusal(
			mcpserver.ServerSetupFailed,
			root,
			scope,
			fmt.Errorf("create MCP server: %w", err),
		)
	}
	return state, nil
}

func newServeServer(
	workspaceRegistry *workspace.Registry,
	registry *runner.Registry,
	store *runstore.Store,
	config mcpserver.Config,
) (*mcpserver.Server, error) {
	server, err := mcpserver.New(workspaceRegistry, registry, store, config)
	if err != nil {
		return nil, fmt.Errorf("configure MCP server: %w", err)
	}
	if err := server.Prepare(); err != nil {
		return nil, fmt.Errorf("construct SDK server: %w", err)
	}
	return server, nil
}

// servedRoot returns the absolute root a start with options serves: an implicit
// one is anchored to its linked worktree. With an error it returns the root to
// report the refusal for, the directory it could not resolve.
func servedRoot(options serveOptions) (string, error) {
	absolute, err := filepath.Abs(options.Root)
	if err != nil {
		return options.Root, fmt.Errorf("make the serve root absolute: %w", err)
	}
	options.Root = absolute
	root, err := resolveServeRoot(options)
	if err != nil {
		return absolute, err
	}
	return root, nil
}

func resolveServeRoot(options serveOptions) (string, error) {
	if options.RootExplicit {
		return options.Root, nil
	}
	root, err := workspace.ResolveImplicitRoot(options.Root)
	if err != nil {
		return "", fmt.Errorf("resolve serve root: %w", err)
	}
	return root, nil
}

// resolveWorkspaceState reads the policy and verifies managed surfaces at its
// scope. Discovery and run storage continue to use the independent served root.
func resolveWorkspaceState(
	root string,
	logger *slog.Logger,
) (agentinit.ScopeTrace, policy.Policy, agentinit.ManagedSurfaces, *mcpserver.Refusal) {
	scope, err := agentinit.ResolveScope(root)
	if err != nil {
		return scope, policy.Policy{}, agentinit.ManagedSurfaces{}, mcpserver.NewRefusal(
			mcpserver.ScopeSearchFailed,
			root,
			scope,
			fmt.Errorf("resolve workspace state root: %w", err),
		)
	}
	if scope.PolicyDir == "" {
		return scope, policy.Policy{}, agentinit.ManagedSurfaces{}, mcpserver.NewRefusal(
			mcpserver.PolicyNotFound,
			root,
			scope,
			fmt.Errorf(
				"no .just-mcp-work.json found in the searched directories for served root %s",
				root,
			),
		)
	}
	logger.Info("workspace state root resolved", "state_root", scope.PolicyDir)
	// Read policy before verifying managed surfaces; resolve runner selections
	// only after verification, so an edited managed block stops the server
	// before any runner is built.
	workspacePolicy, code, err := loadWorkspacePolicy(scope.PolicyDir)
	if err != nil {
		return scope, policy.Policy{}, agentinit.ManagedSurfaces{},
			mcpserver.NewRefusal(code, root, scope, err)
	}
	surfaces, err := agentinit.VerifyManagedSurfaces(scope.PolicyDir, workspacePolicy.Shell)
	if err != nil {
		return scope, policy.Policy{}, agentinit.ManagedSurfaces{}, mcpserver.NewRefusal(
			mcpserver.ManagedSurfacesChanged,
			root,
			scope,
			fmt.Errorf("verify managed surfaces: %w", err),
		)
	}
	return scope, workspacePolicy, surfaces, nil
}

// runnerCatalog is the shared production registration boundary used by serve
// now and by configuration flows that need the same declarations later.
func runnerCatalog() (*runner.Catalog, error) {
	catalog, err := runner.NewCatalog(builtin.Registrations()...)
	if err != nil {
		return nil, fmt.Errorf("register production runners: %w", err)
	}
	return catalog, nil
}

// discoveryExclusions pairs every pattern with the directory it was written
// for: the policy's with the state root init wrote it at, --exclude's with the
// served root, so a policy pattern keeps its meaning when serve runs on a
// subtree of the workspace.
func discoveryExclusions(
	scope agentinit.ScopeTrace,
	policyPatterns []string,
	root string,
	flagPatterns []string,
) ([]workspace.Exclusion, error) {
	var prefix string
	if scope.FromMainCheckout && len(policyPatterns) != 0 {
		parts := make([]string, 0, 2)
		for _, pair := range [][2]string{
			{scope.PolicyDir, scope.MainCheckoutRoot},
			{scope.WorktreeRoot, scope.StartDir},
		} {
			relative, err := filepath.Rel(pair[0], pair[1])
			if err != nil || filepath.IsAbs(relative) || relative == ".." ||
				strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return nil, fmt.Errorf("map policy exclusions: %s does not contain %s", pair[0], pair[1])
			}
			parts = append(parts, relative)
		}
		prefix = filepath.ToSlash(filepath.Join(parts...))
	}
	exclusions := make([]workspace.Exclusion, 0, len(policyPatterns)+len(flagPatterns))
	for _, pattern := range policyPatterns {
		exclude := workspace.Exclusion{Base: scope.PolicyDir, Pattern: pattern}
		if scope.FromMainCheckout {
			exclude.Base = ""
			exclude.Prefix = prefix
		}
		exclusions = append(exclusions, exclude)
	}
	for _, pattern := range flagPatterns {
		exclusions = append(exclusions, workspace.Exclusion{Base: root, Pattern: pattern})
	}
	return exclusions, nil
}

// placeInPolicyDir lets a server whose root came from its start directory reach
// the whole workspace its policy covers. A root the operator named stays the
// limit. An --exclude pattern has no directory of its own there, so it counts
// from the policy's.
func placeInPolicyDir(
	registry *workspace.Registry,
	policyDir string,
	policyPatterns []string,
	options serveOptions,
) error {
	excludes, err := discoveryExclusions(
		agentinit.ScopeTrace{PolicyDir: policyDir},
		policyPatterns,
		policyDir,
		options.Exclude,
	)
	if err != nil {
		return err
	}
	if err := registry.PlaceIn(policyDir, excludes); err != nil {
		return fmt.Errorf("cover the policy directory %s: %w", policyDir, err)
	}
	return nil
}

// loadWorkspacePolicy reads the workspace policy at root. An absent policy, or
// one without the "shell" member, is an error: the shell mode has no default.
func loadWorkspacePolicy(root string) (policy.Policy, mcpserver.RefusalCode, error) {
	workspacePolicy, err := policy.Load(root)
	if err != nil {
		return policy.Policy{}, mcpserver.PolicyUnreadable, fmt.Errorf("load runner policy: %w", err)
	}
	if !workspacePolicy.Found {
		return policy.Policy{}, mcpserver.PolicyNotFound, fmt.Errorf(
			`workspace policy %s is absent; run just-mcp-work init to write it, `+
				`including its "shell" member`,
			policy.Path(root),
		)
	}
	if workspacePolicy.Shell == "" {
		return policy.Policy{}, mcpserver.PolicyShellMissing, fmt.Errorf(
			`workspace policy %s has no "shell" member (written by an older init); `+
				`run just-mcp-work init to choose the shell mode`,
			policy.Path(root),
		)
	}
	return workspacePolicy, "", nil
}

// resolveWorkspacePolicy returns the runners the workspace policy loaded from
// root enables and the directory patterns project discovery skips. A policy
// written before init recorded exclusions skips none.
func resolveWorkspacePolicy(
	root string,
	workspacePolicy policy.Policy,
) (*runner.Registry, []string, error) {
	catalog, err := runnerCatalog()
	if err != nil {
		return nil, nil, fmt.Errorf("create runner catalog: %w", err)
	}
	_, err = catalog.CompleteSelections(workspacePolicy.Selections)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"validate runner policy %s: %w",
			policy.Path(root),
			err,
		)
	}
	registry, err := catalog.Resolve(workspacePolicy.Selections)
	if err != nil {
		return nil, nil, fmt.Errorf(
			"resolve runner policy %s: %w",
			policy.Path(root),
			err,
		)
	}
	return registry, workspacePolicy.Exclude.Patterns(), nil
}

func serverRunError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		return nil
	}
	return fmt.Errorf("run MCP server: %w", err)
}

func initCommand(args []string) error {
	return initCommandWithIO(args, os.Stdin, os.Stdout, os.Stderr)
}

func parseInitPermissions(
	claudePermissionsFlag string,
	shellPermissionFlag string,
) (
	agentinit.ClaudePermissions,
	agentinit.ShellPermission,
	error,
) {
	permissions, err := agentinit.ParseClaudePermissions(claudePermissionsFlag)
	if err != nil {
		return "", "", fmt.Errorf("parse Claude permissions: %w", err)
	}
	if shellPermissionFlag == "" {
		return permissions, "", nil
	}
	shellPermission, err := agentinit.ParseShellPermission(shellPermissionFlag)
	if err != nil {
		return "", "", fmt.Errorf("parse shell permission: %w", err)
	}
	return permissions, shellPermission, nil
}

// validateShellPermission refuses --shell-permission with the disabled shell mode
// for both init flags and the shell question's typed or kept recorded answer.
func validateShellPermission(
	shell policy.Shell,
	permission agentinit.ShellPermission,
) error {
	if permission == "" {
		return nil
	}
	if shell == policy.ShellDisabled {
		return errors.New(
			"--shell-permission cannot be used with the disabled shell mode: " +
				"that mode has no shell permission to set",
		)
	}
	return nil
}

func validateInstructionsAgents(
	target agentinit.InstructionsTarget,
	agentsValue string,
) error {
	if target != agentinit.InstructionsTargetMachine {
		return nil
	}
	var unsupported []string
	for _, agent := range splitCSV(agentsValue) {
		switch agent {
		case "claude", "codex", "antigravity", "windsurf", "grok":
		default:
			unsupported = append(unsupported, agent)
		}
	}
	if len(unsupported) == 0 {
		return nil
	}
	return fmt.Errorf(
		"instructions target machine cannot be used with --agents %q: selected agents "+
			"without a machine-wide instruction path: %s; re-run with "+
			"--agents claude,codex,antigravity,windsurf,grok",
		agentsValue,
		strings.Join(unsupported, ","),
	)
}

//nolint:gocyclo // Keep the required question order and the single Apply handoff explicit.
func initCommandWithIO(
	args []string,
	input io.Reader,
	resultOutput io.Writer,
	diagnosticOutput io.Writer,
) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(diagnosticOutput)
	dir := flags.String("dir", ".", "workspace directory")
	newScope := flags.Bool("new-scope", false, "create a policy at the implicit root of --dir")
	agents := flags.String(
		"agents",
		strings.Join(agentinit.DefaultAgents(), ","),
		"comma-separated agent targets: claude,codex,cursor,antigravity,copilot,windsurf,grok",
	)
	dryRun := flags.Bool("dry-run", false, "print planned diffs without writing files")
	antigravityServerName := flags.String(
		"antigravity-server-name",
		"",
		"native Antigravity MCP server name; omitted preserves the recorded name, "+
			"or uses just-mcp-work for a new workspace",
	)
	keepRecorded := flags.Bool(
		"keep-recorded",
		false,
		"keep every answer an earlier init recorded instead of asking for it again; "+
			"a question without a recorded answer is still asked",
	)
	betaTest := flags.Bool(
		"beta-test",
		false,
		"take part in the JMW beta test, which gives agents and clients JMW beta feedback "+
			"guidance; omitted, it is asked on the console",
	)
	writeMCPConfig := flags.Bool(
		"write-mcp-config",
		true,
		"true writes or rewrites managed workspace MCP config entries; "+
			"false removes them and deletes a file left holding nothing else",
	)
	claudePermissions := flags.String(
		"claude-permissions",
		string(agentinit.ClaudePermissionsAsk),
		"managed tool permissions in .claude/settings.json, applied only when claude "+
			"is a selected agent: ask, yes to apply them, or no to remove them",
	)
	shellFlag := flags.String(
		"shell",
		"",
		"shell tools offered by the server: enabled or disabled; empty asks on the console",
	)
	shellPermission := flags.String(
		"shell-permission",
		"",
		"shell tool handling in Claude permission lists, Codex approval modes "+
			"and Cursor CLI's allow list: "+
			"allow or ask, only with the enabled shell mode; omitted, it is asked only "+
			"in enabled mode unless --keep-recorded keeps it; refused with disabled mode",
	)
	instructionsTargetFlag := flags.String(
		"instructions-target",
		"",
		"agent-instruction destination: project|workspace|machine; empty asks on the console",
	)
	aiFamily := flags.String(
		"ai",
		"",
		"AI families for generated managed server arguments, one per generated "+
			"configuration: any of "+strings.Join(familyNames(aiprofile.Declarable()), ", ")+
			" separated by commas; empty asks on the console",
	)
	instructionsPointer := flags.Bool(
		"instructions-pointer",
		false,
		"write the managed instruction block as a pointer to the server's "+
			"instructions instead of the full contract",
	)
	var runnerModes runnerModeFlag
	flags.Var(
		&runnerModes,
		"runner-mode",
		"runner permission mode as name=mode (case-sensitive); repeat to answer "+
			"runner questions up front",
	)
	excludeMode := flags.String(
		"exclude-mode",
		"",
		"directories project discovery skips besides .git and .just-mcp-work: "+
			strings.Join(excludeModes(), ", ")+"; empty asks on the console",
	)
	exclude := flags.String(
		"exclude",
		"",
		"comma-separated directory names or slash-separated globs of your own for "+
			"discovery to skip, with --exclude-mode custom or both",
	)
	flags.Usage = func() {
		//nolint:errcheck // FlagSet usage callbacks cannot return output errors.
		// nosemgrep: discarded-error
		_, _ = fmt.Fprintln(
			flags.Output(),
			"Usage: just-mcp-work init [--dir <dir>] [--agents <names>] [--dry-run] "+
				"[--keep-recorded] [--new-scope] [--antigravity-server-name <name>] "+
				"[--beta-test[=true|false]] "+
				"[--claude-permissions ask|yes|no] [--shell enabled|disabled] "+
				"[--shell-permission allow|ask] "+
				"[--instructions-target project|workspace|machine] "+
				"[--ai "+initAIFlagValues()+"] "+
				"[--instructions-pointer] "+
				"[--runner-mode <name>=<mode>]... "+
				"[--exclude-mode "+strings.Join(excludeModes(), "|")+"] "+
				"[--exclude <pattern>,...]",
		)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return fmt.Errorf("parse init flags: %w", err)
	}
	if flags.NArg() != 0 {
		return errors.New("init accepts no positional arguments")
	}
	var shell policy.Shell
	if *shellFlag != "" {
		var err error
		shell, err = policy.ParseShell(*shellFlag)
		if err != nil {
			return fmt.Errorf("parse init flags: --shell: %w", err)
		}
	}
	if flagWasSet(flags, "antigravity-server-name") && *antigravityServerName == "" {
		return errors.New("--antigravity-server-name must not be empty")
	}
	selectedAgents := splitCSV(*agents)
	if _, err := agentinit.SelectedAgentSet(
		agentinit.SelectedAgents(selectedAgents),
		*antigravityServerName,
	); err != nil {
		return fmt.Errorf("validate init flags: %w", err)
	}
	permissions, parsedShellPermission, err := parseInitPermissions(
		*claudePermissions,
		*shellPermission,
	)
	if err != nil {
		return fmt.Errorf("parse init flags: %w", err)
	}
	var instructionsTarget agentinit.InstructionsTarget
	if *instructionsTargetFlag != "" {
		instructionsTarget, err = agentinit.ParseInstructionsTarget(*instructionsTargetFlag)
		if err != nil {
			return fmt.Errorf("parse init flags: %w", err)
		}
	}
	catalog, err := runnerCatalog()
	if err != nil {
		return fmt.Errorf("create runner catalog: %w", err)
	}
	scope, pointerInstructions, err := resolveInitInstructionsPointer(
		flags,
		*dir,
		*instructionsPointer,
		*newScope,
	)
	if err != nil {
		return err
	}
	if instructionsTarget != "" {
		if validateErr := validateInstructionsAgents(
			instructionsTarget,
			*agents,
		); validateErr != nil {
			return fmt.Errorf("validate init flags: %w", validateErr)
		}
	}
	var families aiprofile.Selection
	if *aiFamily != "" {
		families, err = parseInitAIFamilies(*aiFamily)
		if err != nil {
			return fmt.Errorf("select AI families: %w", err)
		}
	}
	overrides, err := catalog.CanonicalSelections(runnerModes)
	if err != nil {
		return fmt.Errorf("select runner modes: canonicalize runner mode overrides: %w", err)
	}
	overridden := make(map[string]struct{}, len(runnerModes))
	for _, selection := range runnerModes {
		overridden[selection.Name] = struct{}{}
	}
	recorded, err := readRecordedPolicy(scope)
	if err != nil {
		return fmt.Errorf("read the recorded policy: %w", err)
	}
	if validateErr := validateShellPermission(
		shell,
		parsedShellPermission,
	); validateErr != nil {
		return fmt.Errorf("validate init flags: %w", validateErr)
	}
	exclusions, err := newExclusionPlan(
		scope,
		recorded,
		*excludeMode,
		*exclude,
		flagWasSet(flags, "exclude"),
	)
	if err != nil {
		return fmt.Errorf("select skipped directories: %w", err)
	}
	questions, notices, err := initQuestionPlan{
		scope:              scope,
		agentsFlag:         *agents,
		agents:             agentinit.SelectedAgents(selectedAgents),
		catalog:            catalog,
		overriddenRunners:  overridden,
		recorded:           recorded,
		exclusions:         exclusions,
		betaTestAnswered:   flagWasSet(flags, "beta-test"),
		targetAnswered:     instructionsTarget != "",
		aiFamiliesAnswered: *aiFamily != "",
		shell:              shell,
		shellPermission:    parsedShellPermission,
		claudePermissions:  permissions,
		writeMCPConfig:     *writeMCPConfig,
		dryRun:             *dryRun,
	}.questions()
	if err != nil {
		return err
	}
	var kept questionnaire.Answers
	if *keepRecorded {
		var keptNotices []string
		kept, keptNotices, questions, err = questionnaire.KeepCurrent(questions)
		if err != nil {
			return fmt.Errorf("keep recorded answers: %w", err)
		}
		notices = append(notices, keptNotices...)
	}
	for _, notice := range notices {
		if writeErr := writeInitOutput(diagnosticOutput, "%s\n", notice); writeErr != nil {
			return writeErr
		}
	}
	renderer, advice := initRenderer(input, diagnosticOutput)
	if advice != "" && len(questions) > 0 {
		if writeErr := writeInitOutput(diagnosticOutput, "%s\n", advice); writeErr != nil {
			return writeErr
		}
	}
	answers, err := renderer.Ask(context.Background(), questions)
	if err != nil {
		return fmt.Errorf("ask init questions: %w", err)
	}
	maps.Copy(answers, kept)
	// The answers were given for the scope resolved before asking, and Apply
	// resolves it again; a scope that moved meanwhile would receive
	// permissions nobody confirmed for it.
	answeredScope, err := agentinit.ResolveInitScope(*dir, *newScope)
	if err != nil {
		return fmt.Errorf("resolve init scope: %w", err)
	}
	if answeredScope != scope {
		return fmt.Errorf(
			"the workspace scope changed from %s to %s while init was asking; run init again",
			scope,
			answeredScope,
		)
	}
	if values, asked := answers[betaTestQuestionID]; asked {
		*betaTest = values[0] == questionnaire.Yes
	}
	if values, asked := answers[instructionsTargetQuestionID]; asked {
		instructionsTarget = agentinit.InstructionsTarget(values[0])
	}
	if values, asked := answers[aiFamiliesQuestionID]; asked {
		families, err = aiprofile.ParseSelection(values)
		if err != nil {
			return fmt.Errorf("select AI families %v: %w", values, err)
		}
	}
	canonicalModes, err := answeredRunnerModes(catalog, overrides, answers)
	if err != nil {
		return fmt.Errorf("select runner modes: %w", err)
	}
	excluded, err := exclusions.exclusions(answers)
	if err != nil {
		return fmt.Errorf("select skipped directories: %w", err)
	}
	if values, asked := answers[shellQuestionID]; asked {
		shell = policy.Shell(values[0])
	}
	if shell == policy.ShellEnabled {
		if values, asked := answers[shellPermissionQuestionID]; asked {
			parsedShellPermission = agentinit.ShellPermission(values[0])
		}
	}
	if values, asked := answers[claudePermissionsQuestionID]; asked {
		permissions = agentinit.ClaudePermissionsNo
		if values[0] == questionnaire.Yes {
			permissions = agentinit.ClaudePermissionsYes
		}
	}
	requestedDirectory, err := filepath.Abs(*dir)
	if err != nil {
		return fmt.Errorf("resolve --dir for instructions target: %w", err)
	}
	targetDirectory, err := agentinit.InstructionsDirectory(
		scope,
		*dir,
		instructionsTarget,
	)
	if err != nil {
		return fmt.Errorf("resolve instructions target directory: %w", err)
	}
	if writeErr := writeInitOutput(
		diagnosticOutput,
		"Agent instructions target %s resolves to directory %s.\n",
		instructionsTarget,
		filepath.Clean(targetDirectory),
	); writeErr != nil {
		return writeErr
	}
	if filepath.Clean(targetDirectory) != filepath.Clean(requestedDirectory) {
		if writeErr := writeInitOutput(
			diagnosticOutput,
			"The instruction files are not in the directory --dir named (%s).\n",
			requestedDirectory,
		); writeErr != nil {
			return writeErr
		}
	}
	result, err := agentinit.Apply(
		agentinit.Options{
			Dir:                   *dir,
			NewScope:              *newScope,
			Agents:                selectedAgents,
			BetaTest:              *betaTest,
			PointerInstructions:   pointerInstructions,
			DryRun:                *dryRun,
			WriteMCPConfig:        *writeMCPConfig,
			AntigravityServerName: *antigravityServerName,
			InstructionsTarget:    instructionsTarget,
			AIFamilies:            families,
			RunnerModes:           canonicalModes,
			Exclude:               excluded,
			Shell:                 shell,
			ClaudePermissions:     permissions,
			ShellPermission:       parsedShellPermission,
		},
	)
	if err != nil {
		err = fmt.Errorf("apply agent instructions: %w", err)
	}
	if result.ScopeAboveDir {
		if writeErr := writeInitScopeReport(
			diagnosticOutput,
			result,
			requestedDirectory,
			*dryRun,
		); writeErr != nil {
			return errors.Join(err, writeErr)
		}
	}
	if err != nil {
		return err
	}
	for _, note := range result.Notes {
		if writeErr := writeInitOutput(diagnosticOutput, "%s\n", note); writeErr != nil {
			return writeErr
		}
	}
	return writeInitResult(resultOutput, result, *dryRun, *writeMCPConfig, families)
}

// initRenderer shows the questions as one keyboard-driven form when input and
// the diagnostic output are a terminal that can draw it, and as plain console
// questions everywhere else, the way init has always asked them. The advice
// names a terminal that shows the form when this one cannot.
func initRenderer(input io.Reader, output io.Writer) (questionnaire.Renderer, string) {
	inputFile, inputIsFile := input.(*os.File)
	outputFile, outputIsFile := output.(*os.File)
	if !inputIsFile || !outputIsFile {
		return console.New(input, output), ""
	}
	support := form.Detect(inputFile, outputFile)
	if support.Form {
		return form.New(inputFile, outputFile, "just-mcp-work init"), ""
	}
	return console.New(input, output), support.Advice
}

func resolveInitInstructionsPointer(
	flags *flag.FlagSet,
	dir string,
	requested bool,
	newScope bool,
) (string, bool, error) {
	scope, err := agentinit.ResolveInitScope(dir, newScope)
	if err != nil {
		return "", false, fmt.Errorf("resolve init scope: %w", err)
	}
	if flagWasSet(flags, "instructions-pointer") {
		return scope, requested, nil
	}
	recorded, known, err := agentinit.ReadRecordedInstructionsPointer(scope)
	if err != nil {
		return "", false, fmt.Errorf("read current instruction-block mode: %w", err)
	}
	if known {
		return scope, recorded, nil
	}
	return scope, requested, nil
}

// flagWasSet reports whether the command line named the flag, so a flag whose
// omission means "ask" or "keep the recorded choice" can tell omission from an
// explicit value equal to its zero value.
func flagWasSet(flags *flag.FlagSet, name string) bool {
	set := false
	flags.Visit(func(visited *flag.Flag) {
		if visited.Name == name {
			set = true
		}
	})
	return set
}

func writeInitScopeReport(
	output io.Writer,
	result agentinit.Result,
	requestedDirectory string,
	dryRun bool,
) error {
	if err := writeInitOutput(
		output,
		"The workspace root is %s, not the directory --dir named (%s).\n",
		result.Scope,
		requestedDirectory,
	); err != nil {
		return err
	}
	if len(result.OutsideDir) == 0 {
		return nil
	}
	header := "Files written outside --dir:"
	if dryRun {
		header = "Files to be written outside --dir:"
	}
	if err := writeInitOutput(output, "%s\n", header); err != nil {
		return err
	}
	for _, path := range result.OutsideDir {
		if err := writeInitOutput(output, "  %s\n", path); err != nil {
			return err
		}
	}
	return nil
}

func writeInitResult(
	output io.Writer,
	result agentinit.Result,
	dryRun bool,
	writeMCPConfig bool,
	families aiprofile.Selection,
) error {
	if dryRun {
		for _, diff := range result.Diffs {
			if writeErr := writeInitOutput(output, "%s", diff); writeErr != nil {
				return writeErr
			}
		}
		return nil
	}
	if len(result.Paths) == 0 {
		if err := writeInitOutput(output, "Agent instructions are already up to date.\n"); err != nil {
			return err
		}
	} else {
		for _, path := range result.Paths {
			if writeErr := writeInitOutput(output, "Updated %s\n", path); writeErr != nil {
				return writeErr
			}
		}
	}
	if writeMCPConfig {
		return writeInitOutput(
			output,
			"Restart Codex or your MCP client to load updated server configuration.\n",
		)
	}
	snippet, snippetErr := agentinit.MCPConfigSnippet(result.Scope, families)
	if snippetErr != nil {
		return fmt.Errorf("build MCP config snippet: %w", snippetErr)
	}
	if writeErr := writeInitOutput(
		output,
		"\nPaste this local MCP configuration if your agent does not discover it automatically:\n",
	); writeErr != nil {
		return writeErr
	}
	return writeInitOutput(output, "%s", snippet)
}

// parseInitAIFamilies reads the --ai value, which names as many families as the
// workspace declares, separated the same way the console answer is.
func parseInitAIFamilies(value string) (aiprofile.Selection, error) {
	families, err := aiprofile.ParseSelection(console.SplitAnswerTokens(value))
	if err != nil {
		return nil, fmt.Errorf("parse AI families %q: %w", value, err)
	}
	return families, nil
}

// defaultAIFamilies is offered when no usable selection is recorded: every
// client this product generates a configuration for is declared.
func defaultAIFamilies() aiprofile.Selection {
	return aiprofile.Declarable()
}

func writeInitOutput(output io.Writer, format string, arguments ...any) error {
	if _, err := fmt.Fprintf(output, format, arguments...); err != nil {
		return fmt.Errorf("write init output: %w", err)
	}
	return nil
}

func currentModesForCatalog(
	catalog *runner.Catalog,
	selections []runner.Selection,
) (map[string]runner.Mode, bool, error) {
	requests := catalog.PermissionRequests()
	byName := make(map[string]runner.PermissionRequest, len(requests))
	for _, request := range requests {
		byName[request.Name] = request
	}
	current := make(map[string]runner.Mode, len(requests))
	changed := len(selections) != len(requests)
	for _, selection := range selections {
		request, registered := byName[selection.Name]
		if !registered {
			changed = true
			continue
		}
		if _, supported := findRequestedMode(request, string(selection.Mode)); !supported {
			return nil, false, fmt.Errorf(
				"runner %q has unsupported current mode %q",
				selection.Name,
				selection.Mode,
			)
		}
		current[selection.Name] = selection.Mode
	}
	if len(current) != len(requests) {
		changed = true
	}
	return current, changed, nil
}

func findRequestedMode(request runner.PermissionRequest, value string) (runner.Mode, bool) {
	for _, choice := range request.Choices {
		if value == string(choice.Mode) {
			return choice.Mode, true
		}
	}
	return "", false
}

func requestModeNames(request runner.PermissionRequest) string {
	names := make([]string, 0, len(request.Choices))
	for _, choice := range request.Choices {
		names = append(names, string(choice.Mode))
	}
	return strings.Join(names, ", ")
}

func familyNames(families []aiprofile.Family) []string {
	names := make([]string, 0, len(families))
	for _, family := range families {
		names = append(names, string(family))
	}
	return names
}

// initAIFlagValues documents --ai the way it is answered: one family, or
// several separated by commas.
func initAIFlagValues() string {
	names := familyNames(aiprofile.Declarable())
	return strings.Join(names, "|") + "|" + strings.Join(names, ",")
}

func printUsage(output io.Writer) error {
	if _, err := fmt.Fprintln(output, "Usage: just-mcp-work <command> [options]"); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}
	if _, err := fmt.Fprintln(output, "\nCommands:"); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}
	if _, err := fmt.Fprintln(
		output,
		"  serve           Start the local STDIO MCP server",
	); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}
	if _, err := fmt.Fprintln(
		output,
		"  init            Add managed task-server instructions for coding agents",
	); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}
	if _, err := fmt.Fprintln(
		output,
		"  doctor          Check workspace startup without serving",
	); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}
	if _, err := fmt.Fprintln(output, "  version         Print version and commit"); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}
	return nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// durationEnvOr returns the duration in the environment variable name, or
// fallback when the variable is empty. Any other value is an error.
func durationEnvOr(name string, fallback time.Duration) (time.Duration, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration such as 90s, 15m or 720h, got %q", name, value)
	}
	return duration, nil
}

// unlessFlagSet returns err, which rejects the default of a flag, unless the
// command line gives the flag a value of its own.
func unlessFlagSet(flags *flag.FlagSet, name string, err error) error {
	if flagWasSet(flags, name) {
		return nil
	}
	return err
}

func splitCSV(value string) []string {
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}
