// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"strings"
	"testing"
)

func TestAlertMessageCarriesTheReport(t *testing.T) {
	m := alertMessage("Send this message?", []string{"from: me@example.org", "to: you@example.org"})
	for _, want := range []string{"Send this message?", "from: me@example.org", "to: you@example.org"} {
		if !strings.Contains(m, want) {
			t.Fatalf("%q lacks %q", m, want)
		}
	}
}

func TestAlertMessageDropsNUL(t *testing.T) {
	// A C string ends at NUL: what follows would vanish from the alert unseen.
	m := alertMessage("Send\x00 this?", []string{"to: a@example.org\x00, b@example.org"})
	if strings.ContainsRune(m, 0) || !strings.Contains(m, "b@example.org") {
		t.Fatalf("got %q", m)
	}
}
