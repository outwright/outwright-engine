// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"slices"
	"strings"
	"testing"
)

// mixed is a multipart/mixed message of a text and the given parts, each its headers and body.
func mixed(parts ...string) []byte {
	var b strings.Builder
	b.WriteString("From: bo@example.org\r\nSubject: x\r\nContent-Type: multipart/mixed; boundary=\"m\"\r\n\r\n" +
		"--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe text.\r\n")
	for _, p := range parts {
		b.WriteString("--m\r\n" + p + "\r\n")
	}
	b.WriteString("--m--\r\n")
	return []byte(b.String())
}

// files is whether a parsed message carries a file.
func files(t *testing.T, raw []byte) bool {
	t.Helper()
	m, err := Parse(raw, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(m.Attachments, Attachment.IsFile)
}

func TestWhatIsAFile(t *testing.T) {
	for name, tc := range map[string]struct {
		part string
		file bool
	}{
		"an attachment":                   {"Content-Type: text/csv\r\nContent-Disposition: attachment; filename=\"a.csv\"\r\n\r\na,b", true},
		"a named pdf sent inline":         {"Content-Type: application/pdf; name=\"a.pdf\"\r\nContent-Disposition: inline; filename=\"a.pdf\"\r\n\r\n%PDF", true},
		"a pdf without a name":            {"Content-Type: application/pdf\r\n\r\n%PDF", true},
		"a picture in the text":           {"Content-Type: image/png\r\nContent-ID: <p1@example.org>\r\n\r\nPNG", false},
		"a picture sent inline":           {"Content-Type: image/jpeg; name=\"p.jpg\"\r\nContent-Disposition: inline; filename=\"p.jpg\"\r\n\r\nJPG", false},
		"more text sent inline":           {"Content-Type: text/plain\r\nContent-Disposition: inline\r\n\r\nMore.", false},
		"an invitation":                   {"Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR", false},
		"a named calendar":                {"Content-Type: text/calendar; name=\"trip.ics\"\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR", true},
		"an attached message sent inline": {"Content-Type: message/rfc822\r\nContent-Disposition: inline\r\n\r\nSubject: Fwd\r\n\r\nHi.", true},
		"a detached signature file":       {"Content-Type: application/pgp-signature; name=\"r.tar.gz.asc\"\r\nContent-Disposition: attachment; filename=\"r.tar.gz.asc\"\r\n\r\nSIG", true},
	} {
		if got := files(t, mixed(tc.part)); got != tc.file {
			t.Errorf("%s: file %v", name, got)
		}
	}
}

// A multipart/signed's signature is the message's, not a file, whether or not it is verified.
func TestASignatureIsNoFile(t *testing.T) {
	signed := func(inner string) []byte {
		return []byte("From: bo@example.org\r\nSubject: x\r\n" +
			"Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
			"--s\r\n" + inner + "\r\n--s\r\n" +
			"Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
			"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\nSIG\r\n--s--\r\n")
	}
	if files(t, signed("Content-Type: text/plain\r\n\r\nHello.")) {
		t.Error("the signature alone is a file")
	}
	if !files(t, signed("Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nHi.\r\n"+
		"--m\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=\"a.csv\"\r\n\r\na,b\r\n--m--")) {
		t.Error("the signed file is no file")
	}
}
