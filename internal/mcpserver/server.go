// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package mcpserver exposes workspace tasks through the local STDIO MCP transport.
package mcpserver

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/palchukovsky/just-mcp-work/internal/agentinit"
	"github.com/palchukovsky/just-mcp-work/internal/aiprofile"
	"github.com/palchukovsky/just-mcp-work/internal/executor"
	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runmanager"
	"github.com/palchukovsky/just-mcp-work/internal/runner"
	"github.com/palchukovsky/just-mcp-work/internal/runstats"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
	"github.com/palchukovsky/just-mcp-work/internal/updatecheck"
	"github.com/palchukovsky/just-mcp-work/internal/version"
	"github.com/palchukovsky/just-mcp-work/internal/workspace"
	"github.com/palchukovsky/just-mcp-work/internal/writescope"
)

// The shell tools: registered only when the workspace policy enables the
// shell, refused by name when it disables it.
const (
	defineShellBlockTool  = "define_shell_block"
	runShellCommandTool   = "run_shell_command"
	startShellCommandTool = "start_shell_command"
)

func listTasksDescription() string {
	return "List tasks for one project. Ask for the tasks you need, not the catalog: " +
		"use names, name_prefix, or query. Task IDs stay valid; do not list them again."
}

// shellTargetDescription is what both shell tools say about choosing what runs.
const shellTargetDescription = "Pass exactly one of command and block_id from " +
	"define_shell_block. A block_id takes no working_directory; an argv block takes arguments as " +
	"its full argv, the block's own argv first."

// runShellCommandDescription describes the ad-hoc escape hatch of this server.
func runShellCommandDescription() string {
	return "Run a long or noisy ad-hoc command whose output you will likely not read; run any other " +
		"in a normal shell. Never run a task withheld by a runner mode through this or another shell " +
		"path; prefer run_task/start_task for a discovered one. " +
		"A running receipt is normal: follow its run_id; do not retry. " +
		shellTargetDescription +
		" stdout_format=json returns stdout_json or stdout_json_error for completed output up " +
		"to 65536 bytes."
}

func startShellCommandDescription() string {
	return "Start a long or noisy ad-hoc command asynchronously; run any whose output you will read " +
		"in a normal shell. Never run a task withheld by a runner mode through this or another shell " +
		"path. Nothing reports completion of the run_id it returns: call wait_run before you end " +
		"your turn. " + shellTargetDescription
}

// defaultTimeoutDescription tells a caller, before the launch, the limit a run
// gets when the call sets none: nothing else shows it the server's settings.
func defaultTimeoutDescription(config Config) string {
	if config.TimeoutUnlimited {
		return " Default task_timeout_ms: 0, unlimited."
	}
	return fmt.Sprintf(" Default task_timeout_ms: %d.", config.Timeout.Milliseconds())
}

// Config controls server-side execution defaults.
//
//nolint:govet // Field order groups process settings before the logger dependency.
type Config struct {
	// Shell is the workspace policy's shell mode; New accepts only
	// policy.ShellEnabled and policy.ShellDisabled, with no default.
	Shell policy.Shell
	// ShellPermission is the recorded answer on running shell commands without a
	// client confirmation. Only agentinit.ShellPermissionAllow lets a call set env.
	ShellPermission  agentinit.ShellPermission
	BetaTest         bool
	AgentGuidePath   string
	AIProfile        aiprofile.Profile
	Timeout          time.Duration
	TimeoutUnlimited bool
	// SyncDeadline must not be negative; zero uses the default synchronous wait of one minute.
	// New cuts a longer one to the 110 seconds one call may last and logs that.
	SyncDeadline time.Duration
	// Retention must not be negative; zero uses the default retention of 72 hours.
	Retention time.Duration
	// Grace must not be negative; zero uses the default process stop grace of two seconds.
	Grace   time.Duration
	Logger  *slog.Logger
	Updates *updatecheck.Checker
}

// Server owns MCP handlers and their workspace dependencies.
type Server struct {
	prepared          *mcp.Server
	resolveWriteScope func(string, []string, []string) (writescope.Scope, error)
	workspace         *workspace.Registry
	runners           *runner.Registry
	store             *runstore.Store
	manager           *runmanager.Manager
	stats             *runstats.Collector
	updates           *updatecheck.Checker
	config            Config

	shellBlocks   map[string]shellBlock
	shellBlocksMu sync.Mutex
	// listDiscoveryTimeout bounds each runner call in list_tasks and list_projects.
	listDiscoveryTimeout time.Duration
	// maxCallWait bounds how long one call launches its run and waits for it.
	maxCallWait time.Duration
}

// New creates an MCP server facade.
//
//nolint:gocyclo // Each constructor branch keeps one configuration invariant explicit.
func New(
	workspaceRegistry *workspace.Registry,
	runners *runner.Registry,
	store *runstore.Store,
	config Config,
) (*Server, error) {
	if _, err := policy.ParseShell(string(config.Shell)); err != nil {
		return nil, fmt.Errorf("validate Config.Shell: %w", err)
	}
	if workspaceRegistry == nil || runners == nil || store == nil {
		return nil, fmt.Errorf("workspace registry, runner registry, and run store are required")
	}
	if workspaceRegistry.Root() != store.Root() {
		return nil, fmt.Errorf(
			"workspace registry root %q does not match run store root %q",
			workspaceRegistry.Root(),
			store.Root(),
		)
	}
	if workspaceRegistry.WorktreeRoot() != store.WorktreeRoot() {
		return nil, fmt.Errorf(
			"workspace registry worktree root %q does not match run store worktree root %q",
			workspaceRegistry.WorktreeRoot(),
			store.WorktreeRoot(),
		)
	}
	profile, err := aiprofile.Canonical(config.AIProfile)
	if err != nil {
		return nil, fmt.Errorf("validate AI profile: %w", err)
	}
	config.AIProfile = profile
	if err := validateTaskTimeout(config); err != nil {
		return nil, err
	}
	if config.Timeout == 0 && !config.TimeoutUnlimited {
		config.Timeout = 15 * time.Minute
	}
	if config.TimeoutUnlimited {
		config.Timeout = 0
	}
	if config.Retention < 0 {
		return nil, fmt.Errorf("Config.Retention must not be negative, got %s", config.Retention)
	}
	if config.Retention == 0 {
		config.Retention = 72 * time.Hour
	}
	if config.Grace < 0 {
		return nil, fmt.Errorf("Config.Grace must not be negative, got %s", config.Grace)
	}
	if config.Grace == 0 {
		config.Grace = 2 * time.Second
	}
	if config.SyncDeadline < 0 {
		return nil, fmt.Errorf("Config.SyncDeadline must not be negative, got %s", config.SyncDeadline)
	}
	if config.SyncDeadline == 0 {
		config.SyncDeadline = time.Minute
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	if config.SyncDeadline > maxCallWait {
		config.Logger.Warn(
			"the synchronous wait is longer than one call may last and is cut",
			"sync_deadline",
			config.SyncDeadline,
			"longest_call",
			maxCallWait,
		)
		config.SyncDeadline = maxCallWait
	}
	if config.Updates == nil {
		config.Updates = updatecheck.New(
			updatecheck.Config{
				// The version does not depend on the tree, so all of them share one check.
				StatePath:      filepath.Join(store.Home(), "version.json"),
				CurrentVersion: version.Current(),
				Logger:         config.Logger,
			},
		)
	}
	// The servers of other trees clean this one by the recorded value.
	if err := store.RecordRetention(config.Retention); err != nil {
		return nil, fmt.Errorf("record Config.Retention: %w", err)
	}
	stats := runstats.New(store)
	return &Server{
		workspace:            workspaceRegistry,
		runners:              runners,
		store:                store,
		manager:              runmanager.New(stats.Invalidate, runmanager.MaxConcurrentRuns),
		stats:                stats,
		updates:              config.Updates,
		config:               config,
		shellBlocks:          make(map[string]shellBlock),
		listDiscoveryTimeout: discoveryDeadline,
		maxCallWait:          maxCallWait,
		resolveWriteScope:    writescope.Resolve,
	}, nil
}

func validateTaskTimeout(config Config) error {
	if config.Timeout < 0 {
		return fmt.Errorf("task timeout must not be negative")
	}
	if !config.TimeoutUnlimited && config.Timeout > 0 && config.Timeout < time.Millisecond {
		return fmt.Errorf("task timeout must be zero or at least 1ms")
	}
	return nil
}

func shutdownBudget(grace time.Duration) time.Duration {
	return 2*grace + time.Second
}

// Prepare constructs the SDK server and its instructions before serving. It is
// idempotent and must be called before Run to report construction as startup.
func (s *Server) Prepare() error {
	if s.prepared != nil {
		return nil
	}
	server, err := s.newMCPServer()
	if err != nil {
		return err
	}
	s.prepared = server
	return nil
}

// Run serves only STDIO MCP traffic. Logs are handled by the configured logger.
func (s *Server) Run(ctx context.Context) error {
	s.updates.Start(ctx)
	defer s.updates.Close()
	var once sync.Once
	done := make(chan struct{})
	begin := func() {
		once.Do(func() {
			go func() {
				defer close(done)
				shutdownCtx, cancel := context.WithTimeout(
					context.Background(),
					shutdownBudget(s.config.Grace),
				)
				defer cancel()
				s.manager.Shutdown(shutdownCtx)
			}()
		})
	}
	defer func() {
		begin()
		<-done
	}()
	if err := s.Prepare(); err != nil {
		return err
	}
	return runStdio(ctx, s.prepared, s.config.Logger, begin)
}

func runStdio(
	ctx context.Context,
	server *mcp.Server,
	logger *slog.Logger,
	begin func(),
) error {
	stop := context.AfterFunc(ctx, begin)
	defer stop()
	var stdinEOF atomic.Bool
	transport := &mcp.IOTransport{
		Reader: shutdownReader{ReadCloser: os.Stdin, begin: begin, eof: &stdinEOF},
		Writer: nopCloserWriter{Writer: os.Stdout},
	}
	if err := server.Run(ctx, transport); err != nil {
		if isClientCloseError(stdinEOF.Load(), err) {
			logger.Info("session ended after the client closed its input", "error", err)
			return nil
		}
		return fmt.Errorf("run MCP transport: %w", err)
	}
	return nil
}

func isClientCloseError(stdinEOF bool, err error) bool {
	// go-sdk v1.6.1 uses this code for jsonrpc2.ErrServerClosing.
	const serverClosingCode = -32004
	var wireError *jsonrpc.Error
	return stdinEOF && errors.As(err, &wireError) && wireError.Code == serverClosingCode
}

// Wrap the reader because the SDK connection carries unexported hooks.
type shutdownReader struct {
	io.ReadCloser
	begin func()
	eof   *atomic.Bool
}

func (r shutdownReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		r.eof.Store(true)
	}
	if err != nil {
		r.begin()
	}
	//nolint:wrapcheck // The SDK must receive the original read error unchanged.
	return n, err
}

type nopCloserWriter struct {
	io.Writer
}

func (nopCloserWriter) Close() error {
	return nil
}

