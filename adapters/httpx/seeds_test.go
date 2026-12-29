// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpx

import (
	"strings"
	"testing"
	"time"
)

// The seeds and checks of the fuzz tests of this package.
// isLoopbackSeeds are FuzzIsLoopback's seeds.
func isLoopbackSeeds(_ testing.TB, add func(host string)) {
	for _, s := range []string{"localhost", "127.0.0.1", "[::1]", "example.org", "...", "["} {
		add(s)
	}
}

func checkIsLoopback(t *testing.T, host string) {
	if IsLoopback(host) && strings.Contains(strings.ToLower(host), "example") {
		t.Fatalf("%q is no loopback", host)
	}
}

var retryNow = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func retryAfterSeeds(_ testing.TB, add func(value string)) {
	for _, s := range []string{"", "30", " 120 ", "-5", "99999999999999999999", "Sun, 13 Dec 2026 10:05:00 GMT",
		"Sat, 12 Dec 2026 10:00:00 GMT", "soon", strings.Repeat("1", MaxRetryAfterText+1)} {
		add(s)
	}
}

// checkRetryAfter: whatever the value, the wait is within a year and never below zero, and no
// value is a wait without being given.
func checkRetryAfter(t *testing.T, value string) {
	wait, given := RetryAfter(value, retryNow)
	if wait < 0 || wait > longestRetryAfter || (!given && wait != 0) {
		t.Fatalf("%q: %v, %v", value, wait, given)
	}
}
