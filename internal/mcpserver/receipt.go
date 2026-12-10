// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/executor"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

const (
	// failureTailBytes is how much of each stream the receipt of a failed run
	// carries when the call sets no tail_bytes.
	failureTailBytes int64 = 4096
	// smallOutputBytes is how much output of a successful shell command its
	// receipt carries whole: a second call to read it would cost more than it
	// does. A task stays silent, because its success is the whole answer.
	smallOutputBytes int64 = 512
	// runningMessage is what an agent forgets most often after a start.
	runningMessage = "Nothing reports completion: call wait_run before you end your turn."
	// stoppedMessage and orphanedMessage replace it for a run that no wait ends.
	stoppedMessage = "A signal suspended the process, it will not go on by itself: " +
		"call stop_run."
	orphanedMessage = "The server that started this run is gone, so its status will not " +
		"change: do not wait, read its logs."
)

// shellRunner is the runner name of an ad-hoc shell command.
const shellRunner = "shell"

// runReceipt is the answer of every tool that starts, follows, or stops a run.
// It carries what the caller needs to choose its next step and nothing else:
// agents pay for every field on every call. get_run returns the whole record.
//
//nolint:govet,lll // Field order follows the stable MCP response shape; the schema help text is one string per field.
type runReceipt struct {
	RunID           string          `json:"run_id,omitempty"`
	Status          runstore.Status `json:"status,omitempty"`
	ExitCode        *int            `json:"exit_code,omitempty" jsonschema:"absent while running"`
	DurationMS      *int64          `json:"duration_ms,omitempty"`
	LastOutputAgeMS *int64          `json:"last_output_age_ms,omitempty" jsonschema:"while running: silence so far"`
	AlreadyFinished bool            `json:"already_finished,omitempty"`
	CWD             string          `json:"cwd,omitempty" jsonschema:"where the run worked"`
	Message         string          `json:"message,omitempty"`
	StdoutTail      string          `json:"stdout_tail,omitempty"`
	StderrTail      string          `json:"stderr_tail,omitempty"`
	StdoutBytes     int64           `json:"stdout_bytes,omitempty" jsonschema:"stream size, when stdout_tail is not all of it"`
	StderrBytes     int64           `json:"stderr_bytes,omitempty" jsonschema:"stream size, when stderr_tail is not all of it"`
	StdoutPath      string          `json:"stdout_path,omitempty" jsonschema:"complete log of a failed run"`
	StderrPath      string          `json:"stderr_path,omitempty" jsonschema:"complete log of a failed run"`
	Error           *toolError      `json:"error,omitempty"`
}

// rejectedReceipt is the receipt of a call refused before a run record exists.
func rejectedReceipt(err error) runReceipt {
	return runReceipt{Error: newToolError(err)}
}

// startedReceipt answers a start: the run ID and what to do with it. A run that
// has already finished gets its final receipt, which saves the wait.
func (s *Server) startedReceipt(run *executor.Run) runReceipt {
	meta := run.Meta()
	if meta.Status != runstore.StatusRunning {
		return s.receiptFor(meta, nil)
	}
	return runReceipt{RunID: meta.RunID, Status: meta.Status, Message: runningMessage}
}

// receiptByID is the current receipt of a recorded run.
func (s *Server) receiptByID(runID string, tailBytes *int64) (runReceipt, error) {
	meta, _, err := s.metaFor(runID)
	if err != nil {
		return runReceipt{}, fmt.Errorf("read run metadata: %w", err)
	}
	return s.receiptFor(meta, tailBytes), nil
}

