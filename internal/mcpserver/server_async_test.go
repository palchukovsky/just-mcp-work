// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/palchukovsky/just-mcp-work/internal/policy"
	"github.com/palchukovsky/just-mcp-work/internal/runmanager"
	"github.com/palchukovsky/just-mcp-work/internal/runstore"
)

func TestSyncShellReceiptTails(t *testing.T) {
	requested := int64(4096)
	small := int64(3)
	zero := int64(0)
	failingCommand := "printf stdout; printf stderr >&2; exit 1"
	smallTailCommand := "printf 0123456789; printf abcdefghijklmnop >&2"
	successTails := receiptTails{stdout: "shell-output"}
	failingTails := receiptTails{stdout: "stdout", stderr: "stderr"}
	smallTails := receiptTails{stdout: "789", stderr: "nop"}
	smallStdoutBytes := int64(10)
	smallStderrBytes := int64(16)
	if runtime.GOOS == "windows" {
		failingCommand = "echo stdout& echo stderr>&2& exit /b 1"
		smallTailCommand = "echo 0123456789& echo abcdefghijklmnop>&2"
		successTails = receiptTails{stdout: "shell-output\r\n"}
		failingTails = receiptTails{stdout: "stdout\r\n", stderr: "stderr\r\n"}
		smallTails = receiptTails{stdout: "9\r\n", stderr: "p\r\n"}
		smallStdoutBytes += 2
		smallStderrBytes += 2
	}
	for _, test := range []struct {
		name            string
		command         string
		tailBytes       *int64
		status          runstore.Status
		wantTails       receiptTails
		wantTailLen     int
		wantStdoutBytes int64
		wantStderrBytes int64
	}{
		{
			name:      "requested success",
			command:   shellOutputCommand(),
			tailBytes: &requested,
			status:    runstore.StatusOK,
			wantTails: successTails,
		},
		{
			name:      "omitted small success",
			command:   shellOutputCommand(),
			status:    runstore.StatusOK,
			wantTails: successTails,
		},
		{
			name:      "omitted failing",
			command:   failingCommand,
			status:    runstore.StatusNonzero,
			wantTails: failingTails,
		},
		{
			name:            "zero failing",
			command:         failingCommand,
			tailBytes:       &zero,
			status:          runstore.StatusNonzero,
			wantTails:       receiptTails{},
			wantStdoutBytes: int64(len(failingTails.stdout)),
			wantStderrBytes: int64(len(failingTails.stderr)),
		},
		{
			name:            "requested small tail",
			command:         smallTailCommand,
			tailBytes:       &small,
			status:          runstore.StatusOK,
			wantTails:       smallTails,
			wantTailLen:     int(small),
			wantStdoutBytes: smallStdoutBytes,
			wantStderrBytes: smallStderrBytes,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
			_, receipt, err := server.runShellCommand(
				context.Background(),
				nil,
				runShellCommandInput{Command: test.command, TailBytes: test.tailBytes},
			)
			if err != nil || receipt.Status != test.status {
				t.Fatalf("runShellCommand = %#v, %v", receipt, err)
			}
			gotTails := receiptTails{stdout: receipt.StdoutTail, stderr: receipt.StderrTail}
			if gotTails != test.wantTails {
				t.Fatalf("receipt tails = %#v, want %#v", gotTails, test.wantTails)
			}
			if test.wantTailLen > 0 &&
				(len(receipt.StdoutTail) != test.wantTailLen || len(receipt.StderrTail) != test.wantTailLen) {
				t.Fatalf(
					"tail lengths = %d/%d, want %d",
					len(receipt.StdoutTail),
					len(receipt.StderrTail),
					test.wantTailLen,
				)
			}
			if receipt.StdoutBytes != test.wantStdoutBytes {
				t.Fatalf("stdout_bytes = %d, want %d", receipt.StdoutBytes, test.wantStdoutBytes)
			}
			if receipt.StderrBytes != test.wantStderrBytes {
				t.Fatalf("stderr_bytes = %d, want %d", receipt.StderrBytes, test.wantStderrBytes)
			}
		})
	}
}

type receiptTails struct {
	stdout string
	stderr string
}

func TestSyncShellTailBytesRejectBeforeRunStart(t *testing.T) {
	for _, tailBytes := range []int64{-1, 65537} {
		t.Run(strconv.FormatInt(tailBytes, 10), func(t *testing.T) {
			root := t.TempDir()
			server := newShellTestServer(t, root, policy.ShellEnabled)
			marker := filepath.Join(root, "tail-bytes-marker")
			result, receipt, err := server.runShellCommand(
				context.Background(),
				nil,
				runShellCommandInput{
					Command:   shellMarkerCommand(marker),
					TailBytes: &tailBytes,
				},
			)
			if err != nil || result == nil || !result.IsError ||
				receipt.Error == nil || receipt.Error.Message != "tail_bytes must be between 0 and 65536" {
				t.Fatalf("invalid tail_bytes result = %#v, %#v, %v", result, receipt, err)
			}
			page, listErr := server.store.ListRecent(1)
			if listErr != nil || len(page.Runs) != 0 {
				t.Fatalf("runs after invalid tail_bytes = %#v, %v", page, listErr)
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatalf("invalid tail_bytes started command: %v", statErr)
			}
		})
	}
}

