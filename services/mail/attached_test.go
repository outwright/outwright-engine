// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// lines is a message of these lines, ended as mail is.
func lines(l ...string) string { return strings.Join(l, "\r\n") }

// innermost is a message attached to the attached one: a forward of a forward.
var innermost = lines(
	"From: Carl <carl@example.org>", "To: bo@example.org", "Subject: The first word", "Date: Mon, 02 Nov 2026 09:00:00 +0000",
	"Content-Type: text/plain; charset=utf-8", "", "Where it began.", "")

// attachedMessage is a message forwarded as an attachment: HTML, a picture it shows, a file and a
// message of its own attached.
var attachedMessage = lines(
	"From: =?UTF-8?Q?Bo_=C3=85berg?= <bo@example.org>", "To: anna@example.org", "Cc: carl@example.org",
	"Subject: =?UTF-8?Q?=C3=85rets_julkalender?=", "Date: Tue, 01 Dec 2026 10:00:00 +0000",
	"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="i1"`, "",
	"--i1", `Content-Type: multipart/related; boundary="r1"`, "",
	"--r1", "Content-Type: text/html; charset=utf-8", "", `<p>The calendar <img src="cid:logo@x"></p>`,
	"--r1", "Content-Type: image/png", "Content-ID: <logo@x>", "Content-Transfer-Encoding: base64", "", "iVBORw0KGgo=",
	"--r1--",
	"--i1", `Content-Type: text/csv; name="days.csv"`, `Content-Disposition: attachment; filename="days.csv"`, "", "a,b",
	"--i1", "Content-Type: message/rfc822", `Content-Disposition: attachment; filename="first.eml"`, "", innermost,
	"--i1--", "")

// forwarding is a message with attachedMessage attached, and a file that is no message.
func forwarding(attachedType, attachedName string) []byte {
	return []byte(lines(
		"From: sven@example.org", "To: jk@example.org", "Subject: Fwd: the calendar", "Date: Tue, 08 Dec 2026 10:00:00 +0000",
		"MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="o1"`, "",
		"--o1", "Content-Type: text/plain; charset=utf-8", "", "See the attached.",
		"--o1", "Content-Type: "+attachedType, `Content-Disposition: attachment; filename="`+attachedName+`"`, "", attachedMessage,
		"--o1", `Content-Type: application/pdf; name="programme.pdf"`, "Content-Transfer-Encoding: base64", "", "JVBERi0xLjQ=",
		"--o1--", ""))
}

// An attached message opens as a message: its people, subject and date, its text and HTML, and
// its own attachments, each read by its number; a message attached to it opens the same way.
func TestAnAttachedMessageOpensAsAMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(forwarding("message/rfc822", "Årets julkalender.eml"), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	id := h.rows(model.FolderInbox)[0].ID
	o, err := c.OpenAttached(ctx(), id, []int{0})
	if err != nil {
		t.Fatal(err)
	}
	if o.Row.Subject != "Årets julkalender" || o.Row.From.Name != "Bo Åberg" || len(o.Row.To) != 1 || len(o.Row.Cc) != 1 ||
		o.Row.Date.Day() != 1 || o.Row.Account != h.account.ID {
		t.Errorf("row %+v", o.Row)
	}
	if !strings.Contains(o.HTML, "cid:logo@x") || !strings.Contains(o.Text, "The calendar") {
		t.Errorf("text %q html %q", o.Text, o.HTML)
	}
	var names []string
	for _, p := range o.Parts {
		names = append(names, p.Name)
	}
	if len(o.Parts) != 3 || o.Parts[0].ContentID != "logo@x" || o.Parts[1].Name != "days.csv" || o.Parts[2].Name != "first.eml" {
		t.Fatalf("parts %q %+v", names, o.Parts)
	}
	part, data, err := c.AttachedPart(ctx(), id, []int{0}, 1)
	if err != nil || part.Name != "days.csv" || string(data) != "a,b" {
		t.Errorf("file %+v %q %v", part, data, err)
	}
	inner, err := c.OpenAttached(ctx(), id, []int{0, 2})
	if err != nil || inner.Row.Subject != "The first word" || !strings.Contains(inner.Text, "Where it began.") {
		t.Errorf("the message attached to it %+v %v", inner.Row, err)
	}
}

// An attachment opens as a message only when it is one: by its type, or a .eml sent under a type
// that says nothing; a file that is no message, or a number past the end, is refused.
func TestOnlyAMessageOpensAsOne(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(forwarding("application/octet-stream", "calendar.eml"), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	id := h.rows(model.FolderInbox)[0].ID
	if o, err := c.OpenAttached(ctx(), id, []int{0}); err != nil || o.Row.Subject != "Årets julkalender" {
		t.Errorf("a .eml of a generic type %+v %v", o.Row, err)
	}
	for _, path := range [][]int{{1}, {9}, {0, 1}, {}, {0, 0, 0, 0, 0, 0, 0, 0, 0, 0}} {
		if _, err := c.OpenAttached(ctx(), id, path); !errors.Is(err, ErrNoSuchPart) && !errors.Is(err, ErrNotAMessage) {
			t.Errorf("path %v opened: %v", path, err)
		}
	}
}

// An attached message read again from the same bytes (its pictures, one by one) is not parsed
// again; one at another path is its own.
func TestAnAttachedMessageIsReadOnceForItsParts(t *testing.T) {
	t.Parallel()
	var k attachedCache
	from := []byte("raw")
	k.put(1, []int{0}, from, mime.Message{Subject: "outer"})
	k.put(1, []int{0, 2}, from, mime.Message{Subject: "inner"})
	if m, ok := k.get(1, []int{0}, from); !ok || m.Subject != "outer" {
		t.Errorf("kept %+v %v", m, ok)
	}
	if _, ok := k.get(1, []int{0}, []byte("other")); ok {
		t.Error("kept for other bytes")
	}
	k.put(2, []int{1}, from, mime.Message{})
	if _, ok := k.get(1, []int{0}, from); ok {
		t.Error("more kept than attachedKept")
	}
}

// attachedMessageSeeds are FuzzAttachedMessage's seeds, run as unit cases by
// TestAttachedMessageSeeds.
func attachedMessageSeeds(_ testing.TB, add func(name string, kind string, data []byte)) {
	add("a.eml", "message/rfc822", []byte(attachedMessage))
	add("a.eml", "application/octet-stream", []byte("From: x\r\n\r\n"))
}

func TestAttachedMessageSeeds(t *testing.T) {
	t.Parallel()
	attachedMessageSeeds(t, func(name string, kind string, data []byte) { checkAttachedMessage(t, name, kind, data) })
}

func checkAttachedMessage(t *testing.T, name string, kind string, data []byte) {
	if m, err := asMessage(name, kind, data); err == nil && len(m.Attachments) > 1000 {
		t.Fatal("more parts than the limit")
	}
}
