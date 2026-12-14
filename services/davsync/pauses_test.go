// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"net/http"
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

// lasting is how many answers of status it takes for one to reach the service: the client sends
// a request answered 429 or 503 again retry.Tries times first.
func lasting(status int) int {
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		return retry.Tries + 1
	}
	return 1
}