func TestSyncShellTailBytesAcceptsUpperBound(t *testing.T) {
	tailBytes := int64(65536)
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	result, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: shellOutputCommand(), TailBytes: &tailBytes},
	)
	if err != nil || result != nil || receipt.Status != runstore.StatusOK {
		t.Fatalf("tail_bytes=65536 = %#v, %#v, %v, want a completed run", result, receipt, err)
	}
}

func TestSyncShellStdoutJSON(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		mode           string
		stdout         string
		wantJSON       string
		wantStdoutTail string
		tailBytes      *int64
		wantErrorParts []string
		wantJSONSet    bool
	}{
		{
			name:           "object with independent tail",
			mode:           "stdout",
			stdout:         `{"answer":42}`,
			wantJSON:       `{"answer":42}`,
			wantJSONSet:    true,
			wantStdoutTail: `r":42}`,
			tailBytes:      new(int64(6)),
		},
		{
			name:        "array",
			mode:        "stdout",
			stdout:      `["one",2,false]`,
			wantJSON:    `["one",2,false]`,
			wantJSONSet: true,
		},
		{
			name:        "largest exact integer",
			mode:        "stdout",
			stdout:      `{"id":9007199254740992}`,
			wantJSON:    `{"id":9007199254740992}`,
			wantJSONSet: true,
		},
		{
			name:           "integer beyond the exact float64 range",
			mode:           "stdout",
			stdout:         `{"id":9007199254740993}`,
			wantStdoutTail: `{"id":9007199254740993}`,
			wantErrorParts: []string{
				"stdout JSON number at $.id",
				"float64 round trip",
				"get_run_logs",
			},
		},
		{
			name:           "integer beyond int64",
			mode:           "stdout",
			stdout:         `{"id":99999999999999999999}`,
			wantStdoutTail: `{"id":99999999999999999999}`,
			wantErrorParts: []string{
				"stdout JSON number at $.id",
				"get_run_logs",
			},
		},
		{
			name:           "nested inexact integer names its path",
			mode:           "stdout",
			stdout:         `{"rows":[{"ok":1},{"id":9007199254740993}]}`,
			wantStdoutTail: `{"rows":[{"ok":1},{"id":9007199254740993}]}`,
			wantErrorParts: []string{
				"stdout JSON number at $.rows[1].id",
			},
		},
		{
			name:        "null",
			mode:        "stdout",
			stdout:      "null",
			wantJSON:    "null",
			wantJSONSet: true,
		},
		{
			name:           "invalid",
			mode:           "stdout",
			stdout:         "not JSON",
			wantStdoutTail: "not JSON",
			wantErrorParts: []string{"parse stdout as JSON:", "invalid character"},
		},
		{
			name:           "trailing value",
			mode:           "stdout",
			stdout:         `{"answer":42} false`,
			wantStdoutTail: `{"answer":42} false`,
			wantErrorParts: []string{"parse stdout as JSON:", "multiple JSON values"},
		},
		{
			name:           "invalid UTF-8",
			mode:           "invalid-utf8",
			wantStdoutTail: "{\"v\":\"\xff\"}",
			wantErrorParts: []string{"parse stdout as JSON:", "not valid UTF-8"},
		},
		{
			name: "oversize",
			mode: "oversize",
			wantErrorParts: []string{
				strconv.FormatInt(stdoutJSONLimit+1, 10),
				strconv.FormatInt(stdoutJSONLimit, 10),
				"get_run_logs",
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
			block := defineArgvShellBlockForTest(t, server, shellArgvHelperBase(testCase.mode), "")
			arguments := []string(nil)
			if testCase.mode == "stdout" {
				arguments = append(shellArgvHelperBase(testCase.mode), testCase.stdout)
			}
			_, receipt, err := server.runShellCommand(
				context.Background(),
				nil,
				runShellCommandInput{
					BlockID:      block.BlockID,
					Arguments:    arguments,
					TailBytes:    testCase.tailBytes,
					StdoutFormat: "json",
				},
			)
			if err != nil || receipt.Status != runstore.StatusOK {
				t.Fatalf("stdout JSON run = %#v, %v", receipt, err)
			}
			if receipt.StdoutTail != testCase.wantStdoutTail {
				t.Fatalf("stdout tail = %q, want %q", receipt.StdoutTail, testCase.wantStdoutTail)
			}
			encodedValue, marshalErr := json.Marshal(receipt.StdoutJSON)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			if testCase.wantJSONSet {
				if receipt.StdoutJSON == nil || string(encodedValue) != testCase.wantJSON ||
					receipt.StdoutJSONError != "" {
					t.Fatalf("structured stdout = %s, %q", encodedValue, receipt.StdoutJSONError)
				}
			} else {
				if receipt.StdoutJSON != nil {
					t.Fatalf("structured stdout = %#v, want unset", receipt.StdoutJSON)
				}
				for _, part := range testCase.wantErrorParts {
					if !strings.Contains(receipt.StdoutJSONError, part) {
						t.Fatalf("stdout_json_error = %q, want %q", receipt.StdoutJSONError, part)
					}
				}
			}
		})
	}
}