func (s *Server) newMCPServer() (*mcp.Server, error) {
	instructions, err := agentinit.Prompt(
		s.config.AIProfile,
		s.config.BetaTest,
		s.config.AgentGuidePath,
		s.config.Shell,
	)
	if err != nil {
		return nil, fmt.Errorf("generate server instructions: %w", err)
	}
	server := mcp.NewServer(
		&mcp.Implementation{Name: "just-mcp-work", Version: version.Current().Display()},
		&mcp.ServerOptions{
			Instructions: instructions,
			Logger:       s.config.Logger,
		},
	)
	parameters := make(toolParameters)
	server.AddReceivingMiddleware(parameters.explainUnknown)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "list_projects",
			Description: "List task projects.",
		},
		recoverTool(withUpdateNotification(s, s.listProjects)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "list_tasks",
			Description: listTasksDescription(),
		},
		recoverTool(withUpdateNotification(s, s.listTasks)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name: "run_task",
			Description: "Run a discovered task. Arguments are positional; declared parameters reject " +
				"name=value, but a variadic one takes KEY=value items. A running receipt is normal: " +
				"follow its run_id; do not start the task again." +
				defaultTimeoutDescription(s.config),
		},
		recoverTool(withUpdateNotification(s, s.runTask)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name: "start_task",
			Description: "Start a discovered task asynchronously. Arguments are positional; declared " +
				"parameters reject name=value, but a variadic one takes KEY=value items. Prefer it for long " +
				"check/verify gates. Nothing reports completion of the run_id it returns: call wait_run " +
				"before you end your turn; do not start the task again." +
				defaultTimeoutDescription(s.config),
		},
		recoverTool(withUpdateNotification(s, s.startTask)),
	)
	switch s.config.Shell {
	case policy.ShellEnabled:
		addTool(
			parameters,
			server,
			&mcp.Tool{
				Name:        defineShellBlockTool,
				Description: defineShellBlockDescription(),
			},
			recoverTool(withUpdateNotification(s, s.defineShellBlock)),
		)
		addTool(
			parameters,
			server,
			&mcp.Tool{
				Name:        runShellCommandTool,
				Description: runShellCommandDescription() + defaultTimeoutDescription(s.config),
			},
			recoverTool(withUpdateNotification(s, s.runShellCommand)),
		)
		addTool(
			parameters,
			server,
			&mcp.Tool{
				Name:        startShellCommandTool,
				Description: startShellCommandDescription() + defaultTimeoutDescription(s.config),
			},
			recoverTool(withUpdateNotification(s, s.startShellCommand)),
		)
	case policy.ShellDisabled:
		server.AddReceivingMiddleware(refuseShellTools)
	}
	addTool(
		parameters,
		server,
		&mcp.Tool{Name: "get_run", Description: "Get a run's full record and log file paths."},
		recoverTool(withUpdateNotification(s, s.getRun)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "get_run_logs",
			Description: "Read a stdout or stderr log page.",
		},
		recoverTool(withUpdateNotification(s, s.getRunLogs)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "search_run_logs",
			Description: searchRunLogsDescription(),
		},
		recoverTool(withUpdateNotification(s, s.searchRunLogs)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "get_run_status",
			Description: "Get a run snapshot.",
		},
		recoverTool(withUpdateNotification(s, s.getRunStatus)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "wait_run",
			Description: "Wait for a run, up to 110 s a call; repeat while it answers running.",
		},
		recoverTool(withUpdateNotification(s, s.waitRun)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "stop_run",
			Description: "Stop a run owned by this server.",
		},
		recoverTool(withUpdateNotification(s, s.stopRun)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "list_runs",
			Description: "List recent runs.",
		},
		recoverTool(withUpdateNotification(s, s.listRuns)),
	)
	addTool(
		parameters,
		server,
		&mcp.Tool{
			Name:        "version_status",
			Description: "Check for updates.",
		},
		recoverTool(s.versionStatus),
	)
	return server, nil
}

// refuseShellTools answers a tools/call of a shell tool, which a disabled
// shell leaves unregistered, with the SDK's own unknown-tool error form and a
// message naming the policy. Every other request reaches next untouched.
func refuseShellTools(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		shellTools := []string{defineShellBlockTool, runShellCommandTool, startShellCommandTool}
		call, ok := req.(*mcp.CallToolRequest)
		if ok && slices.Contains(shellTools, call.Params.Name) {
			return nil, &jsonrpc.Error{
				Code:    jsonrpc.CodeInvalidParams,
				Message: shellDisabledMessage(call.Params.Name),
			}
		}
		return next(ctx, method, req)
	}
}

// shellDisabledMessage refuses what only an enabled shell gives the caller.
func shellDisabledMessage(what string) string {
	return what + ` is unavailable: the workspace policy sets "shell": "disabled"`
}

type versionStatusInput struct{}

func (s *Server) versionStatus(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	_ versionStatusInput,
) (*mcp.CallToolResult, updatecheck.Status, error) {
	return nil, s.updates.CheckNow(ctx), nil
}

//nolint:govet // Field order follows the MCP request shape.
type listProjectsInput struct {
	Path          *string  `json:"path,omitempty" jsonschema:"root-relative or absolute; default ."`
	MaxDepth      *int     `json:"max_depth,omitempty" jsonschema:"depth; default 1, -1 unlimited"`
	Runners       []string `json:"runners,omitempty"`
	IncludeHidden *bool    `json:"include_hidden,omitempty" jsonschema:"hidden; default false"`
}

//nolint:govet // Field order follows the stable MCP JSON response shape.
type projectOutput struct {
	RelPath  string            `json:"rel_path"`
	Runners  []string          `json:"runners"`
	Status   string            `json:"status"`
	Errors   map[string]string `json:"errors,omitempty"`
	Warnings map[string]string `json:"warnings,omitempty"`
	Worktree *Worktree         `json:"worktree,omitempty" jsonschema:"linked git worktree metadata"`
}

// Worktree identifies a project as a linked Git worktree.
type Worktree struct {
	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	MainCheckout string `json:"main_checkout" jsonschema:"main checkout path, named like rel_path; <outside-workspace>, outside the tree this row was found in; or <bare-repository>"`
}

//nolint:govet,lll // Field order follows the stable MCP JSON response shape; the schema help text is one string per field.
type listProjectsOutput struct {
	Projects        []projectOutput     `json:"projects"`
	Root            string              `json:"root" jsonschema:"server root: the directory rel_path . names"`
	RestOfWorkspace string              `json:"rest_of_workspace,omitempty" jsonschema:"the server root is only a part of this directory; pass it as path to list the rest, whose rel_path is absolute"`
	AppliedFilter   appliedFilterOutput `json:"applied_filter"`
	Error           *toolError          `json:"error,omitempty"`
}

//nolint:govet // Field order follows the stable MCP JSON response shape.
type appliedFilterOutput struct {
	Path            string           `json:"path"`
	MaxDepth        int              `json:"max_depth"`
	Runners         []string         `json:"runners"`
	IncludeHidden   bool             `json:"include_hidden"`
	DefaultsApplied []string         `json:"defaults_applied"`
	Pruned          workspace.Pruned `json:"pruned"`
}

func (s *Server) listProjects(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input listProjectsInput,
) (*mcp.CallToolResult, listProjectsOutput, error) {
	filter, applied := projectFilter(input)
	filter.CallDeadline = runner.Deadline{Timeout: s.listDiscoveryTimeout}
	output := listProjectsOutput{
		Root:            s.workspace.Root(),
		RestOfWorkspace: s.workspace.RestRoot(),
	}
	projects, pruned, err := s.workspace.Discover(ctx, filter)
	if err != nil {
		output.Error = newToolError(err)
		return toolErrorResult(err), output, nil
	}
	applied.Pruned = pruned
	output.AppliedFilter = applied
	output.Projects = make([]projectOutput, 0, len(projects))
	for _, project := range projects {
		output.Projects = append(
			output.Projects,
			projectOutput{
				RelPath:  project.RelPath,
				Runners:  project.Runners,
				Status:   project.Status,
				Errors:   project.Errors,
				Warnings: project.Warnings,
				Worktree: worktreeOutput(project.Worktree),
			},
		)
	}
	return nil, output, nil
}

func worktreeOutput(worktree *workspace.Worktree) *Worktree {
	if worktree == nil {
		return nil
	}
	return &Worktree{MainCheckout: worktree.MainCheckout}
}

func projectFilter(input listProjectsInput) (workspace.Filter, appliedFilterOutput) {
	filter := workspace.Filter{Runners: append([]string(nil), input.Runners...)}
	applied := appliedFilterOutput{Runners: append([]string{}, input.Runners...)}
	if input.Path == nil {
		filter.Path = "."
		applied.Path = "."
		applied.DefaultsApplied = append(applied.DefaultsApplied, "path")
	} else {
		filter.Path = *input.Path
		applied.Path = *input.Path
	}
	if input.MaxDepth == nil {
		filter.MaxDepth = 1
		applied.MaxDepth = 1
		applied.DefaultsApplied = append(applied.DefaultsApplied, "max_depth")
	} else {
		filter.MaxDepth = *input.MaxDepth
		applied.MaxDepth = *input.MaxDepth
	}
	if input.Runners == nil {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "runners")
	}
	if input.IncludeHidden == nil {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "include_hidden")
	} else {
		filter.IncludeHidden = *input.IncludeHidden
		applied.IncludeHidden = *input.IncludeHidden
	}
	return filter, applied
}

// Task selectors and response modes of list_tasks. The defaults keep the
// response of a request that names none of them exactly as it was before
// server-side task filtering existed.
const (
	taskVisibilityAll     = "all"
	taskVisibilityPublic  = "public"
	taskVisibilityPrivate = "private"
	taskDetailFull        = "full"
	taskDetailCompact     = "compact"
	taskListDefaultLimit  = 50
	runListDefaultLimit   = 20
	maxListLimit          = 200
)

//nolint:govet,lll // Field order follows the MCP request shape; the schema help text is one string per field.
type listTasksInput struct {
	ProjectPath     string   `json:"project_path" jsonschema:"workspace-relative or absolute; \".\" is the root; rel_path from list_projects"`
	Runner          string   `json:"runner,omitempty"`
	Names           []string `json:"names,omitempty"`
	NamePrefix      string   `json:"name_prefix,omitempty"`
	Query           string   `json:"query,omitempty"`
	Visibility      string   `json:"visibility,omitempty" jsonschema:"default all"`
	Detail          string   `json:"detail,omitempty" jsonschema:"compact (default) or full"`
	IncludeStats    *bool    `json:"include_stats,omitempty"`
	IncludeMetadata *bool    `json:"include_metadata,omitempty"`
	Limit           *int     `json:"limit,omitempty" jsonschema:"default 50; max 200"`
	Cursor          string   `json:"cursor,omitempty"`
}

//nolint:govet // Field order follows the stable MCP JSON response shape.
type listTasksOutput struct {
	Tasks []taskOutput `json:"tasks"`
	// Errors and Warnings explain a runner that contributes no task here, so
	// the caller does not have to fall back to list_projects to learn why.
	Errors        map[string]string       `json:"errors,omitempty"`
	Warnings      map[string]string       `json:"warnings,omitempty"`
	AppliedFilter appliedTaskFilterOutput `json:"applied_filter"`
	Truncated     bool                    `json:"truncated,omitempty"`
	NextCursor    string                  `json:"next_cursor,omitempty"`
	Error         *toolError              `json:"error,omitempty"`
}

// taskOutput keeps the field order and the JSON names of runner.Task, and adds
// the run statistics. The fields are listed explicitly because a compact
// listing omits some of them.
//
//nolint:govet // Field order follows the stable MCP JSON task response shape.
type taskOutput struct {
	ID          string              `json:"task_id"`
	Runner      string              `json:"runner"`
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Params      []runner.Param      `json:"parameters,omitempty"`
	Private     bool                `json:"private"`
	Meta        map[string]any      `json:"metadata,omitempty"`
	Stats       *runstats.Aggregate `json:"stats,omitempty"`
}

