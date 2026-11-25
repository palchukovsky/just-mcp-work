// Copyright (c) Eugene V. Palchukovsky
// SPDX-License-Identifier: MIT
// Please see https://github.com/palchukovsky/just-mcp-work for details.

package runnertest

import (
	"context"
	"fmt"
	"time"
)

// CheckFakeLaunchBudget rejects short wall-clock budgets at unblocked fake runner entries.
func CheckFakeLaunchBudget(ctx context.Context) error {
	// go doc testing/synctest (Go 1.27.4): bubbles start in 2000 UTC; none here sleeps a year.
	if time.Now().UTC().Year() == 2000 {
		return nil
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil
	}
	if remaining := time.Until(deadline); remaining < 500*time.Millisecond {
		return fmt.Errorf(
			"fake step ran unblocked under a short launch budget outside a synctest bubble "+
				"(%s remaining); its verdict would depend on wall-clock speed",
			remaining,
		)
	}
	return nil
}