func TestSyncShellStdoutJSONAcceptsSizeLimit(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	block := defineArgvShellBlockForTest(t, server, shellArgvHelperBase("json-limit"), "")
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{BlockID: block.BlockID, StdoutFormat: "json"},
	)
	var value string
	var ok bool
	if receipt.StdoutJSON != nil {
		value, ok = (*receipt.StdoutJSON).(string)
	}
	if err != nil || receipt.Status != runstore.StatusOK || receipt.StdoutJSONError != "" || !ok ||
		len(value) != int(stdoutJSONLimit-2) || receipt.StdoutBytes != 0 {
		t.Fatalf(
			"size-limit structured stdout = %T/%d, %#v, %v",
			receipt.StdoutJSON,
			len(value),
			receipt,
			err,
		)
	}
}

func TestSyncShellStdoutJSONIsAbsentFromRunningReceipt(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	immediate := int64(0)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{
			Command:      shellSleepCommand(),
			MaxWaitMS:    &immediate,
			StdoutFormat: "json",
		},
	)
	if err != nil || receipt.Status != runstore.StatusRunning {
		t.Fatalf("running JSON run = %#v, %v", receipt, err)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "stdout_json") {
		t.Fatalf("running receipt has structured stdout fields: %s", encoded)
	}
	stopRunOrFail(t, server, receipt.RunID)
}

func TestSyncShellStdoutJSONOnAlreadyCompletedImmediateReceipt(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	run, output := server.startShellRun(
		context.Background(),
		runShellCommandInput{
			Arguments: append(shellArgvHelperBase("stdout"), `{"done":true}`),
		},
	)
	if run == nil || output.Error != nil {
		t.Fatalf("start terminal receipt fixture = %#v", output)
	}
	<-run.Done()
	receipt := server.shellCommandReceipt(
		server.waitForSyncReceipt(context.Background(), nil, run, time.Now(), nil),
		runShellCommandInput{StdoutFormat: "json"},
	)
	encoded, err := json.Marshal(receipt.StdoutJSON)
	if err != nil || receipt.Status != runstore.StatusOK ||
		receipt.StdoutJSON == nil || receipt.StdoutJSONError != "" ||
		string(encoded) != `{"done":true}` {
		t.Fatalf("already-completed immediate receipt = %s, %#v, %v", encoded, receipt, err)
	}
}

func TestSyncShellStdoutFormatRejectsBeforeRunStart(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	marker := filepath.Join(root, "stdout-format-marker")
	result, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{
			Command:      shellBlockMarkerCommand(marker),
			StdoutFormat: "yaml",
		},
	)
	if err != nil || result == nil || !result.IsError || receipt.Error == nil ||
		receipt.Error.Message != `stdout_format must be omitted or "json"` {
		t.Fatalf("invalid stdout_format result = %#v, %#v, %v", result, receipt, err)
	}
	page, listErr := server.store.ListRecent(1)
	if listErr != nil || len(page.Runs) != 0 {
		t.Fatalf("runs after invalid stdout_format = %#v, %v", page, listErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("invalid stdout_format started command: %v", statErr)
	}
}

