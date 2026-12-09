// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

//go:build !windows

package executor

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// prepare starts cmd in a session of its own. The process leads a new process
// group, which terminate signals, and it has no controlling terminal: a process
// group alone would leave the task a background job of the terminal the MCP
// client runs in, where the first terminal read stops it with SIGTTIN and the
// run hangs without output.
func prepare(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func attach(*exec.Cmd) (func() error, func() error, error) { return nil, nil, nil }

func terminate(cmd *exec.Cmd, grace time.Duration, killTree func() error) error {
	if cmd.Process == nil {
		return nil
	}
	if killTree != nil {
		return killTree()
	}
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		if processGroupGone(err) {
			return nil
		}
		return fmt.Errorf("send SIGTERM to process group: %w", err)
	}
	gone, probeErr := waitProcessGroupGone(pgid, grace)
	if probeErr != nil {
		return fmt.Errorf("probe process group after SIGTERM: %w", probeErr)
	}
	if gone {
		return nil
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil {
		if processGroupGone(err) {
			return nil
		}
		return fmt.Errorf("send SIGKILL to process group: %w", err)
	}
	gone, probeErr = waitProcessGroupGone(pgid, time.Second)
	if probeErr != nil {
		return fmt.Errorf("probe process group after SIGKILL: %w", probeErr)
	}
	if !gone {
		return fmt.Errorf("process group did not exit after SIGKILL")
	}
	return nil
}

func waitProcessGroupGone(pgid int, limit time.Duration) (bool, error) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(-pgid, 0); err != nil {
			if processGroupGone(err) {
				return true, nil
			}
			return false, err //nolint:wrapcheck // The caller adds the signal-specific context.
		}
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
	}
	return false, nil
}

// processGroupGone reports whether a signal or probe failure means the group
// this executor started no longer exists. ESRCH says so directly. EPERM says it
// too: every process in our own group runs as this user, so the only way the
// kernel can refuse the signal is that the group number was recycled by a
// process belonging to somebody else, which the system does readily under a
// load that starts many processes.
func processGroupGone(err error) bool {
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM)
}
