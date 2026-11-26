// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runner

import "testing"

func TestIsASCIIName(t *testing.T) {
	for _, test := range []struct {
		name        string
		punctuation string
		want        bool
	}{
		{"", "-_.", false},
		{"a", "", true},
		{"Z9", "", true},
		{"0azAZ09", "", true},
		{"a-b_c.d", "-_.", true},
		{"a-b", "", false},
		{"-name", "-_.", false},
		{".name", "-_.", false},
		{"_name", "-_.", false},
		{"name@date[1m]", "._-@[]", true},
		{"name@date", "-_.", false},
		{"a/b", "._-@[]", false},
		{"a:b", "._-@[]", false},
		{"a b", "._-@[]", false},
		{"é", "._-@[]", false},
		{"aé", "._-@[]", false},
	} {
		t.Run(test.name+"/"+test.punctuation, func(t *testing.T) {
			if got := IsASCIIName(test.name, test.punctuation); got != test.want {
				t.Errorf(
					"IsASCIIName(%q, %q) = %t, want %t",
					test.name,
					test.punctuation,
					got,
					test.want,
				)
			}
		})
	}
}