// TestSyncShellStdoutJSONFollowsTheTerminalStatus keeps a cancelled or timed-out
// run from returning a confident stdout_json parsed from whatever reached the
// log before it stopped, and keeps a nonzero exit - which still printed its
// whole output - parsed as before.
func TestSyncShellStdoutJSONFollowsTheTerminalStatus(t *testing.T) {
	for _, testCase := range []struct {
		status   runstore.Status
		wantJSON bool
	}{
		{status: runstore.StatusNonzero, wantJSON: true},
		{status: runstore.StatusCancelled},
		{status: runstore.StatusTimeout},
		{status: runstore.StatusSpawnError},
	} {
		t.Run(string(testCase.status), func(t *testing.T) {
			server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
			handle, err := server.store.Begin(runstore.Meta{TaskID: "shell:command"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = handle.Stdout().Write([]byte(`{"complete":true}`)); err != nil {
				t.Fatal(err)
			}
			if err = handle.Finish(testCase.status, 0, "", false, false); err != nil {
				t.Fatal(err)
			}
			receipt := server.shellCommandReceipt(
				runReceipt{RunID: handle.Meta.RunID, Status: testCase.status},
				runShellCommandInput{StdoutFormat: "json"},
			)
			if testCase.wantJSON {
				encoded, marshalErr := json.Marshal(receipt.StdoutJSON)
				if marshalErr != nil || receipt.StdoutJSON == nil ||
					string(encoded) != `{"complete":true}` || receipt.StdoutJSONError != "" {
					t.Fatalf("terminal status structured stdout = %s, %q", encoded, receipt.StdoutJSONError)
				}
				return
			}
			if receipt.StdoutJSON != nil {
				t.Fatalf("unfinished run structured stdout = %#v, want unset", receipt.StdoutJSON)
			}
			for _, part := range []string{string(testCase.status), "get_run_logs"} {
				if !strings.Contains(receipt.StdoutJSONError, part) {
					t.Fatalf("stdout_json_error = %q, want %q", receipt.StdoutJSONError, part)
				}
			}
		})
	}
}

func TestSyncShellStdoutJSONReportsStoreReadFailure(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "shell:command"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Stdout().Write([]byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := handle.Finish(runstore.StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(
		filepath.Join(server.store.LogRoot(), handle.Meta.RunID, "stdout.log"),
	); err != nil {
		t.Fatal(err)
	}
	output := runShellCommandOutput{runReceipt: runReceipt{RunID: handle.Meta.RunID}}
	server.attachStdoutJSON(&output)
	if output.StdoutJSON != nil ||
		!strings.Contains(output.StdoutJSONError, "read stdout for JSON:") {
		t.Fatalf("store read failure = %#v", output)
	}
}

func TestStreamTruncationFlagsReachTheRunRecord(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	block := defineArgvShellBlockForTest(t, server, shellArgvHelperBase("truncate"), "")
	for _, testCase := range []struct {
		input runShellCommandInput
		want  bool
	}{
		{input: runShellCommandInput{BlockID: block.BlockID}, want: true},
		{input: runShellCommandInput{Command: shellOutputCommand()}},
	} {
		_, receipt, err := server.runShellCommand(context.Background(), nil, testCase.input)
		if err != nil || receipt.Status != runstore.StatusOK {
			t.Fatalf("run %#v = %#v, %v", testCase.input, receipt, err)
		}
		recorded := runRecordForTest(t, server, receipt.RunID)
		if recorded.StdoutTruncated != testCase.want || recorded.StderrTruncated != testCase.want {
			t.Errorf(
				"run %#v truncation = %t/%t, want %t",
				testCase.input,
				recorded.StdoutTruncated,
				recorded.StderrTruncated,
				testCase.want,
			)
		}
	}
}

// The bubble stops the clock, so the deadlines compare exactly.
func TestWaitUntilNeverPassesTheLongestCall(t *testing.T) {
	testCases := []struct {
		maxWaitMS *int64
		name      string
		wantErr   string
		want      time.Duration
	}{
		{name: "omitted", want: time.Minute},
		{name: "answer at once", maxWaitMS: new(int64(0)), want: 0},
		{name: "exact", maxWaitMS: new(int64(1500)), want: 1500 * time.Millisecond},
		{name: "longest", maxWaitMS: new(int64(110000)), want: 110 * time.Second},
		{name: "longer than a call may last", maxWaitMS: new(int64(600000)), want: 110 * time.Second},
		{name: "beyond a duration", maxWaitMS: new(int64(math.MaxInt64)), want: 110 * time.Second},
		{name: "as long as possible", maxWaitMS: new(int64(-1)), want: 110 * time.Second},
		{
			name:      "negative",
			maxWaitMS: new(int64(-2)),
			wantErr:   "max_wait_ms must be -1 or greater, got -2",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &Server{maxCallWait: maxCallWait}
				until, err := server.waitUntil(testCase.maxWaitMS, time.Minute)
				if testCase.wantErr != "" {
					if err == nil || err.Error() != testCase.wantErr {
						t.Fatalf("error = %v, want %q", err, testCase.wantErr)
					}
					return
				}
				if err != nil || time.Until(until) != testCase.want {
					t.Fatalf("wait = %v, %v, want %v", time.Until(until), err, testCase.want)
				}
			})
		})
	}
}

// An agent that asks for a longer wait than its client allows still gets an
// answer in time, and gets the result by repeating wait_run.
func TestLongWaitAnswersBeforeTheClientGivesUp(t *testing.T) {
	// The launch has to fit into its call too, so that call gets more time.
	const launchCallWait, waitCallWait = time.Second, 20 * time.Millisecond
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	for _, maxWaitMS := range []int64{-1, 600000} {
		server.maxCallWait = launchCallWait
		_, started, err := server.runShellCommand(
			context.Background(),
			nil,
			runShellCommandInput{Command: shellSleepCommand(), MaxWaitMS: &maxWaitMS},
		)
		if err != nil || started.Status != runstore.StatusRunning {
			t.Fatalf("max_wait_ms=%d = %#v, %v, want a running receipt", maxWaitMS, started, err)
		}
		server.maxCallWait = waitCallWait
		for _, input := range []waitRunInput{
			{RunID: started.RunID},
			{RunID: started.RunID, MaxWaitMS: &maxWaitMS},
		} {
			_, waited, waitErr := server.waitRun(context.Background(), nil, input)
			if waitErr != nil || waited.Status != runstore.StatusRunning {
				t.Fatalf("wait_run %#v = %#v, %v, want a running receipt", input, waited, waitErr)
			}
		}
		stopRunOrFail(t, server, started.RunID)
	}

	server.maxCallWait = launchCallWait
	_, started, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: shellBriefSleepCommand()},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("start = %#v, %v", started, err)
	}
	server.maxCallWait = waitCallWait
	finished := started
	for finished.Status == runstore.StatusRunning {
		if _, finished, err = server.waitRun(
			context.Background(),
			nil,
			waitRunInput{RunID: started.RunID},
		); err != nil {
			t.Fatal(err)
		}
	}
	if finished.Status != runstore.StatusOK {
		t.Fatalf("repeated wait_run = %#v, want the result", finished)
	}
}

func TestLongSyncDeadlineIsCutAndLogged(t *testing.T) {
	source := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	var log strings.Builder
	server, err := New(source.workspace, source.runners, source.store, Config{
		Shell:        policy.ShellEnabled,
		SyncDeadline: 5 * time.Minute,
		Logger:       slog.New(slog.NewTextHandler(&log, nil)),
	})
	if err != nil || server.config.SyncDeadline != maxCallWait {
		t.Fatalf("server = %#v, %v, want a sync deadline of %v", server, err, maxCallWait)
	}
	if !strings.Contains(log.String(), "sync_deadline=5m0s longest_call=1m50s") {
		t.Fatalf("log = %q, want the cut deadline", log.String())
	}
}

