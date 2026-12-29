// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// resetKept are the tables holding an account's rows that a reset keeps: the account, what the
// owner chose or queued, the containers the owner's choices sit on, and what the push and the
// diagnostics keep.
var resetKept = []string{
	"account", "account_leaving", "account_off", "account_setting", "address_book", "auto_reply_change", "block_path", "blocked_change",
	"blocked_move", "blocked_sender", "calendar", "conversation_fill", "diagnostics_journal", "folder",
	"gate_rules", "graph_folder", "jmap_folder", "meeting_mail_owed", "notice_folder_mark", "notice_mark",
	"push_dropped", "push_issued", "push_registration", "push_retry", "stamp_gone", "unsubscribed",
}

// resetCleared are the tables holding an account's rows that a reset empties of them.
var resetCleared = []string{
	"auto_replies", "caldav_scheduling", "contact", "contact_email", "conversation", "conversation_recounted",
	"event", "folder_refusal", "message", "message_ref", "pending_action", "person_account",
}

// seeded is what seedForReset put in an account.
type seeded struct {
	messages []model.MessageID
	calendar model.CalendarID
	events   []int64
	contacts []int64
	book     model.AddressBookID
}

// seedForReset gives the account mail in its Inbox, a queued flag, a calendar with an event, an
// address book with a contact, the sync state of each, and the server-learned settings.
func seedForReset(f *fixture, account model.AccountID) seeded {
	f.t.Helper()
	var s seeded
	a, err := f.s.Account(ctx, account)
	f.must(err)
	a.CalDAV, a.CardDAV = "https://dav.example.org/", "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, a))
	inbox := f.folderOf(account, model.FolderInbox)
	s.messages = f.upsert(inbox.ID, msg{uid: 1, from: "bo@example.org"}, msg{uid: 2, from: "cia@example.org", to: []string{"bo@example.org"}})
	f.enqueue(model.SetFlagged(s.messages[0], true))
	f.must(f.exec(`UPDATE folder SET highest_modseq = 7, held_since = 1 WHERE account = ?`, string(account)))
	f.must(f.s.ReplaceCalendars(ctx, account, []CalendarListing{{Href: "/cal/" + string(account) + "/", Name: "Work"}}))
	cals, err := f.s.Calendars(ctx, account)
	if len(cals) != 1 {
		f.t.Fatalf("calendars %v %v", cals, err)
	}
	f.must(err)
	s.calendar = cals[0].ID
	f.must(f.s.SetCalendarSyncToken(ctx, s.calendar, "token"))
	f.must(f.exec(`UPDATE calendar SET window_listed_from = 1 WHERE id = ?`, int64(s.calendar)))
	_, err = f.s.UpsertRemoteEvent(ctx, RemoteEvent{Calendar: s.calendar, Href: "/cal/e1.ics", ETag: "e1", ICS: []byte("BEGIN:VCALENDAR"),
		Series: single("u1-"+string(account), meeting("Standup"))}, calWindow)
	f.must(err)
	f.must(f.s.ReplaceAddressBooks(ctx, account, []BookListing{{Href: "/book/" + string(account) + "/", Name: "Contacts"}}))
	books, err := f.s.AddressBooks(ctx, account)
	f.must(err)
	s.book = books[0].ID
	f.must(f.exec(`UPDATE address_book SET sync_token = 'token' WHERE id = ?`, int64(s.book)))
	_, err = f.s.UpsertRemoteContact(ctx, RemoteContact{Book: s.book, Href: "/book/a.vcf", ETag: "e1", VCard: []byte("BEGIN:VCARD"),
		Details: personAt("Bo", "Berg", "bo@example.org")})
	f.must(err)
	for _, key := range []string{SettingJMAPOffered, SettingFolderPrefix, SettingAheadSpent} {
		f.must(f.s.SetAccountSetting(ctx, account, key, `"learned"`))
	}
	f.must(f.s.SetAccountSetting(ctx, account, "signature_kind", `"own"`))
	f.must(f.exec(`INSERT INTO auto_replies (account, path, state) VALUES (?, 'x', '{}')`, string(account)))
	f.must(f.exec(`INSERT INTO caldav_scheduling (account, schedules) VALUES (?, 1)`, string(account)))
	f.must(f.exec(`INSERT INTO folder_refusal (account, change, name, gave_up) VALUES (?, 1, 'x', 0)`, string(account)))
	f.must(f.exec(`INSERT INTO conversation_recounted (account, thread) VALUES (?, 't1')`, string(account)))
	s.events = f.idsOf(`SELECT id FROM event WHERE account = ?`, string(account))
	s.contacts = f.idsOf(`SELECT id FROM contact WHERE account = ?`, string(account))
	return s
}

