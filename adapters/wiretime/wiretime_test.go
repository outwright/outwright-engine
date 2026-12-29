// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package wiretime

import (
	"testing"
	"time"
)

// TestWireTime is the one observer of the requests to servers.
func TestWireTime(t *testing.T) {
	SetObserver(nil)
	t.Cleanup(func() { SetObserver(nil) })
	if On() {
		t.Fatal("observing with none set")
	}
	Observe(Request{Protocol: "imap", Op: "NOOP", Took: time.Millisecond})

	var got []Request
	SetObserver(func(r Request) { got = append(got, r) })
	if !On() {
		t.Fatal("not observing")
	}
	Observe(Request{Protocol: "imap", Op: "SELECT", Server: "example.org:993", Took: 3 * time.Millisecond})
	Observe(Request{Protocol: "http", Op: "PROPFIND", Server: "example.org:443", Took: time.Millisecond})
	if len(got) != 2 || got[0].Op != "SELECT" || got[1].Op != "PROPFIND" {
		t.Fatalf("observed %+v", got)
	}
	SetObserver(nil)
	Observe(Request{Protocol: "imap", Op: "NOOP"})
	if len(got) != 2 {
		t.Fatalf("observed after the observer was taken away: %+v", got)
	}
	if Server("example.org", 993) != "example.org:993" || Server("::1", 25) != "[::1]:25" {
		t.Errorf("servers %q %q", Server("example.org", 993), Server("::1", 25))
	}
	for word, want := range map[string]string{"select": "SELECT", "FETCH": "FETCH", "": "OTHER", "UID FETCH": "OTHER", "a1b": "OTHER", "abcdefghijklmnopq": "OTHER"} {
		if got := Verb(word); got != want {
			t.Errorf("Verb(%q) = %q, want %q", word, got, want)
		}
	}
}
