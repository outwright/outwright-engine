// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/base64"
	"strings"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/model"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// paneLetter is an HTML message showing a picture of its own by cid:, with a file and an
// invitation's calendar part.
func paneLetter() []byte {
	picture := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'})
	calendar := "BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:m1@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	return []byte("From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Planning\r\n" +
		"Date: Mon, 02 Nov 2026 09:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n" +
		"--m\r\nContent-Type: multipart/related; boundary=\"r\"\r\n\r\n" +
		"--r\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hej <img src=\"cid:logo@example.org\"></p>\r\n" +
		"--r\r\nContent-Type: image/png\r\nContent-ID: <logo@example.org>\r\nContent-Disposition: inline\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + picture + "\r\n--r--\r\n" +
		"--m\r\nContent-Type: text/calendar; method=REQUEST; charset=utf-8\r\n\r\n" + calendar +
		"--m\r\nContent-Type: application/pdf; name=\"plan.pdf\"\r\nContent-Disposition: attachment; filename=\"plan.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQ=\r\n--m--\r\n")
}

// The reading pane is given the HTML body as the sender wrote it (shown in the app's locked web
// view), beside the text, and each attachment's Content-ID and whether it is the message's calendar
// part, which the meeting card stands for.
func TestReadGivesTheHTMLAndThePartsTheyName(t *testing.T) {
	f := newFixture(t)
	f.imap.Deliver(paneLetter(), "INBOX")
	f.connect()
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf("Planning")}, "")
	m := a.Messages[0]
	if !strings.Contains(m.HTML, `<img src="cid:logo@example.org">`) {
		t.Errorf("html %q", m.HTML)
	}
	if strings.TrimSpace(m.Text) != "Hej" {
		t.Errorf("text %q", m.Text)
	}
	var picture, calendar, file *mailcmd.AttachmentInfo
	for i := range m.Attachments {
		switch p := &m.Attachments[i]; {
		case p.Type == "image/png":
			picture = p
		case strings.HasPrefix(p.Type, "text/calendar"):
			calendar = p
		case p.Name == "plan.pdf":
			file = p
		}
	}
	if picture == nil || picture.ContentID != "logo@example.org" || picture.Calendar {
		t.Errorf("picture %+v", picture)
	}
	if calendar == nil || !calendar.Calendar {
		t.Errorf("calendar part %+v of %+v", calendar, m.Attachments)
	}
	if file == nil || file.ContentID != "" || file.Calendar {
		t.Errorf("file %+v", file)
	}
}

// A plain message carries no HTML.
func TestReadOfPlainTextHasNoHTML(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plain"})
	f.connect()
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf("Plain")}, "")
	if a.Messages[0].HTML != "" {
		t.Errorf("html %q", a.Messages[0].HTML)
	}
}

// A message a protection opened names that protection, so an app shows its screens.
func TestReadNamesTheProtectionThatOpenedIt(t *testing.T) {
	inner := "From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Budget\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\nQuarterly numbers\r\n"
	p := &mailtest.Protection{Inner: []byte(inner), Facts: &model.ProtectionFacts{Decryption: model.Decrypted, Protection: "openpgp"}}
	f := newFixture(t, options{protections: []mailservice.Protection{p}})
	f.imap.Deliver([]byte("From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: ...\r\nDate: Mon, 02 Nov 2026 09:00:00 +0000\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"e\"\r\n\r\n"+
		"--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--e\r\nContent-Type: application/octet-stream\r\n\r\n"+
		"-----BEGIN PGP MESSAGE-----\r\nxx\r\n-----END PGP MESSAGE-----\r\n--e--\r\n"), "INBOX")
	f.connect()
	id := f.search("").Messages[0].ID
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
	if a.Messages[0].Protection != "openpgp" {
		t.Errorf("protection %q", a.Messages[0].Protection)
	}
}
