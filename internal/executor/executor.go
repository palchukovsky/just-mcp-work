// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

// Package executor runs runner-provided commands and streams their output to a run store.
package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

// Config controls generic process execution behavior.
type Config struct {
	Timeout          time.Duration
	TimeoutUnlimited bool
	TailSize         int
	Grace            time.Duration
}

// Result is the compact receipt returned to callers. ExitCode is nil until the
// run has finished, so a running receipt carries no exit_code instead of a zero
// that reads as success.
//
//nolint:govet // Field order follows the stable MCP receipt response shape.
type Result struct {
	RunID      string          `json:"run_id"`
	OK         bool            `json:"ok"`
	ExitCode   *int            `json:"exit_code,omitempty"`
	DurationMS int64           `json:"duration_ms"`
	Message    string          `json:"message"`
	Status     runstore.Status `json:"status"`
	StderrTail string          `json:"stderr_tail,omitempty"`
	StdoutTail string          `json:"stdout_tail,omitempty"`
	LogsReady  bool            `json:"logs_available"`
}

// Run is one started process that can be observed or stopped independently of a request.
//
//nolint:govet // Fields stay grouped by process lifecycle ownership.
type Run struct {
	cmd        *exec.Cmd
	handle     *runstore.Handle
	config     Config
	stdoutTail *Tail
	stderrTail *Tail
	killTree   func() error
	cleanup    func() error
	done       chan struct{}
	stop       chan stopRequest
	stopOnce   sync.Once

	mu                   sync.RWMutex
	meta                 runstore.Meta
	result               Result
	finalErr             error
	metadataRepairNeeded bool
}

type stopRequest struct {
	status  runstore.Status
	errText string
}

// Start starts cmd without binding its lifetime to an MCP request context.
func Start(cmd *exec.Cmd, handle *runstore.Handle, config Config) (*Run, error) {
	if cmd == nil || handle == nil {
		return nil, fmt.Errorf("command and run handle are required")
	}
	config = normalizeConfig(config)
	run := &Run{
		cmd:        cmd,
		handle:     handle,
		config:     config,
		stdoutTail: NewTail(config.TailSize),
		stderrTail: NewTail(config.TailSize),
		done:       make(chan struct{}),
		stop:       make(chan stopRequest, 1),
		meta:       cloneMeta(handle.Meta),
	}
	cmd.Stdin = nil
	cmd.Stdout = io.MultiWriter(handle.Stdout(), run.stdoutTail)
	cmd.Stderr = io.MultiWriter(handle.Stderr(), run.stderrTail)
	cmd.WaitDelay = config.Grace
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		finalErr := handle.Finish(
			runstore.StatusSpawnError,
			-1,
			err.Error(),
			run.stdoutTail.Truncated(),
			run.stderrTail.Truncated(),
		)
		run.complete(
			compact(
				handle.Meta,
				false,
				-1,
				runstore.StatusSpawnError,
				run.stderrTail.String(),
				run.stdoutTail.String(),
			),
			finalErr,
		)
		return run, fmt.Errorf("start task process: %w", err)
	}
	cleanup, killTree, attachErr := attach(cmd)
	run.cleanup = cleanup
	run.killTree = killTree
	if attachErr != nil {
		run.failSetup(attachErr)
		return run, attachErr
	}
	handle.Meta.PID = cmd.Process.Pid
	handle.Meta.ProcessIdentity = runstore.ProcessIdentity(handle.Meta.PID)
	if err := handle.PersistRunning(); err != nil {
		// A metadata write failure must not kill a started process: the run keeps
		// going and reports the failure through its own stderr stream.
		if warningErr := writeExecutorWarning(
			handle,
			fmt.Errorf("publish running metadata: %w", err),
		); warningErr != nil {
			handle.Meta.Error = warningErr.Error()
		}
	}
	run.meta = cloneMeta(handle.Meta)
	go run.await()
	return run, nil
}

func normalizeConfig(config Config) Config {
	if config.TimeoutUnlimited {
		config.Timeout = 0
	} else if config.Timeout <= 0 {
		config.Timeout = 15 * time.Minute
	}
	if config.TailSize <= 0 {
		config.TailSize = 64 << 10
	}
	if config.Grace <= 0 {
		config.Grace = 2 * time.Second
	}
	return config
}

