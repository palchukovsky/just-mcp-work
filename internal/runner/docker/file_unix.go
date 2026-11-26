// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

//go:build unix

package docker

import "golang.org/x/sys/unix"

// Do not wait for a writer if the inspected input is replaced by a FIFO before open.
const nonblockingFileFlag = unix.O_NONBLOCK