// receiptFor describes the run at the moment of meta. A nil tailBytes leaves
// the amount of output to defaultTail. Output that cannot be read is named in
// the message: the status is known without it.
func (s *Server) receiptFor(meta runstore.Meta, tailBytes *int64) runReceipt {
	output := runReceipt{
		RunID:      meta.RunID,
		Status:     meta.Status,
		DurationMS: new(durationFor(meta)),
	}
	if meta.Status == runstore.StatusRunning {
		output.Message = nextStep(meta)
	} else {
		output.ExitCode = new(meta.ExitCode)
		output.CWD = meta.CWD
		output.Message = finishedMessage(meta)
	}
	if err := s.attachOutput(&output, meta, tailBytes); err != nil {
		output.addToMessage(err.Error())
	}
	return output
}

func (output *runReceipt) addToMessage(text string) {
	if output.Message != "" {
		output.Message += "; "
	}
	output.Message += text
}

// nextStep is what the reader of an unfinished run's receipt does next.
func nextStep(meta runstore.Meta) string {
	if !runstore.ProcessMatches(meta.OwnerPID, meta.OwnerIdentity) {
		return orphanedMessage
	}
	if runstore.ProcessMatches(meta.PID, meta.ProcessIdentity) &&
		runstore.ProcessStopped(meta.PID) {
		return stoppedMessage
	}
	return runningMessage
}

// finishedMessage is what status and exit_code do not say about a finished run.
func finishedMessage(meta runstore.Meta) string {
	if meta.Status == runstore.StatusNonzero &&
		meta.Error == fmt.Sprintf("exit status %d", meta.ExitCode) {
		return ""
	}
	return meta.Error
}

func (s *Server) attachOutput(
	output *runReceipt,
	meta runstore.Meta,
	tailBytes *int64,
) error {
	logs, err := s.store.LogState(meta.RunID)
	if err != nil {
		return fmt.Errorf("read run log state: %w", err)
	}
	running := meta.Status == runstore.StatusRunning
	if running {
		age := outputAge(meta, logs)
		output.LastOutputAgeMS = &age
	}
	limit := defaultTail(meta, logs)
	if tailBytes != nil {
		limit = *tailBytes
	}
	if running && limit == 0 {
		// The size of an unfinished stream decides nothing.
		return nil
	}
	var stdoutErr, stderrErr error
	output.StdoutTail, output.StdoutBytes, stdoutErr = s.tail(
		meta.RunID,
		"stdout",
		logs.StdoutBytes,
		limit,
	)
	output.StderrTail, output.StderrBytes, stderrErr = s.tail(
		meta.RunID,
		"stderr",
		logs.StderrBytes,
		limit,
	)
	return errors.Join(stdoutErr, stderrErr, s.attachLogPaths(output))
}

// defaultTail is the output a receipt carries when the call sets no tail_bytes.
func defaultTail(meta runstore.Meta, logs runstore.LogState) int64 {
	switch meta.Status {
	case runstore.StatusRunning:
		return 0
	case runstore.StatusOK:
		if meta.Runner == shellRunner && logs.StdoutBytes+logs.StderrBytes <= smallOutputBytes {
			return smallOutputBytes
		}
		return 0
	case runstore.StatusNonzero,
		runstore.StatusTimeout,
		runstore.StatusCancelled,
		runstore.StatusSpawnError:
	}
	return failureTailBytes
}

// tail returns the end of one stream and, when that is not all of it, the size
// of the stream.
func (s *Server) tail(runID, stream string, size, limit int64) (string, int64, error) {
	if size == 0 {
		return "", 0, nil
	}
	data, err := s.store.ReadLogTail(runID, stream, limit)
	if err != nil {
		return "", size, fmt.Errorf("read %s tail: %w", stream, err)
	}
	if int64(len(data)) < size {
		return string(data), size, nil
	}
	return string(data), 0, nil
}

// attachLogPaths names the complete log of each stream a failed run's receipt
// does not show whole: that is where its reader goes next.
func (s *Server) attachLogPaths(output *runReceipt) error {
	if output.Status == runstore.StatusOK || output.Status == runstore.StatusRunning ||
		output.StdoutBytes == 0 && output.StderrBytes == 0 {
		return nil
	}
	stdoutPath, stderrPath, err := s.store.LogPaths(output.RunID)
	if err != nil {
		return fmt.Errorf("locate run logs: %w", err)
	}
	if output.StdoutBytes > 0 {
		output.StdoutPath = stdoutPath
	}
	if output.StderrBytes > 0 {
		output.StderrPath = stderrPath
	}
	return nil
}