func (r *Run) failSetup(err error) {
	var terminationErr error
	if r.killTree != nil {
		terminationErr = r.killTree()
	} else if r.cmd.Process != nil {
		terminationErr = r.cmd.Process.Kill()
	}
	waitErr := r.cmd.Wait()
	var cleanupErr error
	if r.cleanup != nil {
		cleanupErr = r.cleanup()
	}
	finalErr := r.handle.Finish(
		runstore.StatusSpawnError,
		-1,
		err.Error(),
		r.stdoutTail.Truncated(),
		r.stderrTail.Truncated(),
	)
	r.complete(
		compact(
			r.handle.Meta,
			false,
			-1,
			runstore.StatusSpawnError,
			r.stderrTail.String(),
			r.stdoutTail.String(),
		),
		errors.Join(err, terminationErr, waitErr, cleanupErr, finalErr),
	)
}

// timeoutText names the limit that stopped a run and who set it, because the
// remedy differs: a caller that set no limit does not know one applied.
func timeoutText(limit time.Duration, serverDefault bool) string {
	if serverDefault {
		return fmt.Sprintf(
			"Task exceeded the server's default timeout of %s: the call set no task_timeout_ms; "+
				"pass it (0 is unlimited) or change --timeout or JMW_TIMEOUT.",
			limit,
		)
	}
	return fmt.Sprintf(
		"Task exceeded the task_timeout_ms of its call, %s; raise it or pass 0 for no limit.",
		limit,
	)
}

func (r *Run) await() {
	waitDone := make(chan error, 1)
	go func() { waitDone <- r.cmd.Wait() }()
	var timeout <-chan time.Time
	var timer *time.Timer
	if !r.config.TimeoutUnlimited {
		timer = time.NewTimer(r.config.Timeout)
		defer timer.Stop()
		timeout = timer.C
	}

	var (
		waitErr        error
		terminationErr error
		status         = runstore.StatusOK
		errText        string
	)
	select {
	case waitErr = <-waitDone:
	case <-timeout:
		status = runstore.StatusTimeout
		errText = timeoutText(r.config.Timeout, r.handle.Meta.TaskTimeoutDefault)
		terminationErr = terminate(r.cmd, r.config.Grace, r.killTree)
		waitErr = <-waitDone
	case request := <-r.stop:
		status = request.status
		errText = request.errText
		terminationErr = terminate(r.cmd, r.config.Grace, r.killTree)
		waitErr = <-waitDone
	}
	exitCode := 0
	exited := false
	if r.cmd.ProcessState != nil {
		exitCode = r.cmd.ProcessState.ExitCode()
		exited = r.cmd.ProcessState.Success()
	}
	// Wait folds two unrelated failures into one error. The process exiting
	// non-zero arrives as *exec.ExitError; a failure to drain its output while
	// the process itself succeeded arrives as anything else, ErrWaitDelay among
	// them. Only the first is the task's own status. Calling the second nonzero
	// contradicts the zero exit code standing beside it in the same receipt, so
	// it stays out of the status and is reported as what it is.
	var exitErr *exec.ExitError
	if waitErr != nil && exited && !errors.As(waitErr, &exitErr) {
		errText = joinErrorText(errText, fmt.Errorf("capturing task output failed: %w", waitErr))
		waitErr = nil
	}
	if status == runstore.StatusOK && waitErr != nil {
		status = runstore.StatusNonzero
	}
	if errText == "" {
		errText = errorText(waitErr, status)
	}
	if terminationErr != nil {
		errText = joinErrorText(errText, terminationErr)
	}
	denied := deniedWrite(status, r.handle.Meta.WriteScope, r.stderrTail.String())
	if denied != nil {
		errText = joinErrorText(errText, denied)
	}
	var cleanupErr error
	if r.cleanup != nil {
		cleanupErr = r.cleanup()
	}
	finalErr := r.handle.Finish(
		status,
		exitCode,
		errText,
		r.stdoutTail.Truncated(),
		r.stderrTail.Truncated(),
	)
	r.complete(
		compact(
			r.handle.Meta,
			status == runstore.StatusOK,
			exitCode,
			status,
			r.stderrTail.String(),
			r.stdoutTail.String(),
		),
		errors.Join(finalErr, terminationErr, cleanupErr),
	)
}

