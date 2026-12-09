// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"errors"
	"strings"
	"testing"
)

// A device the system does not name (an iOS-family device of a model the phone does not know) whose
// host name is the loopback one is never named "localhost": the other device would show that.
func TestADeviceWithoutANameIsNeverCalledLocalhost(t *testing.T) {
	for _, host := range []string{"localhost", "LOCALHOST", "localhost.localdomain", "localhost.local", " localhost "} {
		if got := nameFor("", host, nil); got == "" || strings.Contains(strings.ToLower(got), "localhost") {
			t.Errorf("host %q: named %q", host, got)
		}
	}
	for _, failed := range []struct {
		host string
		err  error
	}{{"", nil}, {"mac", errors.New("no host name")}, {"  ", nil}, {".local", nil}} {
		if got := nameFor("", failed.host, failed.err); got == "" || strings.TrimSpace(got) != got {
			t.Errorf("host %q, %v: named %q", failed.host, failed.err, got)
		}
	}
	// A real host name stays the name, without the local domain; the system's own wins over it.
	if got := nameFor("", "Studio.local", nil); got != "Studio" {
		t.Errorf("got %q", got)
	}
	if got := nameFor("iPad", "localhost", nil); got != "iPad" {
		t.Errorf("got %q", got)
	}
}
