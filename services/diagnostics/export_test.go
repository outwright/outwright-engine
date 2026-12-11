// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// anna is an account with real-looking addresses and hosts, kept in st.
func anna(t *testing.T, st *store.Store) model.Account {
	t.Helper()
	a := model.NewAccount(model.NewAccountID(), "anna@example.org", model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"},
		model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	a.DisplayName, a.User, a.SortOrder = "Anna Andersson", "anna", 1
	a.CalDAV, a.CardDAVUnconfirmed = "https://calendar.example.org/dav/", "https://contacts.example.net/dav/"
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func export(t *testing.T, j *Journal) string {
	t.Helper()
	b, err := j.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestAnExportNamesNoAddressOrHost: a journal that saw an authentication failure for an address
// on a host, and every other kind of entry, exports neither, and does export the code.
// DiagnosticsReportTests.noAddressOrHostAppears too.
func TestAnExportNamesNoAddressOrHost(t *testing.T) {
	st := openStore(t)
	a := model.NewAccount(model.NewAccountID(), "jk@example.org", model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"},
		model.Endpoint{Host: "mail.example.org", Port: 465, Security: "tls"})
	a.DisplayName = "Göran Ekström"
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	other := anna(t, st)
	c := &clock{now: start}
	failure := &mail.SyncError{Kind: mail.KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed,
		Text: "jk@example.org is not known on mail.example.org"}}
	j := New(Config{Store: st, Now: c.Now, Version: "1.2.3", System: "darwin arm64", LastError: func(id model.AccountID) error {
		if id == a.ID {
			return failure
		}
		return nil
	}})
	j.NoteSync(a.ID, "mail", failure.Code())
	j.NoteSync(other.ID, "calendar", "dav.status.401")
	j.NoteSync(other.ID, "contacts", "")
	j.NoteSend(other.ID, "", false)
	j.NoteSend(a.ID, "smtp.recipient_rejected.550", false)
	text := export(t, j)
	lowered := strings.ToLower(text)
	for _, leaked := range []string{"jk@example.org", "mail.example.org", "göran", "ekström", "anna", "andersson",
		"imap.example.org", "smtp.example.org", "calendar.example.org", "contacts.example.net", "not known",
		string(a.ID), string(other.ID)} {
		if strings.Contains(lowered, leaked) {
			t.Errorf("%q is in the export:\n%s", leaked, text)
		}
	}
	for _, want := range []string{"imap.authentication_failed", "account 1: imap.authentication_failed", "Version: 1.2.3",
		"System: darwin arm64", "Accounts: 2", "sync account 1 mail imap.authentication_failed",
		"send account 1 smtp.recipient_rejected.550", "sync account 2 calendar dav.status.401 retryable", "send account 2 ok"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is not in the export:\n%s", want, text)
		}
	}
}

// DiagnosticsReportTests.theSummaryShowsEachProtocolsHealth
func TestTheSummaryShowsEachProtocolsHealth(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	j := New(Config{Store: st, Now: c.Now})
	j.NoteSync(a.ID, "mail", "")
	c.move(time.Minute)
	j.NoteSync(a.ID, "mail", "imap.net.timeout")
	c.move(time.Minute)
	j.NoteSync(a.ID, "mail", "imap.net.closed")
	c.move(time.Minute)
	j.NoteSend(a.ID, "smtp.authentication_failed", true)
	text := export(t, j)
	for _, want := range []string{"  mail: last ok 2027-01-15T08:00:00Z, last error imap.net.closed, 2 in a row",
		"  send: never ok, last error smtp.authentication_failed, 1 in a row"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is not in the export:\n%s", want, text)
		}
	}
	if strings.Contains(text, "  calendar:") {
		t.Errorf("a protocol with no entries is in the summary:\n%s", text)
	}
	c.move(time.Minute)
	j.NoteSync(a.ID, "mail", "")
	if text := export(t, j); !strings.Contains(text, "  mail: ok 2027-01-15T08:04:00Z") {
		t.Errorf("the mail healed is not in the export:\n%s", text)
	}
}

