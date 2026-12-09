// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package wait

import (
	"slices"
	"strings"
	"testing"
)

func TestClockCallsFindsEveryKind(t *testing.T) {
	got, err := ClockCalls("testdata", func(rel string) bool { return rel == "skipped_test.go" })
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"deadline_test.go:15: time.Now().Add",
		"deadline_test.go:16: time.Now().Add",
		"deadline_test.go:17: time.Now().Add",
		"deadline_test.go:18: time.Now().Sub",
		"deadline_test.go:19: Timeout",
		"deadline_test.go:20: IdleTimeout",
		"deadline_test.go:21: IdleTimeout",
		"deadline_test.go:22: time.Until",
		"fake_test.go:7: .DelayFetch",
		"fake_test.go:8: .ThrottleBatch",
		"fake_test.go:9: .Throttle",
		"fake_test.go:10: AcceptDelay",
		"fake_test.go:11: AcceptDelay",
		"since_test.go:9: time.Since",
		"since_test.go:11: time.Since",
		"sleep_test.go:12: time.Sleep",
		"sleep_test.go:13: time.After",
		"sleep_test.go:14: time.NewTimer",
		"sleep_test.go:15: time.NewTicker",
		"sleep_test.go:16: time.Tick",
		"sleep_test.go:17: time.AfterFunc",
		"sleep_test.go:18: context.WithTimeout",
		"supporttest/support.go:8: time.Sleep",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ClockCalls found\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestClockCallsSkipsTheHelpers(t *testing.T) {
	got, err := ClockCalls("testdata", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range got {
		if strings.HasPrefix(g, "fakes/wait/") {
			t.Fatalf("ClockCalls reported the wait helpers: %s", g)
		}
	}
	if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, "skipped_test.go:") }) {
		t.Fatalf("without a skip, ClockCalls left out skipped_test.go: %v", got)
	}
}
