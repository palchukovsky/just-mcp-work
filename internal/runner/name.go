// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import "strings"

// IsASCIIName requires a letter or digit first, followed by those or the given punctuation.
func IsASCIIName(name, punctuation string) bool {
	if name == "" {
		return false
	}
	for index, char := range name {
		letterOrDigit := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9'
		if !letterOrDigit && (index == 0 || !strings.ContainsRune(punctuation, char)) {
			return false
		}
	}
	return true
}
