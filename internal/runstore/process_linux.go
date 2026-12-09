// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

//go:build linux

package runstore

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	linuxProcessStartField = 19
	linuxProcessStopped    = "T"
)

func processIdentity(pid int) (string, bool) {
	return linuxProcessIdentity(pid, os.ReadFile, unixProcessAlive)
}

func linuxProcessIdentity(
	pid int,
	readFile func(string) ([]byte, error),
	processAlive func(int) bool,
) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	stat, err := readFile(linuxStatPath(pid))
	if err != nil {
		return "", processAlive(pid)
	}
	fields := linuxStatFields(stat)
	if len(fields) <= linuxProcessStartField {
		return "", true
	}
	bootTime := linuxBootTime()
	if bootTime == "" {
		return "linux:" + fields[linuxProcessStartField], true
	}
	return fmt.Sprintf(
		"linux:%s:%s",
		bootTime,
		fields[linuxProcessStartField],
	), true
}

func processStopped(pid int) bool {
	stat, err := os.ReadFile(linuxStatPath(pid))
	if err != nil {
		return false
	}
	fields := linuxStatFields(stat)
	return len(fields) > 0 && fields[0] == linuxProcessStopped
}

func linuxStatPath(pid int) string {
	return filepath.Join("/proc", strconv.Itoa(pid), "stat")
}

// linuxStatFields returns the stat fields after the command name, starting with
// the process state. The name is in parentheses and may itself hold spaces.
func linuxStatFields(stat []byte) []string {
	endCommand := strings.LastIndex(string(stat), ") ")
	if endCommand < 0 {
		return nil
	}
	return strings.Fields(string(stat[endCommand+2:]))
}

func linuxBootTime() string {
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(stat), "\n") {
		if value, found := strings.CutPrefix(line, "btime "); found {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
