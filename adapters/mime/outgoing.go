// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import "time"

// Outgoing is a message to write. An empty HTMLBody, InReplyTo or ContentID is none.
type Outgoing struct {
	From        Address
	To, Cc, Bcc []Address
	Subject     string
	TextBody    string
	HTMLBody    string
	Attachments []Attachment
	InReplyTo   string
	References  []string
	Date        time.Time
	MessageID   string
	// Calendar, when set, makes the body multipart/alternative of the text and this part; the
	// HTML is then not written.
	Calendar *CalendarPart
	// ExtraHeaders are written after the standard ones, names and values cleaned of line breaks.
	ExtraHeaders []Header
}