func TestWaitRunAcceptsLegacyTimeoutMS(t *testing.T) {
	legacy := int64(25)
	wait, err := waitRunInput{TimeoutMS: &legacy}.maxWait()
	if err != nil || wait == nil || *wait != 25 {
		t.Fatalf("legacy timeout_ms wait = %v, %v", wait, err)
	}
	current := int64(25)
	wait, err = waitRunInput{MaxWaitMS: &current, TimeoutMS: &legacy}.maxWait()
	if err != nil || wait == nil || *wait != 25 {
		t.Fatalf("matching wait aliases = %v, %v", wait, err)
	}
	legacy++
	if _, err = (waitRunInput{MaxWaitMS: &current, TimeoutMS: &legacy}).maxWait(); err == nil {
		t.Fatal("conflicting wait aliases must be rejected")
	}
}

func TestStartedRunIgnoresRequestCancellation(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	ctx, cancel := context.WithCancel(context.Background())
	_, started, err := server.startShellCommand(
		ctx,
		nil,
		startShellCommandInput{Command: shellSleepCommand()},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("start = %#v, %v", started, err)
	}
	cancel()
	time.Sleep(50 * time.Millisecond)
	recorded := runRecordForTest(t, server, started.RunID)
	if recorded.Status != runstore.StatusRunning {
		t.Fatalf("run after request cancellation = %#v, want still running", recorded)
	}
	if recorded.Live == nil || !recorded.Live.ProcessAlive {
		t.Fatalf("process must stay alive after request cancellation: %#v", recorded.Live)
	}
	stopRunOrFail(t, server, started.RunID)
}

func TestShellReadFromStdinSeesEndOfInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the command is a POSIX shell command")
	}
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	_, receipt, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: "read -r x; echo status=$?", TailBytes: new(int64(64))},
	)
	if err != nil || receipt.Status != runstore.StatusOK || receipt.StdoutTail != "status=1\n" {
		t.Fatalf("read from stdin = %#v, %v, want an immediate end of input", receipt, err)
	}
}

func TestStoppedProcessIsReported(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("process state is readable only on macOS and Linux")
	}
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	_, started, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: "kill -STOP $$; echo resumed"},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("start = %#v, %v", started, err)
	}
	defer stopRunOrFail(t, server, started.RunID)
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		recorded := runRecordForTest(t, server, started.RunID)
		if recorded.Live == nil {
			t.Fatalf("record of a stopped process = %#v, want running", recorded)
		}
		if recorded.Live.ProcessStopped {
			_, status, statusErr := server.getRunStatus(
				context.Background(),
				nil,
				getRunStatusInput{RunID: started.RunID},
			)
			if statusErr != nil || status.Message != stoppedMessage {
				t.Fatalf("receipt of a stopped process = %#v, %v", status, statusErr)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a stopped process was never reported as process_stopped")
}

// A run of another server ends while its owner lives, so the wait lasts as long as
// asked. Once the owner is gone nothing will end it, and the answer comes at once.
func TestForeignRunIsWaitedForWhileItsOwnerLives(t *testing.T) {
	for _, testCase := range []struct {
		newRun  func(*testing.T) (*Server, string)
		name    string
		message string
		waitMS  int64
		least   time.Duration
		most    time.Duration
	}{
		{
			name:    "live owner",
			newRun:  newRunOfLiveServer,
			message: runningMessage,
			waitMS:  100,
			least:   100 * time.Millisecond,
			most:    5 * time.Second,
		},
		{
			name:    "owner gone",
			newRun:  newForeignRun,
			message: orphanedMessage,
			waitMS:  6000,
			most:    5 * time.Second,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server, runID := testCase.newRun(t)
			assertNotOwned(t, server, runID)
			begin := time.Now()
			_, waited, err := server.waitRun(
				context.Background(),
				nil,
				waitRunInput{RunID: runID, MaxWaitMS: &testCase.waitMS},
			)
			elapsed := time.Since(begin)
			if err != nil || waited.Status != runstore.StatusRunning {
				t.Fatalf("wait on a foreign run = %#v, %v, want an unfinished snapshot", waited, err)
			}
			if waited.Message != testCase.message {
				t.Errorf("message = %q, want %q", waited.Message, testCase.message)
			}
			if elapsed < testCase.least || elapsed > testCase.most {
				t.Errorf(
					"wait took %v, want from %v to %v",
					elapsed, testCase.least, testCase.most,
				)
			}
		})
	}
}

func TestForeignRunCannotBeStopped(t *testing.T) {
	server, runID := newForeignRun(t)
	result, stopped, err := server.stopRun(context.Background(), nil, stopRunInput{RunID: runID})
	if err != nil || result == nil || !result.IsError || stopped.Error == nil {
		t.Fatalf("stopping a foreign run = %#v, %#v, %v, want a refusal", result, stopped, err)
	}
	if !strings.Contains(stopped.Error.Message, "cannot be stopped by this server") {
		t.Fatalf("refusal message = %q", stopped.Error.Message)
	}
}