// leaveStdoutToItsLog takes the text of stdout out of a finished run's receipt.
// A failed run's receipt then names the log, as for any text it does not carry.
func (s *Server) leaveStdoutToItsLog(output *runReceipt) {
	output.StdoutTail, output.StdoutBytes = "", 0
	if output.Status == runstore.StatusOK {
		return
	}
	stdoutPath, _, err := s.store.LogPaths(output.RunID)
	if err != nil {
		output.addToMessage(fmt.Sprintf("locate run logs: %v", err))
		return
	}
	output.StdoutPath = stdoutPath
}

// outputAge is how long a run has been silent, counted from its start while it
// has written nothing.
func outputAge(meta runstore.Meta, logs runstore.LogState) int64 {
	last := logs.LastOutputAt
	if last.IsZero() {
		last = meta.StartedAt
	}
	return maxDuration(time.Since(last), 0).Milliseconds()
}

// runRecord is everything known about one run: the ledger's record, the verdict
// it amounts to, the state of a live process, and the absolute log paths, so a
// client can read a whole log with its own tools.
//
//nolint:govet // Field order follows the stable MCP JSON response shape.
type runRecord struct {
	runstore.Meta
	OK         bool       `json:"ok"`
	Completed  bool       `json:"completed"`
	StdoutPath string     `json:"stdout_path"`
	StderrPath string     `json:"stderr_path"`
	Live       *liveState `json:"live,omitempty" jsonschema:"present while the run is not finished"`
}

// liveState is what can be observed only while the run is not finished.
//
//nolint:govet // Field order follows the stable MCP JSON response shape.
type liveState struct {
	ProcessAlive        bool   `json:"process_alive"`
	ProcessStopped      bool   `json:"process_stopped,omitempty"`
	OwnedByThis         bool   `json:"owned_by_this_server"`
	LastOutputAgeMS     int64  `json:"last_output_age_ms"`
	TimeToTaskTimeoutMS *int64 `json:"time_to_task_timeout_ms,omitempty"`
}

func (s *Server) runRecordFor(meta runstore.Meta) (*runRecord, error) {
	stdoutPath, stderrPath, err := s.store.LogPaths(meta.RunID)
	if err != nil {
		return nil, fmt.Errorf("locate run logs: %w", err)
	}
	record := &runRecord{
		Meta:       meta,
		OK:         meta.Status == runstore.StatusOK,
		Completed:  meta.Status != runstore.StatusRunning,
		StdoutPath: stdoutPath,
		StderrPath: stderrPath,
	}
	if record.Completed {
		return record, nil
	}
	logs, err := s.store.LogState(meta.RunID)
	if err != nil {
		return nil, fmt.Errorf("read run log state: %w", err)
	}
	record.DurationMS = durationFor(meta)
	record.StdoutBytes = logs.StdoutBytes
	record.StderrBytes = logs.StderrBytes
	alive := runstore.ProcessMatches(meta.PID, meta.ProcessIdentity)
	record.Live = &liveState{
		ProcessAlive:   alive,
		ProcessStopped: alive && runstore.ProcessStopped(meta.PID),
		OwnedByThis: meta.OwnerPID == os.Getpid() &&
			runstore.ProcessMatches(meta.OwnerPID, meta.OwnerIdentity),
		LastOutputAgeMS: outputAge(meta, logs),
	}
	if meta.TaskTimeoutMS != nil {
		limit := time.Duration(*meta.TaskTimeoutMS) * time.Millisecond
		left := maxDuration(limit-time.Since(meta.StartedAt), 0).Milliseconds()
		record.Live.TimeToTaskTimeoutMS = &left
	}
	return record, nil
}
