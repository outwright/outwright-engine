// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// PersonServerSearchTests.serverSearchBringsInAPersonsOlderMail
func TestAServerSearchBringsInAPersonsOlderMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "recent from bo", date: daysAgo(2)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old from bo", date: daysAgo(400)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old from carl", from: "carl@example.org", date: daysAgo(400)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old to bo", from: "jk@example.org", to: "bo@example.org", date: daysAgo(410)}.bytes(), "Sent")
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	found, err := s.SearchServer(ctx(), ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionFrom}, 10)
	must(t, err)
	if len(found) != 1 {
		t.Errorf("found %d from bo", len(found))
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"old from bo", "recent from bo"}) {
		t.Errorf("inbox = %v", got)
	}
	found, err = s.SearchServer(ctx(), ServerQuery{People: []string{"Bo@Example.org "}, Direction: DirectionTo}, 10)
	must(t, err)
	if len(found) != 1 {
		t.Errorf("found %d to bo", len(found))
	}
	if got := subjects(h.rows(model.FolderSent)); !slices.Equal(got, []string{"old to bo"}) {
		t.Errorf("sent = %v", got)
	}
}

// PersonServerSearchTests.serverSearchLooksInAFolderNotOpenedHereYet
func TestAServerSearchLooksInAFolderNotOpenedHereYet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "sent to bo", from: "jk@example.org", to: "bo@example.org", date: daysAgo(3)}.bytes(), "Sent")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	found, err := s.SearchServer(ctx(), ServerQuery{People: []string{"bo@example.org"}, Direction: DirectionTo}, 10)
	must(t, err)
	if len(found) != 1 {
		t.Errorf("found %d", len(found))
	}
	// The folder synced afterwards keeps what the search brought in, once.
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	if got := subjects(h.rows(model.FolderSent)); !slices.Equal(got, []string{"sent to bo"}) {
		t.Errorf("sent = %v", got)
	}
}

// PersonServerSearchTests.beforeKeepsOnlyOlderHits
func TestBeforeKeepsOnlyOlderHits(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget now", date: daysAgo(100)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget then", date: daysAgo(300)}.bytes(), "INBOX")
	s := h.synced()
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}, Before: daysAgo(200)}, 10)
	must(t, err)
	if len(found) != 1 {
		t.Errorf("found %d", len(found))
	}
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"budget then"}) {
		t.Errorf("inbox = %v", got)
	}
}

func TestAQueryOfNothingAsksNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.imap.ForgetServedCommands()
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"  "}, People: []string{" "}}, 10)
	if err != nil || len(found) != 0 || len(h.imap.ServedCommands()) != 0 {
		t.Errorf("found %v, err %v, served %v", found, err, h.imap.ServedCommands())
	}
}

func TestAQueryAsksAboutAtMostFivePeople(t *testing.T) {
	t.Parallel()
	q := ServerQuery{People: []string{"a@x.org", "b@x.org", "c@x.org", "d@x.org", "e@x.org", "f@x.org"}, Direction: DirectionFrom}
	if n := len(q.searches()); n != maxPeople {
		t.Errorf("%d searches", n)
	}
}

// SearchModel.close on main: what a server search brought in goes again when the search is done
// with, unless a change to it still waits for the server; the folder's list is told.
func TestWhatASearchBroughtInIsForgottenUnlessAChangeWaits(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget long ago", date: daysAgo(400)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget years ago", date: daysAgo(800)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget now", date: daysAgo(2)}.bytes(), "INBOX")
	var told []Change
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, Changes: func(c Change) { told = append(told, c) }})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}}, 10)
	must(t, err)
	if len(found) != 2 {
		t.Fatalf("found %d", len(found))
	}
	var flagged, other, recent model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		switch r.Subject {
		case "budget long ago":
			flagged = r.ID
		case "budget years ago":
			other = r.ID
		case "budget now":
			recent = r.ID
		}
	}
	h.enqueue(model.SetFlagged(flagged, true))
	told = nil
	// The one with a change waiting stays, the other goes; a message the folder's sync holds (the
	// recent one) is never taken, whoever names it.
	gone, err := s.ForgetFound(ctx(), append(slices.Clone(found), recent))
	must(t, err)
	if !slices.Equal(gone, []model.MessageID{other}) {
		t.Errorf("forgotten %v, want %v", gone, other)
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"budget long ago", "budget now"}) {
		t.Errorf("inbox = %v", got)
	}
	if len(told) != 1 || !slices.Equal(told[0].Removed, []model.MessageID{other}) {
		t.Errorf("told %+v", told)
	}
}

