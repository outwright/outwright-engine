// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"errors"
	"testing"
)

// An event's and a contact's id go out as opaque prefixed text and come back as the same id.
func TestEventAndContactWireIDsGoOutAndComeBack(t *testing.T) {
	for _, id := range []EventID{1, 7, 9_007_199_254_740_993} {
		got, err := ParseEventID(id.Wire())
		if err != nil || got != id {
			t.Errorf("event %d: %q back as %d, %v", id, id.Wire(), got, err)
		}
	}
	for _, id := range []ContactID{1, 91} {
		got, err := ParseContactID(id.Wire())
		if err != nil || got != id {
			t.Errorf("contact %d: %q back as %d, %v", id, id.Wire(), got, err)
		}
	}
	if EventID(7).Wire() == ContactID(7).Wire() || EventID(7).Wire() == MessageID(7).Wire() || ContactID(7).Wire() == FolderID(7).Wire() {
		t.Error("ids of two kinds read the same")
	}
}

func TestAnEventOrContactWireIDOfTheWrongKindIsRefused(t *testing.T) {
	for _, text := range []string{"", "e", "e0", "e01", "m1", "c1", "E1"} {
		if id, err := ParseEventID(text); !errors.Is(err, ErrWireID) {
			t.Errorf("event %q: %d, %v", text, id, err)
		}
	}
	for _, text := range []string{"", "c", "c-1", "e1", "f1"} {
		if id, err := ParseContactID(text); !errors.Is(err, ErrWireID) {
			t.Errorf("contact %q: %d, %v", text, id, err)
		}
	}
}

// A calendar's and an address book's id go out as opaque prefixed text and come back as the same
// id; neither is taken for another kind's.
func TestCalendarAndAddressBookWireIDsGoOutAndComeBack(t *testing.T) {
	for _, id := range []CalendarID{1, 12} {
		got, err := ParseCalendarID(id.Wire())
		if err != nil || got != id {
			t.Errorf("calendar %d: %q back as %d, %v", id, id.Wire(), got, err)
		}
	}
	for _, id := range []AddressBookID{1, 3} {
		got, err := ParseAddressBookID(id.Wire())
		if err != nil || got != id {
			t.Errorf("book %d: %q back as %d, %v", id, id.Wire(), got, err)
		}
	}
	for _, text := range []string{"", "k", "k0", "e1", "c1", "b1"} {
		if _, err := ParseCalendarID(text); !errors.Is(err, ErrWireID) {
			t.Errorf("calendar %q taken", text)
		}
	}
	for _, text := range []string{"", "b", "k1", "c1"} {
		if _, err := ParseAddressBookID(text); !errors.Is(err, ErrWireID) {
			t.Errorf("book %q taken", text)
		}
	}
}
