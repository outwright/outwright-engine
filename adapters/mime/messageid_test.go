// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"testing"
)

// A new Message-ID is on the sending address's domain, different each time, and always one a
// message can carry: an address whose domain cannot be written gets one of its own.
func TestNewMessageID(t *testing.T) {
	a, b := NewMessageID("jk@example.org"), NewMessageID("jk@example.org")
	if a == b || !strings.HasSuffix(a, "@example.org") || !CanWriteMessageID(a) {
		t.Errorf("%q, %q", a, b)
	}
	for _, from := range []string{"", "no address", "jk@", "jk@exämple.org", "jk@" + strings.Repeat("x", 1_000) + ".example.org"} {
		if id := NewMessageID(from); !CanWriteMessageID(id) || !strings.Contains(id, "@") {
			t.Errorf("%q: %q", from, id)
		}
	}
}
