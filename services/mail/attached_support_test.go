// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"strings"
	"testing"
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

// attachedMessageSeeds are FuzzAttachedMessage's seeds, run as unit cases by
// TestAttachedMessageSeeds.
func attachedMessageSeeds(_ testing.TB, add func(name string, kind string, data []byte)) {
	add("a.eml", "message/rfc822", []byte(attachedMessage))
	add("a.eml", "application/octet-stream", []byte("From: x\r\n\r\n"))
}

func checkAttachedMessage(t *testing.T, name string, kind string, data []byte) {
	if m, err := asMessage(name, kind, data); err == nil && len(m.Attachments) > 1000 {
		t.Fatal("more parts than the limit")
	}
}
