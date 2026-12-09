// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

// Parse reads a message within the limits. Everything read is hostile: bounded, and never a panic.
func Parse(b []byte, l Limits) (Message, error) { return read(b, l, false) }

// ParseHeaders reads a message's header fields only; its bodies and attachments stay empty.
func ParseHeaders(b []byte, l Limits) (Message, error) { return read(b, l, true) }

func read(b []byte, l Limits, headersOnly bool) (Message, error) {
	if len(b) == 0 {
		return Message{}, ErrNotAMessage
	}
	if len(b) > l.MessageBytes {
		return Message{}, ErrTooLarge
	}
	block, err := parseHeaderBlock(b, 0, len(b), l.HeaderBytes)
	if err != nil {
		return Message{}, err
	}
	if len(block.fields) == 0 {
		return Message{}, ErrNotAMessage
	}
	m := readMessageHeaders(block.headers)
	m.RawHeaders = block.fields
	if headersOnly {
		m.Invitation = isInvitationType(structured(block.get("content-type")))
		return m, nil
	}
	w := newWalker(b, l)
	if err := w.walkBody(block.headers, [2]int{block.bodyStart, len(b)}, 0, ""); err != nil {
		return Message{}, err
	}
	m.TextBody, m.HasText, m.TextShortened = w.text, w.hasText, w.textShortened
	m.HTMLBody, m.HasHTML = w.html, w.hasHTML
	m.Attachments, m.Calendar = w.attachments, w.calendar
	m.Invitation = w.calendar != nil && w.calendar.IsInvitation()
	return m, nil
}