// newRunOfLiveServer publishes a running ledger entry owned by another process,
// which lives until the test ends.
func newRunOfLiveServer(t *testing.T) (*Server, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	// #nosec G204,G702 -- fixed test binary and helper selector.
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestMCPServerHelperProcess")
	cmd.Env = append(os.Environ(), "JMW_TEST_HELPER_PROCESS=sleep")
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		//nolint:errcheck // Cancellation is the expected helper exit path.
		_ = cmd.Wait()
	})
	identity := runstore.ProcessIdentity(cmd.Process.Pid)
	if identity == "" {
		t.Skip("process identity is unavailable on this platform")
	}
	if !runstore.ProcessMatches(cmd.Process.Pid, identity) {
		t.Fatal("foreign helper must be live for the ownership assertion")
	}
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "shell:command"})
	if err != nil {
		t.Fatal(err)
	}
	finishRunningRunAtCleanup(t, handle)
	handle.Meta.OwnerPID = cmd.Process.Pid
	handle.Meta.OwnerIdentity = identity
	if persistErr := handle.PersistRunning(); persistErr != nil {
		t.Fatal(persistErr)
	}
	return server, handle.Meta.RunID
}

func assertNotOwned(t *testing.T, server *Server, runID string) {
	t.Helper()
	if recorded := runRecordForTest(t, server, runID); recorded.Live == nil ||
		recorded.Live.OwnedByThis {
		t.Fatalf("a run of another server is reported as owned: %#v", recorded.Live)
	}
}

func TestStatusDoesNotTreatReusedOwnerPIDAsThisServer(t *testing.T) {
	identity := runstore.ProcessIdentity(os.Getpid())
	if identity == "" {
		t.Skip("process identity is unavailable on this platform")
	}
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "shell:command"})
	if err != nil {
		t.Fatal(err)
	}
	finishRunningRunAtCleanup(t, handle)
	handle.Meta.OwnerPID = os.Getpid()
	handle.Meta.OwnerIdentity = identity + ":reused"
	if persistErr := handle.PersistRunning(); persistErr != nil {
		t.Fatal(persistErr)
	}
	assertNotOwned(t, server, handle.Meta.RunID)
}

func TestRunRecordUsesPersistedTaskTimeout(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	timeout := int64((10 * time.Second) / time.Millisecond)
	handle, err := server.store.Begin(
		runstore.Meta{TaskID: "shell:command", TaskTimeoutMS: &timeout},
	)
	if err != nil {
		t.Fatal(err)
	}
	finishRunningRunAtCleanup(t, handle)
	server.config.Timeout = 0
	server.config.TimeoutUnlimited = true
	recorded := runRecordForTest(t, server, handle.Meta.RunID)
	if recorded.TaskTimeoutMS == nil || *recorded.TaskTimeoutMS != timeout ||
		recorded.Live == nil || recorded.Live.TimeToTaskTimeoutMS == nil ||
		*recorded.Live.TimeToTaskTimeoutMS > timeout {
		t.Fatalf("persisted task timeout = %#v, %#v", recorded, recorded.Live)
	}
}

// TestRunRecordOfFinishedRunOmitsLiveState pins what the guide promises about a
// finished run: the task timeout itself stays, the countdown to it goes together
// with everything else that only a live process has.
func TestRunRecordOfFinishedRunOmitsLiveState(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	timeout := int64((10 * time.Second) / time.Millisecond)
	handle, err := server.store.Begin(
		runstore.Meta{TaskID: "shell:command", TaskTimeoutMS: &timeout},
	)
	if err != nil {
		t.Fatal(err)
	}
	if finishErr := handle.Finish(runstore.StatusOK, 0, "", false, false); finishErr != nil {
		t.Fatal(finishErr)
	}
	recorded := runRecordForTest(t, server, handle.Meta.RunID)
	if !recorded.Completed || !recorded.OK || recorded.TaskTimeoutMS == nil ||
		recorded.Live != nil {
		t.Fatalf("finished run record = %#v", recorded)
	}
}

func TestShutdownBudgetCoversTerminationAndWaitDelay(t *testing.T) {
	const grace = 3 * time.Second
	if got, want := shutdownBudget(grace), 2*grace+time.Second; got != want {
		t.Fatalf("shutdown budget = %v, want %v", got, want)
	}
}

func TestStatusZeroTailSuppressesLiveOutput(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	_, started, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: shellLongOutputCommand()},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("start shell command = %#v, %v", started, err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		state, stateErr := server.store.LogState(started.RunID)
		if stateErr == nil && state.StdoutBytes > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	zero := int64(0)
	_, status, err := server.getRunStatus(
		context.Background(),
		nil,
		getRunStatusInput{RunID: started.RunID, TailBytes: &zero},
	)
	if err != nil || status.StdoutTail != "" || status.StderrTail != "" {
		t.Fatalf("zero-tail status = %#v, %v", status, err)
	}
	stopRunOrFail(t, server, started.RunID)
}

