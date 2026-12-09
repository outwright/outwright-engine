// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import "bytes"

// cursor is a walk over the bytes of one response.
type cursor struct {
	b   []byte
	pos int
}

func (c *cursor) current() (byte, bool) {
	if c.pos < len(c.b) {
		return c.b[c.pos], true
	}
	return 0, false
}

func (c *cursor) skipSpace() bool {
	skipped := false
	for c.pos < len(c.b) && c.b[c.pos] == ' ' {
		c.pos++
		skipped = true
	}
	return skipped
}

// word is the bytes up to the next space.
func (c *cursor) word() string {
	begin := c.pos
	for c.pos < len(c.b) && c.b[c.pos] != ' ' {
		c.pos++
	}
	return lossyText(c.b[begin:c.pos])
}

func (c *cursor) rest() string {
	begin := min(c.pos, len(c.b))
	c.pos = len(c.b)
	return lossyText(c.b[begin:])
}

// bracketed is [...] at the cursor, without its brackets.
func (c *cursor) bracketed() (string, bool) {
	if b, ok := c.current(); !ok || b != '[' {
		return "", false
	}
	close := bytes.IndexByte(c.b[c.pos:], ']')
	if close < 0 {
		return "", false
	}
	code := lossyText(c.b[c.pos+1 : c.pos+close])
	c.pos += close + 1
	return code, true
}

// values are the values up to the end, or up to the ) that closes the list at depth.
func (c *cursor) values(depth int) ([]value, error) {
	if depth > maxDepth {
		return nil, ErrProtocolViolation
	}
	var out []value
	for {
		c.skipSpace()
		b, ok := c.current()
		if !ok {
			if depth > 0 {
				return nil, ErrProtocolViolation
			}
			return out, nil
		}
		switch b {
		case ')':
			if depth == 0 {
				return nil, ErrProtocolViolation
			}
			c.pos++
			return out, nil
		case '(':
			c.pos++
			l, err := c.nested(depth + 1)
			if err != nil {
				return nil, err
			}
			out = append(out, listValue(l))
		case '"':
			s, err := c.quoted()
			if err != nil {
				return nil, err
			}
			out = append(out, stringValue(s))
		case '{':
			s, err := c.literal()
			if err != nil {
				return nil, err
			}
			out = append(out, stringValue(s))
		case '~':
			// A literal8 (RFC 3516), as BINARY answers.
			if !c.literal8() {
				a, err := c.atom()
				if err != nil {
					return nil, err
				}
				out = append(out, atomValue(a))
				continue
			}
			s, err := c.literal()
			if err != nil {
				return nil, err
			}
			out = append(out, stringValue(s))
		default:
			a, err := c.atom()
			if err != nil {
				return nil, err
			}
			out = append(out, atomValue(a))
		}
	}
}

// nested is the list whose ( was just read. Deeper than the limit (a mail can nest its parts as
// deep as it likes) it is read past and kept empty, so the rest of the response still counts.
func (c *cursor) nested(depth int) ([]value, error) {
	if depth > maxDepth {
		return nil, c.skipList()
	}
	return c.values(depth)
}

// skipList is past the rest of a list whose ( was just read, nested lists included, without
// recursion.
func (c *cursor) skipList() error {
	for open := 1; open > 0; {
		c.skipSpace()
		b, ok := c.current()
		if !ok {
			return ErrProtocolViolation
		}
		var err error
		switch b {
		case '(':
			c.pos++
			open++
		case ')':
			c.pos++
			open--
		case '"':
			_, err = c.quoted()
		case '{':
			_, err = c.literal()
		case '~':
			if c.literal8() {
				_, err = c.literal()
			} else {
				_, err = c.atom()
			}
		default:
			_, err = c.atom()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// literal8 is whether the cursor is at a literal8's ~{ : it is then moved past the ~.
func (c *cursor) literal8() bool {
	if c.pos+1 < len(c.b) && c.b[c.pos] == '~' && c.b[c.pos+1] == '{' {
		c.pos++
		return true
	}
	return false
}

func (c *cursor) quoted() ([]byte, error) {
	c.pos++
	var out []byte
	for c.pos < len(c.b) {
		b := c.b[c.pos]
		c.pos++
		switch b {
		case '"':
			return out, nil
		case '\\':
			if c.pos >= len(c.b) {
				return nil, ErrProtocolViolation
			}
			out = append(out, c.b[c.pos])
			c.pos++
		case '\r', '\n':
			return nil, ErrProtocolViolation
		default:
			out = append(out, b)
		}
	}
	return nil, ErrProtocolViolation
}

func (c *cursor) literal() ([]byte, error) {
	close := bytes.IndexByte(c.b[c.pos:], '}')
	if close < 0 {
		return nil, ErrProtocolViolation
	}
	close += c.pos
	n, ok, err := literalLength(c.b[c.pos : close+1])
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrProtocolViolation
	}
	begin := close + 1
	if !bytes.HasPrefix(c.b[begin:], []byte("\r\n")) {
		return nil, ErrProtocolViolation
	}
	begin += 2
	if n > len(c.b)-begin {
		return nil, ErrProtocolViolation
	}
	c.pos = begin + n
	return c.b[begin:c.pos], nil
}

func endsAtom(b byte) bool {
	return b == ' ' || b == '(' || b == ')' || b == '"' || b == '{' || b < 0x20 || b == 0x7f
}

// sectionOpener is whether name is a fetch item whose [ opens a section (RFC 3501 BODY[ and
// BODY.PEEK[, RFC 3516 BINARY[, BINARY.PEEK[ and BINARY.SIZE[); anywhere else a [ is an atom's
// own character.
func sectionOpener(name []byte) bool {
	for _, opener := range [...]string{"BODY", "BODY.PEEK", "BINARY", "BINARY.PEEK", "BINARY.SIZE"} {
		if bytes.EqualFold(name, []byte(opener)) {
			return true
		}
	}
	return false
}

// atom is an atom; a section after BODY or BINARY (such as BODY[HEADER.FIELDS (A B)]) is kept
// whole, spaces and parentheses included. A [ after anything else (a folder a[b, a keyword
// todo[x) is one of the atom's characters.
func (c *cursor) atom() (string, error) {
	begin := c.pos
	brackets := 0
	for c.pos < len(c.b) {
		b := c.b[c.pos]
		if brackets > 0 {
			switch b {
			case '[':
				brackets++
			case ']':
				brackets--
			case '\r', '\n':
				return "", ErrProtocolViolation
			}
			if brackets > maxDepth {
				return "", ErrProtocolViolation
			}
			c.pos++
			continue
		}
		if endsAtom(b) {
			break
		}
		if b == '[' && sectionOpener(c.b[begin:c.pos]) {
			brackets++
		}
		c.pos++
	}
	if c.pos == begin || brackets != 0 {
		return "", ErrProtocolViolation
	}
	return lossyText(c.b[begin:c.pos]), nil
}
