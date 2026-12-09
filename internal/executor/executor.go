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

// Run is one started process that can be observed or stopped independently of a request.
//
//nolint:govet // Fields stay grouped by process lifecycle ownership.
type Run struct {
	cmd        *exec.Cmd
	handle     *runstore.Handle
	config     Config
	stdoutTail *Tail
	stderrTail *Tail
	// refusals watch both streams of a run with a write scope, and no others:
	// nothing refuses the writes of the rest.
	refusals []*refusalScan
	killTree func() error
	cleanup  func() error
	done     chan struct{}
	stop     chan stopRequest
	stopOnce sync.Once

	mu                   sync.RWMutex
	meta                 runstore.Meta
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
	stdout := []io.Writer{handle.Stdout(), run.stdoutTail}
	stderr := []io.Writer{handle.Stderr(), run.stderrTail}
	if len(handle.Meta.WriteScope) > 0 {
		inStderr, inStdout := &refusalScan{}, &refusalScan{}
		run.refusals = []*refusalScan{inStderr, inStdout}
		stdout = append(stdout, inStdout)
		stderr = append(stderr, inStderr)
	}
	cmd.Stdout = io.MultiWriter(stdout...)
	cmd.Stderr = io.MultiWriter(stderr...)
	cmd.WaitDelay = config.Grace
	prepare(cmd)
	if err := cmd.Start(); err != nil {
		run.complete(handle.Finish(
			runstore.StatusSpawnError,
			-1,
			err.Error(),
			run.stdoutTail.Truncated(),
			run.stderrTail.Truncated(),
		))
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
	r.complete(errors.Join(err, terminationErr, waitErr, cleanupErr, finalErr))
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
	if denied := deniedWrite(status, r.refusals); denied != nil {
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
	r.complete(errors.Join(finalErr, terminationErr, cleanupErr))
}

func (r *Run) complete(finalErr error) {
	r.mu.Lock()
	r.meta = cloneMeta(r.handle.Meta)
	r.finalErr = finalErr
	r.metadataRepairNeeded = errors.Is(finalErr, runstore.ErrFinalMetadataPersistence)
	r.mu.Unlock()
	close(r.done)
}

// Done closes when the process and its ledger entry are terminal.
func (r *Run) Done() <-chan struct{} { return r.done }

// Wait returns when the run finishes or ctx expires without stopping the process.
func (r *Run) Wait(ctx context.Context) runstore.Meta {
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	return r.Meta()
}

// Stop terminates a running process and records it as cancelled.
func (r *Run) Stop() error { return r.StopWithReason("Task cancelled") }

// StopWithReason terminates a running process, records it as cancelled and returns
// once it has finished. Reason becomes the ledger error text.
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
	meta.EnvNames = append([]string(nil), meta.EnvNames...)
	meta.WriteScope = append([]string(nil), meta.WriteScope...)
	return meta
}

// RepairFinalMetadata retries a terminal metadata write that failed during
// finalization. It never reopens or rewrites the run logs.
func (r *Run) RepairFinalMetadata() error {
	select {
	case <-r.done:
	default:
		return fmt.Errorf("run %q is not terminal", r.Meta().RunID)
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
) (runstore.Meta, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if cmd == nil || handle == nil {
			return runstore.Meta{}, fmt.Errorf("command and run handle are required")
		}
		if err := handle.Finish(
			runstore.StatusCancelled,
			-1,
			ctxErr.Error(),
			false,
			false,
		); err != nil {
			return handle.Meta, fmt.Errorf("finish cancelled run: %w", err)
		}
		return handle.Meta, nil
	}
	run, startErr := Start(cmd, handle, config)
	if run == nil {
		return runstore.Meta{}, startErr
	}
	if startErr != nil {
		return run.Meta(), errors.Join(startErr, run.Err())
	}
	select {
	case <-run.Done():
		return run.Meta(), run.Err()
	case <-ctx.Done():
		stopErr := run.Stop()
		return run.Meta(), errors.Join(stopErr, run.Err())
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
// exit zero: a shell list keeps only the status of its last command and a
// pipeline that of its last part, so the exit code alone would tell the caller
// that everything was written. The boundary leaves no other trace than the
// kernel's text in the output.
func deniedWrite(status runstore.Status, refusals []*refusalScan) error {
	if status != runstore.StatusOK {
		return nil
	}
	for _, stream := range refusals {
		if line := stream.refusal(); line != "" {
			return fmt.Errorf(
				"the exit code is 0, but the output reports a refused operation: %q; "+
					"only write_scope is writable",
				line,
			)
		}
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