func TestAdmissionRejectsBeforeRejectedShellCommandStarts(t *testing.T) {
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	server.manager = runmanager.New(server.stats.Invalidate, 1)
	_, first, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: shellSleepCommand()},
	)
	if err != nil || first.Status != runstore.StatusRunning {
		t.Fatalf("first shell command = %#v, %v", first, err)
	}
	marker := filepath.Join(root, "rejected-marker")
	_, rejected, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: shellMarkerCommand(marker)},
	)
	if err != nil || rejected.Status != runstore.StatusSpawnError {
		t.Fatalf("rejected shell command = %#v, %v", rejected, err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("rejected command created marker: %v", statErr)
	}
	stopRunOrFail(t, server, first.RunID)
}

func TestStatusRepairsFailedFinalMetadata(t *testing.T) {
	server, runID, _ := failedTerminalRun(t)
	_, status, err := server.getRunStatus(
		context.Background(),
		nil,
		getRunStatusInput{RunID: runID},
	)
	if err != nil || status.Status != runstore.StatusCancelled {
		t.Fatalf("repaired terminal status = %#v, %v", status, err)
	}
	_, stored, err := server.getRun(context.Background(), nil, getRunInput{RunID: runID})
	if err != nil || stored.Run.Status != runstore.StatusCancelled {
		t.Fatalf("repaired terminal metadata = %#v, %v", stored, err)
	}
	if stored.Run.Error != "server shutdown" {
		t.Fatalf("repaired terminal error = %q, want server shutdown", stored.Run.Error)
	}
	if status.Message != stored.Run.Error {
		t.Errorf("repaired terminal status message = %q, want %q", status.Message, stored.Run.Error)
	}
}

func TestListRunsRepairsFailedFinalMetadata(t *testing.T) {
	server, runID, _ := failedTerminalRun(t)
	_, listed, err := server.listRuns(
		context.Background(),
		nil,
		listRunsInput{Status: []string{string(runstore.StatusCancelled)}},
	)
	if err != nil || len(listed.Runs) != 1 ||
		listed.Runs[0].RunID != runID || listed.Runs[0].Status != runstore.StatusCancelled {
		t.Fatalf("listed repaired terminal run = %#v, %v", listed, err)
	}
}

func TestStatisticsRepairFailedFinalMetadata(t *testing.T) {
	server, runID, command := failedTerminalRun(t)
	immediate := int64(0)
	_, started, err := server.runShellCommand(
		context.Background(),
		nil,
		runShellCommandInput{Command: command, MaxWaitMS: &immediate},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("run after terminal repair = %#v, %v", started, err)
	}
	stopRunOrFail(t, server, started.RunID)
	meta, err := server.store.Get(runID)
	if err != nil || meta.Status != runstore.StatusCancelled {
		t.Fatalf("stored repaired terminal run = %#v, %v", meta, err)
	}
	stats, err := server.stats.For(meta.ProjectPath, meta.TaskID, meta.Args)
	if err != nil || stats.Exact == nil || stats.Exact.Runs != 2 ||
		stats.Exact.AbortedRuns != 2 {
		t.Fatalf("statistics after terminal repair = %#v, %v", stats, err)
	}
}