// idsOf is the ids a query answers.
func (f *fixture) idsOf(query string, args ...any) []int64 {
	f.t.Helper()
	rows, err := f.s.db.QueryContext(ctx, query, args...)
	f.must(err)
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		f.must(rows.Scan(&id))
		out = append(out, id)
	}
	f.must(rows.Err())
	return out
}

// tablesWith is every ordinary table with a column of that name.
func (f *fixture) tablesWith(column string) []string {
	f.t.Helper()
	rows, err := f.s.db.QueryContext(ctx, `SELECT m.name FROM sqlite_master m, pragma_table_info(m.name) p
		WHERE m.type = 'table' AND m.sql NOT LIKE 'CREATE VIRTUAL%' AND p.name = ? ORDER BY m.name`, column)
	f.must(err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		f.must(rows.Scan(&name))
		out = append(out, name)
	}
	f.must(rows.Err())
	return out
}

// rowsOf counts each table's rows of the account.
func (f *fixture) rowsOf(account model.AccountID) map[string]int {
	f.t.Helper()
	out := map[string]int{}
	for _, table := range f.tablesWith("account") {
		out[table] = f.count(`SELECT count(*) FROM `+table+` WHERE account = ?`, string(account))
	}
	return out
}

// A reset empties every table of the account's rows but those it keeps, and every row hanging off
// its messages, events and contacts; another account keeps all it had. A table the reset does not
// know fails here, so one added later is never missed.
func TestResetClearsEveryAccountTable(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Eva", "eva@example.org", 1)
	mine := seedForReset(f, f.account.ID)
	seedForReset(f, other.ID)
	before := f.rowsOf(other.ID)
	f.must(f.s.ResetAccountTelling(ctx, f.account.ID, nil, nil))
	for table, n := range f.rowsOf(f.account.ID) {
		switch {
		case slices.Contains(resetKept, table):
		case slices.Contains(resetCleared, table):
			if n != 0 {
				t.Errorf("%s holds %d rows of the account reset", table, n)
			}
		default:
			t.Errorf("%s holds an account's rows, and the reset neither clears nor keeps it: decide which", table)
		}
	}
	if after := f.rowsOf(other.ID); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the other account's rows went from %v to %v", before, after)
	}
	gone := map[string][]int64{"message": {}, "event": {}, "contact": {}}
	for _, id := range mine.messages {
		gone["message"] = append(gone["message"], int64(id))
	}
	gone["event"] = mine.events
	gone["contact"] = mine.contacts
	for column, ids := range gone {
		if len(ids) == 0 {
			t.Fatalf("no %s seeded: the test proves nothing", column)
		}
		for _, table := range f.tablesWith(column) {
			if n := f.count(`SELECT count(*) FROM `+table+` WHERE `+column+` IN (SELECT value FROM json_each(?))`, jsonOf(ids)); n != 0 {
				t.Errorf("%s holds %d rows of the reset account's %ss", table, n, column)
			}
		}
	}
	if n := f.count(`SELECT count(*) FROM person WHERE address = 'cia@example.org'`); n != 1 {
		t.Errorf("the other account's sender counted %d times, want once", n)
	}
}

