// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
)

// Address is a mailbox: a display name, possibly empty, and an address.
type Address struct {
	Name  string
	Email string
}

// Equal is whether two mailboxes are the same address, ignoring case and the names.
func (a Address) Equal(b Address) bool { return strings.ToLower(a.Email) == strings.ToLower(b.Email) }

// parseAddressList reads one address-list header (RFC 5322 section 3.4) leniently, groups
// flattened, at most max addresses. It is linear in its input.
func parseAddressList(in string, max int) []Address {
	var s addressScanner
	for _, r := range in {
		if len(s.result) >= max {
			break
		}
		if s.feed(r) {
			s.finish()
		}
	}
	if len(s.result) < max {
		s.finish()
	}
	return s.result
}

// addressScanner keeps the display text without its quotes, for a name, and beside it the same
// text as written (spec) or the text in angle brackets, quotes and escapes kept, for an address.
type addressScanner struct {
	display, spec, angle, comment strings.Builder
	sawAngle, displayHasAt        bool
	inQuote, escaped              bool
	inAngle                       bool
	parenDepth                    int
	result                        []Address
}

func (s *addressScanner) add(r rune) {
	if s.inAngle {
		writeCounted("address", &s.angle, r)
		return
	}
	writeCounted("address", &s.display, r)
	writeCounted("address", &s.spec, r)
	if r == '@' {
		s.displayHasAt = true
	}
}

// keep writes a quote or an escape to the address text only.
func (s *addressScanner) keep(r rune) {
	if s.inAngle {
		writeCounted("address", &s.angle, r)
	} else {
		writeCounted("address", &s.spec, r)
	}
}

// feed takes one character and answers whether it ends an item.
func (s *addressScanner) feed(r rune) bool {
	switch {
	case s.escaped:
		s.escaped = false
		s.add(r)
	case s.inQuote:
		switch r {
		case '\\':
			s.keep(r)
			s.escaped = true
		case '"':
			s.keep(r)
			s.inQuote = false
		default:
			s.add(r)
		}
	case s.parenDepth > 0:
		switch r {
		case '(':
			s.parenDepth++
		case ')':
			s.parenDepth--
		default:
			writeCounted("address", &s.comment, r)
		}
	default:
		return s.feedPlain(r)
	}
	return false
}

func (s *addressScanner) feedPlain(r rune) bool {
	switch r {
	case '"':
		s.keep(r)
		s.inQuote = true
	case '(':
		s.parenDepth = 1
	case '<':
		s.inAngle, s.sawAngle = true, true
		s.angle.Reset()
	case '>':
		s.inAngle = false
	case ',', ';':
		if !s.inAngle {
			return true
		}
		writeCounted("address", &s.angle, r)
	case ':':
		if !s.inAngle && !s.sawAngle && !s.displayHasAt {
			s.display.Reset()
			s.spec.Reset()
		} else {
			s.add(r)
		}
	default:
		s.add(r)
	}
	return false
}

// finish ends an item: its address as an addr-spec, a quoted local part kept quoted.
func (s *addressScanner) finish() {
	var email, name string
	if s.sawAngle {
		email, name = AddrSpec(s.angle.String(), ""), s.display.String()
	} else {
		email, name = AddrSpec(s.spec.String(), ""), s.comment.String()
	}
	if email != "" {
		if name = strings.TrimSpace(name); name != "" {
			name = decodeWords(name)
		}
		s.result = append(s.result, Address{Name: name, Email: email})
	}
	s.display.Reset()
	s.spec.Reset()
	s.angle.Reset()
	s.comment.Reset()
	s.sawAngle, s.displayHasAt, s.inQuote, s.escaped, s.inAngle, s.parenDepth = false, false, false, false, false, 0
}