func failedTerminalRun(t *testing.T) (*Server, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not block metadata writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory write permissions")
	}
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	command := shellSleepCommand()
	_, started, err := server.startShellCommand(
		context.Background(),
		nil,
		startShellCommandInput{Command: command},
	)
	if err != nil || started.Status != runstore.StatusRunning {
		t.Fatalf("start shell command = %#v, %v", started, err)
	}
	runDir := filepath.Join(server.store.LogRoot(), started.RunID)
	if chmodErr := os.Chmod(runDir, 0o500); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	run, live := server.manager.Get(started.RunID)
	if !live {
		t.Fatal("started run is not locally managed")
	}
	if stopErr := run.StopWithReason("server shutdown"); stopErr == nil {
		t.Fatal("terminal metadata write must fail while the run directory is read-only")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, live = server.manager.Get(started.RunID); !live {
			if _, fallback := server.manager.Terminal(started.RunID); fallback {
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	if _, fallback := server.manager.Terminal(started.RunID); !fallback {
		t.Fatal("failed terminal run was not retained for metadata repair")
	}
	if chmodErr := os.Chmod(runDir, 0o750); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	t.Cleanup(func() {
		//nolint:errcheck // Restoring test-directory permissions is best effort.
		_ = os.Chmod(runDir, 0o750)
	})
	return server, started.RunID, command
}

// TestFinishedMessageSaysOnlyWhatTheStatusDoesNot keeps a receipt from spelling
// out its own status and exit code, and from hiding a diagnostic beside them.
func TestFinishedMessageSaysOnlyWhatTheStatusDoesNot(t *testing.T) {
	const timeout = "Task exceeded configured timeout of 15m0s; adjust --timeout or JMW_TIMEOUT."
	const stopped = "rediscovery of task \"fake:echo\": launch stopped by stop_run"
	const rejected = "unknown task_id \"fake:missing\" for project \".\""
	for _, tc := range []struct {
		name       string
		status     runstore.Status
		diagnostic string
		want       string
		exitCode   int
	}{
		{name: "success", status: runstore.StatusOK},
		{
			name:       "success with a lost log",
			status:     runstore.StatusOK,
			diagnostic: "capture failed",
			want:       "capture failed",
		},
		{
			name:       "exit code",
			status:     runstore.StatusNonzero,
			exitCode:   2,
			diagnostic: "exit status 2",
		},
		{
			name:       "exit code with a cause",
			status:     runstore.StatusNonzero,
			exitCode:   2,
			diagnostic: "exit status 2; capture failed",
			want:       "exit status 2; capture failed",
		},
		{
			name:       "timeout",
			status:     runstore.StatusTimeout,
			diagnostic: timeout,
			want:       timeout,
		},
		{
			name:       "cancelled",
			status:     runstore.StatusCancelled,
			diagnostic: stopped,
			want:       stopped,
		},
		{
			name:       "rejected",
			status:     runstore.StatusSpawnError,
			diagnostic: rejected,
			want:       rejected,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := finishedMessage(runstore.Meta{
				Status:   tc.status,
				ExitCode: tc.exitCode,
				Error:    tc.diagnostic,
			})
			if got != tc.want {
				t.Errorf("message = %q, want %q", got, tc.want)
			}
		})
	}
}

func shellBriefSleepCommand() string {
	if runtime.GOOS == "windows" {
		return "ping -n 2 127.0.0.1 >NUL"
	}
	return "sleep 0.05"
}

func shellMarkerCommand(marker string) string {
	if runtime.GOOS == "windows" {
		return "echo started > \"" + marker + "\" & " + shellSleepCommand()
	}
	return "printf started > " + strconv.Quote(marker) + "; " + shellSleepCommand()
}

// newForeignRun publishes a running ledger entry owned by another server process.
func newForeignRun(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	server := newShellTestServer(t, root, policy.ShellEnabled)
	store, err := runstore.NewForWorktree(server.store.Home(), root, root)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Begin(runstore.Meta{ProjectPath: ".", TaskID: "shell:command"})
	if err != nil {
		t.Fatal(err)
	}
	finishRunningRunAtCleanup(t, handle)
	handle.Meta.OwnerPID = os.Getpid() + 1
	handle.Meta.OwnerIdentity = "other-server"
	if persistErr := handle.PersistRunning(); persistErr != nil {
		t.Fatal(persistErr)
	}
	return server, handle.Meta.RunID
}

func finishRunningRunAtCleanup(t *testing.T, handle *runstore.Handle) {
	t.Helper()
	t.Cleanup(func() {
		if err := handle.Finish(runstore.StatusCancelled, -1, "test cleanup", false, false); err != nil {
			t.Errorf("finish running test run cleanup: %v", err)
		}
	})
}

func stopRunOrFail(t *testing.T, server *Server, runID string) {
	t.Helper()
	_, stopped, err := server.stopRun(context.Background(), nil, stopRunInput{RunID: runID})
	if err != nil || stopped.Status != runstore.StatusCancelled {
		t.Fatalf("stopRun = %#v, %v", stopped, err)
	}
}

type appendDuringSearchContext struct {
	context.Context
	err       error
	appendLog func() error
	called    bool
}

func (c *appendDuringSearchContext) Err() error {
	if !c.called {
		c.called = true
		c.err = c.appendLog()
	}
	return nil
}

//nolint:gocyclo // The assertions keep both reads and the deterministic append together.
func TestSearchRunLogsDoesNotFollowAnAppendPastItsSnapshot(t *testing.T) {
	server := newShellTestServer(t, t.TempDir(), policy.ShellEnabled)
	handle, err := server.store.Begin(runstore.Meta{TaskID: "test:search-live-append"})
	if err != nil {
		t.Fatal(err)
	}
	finished := false
	defer func() {
		if !finished {
			if finishErr := handle.Finish(
				runstore.StatusOK,
				0,
				"",
				false,
				false,
			); finishErr != nil {
				t.Errorf("finish live-append fixture: %v", finishErr)
			}
		}
	}()
	initial := []byte("before snapshot\n")
	if _, err = handle.Stdout().Write(initial); err != nil {
		t.Fatal(err)
	}
	query := "needle"
	ctx := &appendDuringSearchContext{
		Context: context.Background(),
		appendLog: func() error {
			_, writeErr := handle.Stdout().Write([]byte("needle after snapshot\n"))
			if writeErr != nil {
				return fmt.Errorf("append live-search log: %w", writeErr)
			}
			return nil
		},
	}
	_, first, err := server.searchRunLogs(
		ctx,
		nil,
		searchRunLogsInput{RunID: handle.Meta.RunID, Query: &query, Stream: "stdout"},
	)
	if err != nil || first.Error != nil || ctx.err != nil || !ctx.called {
		t.Fatalf("snapshot search = %#v, search error %v, append error %v", first, err, ctx.err)
	}
	if len(first.Streams) != 1 ||
		!first.Streams[0].Complete ||
		first.Streams[0].NextOffset != int64(len(initial)) ||
		len(first.Streams[0].Matches) != 0 {
		t.Fatalf("snapshot search followed the append: %#v", first.Streams)
	}

	_, second, err := server.searchRunLogs(
		context.Background(),
		nil,
		searchRunLogsInput{RunID: handle.Meta.RunID, Query: &query, Stream: "stdout"},
	)
	if err != nil || second.Error != nil || len(second.Streams) != 1 ||
		len(second.Streams[0].Matches) != 1 {
		t.Fatalf("second search did not see the append: %#v, %v", second, err)
	}
	if err = handle.Finish(runstore.StatusOK, 0, "", false, false); err != nil {
		t.Fatal(err)
	}
	finished = true
}