// A reset keeps the owner's choices on the account's folders, calendars and settings, and the
// notification marks, and forgets every piece of sync state and what the server told.
func TestResetKeepsTheOwnersChoices(t *testing.T) {
	f := newFixture(t)
	mine := seedForReset(f, f.account.ID)
	f.must(f.s.SetFavorite(ctx, f.archive.ID, true))
	f.must(f.s.SetFolderSyncMode(ctx, f.archive.ID, ModeOnOpen))
	f.must(f.s.SetFolderAlerts(ctx, f.archive.ID, true, time.Unix(1_800_000_000, 0)))
	f.must(f.s.SetDefaultCalendar(ctx, mine.calendar))
	f.must(f.exec(`UPDATE calendar SET color = 4660 WHERE id = ?`, int64(mine.calendar)))
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, time.Unix(1_800_000_000, 0)))
	f.must(f.s.SetJMAPFolder(ctx, f.sent.ID, "m-sent"))
	f.must(f.s.SetJMAPState(ctx, f.sent.ID, "s9"))
	f.must(f.s.SetGraphFolder(ctx, f.trash.ID, "g-trash", "https://graph.example.org/delta"))
	f.must(f.s.ResetAccountTelling(ctx, f.account.ID, nil, nil))

	archive := f.folder(f.archive.ID)
	if !archive.IsFavorite {
		t.Error("the favourite is gone")
	}
	if mode, err := f.s.FolderSyncMode(ctx, f.archive.ID); err != nil || mode != ModeOnOpen {
		t.Errorf("sync mode %q %v, want on open", mode, err)
	}
	if n := f.count(`SELECT alerts FROM folder WHERE id = ?`, int64(f.archive.ID)); n != 1 {
		t.Error("the folder's alerts are off")
	}
	if n := f.count(`SELECT is_default FROM calendar WHERE id = ?`, int64(mine.calendar)); n != 1 {
		t.Error("the default calendar is not the default")
	}
	if n := f.count(`SELECT color FROM calendar WHERE id = ?`, int64(mine.calendar)); n != 4660 {
		t.Errorf("the calendar's colour is %d", n)
	}
	if ok, err := f.s.HasMark(ctx, f.account.ID, MarkNotices); err != nil || !ok {
		t.Errorf("the notices' mark is gone (%v): notifications stop", err)
	}
	if v, ok, err := f.s.AccountSetting(ctx, f.account.ID, "signature_kind"); err != nil || !ok || v != `"own"` {
		t.Errorf("the owner's setting is %q %v %v", v, ok, err)
	}
	for _, key := range []string{SettingJMAPOffered, SettingFolderPrefix, SettingAheadSpent} {
		if _, ok, err := f.s.AccountSetting(ctx, f.account.ID, key); err != nil || ok {
			t.Errorf("what the server told (%s) is still kept (%v)", key, err)
		}
	}
	if n := f.count(`SELECT count(*) FROM folder WHERE account = ? AND (highest_modseq IS NOT NULL OR held_since IS NOT NULL)`, string(f.account.ID)); n != 0 {
		t.Errorf("%d folders keep their sync state", n)
	}
	if n := f.count(`SELECT count(*) FROM folder WHERE account = ? AND uid_validity != 1`, string(f.account.ID)); n != 0 {
		t.Errorf("%d folders were renumbered", n)
	}
	if n := f.count(`SELECT count(*) FROM calendar WHERE account = ? AND (sync_token IS NOT NULL OR window_listed_from IS NOT NULL)`, string(f.account.ID)); n != 0 {
		t.Errorf("%d calendars keep their sync state", n)
	}
	if n := f.count(`SELECT count(*) FROM address_book WHERE account = ? AND sync_token IS NOT NULL`, string(f.account.ID)); n != 0 {
		t.Errorf("%d address books keep their sync token", n)
	}
	if id, state, ok, err := f.s.JMAPFolder(ctx, f.sent.ID); err != nil || !ok || id != "m-sent" || state != "" {
		t.Errorf("the JMAP folder is %q %q %v %v, want its Mailbox kept and no state", id, state, ok, err)
	}
	if n := f.count(`SELECT count(*) FROM graph_folder WHERE folder = ? AND graph_id = 'g-trash' AND link IS NULL`, int64(f.trash.ID)); n != 1 {
		t.Error("the Graph folder keeps its delta link, or lost its Graph id")
	}
}

// A reset tells how far it has got: none of the account's messages first, all of them last.
func TestResetTellsHowFarItHasGot(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	f.upsert(f.inbox.ID, manyFrom(23)...)
	type step struct{ done, total int }
	var told []step
	f.must(f.s.ResetAccountTelling(ctx, f.account.ID, nil, func(done, total int) { told = append(told, step{done, total}) }))
	if len(told) < 2 {
		t.Fatalf("told %v, want the start and a step at least", told)
	}
	if first := told[0]; first != (step{0, 23}) {
		t.Errorf("first told %+v, want none of 23 done", first)
	}
	if last := told[len(told)-1]; last != (step{23, 23}) {
		t.Errorf("last told %+v, want all 23 done", last)
	}
}