func (r *Run) complete(result Result, finalErr error) {
	r.mu.Lock()
	r.meta = cloneMeta(r.handle.Meta)
	r.result = result
	r.finalErr = finalErr
	r.metadataRepairNeeded = errors.Is(finalErr, runstore.ErrFinalMetadataPersistence)
	r.mu.Unlock()
	close(r.done)
}

// Done closes when the process and its ledger entry are terminal.
func (r *Run) Done() <-chan struct{} { return r.done }

// Snapshot returns the latest non-blocking receipt.
func (r *Run) Snapshot() Result {
	r.mu.RLock()
	if r.result.RunID != "" {
		result := r.result
		r.mu.RUnlock()
		return result
	}
	meta := r.meta
	r.mu.RUnlock()
	return compact(
		meta,
		false,
		0,
		runstore.StatusRunning,
		r.stderrTail.String(),
		r.stdoutTail.String(),
	)
}

// Wait returns when the run finishes or ctx expires without stopping the process.
func (r *Run) Wait(ctx context.Context) Result {
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	return r.Snapshot()
}

// Stop terminates a running process and records it as cancelled.
func (r *Run) Stop() error { return r.StopWithReason("Task cancelled") }

// StopWithReason terminates a running process, records it as cancelled and returns
// once it has finished. Reason becomes the ledger error text and, through
// StatusMessage, the receipt message.
func (r *Run) StopWithReason(reason string) error {
	select {
	case <-r.done:
		return r.Err()
	default:
	}
	r.stopOnce.Do(func() {
		r.stop <- stopRequest{
			status:  runstore.StatusCancelled,
			errText: reason,
		}
	})
	<-r.done
	return r.Err()
}

// Err returns a ledger finalization error, if one occurred.
func (r *Run) Err() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.finalErr
}

// NeedsMetadataRepair reports whether the terminal ledger write failed. A run
// may have another final error without needing to stay retained by the manager.
func (r *Run) NeedsMetadataRepair() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.metadataRepairNeeded
}

// Meta returns the newest in-memory metadata snapshot for this run.
func (r *Run) Meta() runstore.Meta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneMeta(r.meta)
}

func cloneMeta(meta runstore.Meta) runstore.Meta {
	meta.Args = append([]string(nil), meta.Args...)
	meta.WriteScope = append([]string(nil), meta.WriteScope...)
	return meta
}

// RepairFinalMetadata retries a terminal metadata write that failed during
// finalization. It never reopens or rewrites the run logs.
func (r *Run) RepairFinalMetadata() error {
	select {
	case <-r.done:
	default:
		return fmt.Errorf("run %q is not terminal", r.Snapshot().RunID)
	}
	if err := r.handle.PersistFinal(); err != nil {
		return fmt.Errorf("persist final run metadata: %w", err)
	}
	r.mu.Lock()
	r.metadataRepairNeeded = false
	r.mu.Unlock()
	return nil
}

// Execute starts cmd and preserves the synchronous cancellation semantics.
func Execute(
	ctx context.Context,
	cmd *exec.Cmd,
	handle *runstore.Handle,
	config Config,
) (Result, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if cmd == nil || handle == nil {
			return Result{}, fmt.Errorf("command and run handle are required")
		}
		finalErr := handle.Finish(runstore.StatusCancelled, -1, ctxErr.Error(), false, false)
		return compact(
			handle.Meta,
			false,
			-1,
			runstore.StatusCancelled,
			"",
			"",
		), finalErr
	}
	run, startErr := Start(cmd, handle, config)
	if run == nil {
		return Result{}, startErr
	}
	if startErr != nil {
		return run.Snapshot(), errors.Join(startErr, run.Err())
	}
	select {
	case <-run.Done():
		return run.Snapshot(), run.Err()
	case <-ctx.Done():
		stopErr := run.Stop()
		return run.Snapshot(), errors.Join(stopErr, run.Err())
	}
}

