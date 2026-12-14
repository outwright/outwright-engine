// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"os"
	"testing"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/pauses"
)

// TestMain has a server that asks to wait waited for on a clock that jumps over the wait: the
// protocol clients' retries take no real time.
func TestMain(m *testing.M) {
	retry.Shared = pauses.Skipped()
	os.Exit(m.Run())
}
