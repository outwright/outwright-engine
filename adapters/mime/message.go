// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"slices"
	"strings"
	"time"
	"unicode"
)

// Attachment is a part that is not the message's own text: a file, an inline image, a calendar.
type Attachment struct {
	Filename  string
	MIMEType  string
	ContentID string
	Inline    bool
	// Named is whether the part gave its file name (Filename is otherwise one made for its type).
	Named bool
	// Section is the part's number as IMAP numbers parts ("1", "2.1"): the same part a message's
	// BODYSTRUCTURE names. Empty for an attachment not read from a message (one being written).
	Section string
	Data    []byte
}

// IsFile is whether the part is a file the owner was sent, as the paperclip counts: an attached
// message always; else not a picture in the text (inline, or with a Content-ID), not more of the
// text sent inline without a name, and not an invitation's own calendar (one without a name). A
// named file sent inline, as some clients send a PDF, is a file.
func (a Attachment) IsFile() bool {
	kind := strings.ToLower(a.MIMEType)
	switch {
	case kind == "message/rfc822" || kind == "message/global":
		return true
	case a.Inline && (a.ContentID != "" || strings.HasPrefix(kind, "image/") || !a.Named):
		return false
	case kind == "text/calendar" && !a.Named:
		return false
	}
	return true
}

// CalendarPart is a message's iCalendar part and its iTIP method.
type CalendarPart struct {
	Method string
	Data   []byte
}

var invitationMethods = []string{"REQUEST", "ADD", "CANCEL", "REPLY", "COUNTER", "DECLINECOUNTER"}

// IsInvitation is whether the method makes the message an invitation message.
func (c CalendarPart) IsInvitation() bool { return slices.Contains(invitationMethods, c.Method) }

// Message is a message as read.
type Message struct {
	From, To, Cc, Bcc, ReplyTo []Address
	Subject                    string
	Date                       time.Time // zero when there is none
	MessageID                  string
	InReplyTo, References      []string
	TextBody                   string
	HasText                    bool
	TextShortened              bool
	HTMLBody                   string
	HasHTML                    bool
	Attachments                []Attachment
	Bulk                       bool
	Calendar                   *CalendarPart
	Invitation                 bool
	RawHeaders                 []Header
}

// readMessageHeaders fills the fields a message's header holds.
func readMessageHeaders(h headers) Message {
	var m Message
	m.From = parseAddressList(h.get("from"), 1000)
	m.To = parseAddressList(h.get("to"), 1000)
	m.Cc = parseAddressList(h.get("cc"), 1000)
	m.Bcc = parseAddressList(h.get("bcc"), 1000)
	m.ReplyTo = parseAddressList(h.get("reply-to"), 1000)
	m.Subject = decodeWords(h.get("subject"))
	if d, ok := parseDate(h.get("date")); ok {
		m.Date = d
	}
	if ids := messageIDs(h.get("message-id"), 1000); len(ids) > 0 {
		m.MessageID = ids[0]
	}
	m.InReplyTo = messageIDs(h.get("in-reply-to"), 1000)
	m.References = messageIDs(h.get("references"), 1000)
	m.Bulk = isBulk(h)
	return m
}

// messageIDs are message ids without their angle brackets; bare tokens when a sender left the
// brackets out.
func messageIDs(v string, max int) []string {
	var out []string
	var cur strings.Builder
	inside := false
	for _, r := range v {
		switch {
		case r == '<':
			inside = true
			cur.Reset()
		case r == '>' && inside:
			inside = false
			if cur.Len() > 0 {
				out = append(out, cur.String())
			}
		case inside:
			cur.WriteRune(r)
		}
		if len(out) >= max {
			return out
		}
	}
	if len(out) == 0 {
		f := strings.FieldsFunc(v, unicode.IsSpace)
		return f[:min(len(f), max)]
	}
	return out
}

func isBulk(h headers) bool {
	if h.has("list-unsubscribe") || h.has("list-id") {
		return true
	}
	p := strings.ToLower(strings.Trim(h.get("precedence"), " \t"))
	return p == "bulk" || p == "list" || p == "junk"
}