// #107: the servers are asked what the search says. A message that matches is delivered first and
// one that does not after it, so a looser question finds the newer one first, fills the one place
// and leaves the match out.
func TestAServerSearchAsksTheServersWhatTheSearchSays(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		what, query  string
		match, other msg
		otherFlags   []string
	}{
		{what: "subject", query: `subject:"eval 2"`,
			match: msg{subject: "eval 2 notes"}, other: msg{subject: "newsletter", body: "all about eval 2"}},
		{what: "subject words", query: `subject:"eval 2"`,
			match: msg{subject: "Eval #2 notes"}, other: msg{subject: "evaluation"}},
		{what: "a sender's name", query: `from:"Bo Ek"`,
			match: msg{subject: "a", from: `"Ek, Bo" <bo@example.org>`}, other: msg{subject: "b", from: "Bo Carlsson <bc@example.org>"}},
		{what: "words", query: "budget plan",
			match: msg{subject: "plan for the budget"}, other: msg{subject: "budget"}},
		{what: "is:unread", query: "budget is:unread",
			match: msg{subject: "budget a"}, other: msg{subject: "budget b"}, otherFlags: []string{`\Seen`}},
		{what: "is:read", query: "budget is:read",
			match: msg{subject: "budget a"}, other: msg{subject: "budget b"}},
		{what: "is:flagged", query: "budget is:flagged",
			match: msg{subject: "budget a"}, other: msg{subject: "budget b"}},
	} {
		t.Run(c.what, func(t *testing.T) {
			h := newHarness(t)
			c.match.date, c.other.date = daysAgo(500), daysAgo(400)
			var matchFlags []string
			switch c.what {
			case "is:read":
				matchFlags = []string{`\Seen`}
			case "is:flagged":
				matchFlags = []string{`\Flagged`}
			}
			h.imap.Deliver(c.match.bytes(), "INBOX", matchFlags...)
			h.imap.Deliver(c.other.bytes(), "INBOX", c.otherFlags...)
			co, _ := h.coordinator()
			co.RefreshAll(ctx())
			found := co.SearchServer(ctx(), query(t, c.query), 1, SearchWatch{}).Found
			if got := sortedSubjects(h.rows(model.FolderInbox)); len(found) != 1 || !slices.Equal(got, []string{c.match.subject}) {
				t.Errorf("found %d, inbox %v", len(found), got)
			}
		})
	}
}

// #107: folder: and after: narrow where and how far back the servers are asked.
func TestAServerSearchLooksOnlyWhereTheSearchLooks(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget in", date: daysAgo(300)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget long ago", date: daysAgo(900)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget sent", from: "jk@example.org", to: "bo@example.org", date: daysAgo(300)}.bytes(), "Sent")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	after := fixedNow.AddDate(0, 0, -400).Format("2006-01-02")
	h.imap.ForgetServedCommands()
	found := co.SearchServer(ctx(), query(t, "budget folder:inbox after:"+after), 10, SearchWatch{}).Found
	if len(found) != 1 {
		t.Errorf("found %d", len(found))
	}
	for _, line := range h.imap.ServedCommands() {
		if strings.Contains(line, "SENT") && strings.Contains(line, "SELECT") ||
			strings.Contains(line, "SEARCH") && !strings.Contains(line, "SENTSINCE") {
			t.Errorf("asked %s", line)
		}
	}
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"budget in"}) {
		t.Errorf("inbox = %v", got)
	}
	if got := h.rows(model.FolderSent); len(got) != 0 {
		t.Errorf("sent = %v", subjects(got))
	}
	// A search on an account or folder there is none of asks no server anything.
	h.imap.ForgetServedCommands()
	for _, q := range []string{"budget account:nobody@example.org", "budget folder:nowhere"} {
		if found := co.SearchServer(ctx(), query(t, q), 10, SearchWatch{}).Found; len(found) != 0 {
			t.Errorf("%s found %d", q, len(found))
		}
	}
	for _, line := range h.imap.ServedCommands() {
		if strings.Contains(line, "SEARCH") {
			t.Errorf("asked %s", line)
		}
	}
}

// #107: what a server answers that the search does not match (a key IMAP cannot ask, or a server
// that matches more loosely) is let go again and is not among what the search brought in.
func TestWhatTheSearchDoesNotMatchIsLetGo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget", date: daysAgo(400)}.bytes(), "INBOX")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	if found := co.SearchServer(ctx(), query(t, "budget has:attachment"), 10, SearchWatch{}).Found; len(found) != 0 {
		t.Errorf("found %d", len(found))
	}
	if got := h.rows(model.FolderInbox); len(got) != 0 {
		t.Errorf("inbox = %v", subjects(got))
	}
}

func query(t *testing.T, s string) Query {
	t.Helper()
	q, err := ParseQuery(s)
	must(t, err)
	return q
}

// #107: a day of the search is the owner's local day, whatever zone the servers reckon in: the
// servers are asked wide enough, and the store keeps to the day.
func TestAServerSearchKeepsTheOwnersDays(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("east", 10*3600)
	t.Cleanup(func() { time.Local = local })
	day := time.Date(2025, 9, 10, 0, 0, 0, 0, time.Local)
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget the day before", date: day.Add(-12 * time.Hour)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget that day", date: day.Add(2 * time.Hour)}.bytes(), "INBOX")
	co, _ := h.coordinator()
	co.RefreshAll(ctx())
	before := co.SearchServer(ctx(), query(t, "budget before:2025-09-10"), 10, SearchWatch{}).Found
	after := co.SearchServer(ctx(), query(t, "budget after:2025-09-10"), 10, SearchWatch{}).Found
	if len(before) != 1 || len(after) != 1 {
		t.Errorf("before %d, after %d", len(before), len(after))
	}
}

// Letting go of what a search brought is one step: a store failure half-way removes nothing and
// tells nothing.
func TestForgetFoundIsOneTransaction(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "budget long ago", date: daysAgo(400)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "budget years ago", date: daysAgo(800)}.bytes(), "INBOX")
	var told []Change
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, Changes: func(c Change) { told = append(told, c) }})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"budget"}}, 10)
	must(t, err)
	if len(found) != 2 {
		t.Fatalf("found %d", len(found))
	}
	// The second removal fails.
	db, err := sql.Open("sqlite", h.path)
	must(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx(), fmt.Sprintf(`CREATE TRIGGER refuse BEFORE DELETE ON message WHEN OLD.id = %d
		BEGIN SELECT RAISE(ABORT, 'refused'); END`, int64(found[1])))
	must(t, err)
	told = nil
	if _, err := s.ForgetFound(ctx(), found); err == nil {
		t.Fatal("no failure")
	}
	if n := len(h.rows(model.FolderInbox)); n != 2 || len(told) != 0 {
		t.Errorf("%d held, told %+v", n, told)
	}
}
