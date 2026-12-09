// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "strconv"

// Wire is the event's id as the protocol carries it: opaque text, `e` and the number.
func (id EventID) Wire() string { return "e" + strconv.FormatInt(int64(id), 10) }

// Wire is the contact's id as the protocol carries it: opaque text, `c` and the number.
func (id ContactID) Wire() string { return "c" + strconv.FormatInt(int64(id), 10) }

// ParseEventID is the event id Wire wrote; ErrWireID for anything else.
func ParseEventID(text string) (EventID, error) {
	n, err := parseWire(text, "e")
	return EventID(n), err
}

// ParseContactID is the contact id Wire wrote; ErrWireID for anything else.
func ParseContactID(text string) (ContactID, error) {
	n, err := parseWire(text, "c")
	return ContactID(n), err
}

// Wire is the calendar's id as the protocol carries it: opaque text, `k` and the number.
func (id CalendarID) Wire() string { return "k" + strconv.FormatInt(int64(id), 10) }

// Wire is the address book's id as the protocol carries it: opaque text, `b` and the number.
func (id AddressBookID) Wire() string { return "b" + strconv.FormatInt(int64(id), 10) }

// ParseCalendarID is the calendar id Wire wrote; ErrWireID for anything else.
func ParseCalendarID(text string) (CalendarID, error) {
	n, err := parseWire(text, "k")
	return CalendarID(n), err
}

// ParseAddressBookID is the address book id Wire wrote; ErrWireID for anything else.
func ParseAddressBookID(text string) (AddressBookID, error) {
	n, err := parseWire(text, "b")
	return AddressBookID(n), err
}
