// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"net/url"
	"testing"
)

// Plain http goes to ::1 however it is written, and to all of 127.0.0.0/8.
func TestPlainHTTPToEveryLoopbackForm(t *testing.T) {
	for text, want := range map[string]bool{
		"http://[0:0:0:0:0:0:0:1]/dav": true, "http://[::1]/dav": true, "http://127.9.9.9/dav": true,
		"http://localhost./dav": true, "http://127.example.org/dav": false,
	} {
		u, err := url.Parse(text)
		if err != nil {
			t.Fatal(err)
		}
		if got := schemeAllowed(u); got != want {
			t.Errorf("%s: %v, want %v", text, got, want)
		}
	}
}