//nolint:govet // Field order follows the stable MCP JSON response shape.
type appliedTaskFilterOutput struct {
	ProjectPath     string     `json:"project_path"`
	Runner          string     `json:"runner"`
	Names           []string   `json:"names"`
	NamePrefix      string     `json:"name_prefix"`
	Query           string     `json:"query"`
	Visibility      string     `json:"visibility"`
	Detail          string     `json:"detail"`
	IncludeStats    bool       `json:"include_stats"`
	IncludeMetadata bool       `json:"include_metadata"`
	DefaultsApplied []string   `json:"defaults_applied"`
	Discovered      int        `json:"discovered"`
	Returned        int        `json:"returned"`
	Pruned          taskPruned `json:"pruned"`
	// UnknownNames lists requested exact names absent from every discovered task.
	// Runner and visibility removals are reported by Pruned instead.
	UnknownNames []string `json:"unknown_names,omitempty"`
}

// taskPruned counts the discovered tasks each filter stage removed. The stages
// run in field order, so a task removed by one is not counted again by another.
type taskPruned struct {
	Runner     int `json:"runner"`
	Visibility int `json:"visibility"`
	Name       int `json:"name"`
}

// taskFilter is the validated task-level selection of one list_tasks request.
type taskFilter struct {
	// names is nil unless the caller asked for exact names. It holds both the
	// task names and the fully qualified task IDs the caller may have used.
	names           map[string]struct{}
	namePrefix      string
	query           string
	visibility      string
	compact         bool
	includeStats    bool
	includeMetadata bool
}

func (s *Server) listTasks(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input listTasksInput,
) (*mcp.CallToolResult, listTasksOutput, error) {
	filter, applied, err := resolveTaskFilter(input)
	if err != nil {
		return toolErrorResult(err), listTasksOutput{
			AppliedFilter: applied,
			Error:         newToolError(err),
		}, nil
	}
	limit, err := listLimit(input.Limit, taskListDefaultLimit)
	if err == nil && input.Runner != "" {
		_, err = s.runners.Lookup(input.Runner)
	}
	if err != nil {
		return toolErrorResult(err), listTasksOutput{
			AppliedFilter: applied,
			Error:         newToolError(err),
		}, nil
	}
	s.repairTerminalMetadata()
	project, err := s.workspace.Find(
		ctx,
		input.ProjectPath,
		runner.Deadline{Timeout: s.listDiscoveryTimeout},
	)
	if err != nil {
		return toolErrorResult(err), listTasksOutput{
			AppliedFilter: applied,
			Error:         newToolError(err),
		}, nil
	}
	result := listTasksOutput{Errors: project.Errors}
	if input.Runner != "" {
		result.Errors = selectIssues(project.Errors, s.runners, func(name string) bool {
			return name == input.Runner
		})
	}
	selected := s.selectTasks(project, input.Runner, filter, input.Cursor, limit, &applied)
	result.Warnings = s.listingWarnings(project, input.Runner, filter, selected, applied)
	if input.Cursor != "" && !selected.cursorFound {
		cursorErr := fmt.Errorf("unknown task cursor %q", input.Cursor)
		applied.Returned = 0
		result.AppliedFilter = applied
		result.Error = newToolError(cursorErr)
		return toolErrorResult(cursorErr), result, nil
	}
	result.Tasks = selected.tasks
	applied.Returned = len(result.Tasks)
	if selected.truncated {
		result.Truncated = true
		result.NextCursor = selected.nextCursor
	}
	result.AppliedFilter = applied
	return nil, result, nil
}

// selectIssues keeps issues of the wanted runners and all issues whose keys are
// not registered runner names. It excludes only issues owned by other runners.
func selectIssues(
	issues map[string]string,
	runners *runner.Registry,
	wanted func(runnerName string) bool,
) map[string]string {
	selected := make(map[string]string)
	for name, issue := range issues {
		_, isRunner := runners.Get(name)
		if isRunner && !wanted(name) {
			continue
		}
		selected[name] = issue
	}
	if len(selected) == 0 {
		return nil
	}
	return selected
}

// listingWarnings returns the warnings that explain this listing. A runner's
// own warning is left out when the request found all it asked for in other
// runners. An unavailable task is named only when the request singles it out,
// or when there is nothing else to show.
func (s *Server) listingWarnings(
	project workspace.Project,
	runnerName string,
	filter taskFilter,
	selected selectedTaskPage,
	applied appliedTaskFilterOutput,
) map[string]string {
	answered := filter.narrowsNames() && len(selected.runners) > 0 && len(applied.UnknownNames) == 0
	warnings := selectIssues(project.Warnings, s.runners, func(name string) bool {
		if runnerName != "" && name != runnerName {
			return false
		}
		_, contributes := selected.runners[name]
		return contributes || !answered
	})
	if runnerName == "" && !filter.narrowsNames() && len(selected.runners) > 0 {
		return warnings
	}
	for _, name := range project.Runners {
		reasons := unavailableTaskReasons(project.Tasks[name], filter)
		if len(reasons) == 0 || (runnerName != "" && name != runnerName) {
			continue
		}
		if warnings == nil {
			warnings = make(map[string]string)
		}
		if own := warnings[name]; own != "" {
			reasons = append([]string{own}, reasons...)
		}
		warnings[name] = strings.Join(reasons, "\n")
	}
	return warnings
}

// unavailableTaskReasons returns why each selected unavailable task cannot start.
func unavailableTaskReasons(tasks []runner.Task, filter taskFilter) []string {
	var reasons []string
	for _, task := range tasks {
		if task.Unavailable != "" && filter.visible(task) && filter.selects(task) {
			reasons = append(reasons, task.Unavailable)
		}
	}
	return reasons
}

type selectedTaskPage struct {
	// runners names the runners with a selected task on any page.
	runners     map[string]struct{}
	nextCursor  string
	tasks       []taskOutput
	cursorFound bool
	truncated   bool
}

// selectTasks applies the runner filter and task selectors over the complete
// catalog, and builds task output only for the requested page. It records in
// applied what the filters removed and which requested name matched nothing.
func (s *Server) selectTasks(
	project workspace.Project,
	runnerName string,
	filter taskFilter,
	cursor string,
	limit int,
	applied *appliedTaskFilterOutput,
) selectedTaskPage {
	matched := make(map[string]struct{}, len(filter.names))
	selected := selectedTaskPage{
		runners:     make(map[string]struct{}),
		tasks:       make([]taskOutput, 0, min(limit, discoveredTaskCount(project))),
		cursorFound: cursor == "",
	}
	for _, name := range project.Runners {
		for _, task := range project.Tasks[name] {
			if task.Unavailable != "" {
				continue
			}
			applied.Discovered++
			filter.recordExactMatches(task, matched)
			if runnerName != "" && name != runnerName {
				applied.Pruned.Runner++
				continue
			}
			if !filter.visible(task) {
				applied.Pruned.Visibility++
				continue
			}
			if !filter.selects(task) {
				applied.Pruned.Name++
				continue
			}
			selected.runners[name] = struct{}{}
			if !selected.cursorFound {
				if task.ID == cursor {
					selected.cursorFound = true
				}
				continue
			}
			if len(selected.tasks) == limit {
				selected.truncated = true
				continue
			}
			selected.tasks = append(selected.tasks, s.taskOutput(project.RelPath, task, filter))
			selected.nextCursor = task.ID
		}
	}
	for _, name := range applied.Names {
		if _, found := matched[name]; !found {
			applied.UnknownNames = append(applied.UnknownNames, name)
		}
	}
	return selected
}

func discoveredTaskCount(project workspace.Project) int {
	total := 0
	for _, name := range project.Runners {
		total += len(project.Tasks[name])
	}
	return total
}

// visible answers the visibility selector. Task privacy is reported by the
// runner, so this filter never has to look at a task name.
func (f taskFilter) visible(task runner.Task) bool {
	switch f.visibility {
	case taskVisibilityPublic:
		return !task.Private
	case taskVisibilityPrivate:
		return task.Private
	default:
		return true
	}
}

// recordExactMatches records every requested spelling of a discovered task
// before the runner and visibility filters can remove it from the response.
func (f taskFilter) recordExactMatches(task runner.Task, matched map[string]struct{}) {
	if f.names == nil {
		return
	}
	if _, found := f.names[task.Name]; found {
		matched[task.Name] = struct{}{}
	}
	if _, found := f.names[task.ID]; found {
		matched[task.ID] = struct{}{}
	}
}

// narrowsNames reports whether the request selects tasks by name or text.
func (f taskFilter) narrowsNames() bool {
	return f.names != nil || f.namePrefix != "" || f.query != ""
}

// selects answers whether a task satisfies the active name selector.
func (f taskFilter) selects(task runner.Task) bool {
	switch {
	case f.names != nil:
		_, nameFound := f.names[task.Name]
		_, idFound := f.names[task.ID]
		return nameFound || idFound
	case f.namePrefix != "":
		return strings.HasPrefix(task.Name, f.namePrefix)
	case f.query != "":
		return strings.Contains(strings.ToLower(task.Name), f.query) ||
			strings.Contains(strings.ToLower(task.Description), f.query)
	default:
		return true
	}
}

func (s *Server) taskOutput(
	projectPath string,
	task runner.Task,
	filter taskFilter,
) taskOutput {
	output := taskOutput{
		ID:          task.ID,
		Runner:      task.Runner,
		Name:        task.Name,
		Description: task.Description,
		// Parameters stay in a compact listing: without them a parameterized
		// task cannot be invoked, which is what this listing is for.
		Params:  task.Params,
		Private: task.Private,
	}
	if filter.compact {
		output.Description = shortTaskDescription(task.Description)
	}
	if filter.includeMetadata {
		output.Meta = task.Meta
	}
	if filter.includeStats {
		stats, err := s.stats.Task(projectPath, task.ID)
		if err != nil {
			s.config.Logger.Warn("read task duration statistics failed", "task_id", task.ID, "error", err)
		}
		output.Stats = stats
	}
	return output
}

// listedTextRunes bounds each free text a listing returns: a task description or
// a run argument. A listing serves to tell its entries apart; the whole text has
// its own call.
const listedTextRunes = 160

func clipListedText(text string) string {
	if utf8.RuneCountInString(text) <= listedTextRunes {
		return text
	}
	return strings.TrimRightFunc(string([]rune(text)[:listedTextRunes]), unicode.IsSpace) + "..."
}

// shortTaskDescription keeps the first line: a task doc is written for a human
// reader, while an agent only needs to tell one task from another.
func shortTaskDescription(description string) string {
	line, _, _ := strings.Cut(description, "\n")
	return clipListedText(strings.TrimSpace(line))
}

// listedArgs bounds the arguments a listing shows for one run: the first ones
// tell it apart.
const listedArgs = 8

// clipArgs returns the listed form of args and how many of them it left out.
func clipArgs(args []string) ([]string, int) {
	shown := args[:min(len(args), listedArgs)]
	clipped := make([]string, len(shown))
	for index, arg := range shown {
		clipped[index] = clipListedText(arg)
	}
	return clipped, len(args) - len(shown)
}