func compact(
	meta runstore.Meta,
	ok bool,
	exitCode int,
	status runstore.Status,
	stderr string,
	stdout string,
) Result {
	duration := meta.DurationMS
	if duration == 0 && status == runstore.StatusRunning {
		duration = time.Since(meta.StartedAt).Milliseconds()
	}
	result := Result{
		RunID:      meta.RunID,
		OK:         ok,
		DurationMS: duration,
		Message:    StatusMessage(meta),
		Status:     status,
		LogsReady:  true,
	}
	if status != runstore.StatusRunning {
		result.ExitCode = &exitCode
	}
	if !ok {
		result.StderrTail = stderr
		result.StdoutTail = stdout
	}
	return result
}

// StatusMessage is the message a terminal or recorded run reports.
func StatusMessage(meta runstore.Meta) string {
	if meta.Error != "" {
		switch meta.Status {
		case runstore.StatusTimeout, runstore.StatusCancelled, runstore.StatusSpawnError:
			return meta.Error
		case runstore.StatusOK, runstore.StatusNonzero:
			return statusMessage(meta.Status) + ": " + meta.Error
		case runstore.StatusRunning:
			// The ledger can hold a metadata-write warning while the task runs.
		}
	}
	return statusMessage(meta.Status)
}

func statusMessage(status runstore.Status) string {
	switch status {
	case runstore.StatusOK:
		return "OK"
	case runstore.StatusRunning:
		return "Task is running"
	case runstore.StatusNonzero:
		return "Task exited with a non-zero status"
	case runstore.StatusTimeout:
		return "Task timed out"
	case runstore.StatusCancelled:
		return "Task cancelled"
	case runstore.StatusSpawnError:
		return "Failed to start task"
	default:
		return "Unknown task status"
	}
}

func errorText(waitErr error, status runstore.Status) string {
	if waitErr == nil || status == runstore.StatusOK {
		return ""
	}
	return waitErr.Error()
}

func joinErrorText(text string, err error) string {
	if text == "" {
		return err.Error()
	}
	return errors.Join(errors.New(text), err).Error()
}

// deniedWrite reports a write the scope refused although the command went on to
// exit zero: a shell list keeps only the status of its last command, so the
// exit code alone would tell the caller that everything was written. The
// boundary leaves no other trace than the kernel's text on stderr.
func deniedWrite(status runstore.Status, scope []string, stderr string) error {
	const (
		kernelText   = "operation not permitted"
		maxLineBytes = 512
	)
	if status != runstore.StatusOK || len(scope) == 0 {
		return nil
	}
	for line := range strings.Lines(stderr) {
		if !strings.Contains(strings.ToLower(line), kernelText) {
			continue
		}
		line = strings.TrimSpace(line)
		if len(line) > maxLineBytes {
			line = strings.ToValidUTF8(line[:maxLineBytes], "") + "..."
		}
		return fmt.Errorf(
			"the exit code is 0, but stderr reports a refused operation: %q; "+
				"only write_scope is writable",
			line,
		)
	}
	return nil
}

func writeExecutorWarning(handle *runstore.Handle, err error) error {
	message := "just-mcp-work: process-tree setup warning: " + err.Error() + "\n"
	_, writeErr := handle.Stderr().Write([]byte(message))
	if writeErr != nil {
		return fmt.Errorf("write executor warning: %w", writeErr)
	}
	return nil
}

// Tail retains only the newest bytes written to it.
//
//nolint:govet // Field order keeps the protected buffer fields together.
type Tail struct {
	mu        sync.Mutex
	buffer    []byte
	capacity  int
	truncated bool
}

// NewTail creates a bounded stream tail.
func NewTail(capacity int) *Tail {
	if capacity < 0 {
		capacity = 0
	}
	return &Tail{capacity: capacity}
}

// Write implements io.Writer.
func (t *Tail) Write(data []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.capacity == 0 {
		t.truncated = t.truncated || len(data) > 0
		return len(data), nil
	}
	if len(data) > t.capacity {
		t.buffer = append(t.buffer[:0], data[len(data)-t.capacity:]...)
		t.truncated = true
		return len(data), nil
	}
	overflow := len(t.buffer) + len(data) - t.capacity
	if overflow > 0 {
		copy(t.buffer, t.buffer[overflow:])
		t.buffer = t.buffer[:len(t.buffer)-overflow]
		t.truncated = true
	}
	t.buffer = append(t.buffer, data...)
	return len(data), nil
}

// String returns a stable snapshot.
func (t *Tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buffer)
}

// Truncated reports whether old stream bytes were discarded.
func (t *Tail) Truncated() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.truncated
}
