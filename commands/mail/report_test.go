// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"slices"
	"strings"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// flagsOf is the server's flags of the message with subject in path.
func (f *fixture) flagsOf(path, subject string) []string {
	f.t.Helper()
	for _, m := range f.imap.Messages(path) {
		if strings.Contains(string(m.Data), "Subject: "+subject+"\r\n") {
			return m.Flags
		}
	}
	f.t.Fatalf("%s is not in %s", subject, path)
	return nil
}

// TestReportReachesTheServer: mail.report moves to Junk as junk or phishing and to the Inbox as
// not junk, with the keywords on the server; a mail already in Junk reported phishing stays.
func TestReportReachesTheServer(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Junk me"})
	f.deliver(letter{subject: "Phish me"})
	f.deliver(letter{subject: "Phish me too"})
	f.imap.AddFolder("Junk", `\Junk`)
	f.connect()
	junk, phish, both := f.idOf("Junk me"), f.idOf("Phish me"), f.idOf("Phish me too")
	allOK(t, f.change("mail.report", []string{junk, both}, nil), []string{junk, both})
	f.flush()
	// One already in Junk and one in the Inbox, reported phishing together: both ok.
	allOK(t, f.change("mail.report", []string{both, phish}, map[string]string{"phishing": protocol.BoolYes}), []string{both, phish})
	f.flush()
	if got := f.subjectsOn("Junk"); !slices.Equal(got, []string{"Junk me", "Phish me", "Phish me too"}) {
		t.Fatalf("Junk holds %q", got)
	}
	for subject, want := range map[string][]string{"Junk me": {"$Junk"}, "Phish me": {"$Junk", "$Phishing"}, "Phish me too": {"$Junk", "$Phishing"}} {
		if got := f.flagsOf("Junk", subject); !containsAll(got, want) {
			t.Errorf("%s: %v", subject, got)
		}
	}
	allOK(t, f.change("mail.report", []string{junk}, map[string]string{"notJunk": protocol.BoolYes}), []string{junk})
	f.flush()
	if got := f.flagsOf("INBOX", "Junk me"); !slices.Contains(got, "$NotJunk") || slices.Contains(got, "$Junk") {
		t.Errorf("not junk: %v", got)
	}
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// TestReportTakesOneKind: phishing and not junk together are refused; an account without Junk
// answers that id.
func TestReportTakesOneKind(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Stays"})
	f.connect()
	id := f.idOf("Stays")
	if _, err := f.run("mail.report", map[string]string{"ids": id, "phishing": protocol.BoolYes, "notJunk": protocol.BoolYes}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("both: %v", err)
	}
	f.env.DropFolders(t, f.account.ID, model.FolderJunk)
	got := f.change("mail.report", []string{id}, nil)
	if len(got) != 1 || got[0].Outcome != mailcmd.OutcomeFailed || got[0].Code != mailcmd.CodeNoFolder {
		t.Errorf("no Junk: %+v", got)
	}
}

// TestNotJunkMovesOnlyOutOfJunk: not junk takes a mail in Junk to the Inbox, and reports one
// anywhere else where it is (an archived message marked phishing stays archived), $Phishing gone.
func TestNotJunkMovesOnlyOutOfJunk(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Junk", `\Junk`)
	f.deliverTo("Archive", letter{subject: "Archived", flags: []string{"$Phishing"}})
	f.deliverTo("Junk", letter{subject: "In Junk", flags: []string{"$Junk", "$Phishing"}})
	f.imap.AddFolder("Receipts", "")
	f.deliverTo("Receipts", letter{subject: "Filed", flags: []string{"$Phishing"}})
	f.connect()
	archived, junked, filed := f.idOf("Archived"), f.idOf("In Junk"), f.idOf("Filed")
	all := []string{archived, junked, filed}
	allOK(t, f.change("mail.report", all, map[string]string{"notJunk": "yes"}), all)
	f.flush()
	if got := f.subjectsOn("Archive"); !slices.Contains(got, "Archived") {
		t.Errorf("Archive holds %q: the archived mail moved", got)
	}
	if got := f.subjectsOn("INBOX"); !slices.Contains(got, "In Junk") || slices.Contains(got, "Archived") {
		t.Errorf("Inbox holds %q", got)
	}
	if flags := f.flagsOf("Archive", "Archived"); slices.Contains(flags, "$Phishing") || !slices.Contains(flags, "$NotJunk") {
		t.Errorf("archived flags %q", flags)
	}
	if flags := f.flagsOf("Receipts", "Filed"); slices.Contains(flags, "$Phishing") {
		t.Errorf("filed flags %q", flags)
	}
}
