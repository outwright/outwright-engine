// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// Write writes a message: RFC 2047 headers, quoted-printable text, base64 attachments, CRLF line
// ends, no line past 998 octets. Bcc is written only with includeBcc (a draft).
func Write(m Outgoing, includeBcc bool) ([]byte, error) {
	l := DefaultLimits()
	if mailbox(m.From) == "" {
		return nil, ErrNotAMessage
	}
	// An address too long for SMTP is refused, not left out of the header while it is sent to.
	for _, list := range [][]Address{m.To, m.Cc, m.Bcc} {
		for _, a := range list {
			if len(writtenAddress(a.Email)) > maxAddress {
				return nil, ErrNotAMessage
			}
		}
	}
	if len(m.Attachments) >= l.Parts {
		return nil, ErrTooManyParts
	}
	size := len(m.TextBody)
	if m.Calendar != nil {
		size += len(m.Calendar.Data)
	} else {
		size += len(m.HTMLBody)
	}
	for _, a := range m.Attachments {
		size += len(a.Data)
		if size > l.MessageBytes/2 {
			return nil, ErrTooLarge
		}
	}
	if size > l.MessageBytes/2 {
		return nil, ErrTooLarge
	}
	ownID, ok := writtenMessageID(m.MessageID)
	if !ok {
		return nil, ErrNotAMessage
	}
	headers := topHeaders(m, ownID, includeBcc)
	typeHeaders, body := structure(m)
	headers = append(headers, typeHeaders...)
	out := []byte(strings.Join(headers, "\r\n"))
	out = append(out, "\r\n\r\n"...)
	return append(out, body...), nil
}

// CanWriteMessageID is whether id can be written as a message's own: not blank, not too long.
func CanWriteMessageID(id string) bool {
	_, ok := writtenMessageID(id)
	return ok
}

func topHeaders(m Outgoing, ownID string, includeBcc bool) []string {
	h := []string{"Date: " + formatDate(m.Date), fold("From", []string{mailbox(m.From)}, ",")}
	bcc := m.Bcc
	if !includeBcc {
		bcc = nil
	}
	for _, f := range []struct {
		name string
		list []Address
	}{{"To", m.To}, {"Cc", m.Cc}, {"Bcc", bcc}} {
		if line := addressHeader(f.name, f.list); line != "" {
			h = append(h, line)
		}
	}
	h = append(h, "Subject: "+unstructured(m.Subject, 9), "Message-ID: "+ownID)
	// An id that cannot be written is left out: the reply still goes, less well threaded.
	if parent, ok := writtenMessageID(m.InReplyTo); ok && m.InReplyTo != "" {
		h = append(h, "In-Reply-To: "+parent)
	}
	var ids []string
	for _, r := range m.References {
		if id, ok := writtenMessageID(r); ok {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		h = append(h, fold("References", ids, ""))
	}
	h = append(h, "MIME-Version: 1.0")
	for _, x := range m.ExtraHeaders {
		name := strings.Map(func(r rune) rune {
			if r < 0x21 || r >= 0x7f || r == ':' {
				return -1
			}
			return r
		}, x.Name)
		// A name too long for a line with its value is no header anyone wrote on purpose.
		if name != "" && len(name) <= maxHeaderName {
			h = append(h, name+": "+unstructured(x.Value, len(name)+2))
		}
	}
	return h
}

// maxHeaderName is the longest extra header name written.
const maxHeaderName = 76

var textHeaders = []string{"Content-Transfer-Encoding: quoted-printable"}

func textPart(mime, content string) []byte {
	return part(append([]string{"Content-Type: " + mime + "; charset=utf-8"}, textHeaders...), append(encodeQuotedPrintable(content), '\r', '\n'))
}

// structure is the Content-* headers of the whole message and its body, ending in CRLF.
func structure(m Outgoing) ([]string, []byte) {
	headers := append([]string{"Content-Type: text/plain; charset=utf-8"}, textHeaders...)
	body := append(encodeQuotedPrintable(m.TextBody), '\r', '\n')
	switch {
	case m.Calendar != nil:
		b := boundary()
		headers = []string{"Content-Type: multipart/alternative; boundary=\"" + b + "\""}
		body = multipart(b, [][]byte{textPart("text/plain", m.TextBody), calendarPart(*m.Calendar)})
	case m.HTMLBody != "":
		b := boundary()
		headers = []string{"Content-Type: multipart/alternative; boundary=\"" + b + "\""}
		body = multipart(b, [][]byte{textPart("text/plain", m.TextBody), textPart("text/html", m.HTMLBody)})
	}
	// Pictures the HTML shows by Content-ID go with it in multipart/related (RFC 2387).
	shownByHTML := func(a Attachment) bool {
		_, ok := writtenMessageID(a.ContentID)
		return a.Inline && a.ContentID != "" && ok
	}
	var shown, files []Attachment
	for _, a := range m.Attachments {
		if m.HTMLBody != "" && m.Calendar == nil && shownByHTML(a) {
			shown = append(shown, a)
		} else {
			files = append(files, a)
		}
	}
	if len(shown) > 0 {
		b := boundary()
		parts := [][]byte{part(headers, body)}
		for _, a := range shown {
			parts = append(parts, attachmentPart(a))
		}
		body = multipart(b, parts)
		headers = []string{"Content-Type: multipart/related; boundary=\"" + b + "\"; type=\"multipart/alternative\""}
	}
	if len(files) == 0 {
		return headers, body
	}
	b := boundary()
	parts := [][]byte{part(headers, body)}
	for _, a := range files {
		parts = append(parts, attachmentPart(a))
	}
	return []string{"Content-Type: multipart/mixed; boundary=\"" + b + "\""}, multipart(b, parts)
}

// calendarPart is the calendar as an alternative to the text, in base64 so its bytes arrive as
// they are.
func calendarPart(c CalendarPart) []byte {
	t := "Content-Type: text/calendar; charset=utf-8"
	if method := methodToken(cleanHeader(c.Method)); method != "" {
		t += "; method=" + method
	}
	return part([]string{t, "Content-Transfer-Encoding: base64"}, append(base64Lines(c.Data), '\r', '\n'))
}

func attachmentPart(a Attachment) []byte {
	t := mediaToken(a.MIMEType, "application/octet-stream")
	// A text part without a charset is read as US-ASCII (RFC 2046 4.1.2): UTF-8 text says so.
	if strings.HasPrefix(strings.ToLower(t), "text/") && utf8.Valid(a.Data) {
		t += "; charset=utf-8"
	}
	disposition := "attachment"
	if a.Inline {
		disposition = "inline"
	}
	h := []string{"Content-Type: " + t, "Content-Transfer-Encoding: base64",
		"Content-Disposition: " + disposition + ";\r\n " + filenameParameters(a.Filename)}
	if id, ok := writtenMessageID(a.ContentID); ok && a.ContentID != "" {
		h = append(h, "Content-ID: "+id)
	}
	return part(h, append(base64Lines(a.Data), '\r', '\n'))
}

func part(headers []string, body []byte) []byte {
	out := []byte(strings.Join(headers, "\r\n"))
	out = append(out, "\r\n\r\n"...)
	return append(out, body...)
}

func multipart(b string, parts [][]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, "--"+b+"\r\n"...)
		out = append(out, p...)
		out = append(out, '\r', '\n')
	}
	return append(out, "--"+b+"--\r\n"...)
}

func boundary() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "=_Outwright_" + strings.ToUpper(hex.EncodeToString(b))
}
