// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/json"
	"strings"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
)

// read is mail.read's one message with this subject, and its answer as JSON.
func (f *fixture) readOne(subject string) (mailcmd.Message, string) {
	f.t.Helper()
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf(subject)}, "")
	if len(a.Messages) != 1 {
		f.t.Fatalf("read %d messages", len(a.Messages))
	}
	raw, err := json.Marshal(a.Messages[0])
	if err != nil {
		f.t.Fatal(err)
	}
	return a.Messages[0], string(raw)
}

// TestReadAnswersPhishing: a message the server marks $Phishing reads with phishing; another
// without the field at all.
func TestReadAnswersPhishing(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Marked", flags: []string{"$Phishing"}})
	f.deliver(letter{subject: "Plain"})
	f.connect()
	if m, _ := f.readOne("Marked"); !m.Phishing {
		t.Error("the marked message reads unmarked")
	}
	if _, raw := f.readOne("Plain"); strings.Contains(raw, `"phishing"`) {
		t.Errorf("the plain message carries phishing: %s", raw)
	}
}

// TestPicturesNeverOnPhishing: a marked message's pictures are never downloaded unasked and
// Always download is not offered, though its sender is on the list and its domain vouched for;
// the same sender's unmarked mail is allowed.
func TestPicturesNeverOnPhishing(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Marked", from: "eva@example.org", headers: f.vouched("example.org"), flags: []string{"$Phishing"}})
	f.deliver(letter{subject: "Plain", from: "eva@example.org", headers: f.vouched("example.org")})
	f.connect()
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	marked, _ := f.readOne("Marked")
	if marked.PicturesAllowed || marked.PicturesAddress != "" || marked.PicturesDomain != "" {
		t.Errorf("marked: allowed %v, offered %q %q", marked.PicturesAllowed, marked.PicturesAddress, marked.PicturesDomain)
	}
	if plain, _ := f.readOne("Plain"); !plain.PicturesAllowed {
		t.Error("the unmarked mail is not allowed")
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("Marked"), "domain": "yes"}, ""); err == nil {
		t.Error("a marked message's domain was taken")
	}
}