// resolveTaskFilter validates the task selectors and reports the effective
// filter. Defaults list every task of every runner in the compact detail: it is
// what a launch needs, and agents repeat this call more than any other listing.
//
//nolint:gocyclo // Each optional task selector has a separate validation path.
func resolveTaskFilter(input listTasksInput) (taskFilter, appliedTaskFilterOutput, error) {
	applied := appliedTaskFilterOutput{
		ProjectPath: input.ProjectPath,
		Runner:      input.Runner,
		Names:       []string{},
		Visibility:  taskVisibilityAll,
		Detail:      taskDetailCompact,
	}
	filter := taskFilter{visibility: taskVisibilityAll, compact: true}
	if input.Runner == "" {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "runner")
	}
	names, err := exactTaskNames(input.Names)
	if err != nil {
		return taskFilter{}, applied, err
	}
	prefix, err := textSelector("name_prefix", input.NamePrefix)
	if err != nil {
		return taskFilter{}, applied, err
	}
	query, err := textSelector("query", input.Query)
	if err != nil {
		return taskFilter{}, applied, err
	}
	if err := singleTaskSelector(names != nil, prefix != "", query != ""); err != nil {
		return taskFilter{}, applied, err
	}
	if names == nil {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "names")
	} else {
		applied.Names = names
		filter.names = make(map[string]struct{}, len(names))
		for _, name := range names {
			filter.names[name] = struct{}{}
		}
	}
	if prefix == "" {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "name_prefix")
	}
	applied.NamePrefix = prefix
	filter.namePrefix = prefix
	if query == "" {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "query")
	}
	applied.Query = query
	filter.query = strings.ToLower(query)
	switch input.Visibility {
	case "":
		applied.DefaultsApplied = append(applied.DefaultsApplied, "visibility")
	case taskVisibilityAll, taskVisibilityPublic, taskVisibilityPrivate:
		filter.visibility = input.Visibility
		applied.Visibility = input.Visibility
	default:
		return taskFilter{}, applied, fmt.Errorf(
			"visibility must be %s, %s, or %s",
			taskVisibilityPublic,
			taskVisibilityPrivate,
			taskVisibilityAll,
		)
	}
	switch input.Detail {
	case "":
		applied.DefaultsApplied = append(applied.DefaultsApplied, "detail")
	case taskDetailCompact:
	case taskDetailFull:
		filter.compact = false
		applied.Detail = taskDetailFull
	default:
		return taskFilter{}, applied, fmt.Errorf(
			"detail must be %s or %s",
			taskDetailCompact,
			taskDetailFull,
		)
	}
	filter.includeStats = !filter.compact
	if input.IncludeStats == nil {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "include_stats")
	} else {
		filter.includeStats = *input.IncludeStats
	}
	applied.IncludeStats = filter.includeStats
	filter.includeMetadata = !filter.compact
	if input.IncludeMetadata == nil {
		applied.DefaultsApplied = append(applied.DefaultsApplied, "include_metadata")
	} else {
		filter.includeMetadata = *input.IncludeMetadata
	}
	applied.IncludeMetadata = filter.includeMetadata
	return filter, applied, nil
}

