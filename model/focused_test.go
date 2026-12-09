// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "testing"

var stranger = Address{Name: "News", Email: "news@example.org"}

func TestBulkFromAStrangerIsOther(t *testing.T) {
	if c := ClassifyFocused(stranger, true, false, nil, nil); c != InboxOther {
		t.Fatalf("got %q", c)
	}
}

func TestBulkFromACorrespondentIsFocused(t *testing.T) {
	if c := ClassifyFocused(stranger, true, false, map[string]bool{"news@example.org": true}, nil); c != InboxFocused {
		t.Fatalf("got %q", c)
	}
}

func TestAnOverrideWins(t *testing.T) {
	toOther := ClassifyFocused(Address{Email: "Anna@Example.org"}, false, true,
		map[string]bool{"anna@example.org": true}, map[string]InboxClass{"anna@example.org": InboxOther})
	if toOther != InboxOther {
		t.Fatalf("got %q", toOther)
	}
	toFocused := ClassifyFocused(stranger, true, false, nil, map[string]InboxClass{"news@example.org": InboxFocused})
	if toFocused != InboxFocused {
		t.Fatalf("got %q", toFocused)
	}
}

func TestPersonalMailIsFocused(t *testing.T) {
	if c := ClassifyFocused(stranger, false, false, nil, nil); c != InboxFocused {
		t.Fatalf("got %q", c)
	}
}

func TestAReplyToOwnIsFocused(t *testing.T) {
	if c := ClassifyFocused(stranger, true, true, nil, nil); c != InboxFocused {
		t.Fatalf("got %q", c)
	}
}
