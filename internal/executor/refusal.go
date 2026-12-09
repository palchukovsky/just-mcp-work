// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package executor

import (
	"bytes"
	"strings"
)

const (
	// refusalText is the kernel's text for a write the scope refused. Programs
	// spell its first letter both ways, so the search starts after it.
	refusalText = "peration not permitted"
	// refusalLineBytes bounds the part of a line kept and quoted.
	refusalLineBytes = 512
)

// refusalScan watches one output stream for the first line that reports a
// refused operation. It reads the stream as it flows, so neither the size of the
// output nor the place of the line in it matters.
type refusalScan struct {
	line    string
	pending []byte
}

// Write implements io.Writer.
func (s *refusalScan) Write(data []byte) (int, error) {
	written := len(data)
	for len(data) > 0 && s.line == "" {
		part := data[:min(len(data), refusalLineBytes-len(s.pending))]
		if end := bytes.IndexByte(part, '\n'); end >= 0 {
			part = part[:end+1]
		}
		s.pending = append(s.pending, part...)
		data = data[len(part):]
		switch {
		case part[len(part)-1] == '\n':
			s.line = refusalIn(s.pending)
			s.pending = s.pending[:0]
		case len(s.pending) == refusalLineBytes:
			s.line = refusalIn(s.pending)
			// The next part of a long line keeps enough of this one to find a
			// text that lies across the cut.
			s.pending = append(s.pending[:0], s.pending[refusalLineBytes/2:]...)
		}
	}
	return written, nil
}

// refusal returns the line found, or nothing. The stream must have ended.
func (s *refusalScan) refusal() string {
	if s.line == "" {
		return refusalIn(s.pending)
	}
	return s.line
}

func refusalIn(line []byte) string {
	if !bytes.Contains(line, []byte(refusalText)) {
		return ""
	}
	text := strings.ToValidUTF8(string(bytes.TrimSpace(line)), "")
	if len(line) == refusalLineBytes {
		text += "..."
	}
	return text
}