// exactTaskNames normalizes the exact selector. A nil result means the caller
// did not ask for exact names; an empty list is a request that can never match
// and is rejected instead of being read as "every task".
func exactTaskNames(values []string) ([]string, error) {
	if values == nil {
		return nil, nil
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("names must not be empty")
	}
	names := make([]string, 0, len(values))
	for _, value := range values {
		name := strings.TrimSpace(value)
		if name == "" {
			return nil, fmt.Errorf("names must not contain a blank entry")
		}
		if slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// textSelector trims a free-text selector and rejects a blank one, so a
// whitespace-only value cannot silently widen a listing to every task.
func textSelector(field, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if value != "" && trimmed == "" {
		return "", fmt.Errorf("%s must not be blank", field)
	}
	return trimmed, nil
}

// singleTaskSelector rejects a request that combines the exact, the prefix, and
// the substring selector. They answer different questions, and serving such a
// request would have to guess which one the caller meant.
func singleTaskSelector(names, prefix, query bool) error {
	selected := make([]string, 0, 3)
	if names {
		selected = append(selected, "names")
	}
	if prefix {
		selected = append(selected, "name_prefix")
	}
	if query {
		selected = append(selected, "query")
	}
	if len(selected) > 1 {
		return fmt.Errorf(
			"%s must not be combined; use one task selector per request",
			strings.Join(selected, " and "),
		)
	}
	return nil
}

//nolint:govet,lll // Field order follows the MCP request shape; the schema help text is one string per field.
type runTaskInput struct {
	ProjectPath   string            `json:"project_path" jsonschema:"workspace-relative or absolute; \".\" is the root; rel_path from list_projects"`
	TaskID        string            `json:"task_id"`
	Arguments     []string          `json:"arguments,omitempty" jsonschema:"values"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"variables for this run"`
	WriteScope    []string          `json:"write_scope,omitempty" jsonschema:"paths relative to the run's checkout root"`
	TaskTimeoutMS *int64            `json:"task_timeout_ms,omitempty" jsonschema:"ms; omitted inherits server, 0 unlimited"`
	MaxWaitMS     *int64            `json:"max_wait_ms,omitempty" jsonschema:"ms; 0 once started, max 110000"`
	TailBytes     *int64            `json:"tail_bytes,omitempty" jsonschema:"default 4096 on failure; 0 off"`
}

func (s *Server) runTask(
	ctx context.Context,
	request *mcp.CallToolRequest,
	input runTaskInput,
) (*mcp.CallToolResult, runReceipt, error) {
	until, err := s.waitUntil(input.MaxWaitMS, s.config.SyncDeadline)
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	if err := validateTailBytes(input.TailBytes); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	if err := s.validateTaskEnv(input.Env); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	input.ProjectPath = s.workspace.RelPath(input.ProjectPath)
	if err := s.validateWriteScope(input.ProjectPath, input.WriteScope); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	run, output := s.startTaskRun(ctx, input)
	if run == nil {
		return mcpErrorFor(output), output, nil
	}
	return nil, s.waitForSyncReceipt(ctx, request, run, until, input.TailBytes), nil
}

//nolint:lll // The schema help text is one string per field.
type startTaskInput struct {
	TaskTimeoutMS *int64            `json:"task_timeout_ms,omitempty" jsonschema:"ms; omitted inherits server, 0 unlimited"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"variables for this run"`
	ProjectPath   string            `json:"project_path" jsonschema:"workspace-relative or absolute; \".\" is the root; rel_path from list_projects"`
	TaskID        string            `json:"task_id"`
	Arguments     []string          `json:"arguments,omitempty" jsonschema:"values"`
	WriteScope    []string          `json:"write_scope,omitempty" jsonschema:"paths relative to the run's checkout root"`
}

func (s *Server) startTask(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input startTaskInput,
) (*mcp.CallToolResult, runReceipt, error) {
	if err := s.validateTaskEnv(input.Env); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	input.ProjectPath = s.workspace.RelPath(input.ProjectPath)
	if err := s.validateWriteScope(input.ProjectPath, input.WriteScope); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	run, output := s.startTaskRun(ctx, runTaskInput{
		ProjectPath:   input.ProjectPath,
		TaskID:        input.TaskID,
		Arguments:     input.Arguments,
		Env:           input.Env,
		WriteScope:    input.WriteScope,
		TaskTimeoutMS: input.TaskTimeoutMS,
	})
	if run == nil {
		return mcpErrorFor(output), output, nil
	}
	return nil, s.startedReceipt(run), nil
}

// validateWriteScope refuses an unusable scope before a run is recorded. path is
// the project path or working directory the run is asked for: it says which
// checkout the declared paths start from.
func (s *Server) validateWriteScope(path string, declared []string) error {
	if declared == nil {
		return nil
	}
	dir, err := s.workspace.ResolveDir(path)
	if err != nil {
		return fmt.Errorf("validate write_scope: %w", err)
	}
	root, err := s.workspace.CheckoutRoot(dir)
	if err != nil {
		return fmt.Errorf("validate write_scope: %w", err)
	}
	if _, err := writescope.Resolve(root, declared, nil); err != nil {
		return fmt.Errorf("validate write_scope: %w", err)
	}
	return nil
}

// discoveryDeadline bounds each runner subprocess call made for discovery
// or before a task starts.
const discoveryDeadline = 30 * time.Second

func discoveryTimeout(config executor.Config) time.Duration {
	if !config.TimeoutUnlimited && config.Timeout < discoveryDeadline {
		return config.Timeout
	}
	return discoveryDeadline
}

var errLaunchTooLong = errors.New("the launch took longer than one call may last")

// launchContext bounds everything that happens before the process starts. The
// steps of a launch have deadlines of their own, but together they could outlast
// the call, and its answer with the run_id would reach nobody.
func (s *Server) launchContext(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	bounded, stopTimer := context.WithTimeoutCause(
		ctx,
		s.maxCallWait,
		fmt.Errorf("%w, %s", errLaunchTooLong, s.maxCallWait),
	)
	launchCtx, cancel := context.WithCancelCause(bounded)
	return launchCtx, func(cause error) {
		cancel(cause)
		stopTimer()
	}
}

//nolint:gocyclo // The task launch sequence keeps each rejection path explicit.
func (s *Server) startTaskRun(
	ctx context.Context,
	input runTaskInput,
) (*executor.Run, runReceipt) {
	meta := runstore.Meta{
		ProjectPath: input.ProjectPath,
		TaskID:      input.TaskID,
		Args:        input.Arguments,
		EnvNames:    slices.Sorted(maps.Keys(input.Env)),
		AIProfile:   s.config.AIProfile,
	}
	config, err := s.configureTaskTimeout(&meta, input.TaskTimeoutMS)
	if err != nil {
		return nil, rejectedReceipt(err)
	}
	launchCtx, cancelLaunch := s.launchContext(ctx)
	defer cancelLaunch(nil)
	go s.cleanup()
	s.repairTerminalMetadata()
	handle, err := s.store.Begin(meta)
	if err != nil {
		return nil, rejectedReceipt(err)
	}
	if reserveErr := s.manager.Reserve(handle.Meta.RunID, cancelLaunch); reserveErr != nil {
		return nil, s.reject(handle, reserveErr)
	}
	defer s.manager.Release(handle.Meta.RunID)
	d := discoveryTimeout(config)
	deadline := runner.Deadline{Timeout: d, TaskTimeout: d < discoveryDeadline}
	project, err := s.workspace.Find(
		launchCtx,
		input.ProjectPath,
		deadline,
	)
	if launchCtx.Err() != nil {
		reason := fmt.Errorf("project discovery: %w", context.Cause(launchCtx))
		return nil, s.cancel(handle, reason)
	}
	if err != nil {
		return nil, s.reject(handle, err)
	}
	candidate, task, err := s.requestedTask(project, input)
	if err != nil {
		return nil, s.reject(handle, err)
	}
	runnerName := candidate.Name()
	handle.Meta.Runner = runnerName
	handle.Meta.CWD = project.Dir
	if validationErr := validatePositionalTaskArguments(task, input.Arguments); validationErr != nil {
		return nil, s.reject(handle, validationErr)
	}
	if validator, supportsValidation := candidate.(runner.TaskInputValidator); supportsValidation {
		if validationErr := validator.ValidateTaskInput(task, input.Arguments); validationErr != nil {
			return nil, s.reject(handle, validationErr)
		}
	}
	provider, providesWriteScope := candidate.(runner.WriteScopeProvider)
	var undeclared []undeclaredPath
	if input.WriteScope != nil {
		undeclared, err = undeclaredPaths(provider, task, project.Dir, input.Env)
		if err != nil {
			return nil, s.reject(handle, err)
		}
	}
	if versionProvider, ok := candidate.(runner.VersionProvider); ok {
		versionCtx, cancelVersion := runner.CallContext(
			launchCtx,
			fmt.Sprintf("launch-time %s version query for task %q", runnerName, task.ID),
			deadline,
		)
		defer cancelVersion()
		runnerVersion, versionErr := versionProvider.RunnerVersion(versionCtx)
		expired, versionErr := runner.AttachCause(versionCtx, versionErr)
		if launchCtx.Err() != nil {
			reason := fmt.Errorf("runner version for task %q: %w", task.ID, context.Cause(launchCtx))
			return nil, s.cancel(handle, reason)
		}
		if versionErr == nil {
			handle.Meta.RunnerVersion = runnerVersion
		} else if expired {
			return nil, s.reject(handle, versionErr)
		}
	}
	if launchCtx.Err() != nil {
		reason := fmt.Errorf("runner version for task %q: %w", task.ID, context.Cause(launchCtx))
		return nil, s.cancel(handle, reason)
	}
	if persistErr := handle.PersistRunning(); persistErr != nil {
		return nil, s.reject(handle, persistErr)
	}
	if launchCtx.Err() != nil {
		reason := fmt.Errorf("prepare task %q: %w", task.ID, context.Cause(launchCtx))
		return nil, s.cancel(handle, reason)
	}
	buildCtx, cancelBuild := runner.CallContext(
		launchCtx,
		fmt.Sprintf("launch-time rediscovery of task %q", task.ID),
		deadline,
	)
	defer cancelBuild()
	var cmd *exec.Cmd
	if providesWriteScope && input.WriteScope != nil {
		cmd, err = provider.BuildScopedCommand(
			buildCtx,
			project.Dir,
			task,
			input.Arguments,
		)
	} else {
		cmd, err = candidate.BuildCommand(buildCtx, project.Dir, task, input.Arguments)
	}
	_, err = runner.AttachCause(buildCtx, err)
	if launchCtx.Err() != nil {
		reason := fmt.Errorf("rediscovery of task %q: %w", task.ID, context.Cause(launchCtx))
		return nil, s.cancel(handle, reason)
	}
	if err != nil {
		return nil, s.reject(handle, err)
	}
	return s.startRun(launchCtx, handle, cmd, config, input.Env, input.WriteScope, undeclared)
}

var parameterAssignmentPrefix = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*=`)

// validatePositionalTaskArguments refuses an argument that names a parameter
// instead of standing in its place: the runner would take the whole text as the
// value. An unknown name is refused as a likely misspelling, except in a variadic
// parameter, whose list may well consist of KEY=value items.
func validatePositionalTaskArguments(task runner.Task, arguments []string) error {
	if !slices.ContainsFunc(task.Params, func(parameter runner.Param) bool {
		return parameter.Name != ""
	}) {
		return nil
	}
	for index, argument := range arguments {
		prefix := parameterAssignmentPrefix.FindString(argument)
		if prefix == "" {
			continue
		}
		parameterName := strings.TrimSuffix(prefix, "=")
		if slices.ContainsFunc(task.Params, func(parameter runner.Param) bool {
			return parameter.Name == parameterName
		}) {
			return fmt.Errorf(
				"argument %q must be a positional value for declared parameter %q; omit the %q prefix",
				argument,
				parameterName,
				prefix,
			)
		}
		// Only the last parameter can be variadic; it takes every further argument.
		receiver := task.Params[min(index, len(task.Params)-1)]
		if receiver.Kind == runner.ParamSingular {
			return fmt.Errorf(
				"argument %q must be a positional value; "+
					"declared parameter %q does not take the name=value form",
				argument,
				receiver.Name,
			)
		}
	}
	return nil
}

//nolint:govet // Field order follows the MCP request shape.
type runShellCommandInput struct {
	Command string `json:"command,omitempty" jsonschema:"shell command; exclusive with block_id"`
	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	BlockID   string   `json:"block_id,omitempty" jsonschema:"define_shell_block ID; exclusive with command"`
	Arguments []string `json:"arguments,omitempty" jsonschema:"full argv; starts with block argv"`

	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	WorkingDirectory string `json:"working_directory,omitempty" jsonschema:"relative or absolute; default ."`

	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	WriteScope []string `json:"write_scope,omitempty" jsonschema:"paths relative to the run's checkout root"`
	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	TaskTimeoutMS *int64 `json:"task_timeout_ms,omitempty" jsonschema:"ms; omitted inherits server, 0 unlimited"`
	MaxWaitMS     *int64 `json:"max_wait_ms,omitempty" jsonschema:"ms; 0 once started, max 110000"`
	TailBytes     *int64 `json:"tail_bytes,omitempty" jsonschema:"default 4096 on failure; 0 off"`
	StdoutFormat  string `json:"stdout_format,omitempty" jsonschema:"json or omitted"`
}

// runShellCommandOutput carries the structured stdout fields that only
// run_shell_command can produce, so the three other run receipts do not ship an
// unreachable pair of fields in their output schema.
type runShellCommandOutput struct {
	runReceipt
	StdoutJSON      *any   `json:"stdout_json,omitempty" jsonschema:"parsed stdout; any JSON value"`
	StdoutJSONError string `json:"stdout_json_error,omitempty"`
}

func (s *Server) runShellCommand(
	ctx context.Context,
	request *mcp.CallToolRequest,
	input runShellCommandInput,
) (*mcp.CallToolResult, runShellCommandOutput, error) {
	until, err := s.waitUntil(input.MaxWaitMS, s.config.SyncDeadline)
	if err != nil {
		return toolErrorResult(err), shellCommandOutput(rejectedReceipt(err)), nil
	}
	if err = validateTailBytes(input.TailBytes); err != nil {
		return toolErrorResult(err), shellCommandOutput(rejectedReceipt(err)), nil
	}
	if input.StdoutFormat != "" && input.StdoutFormat != "json" {
		err = fmt.Errorf(`stdout_format must be omitted or "json"`)
		return toolErrorResult(err), shellCommandOutput(rejectedReceipt(err)), nil
	}
	command, argv, workingDirectory, err := s.resolveShellCommand(
		input.Command,
		input.BlockID,
		input.WorkingDirectory,
		input.Arguments,
	)
	if err != nil {
		return toolErrorResult(err), shellCommandOutput(rejectedReceipt(err)), nil
	}
	if err = s.validateWriteScope(workingDirectory, input.WriteScope); err != nil {
		return toolErrorResult(err), shellCommandOutput(rejectedReceipt(err)), nil
	}
	input.Command = command
	input.Arguments = argv
	input.WorkingDirectory = workingDirectory
	run, output := s.startShellRun(ctx, input)
	if run == nil {
		return mcpErrorFor(output), shellCommandOutput(output), nil
	}
	receipt := s.waitForSyncReceipt(ctx, request, run, until, input.TailBytes)
	return nil, s.shellCommandReceipt(receipt, input), nil
}

func shellCommandOutput(output runReceipt) runShellCommandOutput {
	return runShellCommandOutput{runReceipt: output}
}

// shellCommandReceipt attaches structured stdout only to a run that reached the
// end of its own output. A cancelled or timed-out run holds whatever reached the
// log before it stopped, so parsing it would return a confident value, or a
// parse error blaming the command, for output that was never complete.
func (s *Server) shellCommandReceipt(
	receipt runReceipt,
	input runShellCommandInput,
) runShellCommandOutput {
	output := shellCommandOutput(receipt)
	if input.StdoutFormat != "json" {
		return output
	}
	switch output.Status {
	case runstore.StatusOK, runstore.StatusNonzero:
		s.attachStdoutJSON(&output)
		if output.StdoutJSON != nil && input.TailBytes == nil {
			// The parsed value is the whole stdout: its text would only repeat it.
			s.leaveStdoutToItsLog(&output.runReceipt)
		}
	case runstore.StatusTimeout, runstore.StatusCancelled, runstore.StatusSpawnError:
		output.StdoutJSONError = fmt.Sprintf(
			"run ended with status %q, so stdout is not a completed document and was not parsed; "+
				"use get_run_logs to read what it wrote",
			output.Status,
		)
	case runstore.StatusRunning:
		// A running receipt carries neither structured stdout field.
	}
	return output
}

type startShellCommandInput struct {
	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	TaskTimeoutMS *int64 `json:"task_timeout_ms,omitempty" jsonschema:"ms; omitted inherits server, 0 unlimited"`
	Command       string `json:"command,omitempty" jsonschema:"shell command; exclusive with block_id"`
	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	BlockID   string   `json:"block_id,omitempty" jsonschema:"define_shell_block ID; exclusive with command"`
	Arguments []string `json:"arguments,omitempty" jsonschema:"full argv; starts with block argv"`

	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	WorkingDirectory string `json:"working_directory,omitempty" jsonschema:"relative or absolute; default ."`

	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	WriteScope []string `json:"write_scope,omitempty" jsonschema:"paths relative to the run's checkout root"`
}

func (s *Server) startShellCommand(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input startShellCommandInput,
) (*mcp.CallToolResult, runReceipt, error) {
	command, argv, workingDirectory, err := s.resolveShellCommand(
		input.Command,
		input.BlockID,
		input.WorkingDirectory,
		input.Arguments,
	)
	if err == nil {
		err = s.validateWriteScope(workingDirectory, input.WriteScope)
	}
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	run, output := s.startShellRun(ctx, runShellCommandInput{
		Command:          command,
		Arguments:        argv,
		WorkingDirectory: workingDirectory,
		WriteScope:       input.WriteScope,
		TaskTimeoutMS:    input.TaskTimeoutMS,
	})
	if run == nil {
		return mcpErrorFor(output), output, nil
	}
	return nil, s.startedReceipt(run), nil
}

func (s *Server) startShellRun(
	ctx context.Context,
	input runShellCommandInput,
) (*executor.Run, runReceipt) {
	workingDirectory := s.canonicalWorkingDirectory(input.WorkingDirectory)
	args := []string{input.Command}
	if len(input.Arguments) > 0 {
		args = append([]string(nil), input.Arguments...)
	}
	meta := runstore.Meta{
		ProjectPath: workingDirectory,
		TaskID:      "shell:command",
		Args:        args,
		AIProfile:   s.config.AIProfile,
	}
	config, err := s.configureTaskTimeout(&meta, input.TaskTimeoutMS)
	if err != nil {
		return nil, rejectedReceipt(err)
	}
	launchCtx, cancelLaunch := s.launchContext(ctx)
	defer cancelLaunch(nil)
	go s.cleanup()
	s.repairTerminalMetadata()
	handle, err := s.store.Begin(meta)
	if err != nil {
		return nil, rejectedReceipt(err)
	}
	if reserveErr := s.manager.Reserve(handle.Meta.RunID, cancelLaunch); reserveErr != nil {
		return nil, s.reject(handle, reserveErr)
	}
	defer s.manager.Release(handle.Meta.RunID)
	dir, err := s.workspace.ResolveDir(workingDirectory)
	if err != nil {
		return nil, s.reject(handle, err)
	}
	handle.Meta.Runner = "shell"
	handle.Meta.CWD = dir
	if persistErr := handle.PersistRunning(); persistErr != nil {
		return nil, s.reject(handle, persistErr)
	}
	if launchCtx.Err() != nil {
		reason := fmt.Errorf("prepare shell command: %w", context.Cause(launchCtx))
		return nil, s.cancel(handle, reason)
	}
	var cmd *exec.Cmd
	if len(input.Arguments) > 0 {
		// #nosec G204 -- the caller intentionally supplied an exact executable argv.
		cmd = exec.CommandContext(context.Background(), input.Arguments[0], input.Arguments[1:]...)
		cmd.Dir = dir
	} else {
		cmd, err = shellCommand(dir, input.Command)
		if err != nil {
			return nil, s.reject(handle, err)
		}
	}
	return s.startRun(launchCtx, handle, cmd, config, nil, input.WriteScope, nil)
}

func (s *Server) configureTaskTimeout(
	meta *runstore.Meta,
	requestedMS *int64,
) (executor.Config, error) {
	config := executor.Config{
		Timeout:          s.config.Timeout,
		TimeoutUnlimited: s.config.TimeoutUnlimited,
		Grace:            s.config.Grace,
	}
	if requestedMS != nil {
		const maxTimeoutMS = int64((1<<63 - 1) / time.Millisecond)
		if *requestedMS < 0 || *requestedMS > maxTimeoutMS {
			return executor.Config{}, fmt.Errorf(
				"task_timeout_ms must be between 0 and %d",
				maxTimeoutMS,
			)
		}
		config.Timeout = time.Duration(*requestedMS) * time.Millisecond
		config.TimeoutUnlimited = *requestedMS == 0
	}
	if !config.TimeoutUnlimited {
		timeout := config.Timeout.Milliseconds()
		meta.TaskTimeoutMS = &timeout
		meta.TaskTimeoutDefault = requestedMS == nil
	}
	return config, nil
}

func (s *Server) startRun(
	ctx context.Context,
	handle *runstore.Handle,
	cmd *exec.Cmd,
	config executor.Config,
	env map[string]string,
	declaredWriteScope []string,
	undeclared []undeclaredPath,
) (*executor.Run, runReceipt) {
	if ctx.Err() != nil {
		reason := fmt.Errorf("prepare process: %w", context.Cause(ctx))
		return nil, s.cancel(handle, reason)
	}
	s.leaveMainCheckoutVenv(cmd, handle.Meta)
	if declaredWriteScope != nil {
		refusal := s.confineRun(ctx, handle, cmd, declaredWriteScope, undeclared)
		if refusal != nil {
			return nil, *refusal
		}
	}
	addTaskEnv(cmd, env)
	if ctx.Err() != nil {
		reason := fmt.Errorf("prepare process: %w", context.Cause(ctx))
		return nil, s.cancel(handle, reason)
	}
	var run *executor.Run
	var startErr, manageErr error
	if err := s.manager.WithLaunchGate(ctx, handle.Meta.RunID, func() {
		run, startErr, manageErr = s.startManagedRun(handle, cmd, config)
	}); err != nil {
		reason := fmt.Errorf("start process: %w", err)
		return nil, s.cancel(handle, reason)
	}
	if run == nil {
		return nil, rejectedReceipt(startErr)
	}
	if startErr != nil {
		if manageErr != nil {
			s.config.Logger.Warn("track failed task run failed", "error", manageErr)
		}
		s.config.Logger.Error(
			"start task process failed",
			"run_id",
			run.Meta().RunID,
			"error",
			startErr,
		)
		return nil, s.receiptFor(run.Meta(), nil)
	}
	if manageErr != nil {
		return nil, s.receiptFor(run.Meta(), nil)
	}
	return run, runReceipt{}
}

// confineRun limits the writes of cmd to the declared paths, the temporary
// directory, and what its runner needs. A non-nil result is the receipt of a run
// that must not start.
func (s *Server) confineRun(
	ctx context.Context,
	handle *runstore.Handle,
	cmd *exec.Cmd,
	declared []string,
	undeclared []undeclaredPath,
) *runReceipt {
	rejected := func(err error) *runReceipt {
		receipt := s.reject(handle, err)
		return &receipt
	}
	cancelled := func() *runReceipt {
		receipt := s.cancel(handle, fmt.Errorf("prepare process: %w", context.Cause(ctx)))
		return &receipt
	}
	root, err := s.workspace.CheckoutRoot(handle.Meta.CWD)
	if err != nil {
		return rejected(err)
	}
	extra := []string{os.TempDir()}
	for _, needed := range undeclared {
		if len(needed.movedBy) == 0 {
			extra = append(extra, needed.path)
		}
	}
	scope, err := s.resolveWriteScope(root, declared, extra)
	if err != nil {
		return rejected(err)
	}
	for _, needed := range undeclared {
		if len(needed.movedBy) > 0 && !scope.Admits(needed.path) {
			return rejected(fmt.Errorf(
				"env: %s sends files the task needs to write out of its write_scope; "+
					"name a path inside a declared one or leave the variable out",
				strings.Join(needed.movedBy, ", "),
			))
		}
	}
	if ctx.Err() != nil {
		return cancelled()
	}
	handle.Meta.WriteScope = scope.Roots()
	if err := handle.PersistRunning(); err != nil {
		return rejected(err)
	}
	if ctx.Err() != nil {
		return cancelled()
	}
	if err := writescope.Wrap(cmd, scope); err != nil {
		return rejected(err)
	}
	// zsh keeps here-documents under TMPPREFIX, /tmp/zsh by default, which is
	// outside the scope; TMPDIR, which the scope admits, does not move it.
	cmd.Env = append(cmd.Environ(), "TMPPREFIX="+filepath.Join(os.TempDir(), "zsh"))
	return nil
}

//nolint:wrapcheck // Preserve separate start and registration errors for the caller.
func (s *Server) startManagedRun(
	handle *runstore.Handle,
	cmd *exec.Cmd,
	config executor.Config,
) (*executor.Run, error, error) {
	run, startErr := executor.Start(cmd, handle, config)
	if run == nil {
		return nil, startErr, nil
	}
	manageErr := s.manager.Start(run)
	if manageErr != nil {
		manageErr = fmt.Errorf("start process: %w", manageErr)
		if stopErr := run.StopWithReason(manageErr.Error()); stopErr != nil {
			s.config.Logger.Warn(
				"stop refused task run failed",
				"run_id",
				handle.Meta.RunID,
				"error",
				stopErr,
			)
		}
		if trackErr := s.manager.Start(run); trackErr != nil {
			s.config.Logger.Warn(
				"track rejected task run failed",
				"run_id",
				handle.Meta.RunID,
				"error",
				trackErr,
			)
		}
	}
	return run, startErr, manageErr
}

// maxCallWait is the longest the server holds one call for a run. Clients give
// up on a call sooner than slow runs end - Claude Code moves it to the
// background after about 120 s, Codex aborts it after 300 s - and an answer they
// no longer wait for loses its run_id.
const maxCallWait = 110 * time.Second

// waitUntil returns when a call that waits for its run has to answer. The time
// counts from the call's arrival, so finding the task is part of it. omitted is
// the wait without max_wait_ms; -1 asks for the longest one, and so does
// everything above it.
func (s *Server) waitUntil(maxWaitMS *int64, omitted time.Duration) (time.Time, error) {
	wait := omitted
	switch {
	case maxWaitMS == nil:
	case *maxWaitMS < -1:
		return time.Time{}, fmt.Errorf("max_wait_ms must be -1 or greater, got %d", *maxWaitMS)
	case *maxWaitMS == -1, *maxWaitMS > s.maxCallWait.Milliseconds():
		wait = s.maxCallWait
	default:
		wait = time.Duration(*maxWaitMS) * time.Millisecond
	}
	return time.Now().Add(wait), nil
}

// waitForSyncReceipt bounds the wait, never the run. The server owns a started
// run whatever becomes of the request: clients give up on a long call by
// cancelling it, and the run must still be there for wait_run. stop_run is what
// ends it.
func (s *Server) waitForSyncReceipt(
	ctx context.Context,
	request *mcp.CallToolRequest,
	run *executor.Run,
	until time.Time,
	tailBytes *int64,
) runReceipt {
	stopProgress := s.progressReporter(ctx, request, run)
	defer stopProgress()
	timer := time.NewTimer(time.Until(until))
	defer timer.Stop()
	select {
	case <-run.Done():
		if err := run.Err(); err != nil {
			s.config.Logger.Error(
				"task ledger finalization failed",
				"run_id",
				run.Meta().RunID,
				"error",
				err,
			)
		}
		s.stats.Invalidate()
	case <-ctx.Done():
		s.config.Logger.Info(
			"request ended before its run; the run continues",
			"run_id",
			run.Meta().RunID,
			"cause",
			context.Cause(ctx),
		)
	case <-timer.C:
	}
	return s.receiptFor(run.Meta(), tailBytes)
}

const stdoutJSONLimit int64 = 65536

// maxExactJSONInteger is the largest integer a float64 holds exactly. The MCP
// SDK applies the output schema through map[string]any, so every parsed number
// becomes a float64 on its way to the client; a token beyond this bound reaches
// the caller with different digits.
const maxExactJSONInteger int64 = 1 << 53

func (s *Server) attachStdoutJSON(output *runShellCommandOutput) {
	// A stream this long never fits a tail, so the receipt names its size.
	if output.StdoutBytes > stdoutJSONLimit {
		output.StdoutJSONError = fmt.Sprintf(
			"stdout is %d bytes, exceeds the %d-byte JSON limit; use get_run_logs to read it",
			output.StdoutBytes,
			stdoutJSONLimit,
		)
		return
	}
	stdout, err := s.store.ReadLog(output.RunID, "stdout", 0, stdoutJSONLimit)
	if err != nil {
		output.StdoutJSONError = fmt.Sprintf("read stdout for JSON: %v", err)
		return
	}
	if !utf8.Valid(stdout) {
		output.StdoutJSONError = "parse stdout as JSON: stdout is not valid UTF-8"
		return
	}
	var stdoutJSON any
	decoder := json.NewDecoder(strings.NewReader(string(stdout)))
	decoder.UseNumber()
	if err := decoder.Decode(&stdoutJSON); err != nil {
		output.StdoutJSONError = fmt.Sprintf("parse stdout as JSON: %v", err)
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = fmt.Errorf("multiple JSON values")
		}
		output.StdoutJSONError = fmt.Sprintf("parse stdout as JSON: %v", err)
		return
	}
	if path, lossy := inexactJSONNumber(stdoutJSON, "$"); lossy {
		output.StdoutJSONError = fmt.Sprintf(
			"stdout JSON number at %s does not survive the MCP output schema's float64 round trip; "+
				"use get_run_logs to read its exact digits",
			path,
		)
		return
	}
	output.StdoutJSON = &stdoutJSON
}

// inexactJSONNumber walks a parsed document and names the first number the
// client would receive with different digits. Reporting the path is the whole
// point: the alternative is a receipt that says ok and carries a wrong number.
func inexactJSONNumber(value any, path string) (string, bool) {
	switch typed := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			if found, lossy := inexactJSONNumber(typed[key], path+"."+key); lossy {
				return found, true
			}
		}
	case []any:
		for index, element := range typed {
			if found, lossy := inexactJSONNumber(element, fmt.Sprintf("%s[%d]", path, index)); lossy {
				return found, true
			}
		}
	case json.Number:
		if !survivesFloat64(typed) {
			return path, true
		}
	}
	return "", false
}

// survivesFloat64 reports whether a JSON number token reaches the client
// unchanged after the output schema converts it to a float64.
func survivesFloat64(token json.Number) bool {
	text := token.String()
	if !strings.ContainsAny(text, ".eE") {
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			// An integer beyond int64 cannot keep its digits through a float64.
			return false
		}
		return value <= maxExactJSONInteger && value >= -maxExactJSONInteger
	}
	_, err := token.Float64()
	return err == nil
}

func (s *Server) progressReporter(
	ctx context.Context,
	request *mcp.CallToolRequest,
	run *executor.Run,
) func() {
	if request == nil || request.Session == nil || request.Params.GetProgressToken() == nil {
		return func() {}
	}
	token := request.Params.GetProgressToken()
	total := s.expectedSeconds(run.Meta())
	report := func() {
		meta := run.Meta()
		logs, err := s.store.LogState(meta.RunID)
		if err != nil {
			s.config.Logger.Debug("read task progress state failed", "run_id", meta.RunID, "error", err)
			return
		}
		elapsed := durationFor(meta)
		if err := request.Session.NotifyProgress(
			ctx,
			&mcp.ProgressNotificationParams{
				ProgressToken: token,
				Message: fmt.Sprintf(
					"run_id=%s elapsed=%ds last_output_age_ms=%d stdout_bytes=%d stderr_bytes=%d",
					meta.RunID,
					elapsed/1000,
					outputAge(meta, logs),
					logs.StdoutBytes,
					logs.StderrBytes,
				),
				Progress: float64(elapsed) / 1000,
				Total:    total,
			},
		); err != nil {
			s.config.Logger.Debug(
				"send task progress notification failed",
				"run_id",
				meta.RunID,
				"error",
				err,
			)
		}
	}
	report()
	stop := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				report()
			}
		}
	}()
	return func() { once.Do(func() { close(stop) }) }
}

// expectedSeconds is the average duration of the same earlier runs, the total a
// progress notification measures itself against; zero when there is none.
func (s *Server) expectedSeconds(meta runstore.Meta) float64 {
	stats, err := s.stats.For(meta.ProjectPath, meta.TaskID, meta.Args)
	if err != nil {
		s.config.Logger.Warn(
			"read task duration statistics failed",
			"task_id",
			meta.TaskID,
			"error",
			err,
		)
		return 0
	}
	if stats == nil || stats.Exact == nil || stats.Exact.AvgDurationMS == nil {
		return 0
	}
	return float64(*stats.Exact.AvgDurationMS) / 1000
}

// cancel closes a launch whose context ended. Only the client, stop_run, and
// shutdown cancel a run; one that ran out of its call has failed to start.
func (s *Server) cancel(handle *runstore.Handle, reason error) runReceipt {
	if errors.Is(reason, errLaunchTooLong) {
		return s.reject(handle, reason)
	}
	return s.finishUnstarted(handle, runstore.StatusCancelled, reason)
}

func (s *Server) reject(handle *runstore.Handle, reason error) runReceipt {
	return s.finishUnstarted(handle, runstore.StatusSpawnError, reason)
}

// finishUnstarted closes the record of a run whose process never started.
func (s *Server) finishUnstarted(
	handle *runstore.Handle,
	status runstore.Status,
	reason error,
) runReceipt {
	err := handle.Finish(status, -1, reason.Error(), false, false)
	output := s.receiptFor(handle.Meta, nil)
	if err != nil {
		output.Message = fmt.Sprintf("%s; finalize run that did not start: %v", output.Message, err)
	}
	return output
}

func shellCommand(dir, command string) (*exec.Cmd, error) {
	if strings.TrimSpace(command) == "" {
		return nil, fmt.Errorf("command must not be empty")
	}
	return platformShellCommand(dir, command), nil
}

// requestedTask finds the task a launch names, with the runner that owns it.
func (s *Server) requestedTask(
	project workspace.Project,
	input runTaskInput,
) (runner.Runner, runner.Task, error) {
	runnerName, _, namespaced := strings.Cut(input.TaskID, ":")
	if !namespaced {
		return nil, runner.Task{}, fmt.Errorf(
			"task_id %q must be namespaced as <runner>:<task>%s",
			input.TaskID,
			namespacedTaskHint(project, input.TaskID),
		)
	}
	candidate, err := s.runners.Lookup(runnerName)
	if err != nil {
		// A bare name may itself contain a colon, as in a module recipe.
		return nil, runner.Task{}, fmt.Errorf("%w%s", err, namespacedTaskHint(project, input.TaskID))
	}
	task, found := taskByID(project.Tasks[runnerName], input.TaskID)
	if found && task.Unavailable == "" {
		return candidate, task, nil
	}
	message := fmt.Sprintf("unknown task_id %q for project %q", input.TaskID, input.ProjectPath)
	if issue := project.Errors[runnerName]; issue != "" {
		message += fmt.Sprintf("; %s discovery error: %s", runnerName, issue)
	}
	if issue := cmp.Or(task.Unavailable, project.Warnings[runnerName]); issue != "" {
		message += fmt.Sprintf("; %s discovery warning: %s", runnerName, issue)
	}
	return nil, runner.Task{}, errors.New(message)
}

// namespacedTaskHint names the task IDs of the project that a bare name, sent
// without its runner, could have meant. It is empty when there is none.
func namespacedTaskHint(project workspace.Project, bareName string) string {
	var hints []string
	for _, name := range project.Runners {
		if task, found := taskByID(project.Tasks[name], name+":"+bareName); found {
			hints = append(hints, strconv.Quote(task.ID))
		}
	}
	if len(hints) == 0 {
		return ""
	}
	return "; did you mean " + strings.Join(hints, " or ") + "?"
}

func taskByID(tasks []runner.Task, wanted string) (runner.Task, bool) {
	for _, task := range tasks {
		if task.ID == wanted {
			return task, true
		}
	}
	return runner.Task{}, false
}

type getRunInput struct {
	RunID string `json:"run_id"`
}

type getRunOutput struct {
	Run   *runRecord `json:"run,omitempty"`
	Error *toolError `json:"error,omitempty"`
}

func (s *Server) getRun(
	_ context.Context,
	_ *mcp.CallToolRequest,
	input getRunInput,
) (*mcp.CallToolResult, getRunOutput, error) {
	meta, _, err := s.metaFor(input.RunID)
	if err != nil {
		return toolErrorResult(err), getRunOutput{Error: newToolError(err)}, nil
	}
	record, err := s.runRecordFor(meta)
	if err != nil {
		return toolErrorResult(err), getRunOutput{Error: newToolError(err)}, nil
	}
	return nil, getRunOutput{Run: record}, nil
}

//nolint:govet // Field order follows the stable MCP JSON request shape.
type getRunLogsInput struct {
	RunID    string `json:"run_id"`
	Stream   string `json:"stream"`
	Offset   int64  `json:"offset,omitempty" jsonschema:"offset; default 0"`
	Limit    int64  `json:"limit,omitempty" jsonschema:"bytes; default 65536"`
	Encoding string `json:"encoding,omitempty" jsonschema:"utf8 or base64, default utf8"`
}

//nolint:govet // Field order follows the stable MCP JSON response shape.
type getRunLogsOutput struct {
	RunID      string     `json:"run_id"`
	Stream     string     `json:"stream"`
	Offset     int64      `json:"offset"`
	NextOffset int64      `json:"next_offset"`
	Encoding   string     `json:"encoding"`
	Data       string     `json:"data"`
	Error      *toolError `json:"error,omitempty"`
}

func (s *Server) getRunLogs(
	_ context.Context,
	_ *mcp.CallToolRequest,
	input getRunLogsInput,
) (*mcp.CallToolResult, getRunLogsOutput, error) {
	encoding := input.Encoding
	if encoding == "" {
		encoding = "utf8"
	}
	if encoding != "utf8" && encoding != "base64" {
		err := fmt.Errorf("encoding must be utf8 or base64")
		return toolErrorResult(err), getRunLogsOutput{Error: newToolError(err)}, nil
	}
	data, err := s.store.ReadLog(input.RunID, input.Stream, input.Offset, input.Limit)
	if err != nil {
		return toolErrorResult(err), getRunLogsOutput{Error: newToolError(err)}, nil
	}
	if encoding == "utf8" {
		data, err = validUTF8Page(data)
		if err != nil {
			return toolErrorResult(err), getRunLogsOutput{Error: newToolError(err)}, nil
		}
	}
	output := getRunLogsOutput{
		RunID:      input.RunID,
		Stream:     input.Stream,
		Offset:     input.Offset,
		NextOffset: input.Offset + int64(len(data)),
		Encoding:   encoding,
	}
	if encoding == "base64" {
		output.Data = base64.StdEncoding.EncodeToString(data)
	} else {
		output.Data = string(data)
	}
	return nil, output, nil
}

//nolint:govet // Field order follows the MCP request shape.
type getRunStatusInput struct {
	RunID     string `json:"run_id"`
	TailBytes *int64 `json:"tail_bytes,omitempty" jsonschema:"default 4096 on failure; 0 off"`
}

//nolint:govet // Field order follows the MCP request shape.
type waitRunInput struct {
	RunID     string `json:"run_id"`
	MaxWaitMS *int64 `json:"max_wait_ms,omitempty" jsonschema:"ms; default and max 110000"`
	TimeoutMS *int64 `json:"timeout_ms,omitempty" jsonschema:"deprecated alias for max_wait_ms"`
	TailBytes *int64 `json:"tail_bytes,omitempty" jsonschema:"default 4096 on failure; 0 off"`
}

// maxWait is the caller's max_wait_ms under either of its two names.
func (input waitRunInput) maxWait() (*int64, error) {
	if input.MaxWaitMS == nil {
		return input.TimeoutMS, nil
	}
	if input.TimeoutMS != nil && *input.MaxWaitMS != *input.TimeoutMS {
		return nil, fmt.Errorf("max_wait_ms and timeout_ms must not conflict")
	}
	return input.MaxWaitMS, nil
}

//nolint:govet // Field order follows the MCP request shape.
type stopRunInput struct {
	RunID     string `json:"run_id"`
	TailBytes *int64 `json:"tail_bytes,omitempty" jsonschema:"default 4096 on failure; 0 off"`
}

func (s *Server) getRunStatus(
	_ context.Context,
	_ *mcp.CallToolRequest,
	input getRunStatusInput,
) (*mcp.CallToolResult, runReceipt, error) {
	if err := validateTailBytes(input.TailBytes); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	output, err := s.receiptByID(input.RunID, input.TailBytes)
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	return nil, output, nil
}

func (s *Server) waitRun(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input waitRunInput,
) (*mcp.CallToolResult, runReceipt, error) {
	if err := validateTailBytes(input.TailBytes); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	maxWait, err := input.maxWait()
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	until, err := s.waitUntil(maxWait, s.maxCallWait)
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	waitCtx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	if run, live := s.manager.Get(input.RunID); live {
		run.Wait(waitCtx)
		s.stats.Invalidate()
	} else if waitErr := s.waitForeignRun(waitCtx, input.RunID); waitErr != nil {
		return toolErrorResult(waitErr), rejectedReceipt(waitErr), nil
	}
	output, err := s.receiptByID(input.RunID, input.TailBytes)
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	return nil, output, nil
}

// waitForeignRun returns when a run this server does not own has finished, its
// owner is gone, so that nobody will record its end, or ctx has ended. The ledger
// entry is all there is to watch.
func (s *Server) waitForeignRun(ctx context.Context, runID string) error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		meta, _, err := s.metaFor(runID)
		if err != nil {
			return fmt.Errorf("read run metadata: %w", err)
		}
		if meta.Status != runstore.StatusRunning ||
			!runstore.ProcessMatches(meta.OwnerPID, meta.OwnerIdentity) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Server) stopRun(
	ctx context.Context,
	_ *mcp.CallToolRequest,
	input stopRunInput,
) (*mcp.CallToolResult, runReceipt, error) {
	if err := validateTailBytes(input.TailBytes); err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	meta, _, err := s.metaFor(input.RunID)
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	if meta.Status != runstore.StatusRunning {
		output := s.receiptFor(meta, input.TailBytes)
		output.AlreadyFinished = true
		return nil, output, nil
	}
	resolved, launching, err := s.manager.CancelLaunch(
		input.RunID,
		fmt.Errorf("launch stopped by stop_run"),
	)
	if err != nil {
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	if launching {
		budget := shutdownBudget(s.config.Grace)
		timer := time.NewTimer(budget)
		defer timer.Stop()
		select {
		case <-resolved:
		case <-ctx.Done():
			return toolErrorResult(context.Cause(ctx)), rejectedReceipt(context.Cause(ctx)), nil
		case <-timer.C:
			err := fmt.Errorf(
				"launch of run %q did not stop within %s after stop_run cancelled it",
				input.RunID,
				budget,
			)
			return toolErrorResult(err), rejectedReceipt(err), nil
		}
	}
	run, live := s.manager.Get(input.RunID)
	if !live {
		if launching {
			s.stats.Invalidate()
			output, receiptErr := s.receiptByID(input.RunID, input.TailBytes)
			if receiptErr != nil {
				return toolErrorResult(receiptErr), rejectedReceipt(receiptErr), nil
			}
			return nil, output, nil
		}
		// Either the run belongs to another server process, or it finished
		// between the two reads above. Re-read before blaming the owner.
		output, receiptErr := s.receiptByID(input.RunID, input.TailBytes)
		if receiptErr != nil {
			return toolErrorResult(receiptErr), rejectedReceipt(receiptErr), nil
		}
		if output.Status != runstore.StatusRunning {
			output.AlreadyFinished = true
			return nil, output, nil
		}
		err := fmt.Errorf(
			"run %q is owned by PID %d and cannot be stopped by this server",
			input.RunID,
			meta.OwnerPID,
		)
		return toolErrorResult(err), rejectedReceipt(err), nil
	}
	if stopErr := run.Stop(); stopErr != nil {
		s.config.Logger.Error("stop task run failed", "run_id", input.RunID, "error", stopErr)
	}
	s.stats.Invalidate()
	return nil, s.receiptFor(run.Meta(), input.TailBytes), nil
}

//nolint:govet // Field order follows the MCP request shape.
type listRunsInput struct {
	//nolint:lll // Struct tags must remain single string literals to preserve the MCP schema.
	Status      []string `json:"status,omitempty" jsonschema:"running, ok, nonzero, timeout, cancelled, or spawn_error"`
	ProjectPath string   `json:"project_path,omitempty"`
	TaskID      string   `json:"task_id,omitempty"`
	Limit       *int     `json:"limit,omitempty" jsonschema:"limit; default 20, max 200"`
	Cursor      string   `json:"cursor,omitempty"`
}

//nolint:govet // Field order follows the stable MCP JSON response shape.
type runListEntry struct {
	RunID           string          `json:"run_id"`
	Status          runstore.Status `json:"status"`
	ProjectPath     string          `json:"project_path,omitempty"`
	TaskID          string          `json:"task_id,omitempty"`
	Args            []string        `json:"args,omitempty"`
	ArgsOmitted     int             `json:"args_omitted,omitempty"`
	StartedAt       time.Time       `json:"started_at"`
	DurationMS      int64           `json:"duration_ms"`
	LastOutputAgeMS *int64          `json:"last_output_age_ms,omitempty"`
}

//nolint:govet // Field order follows the stable MCP response shape.
type listRunsOutput struct {
	Runs            []runListEntry `json:"runs"`
	Scanned         int            `json:"scanned"`
	SkippedMetadata int            `json:"skipped_metadata,omitempty"`
	SkippedIdentity int            `json:"skipped_identity,omitempty"`
	Truncated       bool           `json:"truncated,omitempty"`
	NextCursor      string         `json:"next_cursor,omitempty"`
	Error           *toolError     `json:"error,omitempty"`
}

// listRunsScanLimit bounds how many ledger entries one listing reads before
// applying filters. next_cursor resumes from the oldest inspected entry.
const listRunsScanLimit = 2000

//nolint:gocyclo // Each optional run-list filter has a separate validation path.
func (s *Server) listRuns(
	_ context.Context,
	_ *mcp.CallToolRequest,
	input listRunsInput,
) (*mcp.CallToolResult, listRunsOutput, error) {
	limit, err := listLimit(input.Limit, runListDefaultLimit)
	if err != nil {
		return toolErrorResult(err), listRunsOutput{Error: newToolError(err)}, nil
	}
	statuses := make(map[runstore.Status]struct{}, len(input.Status))
	for _, value := range input.Status {
		status := runstore.Status(value)
		if !validRunStatus(status) {
			statusErr := fmt.Errorf(
				"unknown run status %q; expected running, ok, nonzero, timeout, cancelled, or spawn_error",
				value,
			)
			return toolErrorResult(statusErr), listRunsOutput{Error: newToolError(statusErr)}, nil
		}
		statuses[status] = struct{}{}
	}
	input.ProjectPath = s.workspace.RelPath(input.ProjectPath)
	page, err := s.store.ListRecentPage(listRunsScanLimit, input.Cursor)
	if err != nil {
		return toolErrorResult(err), listRunsOutput{Error: newToolError(err)}, nil
	}
	output := listRunsOutput{
		Runs: make([]runListEntry, 0, min(limit, len(page.Runs))),
	}
	for index, recent := range page.Runs {
		output.Scanned = recent.Scanned
		output.SkippedMetadata = recent.SkippedMetadata
		output.SkippedIdentity = recent.SkippedIdentity
		meta := recent.Meta
		if current, _, metaErr := s.metaFor(meta.RunID); metaErr == nil {
			meta = current
		} else {
			s.config.Logger.Warn(
				"resolve listed run metadata failed",
				"run_id",
				meta.RunID,
				"error",
				metaErr,
			)
		}
		if len(statuses) > 0 {
			if _, found := statuses[meta.Status]; !found {
				continue
			}
		}
		if input.ProjectPath != "" && meta.ProjectPath != input.ProjectPath {
			continue
		}
		if input.TaskID != "" && meta.TaskID != input.TaskID {
			continue
		}
		args, argsOmitted := clipArgs(meta.Args)
		entry := runListEntry{
			RunID:       meta.RunID,
			Status:      meta.Status,
			ProjectPath: meta.ProjectPath,
			TaskID:      meta.TaskID,
			Args:        args,
			ArgsOmitted: argsOmitted,
			StartedAt:   meta.StartedAt,
			DurationMS:  durationFor(meta),
		}
		if meta.Status == runstore.StatusRunning {
			if logState, stateErr := s.store.LogState(meta.RunID); stateErr == nil {
				age := outputAge(meta, logState)
				entry.LastOutputAgeMS = &age
			}
		}
		output.Runs = append(output.Runs, entry)
		if len(output.Runs) == limit {
			if index+1 < len(page.Runs) || page.More {
				output.Truncated = true
				output.NextCursor = meta.RunID
			} else {
				output.Scanned = page.Scanned
				output.SkippedMetadata = page.SkippedMetadata
				output.SkippedIdentity = page.SkippedIdentity
			}
			return nil, output, nil
		}
	}
	output.Scanned = page.Scanned
	output.SkippedMetadata = page.SkippedMetadata
	output.SkippedIdentity = page.SkippedIdentity
	if page.More && len(page.Runs) > 0 {
		output.Truncated = true
		output.NextCursor = page.Runs[len(page.Runs)-1].Meta.RunID
	}
	return nil, output, nil
}

// metaFor prefers the local authoritative snapshot while a run is live or its
// terminal metadata is being repaired. This prevents a failed final write from
// making a completed local run appear to run forever.
func (s *Server) metaFor(runID string) (runstore.Meta, *executor.Run, error) {
	if run, live := s.manager.Get(runID); live {
		return run.Meta(), run, nil
	}
	if run, fallback := s.manager.Terminal(runID); fallback {
		if err := run.RepairFinalMetadata(); err != nil {
			s.config.Logger.Warn(
				"repair terminal task metadata failed",
				"run_id",
				runID,
				"error",
				err,
			)
		} else {
			s.manager.ReleaseTerminal(runID, run)
			s.stats.Invalidate()
		}
		return run.Meta(), run, nil
	}
	meta, err := s.store.Get(runID)
	if err != nil {
		return runstore.Meta{}, nil, fmt.Errorf("get run metadata: %w", err)
	}
	return meta, nil, nil
}

func (s *Server) repairTerminalMetadata() {
	repaired, err := s.manager.RepairTerminals()
	if repaired > 0 {
		s.stats.Invalidate()
	}
	if err != nil {
		s.config.Logger.Warn("repair terminal task metadata failed", "error", err)
	}
}

func durationFor(meta runstore.Meta) int64 {
	if meta.Status == runstore.StatusRunning {
		return maxDuration(time.Since(meta.StartedAt), 0).Milliseconds()
	}
	return meta.DurationMS
}

func validateTailBytes(value *int64) error {
	if value == nil {
		return nil
	}
	if *value < 0 || *value > 65536 {
		return fmt.Errorf("tail_bytes must be between 0 and 65536")
	}
	return nil
}

func listLimit(value *int, fallback int) (int, error) {
	if value == nil {
		return fallback, nil
	}
	if *value <= 0 || *value > maxListLimit {
		return 0, fmt.Errorf("limit must be between 1 and %d", maxListLimit)
	}
	return *value, nil
}

func validRunStatus(status runstore.Status) bool {
	switch status {
	case runstore.StatusRunning,
		runstore.StatusOK,
		runstore.StatusNonzero,
		runstore.StatusTimeout,
		runstore.StatusCancelled,
		runstore.StatusSpawnError:
		return true
	default:
		return false
	}
}

func maxDuration(value, minimum time.Duration) time.Duration {
	if value < minimum {
		return minimum
	}
	return value
}

func (s *Server) canonicalWorkingDirectory(value string) string {
	if value == "" {
		return "."
	}
	return filepath.ToSlash(filepath.Clean(s.workspace.RelPath(value)))
}

func validUTF8Page(data []byte) ([]byte, error) {
	if utf8.Valid(data) {
		return data, nil
	}
	for suffixSize := 1; suffixSize < utf8.UTFMax && suffixSize <= len(data); suffixSize++ {
		split := len(data) - suffixSize
		if utf8.Valid(data[:split]) && !utf8.FullRune(data[split:]) {
			if split == 0 {
				break
			}
			return data[:split], nil
		}
	}
	return nil, fmt.Errorf(
		"log range is not complete valid UTF-8; adjust offset or limit, or use base64",
	)
}

type toolError struct {
	Message string `json:"message"`
}

func newToolError(err error) *toolError { return &toolError{Message: err.Error()} }

func mcpErrorFor(output runReceipt) *mcp.CallToolResult {
	if output.Error == nil {
		return nil
	}
	return toolErrorResult(errors.New(output.Error.Message))
}

func toolErrorResult(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			&mcp.TextContent{Text: err.Error()},
		},
	}
}

func (s *Server) cleanup() {
	if err := s.store.Cleanup(s.config.Retention); err != nil {
		s.config.Logger.Warn("run log cleanup failed", "error", err)
	}
}

func withUpdateNotification[In, Out any](
	s *Server,
	handler mcp.ToolHandlerFor[In, Out],
) mcp.ToolHandlerFor[In, Out] {
	return func(
		ctx context.Context,
		request *mcp.CallToolRequest,
		input In,
	) (*mcp.CallToolResult, Out, error) {
		s.updates.Observe()
		result, output, err := handler(ctx, request, input)
		if err != nil {
			return result, output, err
		}
		notification := s.updates.Notification()
		if notification == nil {
			return result, output, nil
		}
		if result == nil {
			data, marshalErr := json.Marshal(output)
			if marshalErr != nil {
				s.config.Logger.Warn("marshal primary MCP result for update notice failed", "error", marshalErr)
				return nil, output, nil
			}
			result = &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: string(data)},
				},
			}
		}
		result.Content = append(
			result.Content,
			&mcp.TextContent{Text: notification.Message()},
		)
		return result, output, nil
	}
}

func recoverTool[In, Out any](handler mcp.ToolHandlerFor[In, Out]) mcp.ToolHandlerFor[In, Out] {
	return func(
		ctx context.Context,
		request *mcp.CallToolRequest,
		input In,
	) (result *mcp.CallToolResult, output Out, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				result = &mcp.CallToolResult{
					IsError: true,
					Content: []mcp.Content{
						&mcp.TextContent{Text: "internal server error"},
					},
				}
				err = nil
			}
		}()
		return handler(ctx, request, input)
	}
}
