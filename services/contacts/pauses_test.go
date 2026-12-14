// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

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

// lasting is how many answers of status it takes for one to reach the service, for a request
// safe to repeat: the client sends one answered 429 or 503 again retry.Tries times first.
func lasting(status int) int {
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		return retry.Tries + 1
	}
	return 1
}

// lastingPost is lasting for a request not safe to repeat (a POST or PATCH): a 503 without a
// Retry-After may come after the server took it, so it reaches the service at once.
func lastingPost(status int) int {
	if status == http.StatusTooManyRequests {
		return retry.Tries + 1
	}
	return 1
}