// A send under way outside the account's turn keeps its queued change and its draft; one not under
// way goes with the rest.
func TestResetLeavesAClaimedSend(t *testing.T) {
	f := newFixture(t)
	going, err := f.keep(Draft{Body: []byte("going"), Then: model.ActionSend})
	f.must(err)
	waiting, err := f.keep(Draft{Body: []byte("waiting"), Row: model.MessageRow{Thread: "d2", Subject: "Later", InboxClass: model.InboxFocused}, Then: model.ActionSend})
	f.must(err)
	var claimed int64
	for _, p := range f.pending() {
		if p.Action.Message == going {
			claimed = p.ID
		}
	}
	if claimed == 0 {
		t.Fatal("the send is not queued: the test proves nothing")
	}
	f.must(f.s.ResetAccountTelling(ctx, f.account.ID, func(id int64) bool { return id == claimed }, nil))
	left := f.pending()
	if len(left) != 1 || left[0].ID != claimed {
		t.Errorf("queued after the reset: %+v, want the claimed send alone", left)
	}
	if _, ok := f.message(going); !ok {
		t.Error("the draft under way is gone")
	}
	if _, ok := f.message(waiting); ok {
		t.Error("the draft not under way is still kept")
	}
}

// A reset stopped after its first group leaves the account, with every piece of its sync state
// already forgotten, so the next sync fetches all of it again.
func TestResetStoppedHalfwaySyncsWhole(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	seedForReset(f, f.account.ID)
	f.upsert(f.inbox.ID, manyFrom(23)[2:]...)
	stop, cancel := context.WithCancel(ctx)
	defer cancel()
	err := f.s.ResetAccountTelling(stop, f.account.ID, nil, func(done, _ int) {
		if done > 0 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("reset stopped with %v, want it cancelled", err)
	}
	if _, err := f.s.Account(ctx, f.account.ID); err != nil {
		t.Fatalf("the account is gone: %v", err)
	}
	if n := f.count(`SELECT count(*) FROM message WHERE account = ?`, string(f.account.ID)); n == 0 {
		t.Fatal("every message went before the stop: the test proves nothing")
	}
	if n := f.count(`SELECT count(*) FROM folder WHERE account = ? AND (highest_modseq IS NOT NULL OR held_since IS NOT NULL)`, string(f.account.ID)); n != 0 {
		t.Errorf("%d folders keep their sync state", n)
	}
	if n := f.count(`SELECT count(*) FROM calendar WHERE account = ? AND sync_token IS NOT NULL`, string(f.account.ID)); n != 0 {
		t.Errorf("%d calendars keep their sync token", n)
	}
}

// Resetting an account there is not is ErrNoSuchAccount.
func TestResetOfNoAccount(t *testing.T) {
	f := newFixture(t)
	if err := f.s.ResetAccountTelling(ctx, "nobody", nil, nil); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("got %v, want ErrNoSuchAccount", err)
	}
}

// A JMAP Inbox is numbered by the engine, and its mail fetched again after a reset takes new
// numbers above the notification mark: none of it is announced, and mail that arrives after is.
// An IMAP Inbox keeps its server's numbers, and its mark stays as it was.
func TestResetAnnouncesNothingOfAJMAPRefetch(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Eva", "eva@example.org", 1)
	otherInbox := f.folderOf(other.ID, model.FolderInbox)
	f.must(f.s.SetJMAPFolder(ctx, f.inbox.ID, "m-inbox"))
	f.upsert(f.inbox.ID, msg{uid: 1, minutes: 0}, msg{uid: 2, minutes: 1})
	f.upsert(otherInbox.ID, msg{uid: 1, minutes: 0})
	markedAt := minutes(10)
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, markedAt))
	f.must(f.s.MarkNewest(ctx, other.ID, MarkNotices, markedAt))
	f.must(f.s.ResetAccountTelling(ctx, f.account.ID, nil, nil))
	f.must(f.s.ResetAccountTelling(ctx, other.ID, nil, nil))

	// The resync numbers the old mail anew, above the mark, a day after it was set.
	now := minutes(24 * 60)
	f.upsert(f.inbox.ID, msg{uid: 3, minutes: 0}, msg{uid: 4, minutes: 1})
	got, err := f.s.ClaimNew(ctx, f.account.ID, MarkNotices, now)
	f.must(err)
	if len(got) != 0 {
		t.Errorf("announced %d messages fetched again", len(got))
	}
	f.upsert(f.inbox.ID, msg{uid: 5, minutes: 24 * 60})
	got, err = f.s.ClaimNew(ctx, f.account.ID, MarkNotices, now)
	f.must(err)
	if len(got) != 1 {
		t.Errorf("announced %d of the one new message", len(got))
	}
	if n := f.count(`SELECT count(*) FROM notice_mark WHERE account = ? AND last_uid = 1 AND uid_validity = 1`, string(other.ID)); n != 1 {
		t.Error("the IMAP Inbox's mark moved")
	}
}