// DiagnosticsReportTests.theSummaryNamesAnAccountOnlyByFingerprintAndKind: the fingerprint is the
// app's, of the id as the app writes it (upper case), so the phone's report and the daemon's name
// one account alike.
func TestTheSummaryNamesAnAccountOnlyByFingerprintAndKind(t *testing.T) {
	st := openStore(t)
	a := model.NewAccount("6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9", "anna@example.org", model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if text := export(t, New(Config{Store: st})); !strings.Contains(text, "\naccount 1 19f1d18a "+string(model.Standard)+"\n") {
		t.Errorf("the account is not named by its number, fingerprint and provider:\n%s", text)
	}
}

// DiagnosticsReportTests.aRemovedAccountIsLeftOutOfTheSummary: its entries are listed by its
// fingerprint.
func TestARemovedAccountIsLeftOutOfTheSummary(t *testing.T) {
	st := openStore(t)
	j := New(Config{Store: st, Now: (&clock{now: start}).Now})
	gone := model.AccountID("6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9")
	j.NoteSync(gone, "mail", "")
	text := export(t, j)
	if strings.Contains(text, "mail: ok") {
		t.Errorf("a removed account is in the summary:\n%s", text)
	}
	if !strings.Contains(text, "sync 19f1d18a mail ok") {
		t.Errorf("a removed account's entry is not listed by its fingerprint:\n%s", text)
	}
}

// DiagnosticsReportTests.noAccountsStillReports
func TestNoAccountsStillExports(t *testing.T) {
	text := export(t, New(Config{Store: openStore(t)}))
	for _, want := range []string{"Accounts: 0", "Sync problems:\nnone", "Summary:\nnone", "Journal:"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is not in the export:\n%s", want, text)
		}
	}
}

// DiagnosticsReportTests.theReportReadsInTheDesignsOrder: the problems, the summary, then the
// journal.
func TestTheExportReadsInTheDesignsOrder(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	j := New(Config{Store: st})
	j.NoteSend(a.ID, "", false)
	text := export(t, j)
	problems, summary, journal := strings.Index(text, "Sync problems:"), strings.Index(text, "Summary:"), strings.Index(text, "Journal:")
	if problems < 0 || problems > summary || summary > journal {
		t.Errorf("out of order:\n%s", text)
	}
}

// DiagnosticsReport.journalLines: the export lists the newest 2000 entries, and its summary is
// made from them all.
func TestTheExportCapsTheJournal(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	j := New(Config{Store: st, Now: c.Now})
	for range 2_100 {
		c.move(time.Second)
		j.NoteSend(a.ID, "", false)
	}
	j.NoteSend(a.ID, "smtp.net", true)
	text := export(t, j)
	if n := strings.Count(text, " send account 1 "); n != journalLines {
		t.Errorf("%d journal lines, want %d", n, journalLines)
	}
	if !strings.Contains(text, "  send: last ok 2027-01-15T08:35:00Z, last error smtp.net, 1 in a row") {
		t.Errorf("the summary:\n%s", text)
	}
}

// TestTheExportShowsTheWorkRunning: a report sent while something is stuck shows which piece, how
// far it got, how long it has run and what it waits on (#248).
func TestTheExportShowsTheWorkRunning(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	j := New(Config{Store: st, Running: func() []RunningWork {
		return []RunningWork{{Account: a.ID, Kind: "fetch_ahead", Folder: 7, Done: 0, Total: 100, Waiting: "connection",
			For: 20 * time.Minute}}
	}})
	text := export(t, j)
	at := strings.Index(text, "\nRunning:\n")
	if at < 0 {
		t.Fatalf("no running work in the export:\n%s", text)
	}
	line, _, _ := strings.Cut(text[at+len("\nRunning:\n"):], "\n")
	for _, want := range []string{"account 1", "fetch_ahead", "folder 7", "0 of 100", "1200 s", "connection"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q is not in the running piece's line %q", want, line)
		}
	}
}

// TestNoRunningWorkListsNoPiece: without running work the section names no account.
func TestNoRunningWorkListsNoPiece(t *testing.T) {
	st := openStore(t)
	anna(t, st)
	for _, running := range []func() []RunningWork{nil, func() []RunningWork { return nil }} {
		text := export(t, New(Config{Store: st, Running: running}))
		at := strings.Index(text, "\nRunning:\n")
		if at < 0 {
			t.Fatalf("no running section:\n%s", text)
		}
		section, _, _ := strings.Cut(text[at+len("\nRunning:\n"):], "\n\n")
		if strings.Contains(section, "account") {
			t.Errorf("running work listed with none running: %q", section)
		}
	}
}
