// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

var ctx = context.Background()

// fixture is a store with one account and its Inbox, Sent, Trash and Archive.
type fixture struct {
	t                           *testing.T
	s                           *Store
	path                        string
	account                     model.Account
	inbox, sent, trash, archive model.Folder
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureConns(t, 1)
}

// newFixtureConns is newFixture with conns connections at most (open).
func newFixtureConns(t *testing.T, conns int) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outwright.db")
	f := &fixture{t: t, s: openConns(t, path, conns), path: path}
	f.account = f.addAccount("Anna", "anna@example.org", 0)
	for _, folder := range f.folders(f.account.ID) {
		switch folder.Kind {
		case model.FolderInbox:
			f.inbox = folder
		case model.FolderSent:
			f.sent = folder
		case model.FolderTrash:
			f.trash = folder
		case model.FolderArchive:
			f.archive = folder
		}
	}
	return f
}

func makeAccount(name, email string, order int) model.Account {
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), email, e, e)
	a.DisplayName, a.ColorIndex, a.SortOrder = name, order, order
	return a
}

func standardFolders(account model.AccountID) []model.Folder {
	var out []model.Folder
	for _, k := range []struct {
		path string
		kind model.FolderKind
	}{{"INBOX", model.FolderInbox}, {"Sent", model.FolderSent}, {"Trash", model.FolderTrash}, {"Archive", model.FolderArchive}} {
		out = append(out, model.Folder{Account: account, Path: k.path, Name: k.path, Kind: k.kind, UIDValidity: 1})
	}
	return out
}

func (f *fixture) addAccount(name, email string, order int) model.Account {
	f.t.Helper()
	a := makeAccount(name, email, order)
	f.must(f.s.SaveAccount(ctx, a))
	f.must(f.s.ReplaceFolders(ctx, a.ID, standardFolders(a.ID)))
	return a
}

func (f *fixture) folders(account model.AccountID) []model.Folder {
	f.t.Helper()
	all, err := f.s.Folders(ctx, account)
	f.must(err)
	return all
}

func (f *fixture) folderOf(account model.AccountID, kind model.FolderKind) model.Folder {
	f.t.Helper()
	for _, folder := range f.folders(account) {
		if folder.Kind == kind {
			return folder
		}
	}
	f.t.Fatalf("no %s folder", kind)
	return model.Folder{}
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// msg is a message row as a sync would store it.
type msg struct {
	uid     uint32
	thread  string
	subject string
	from    string
	to      []string
	minutes float64
	read    bool
	flagged bool
	class   model.InboxClass
	header  string
	emailID string
}

func (m msg) row() model.MessageRow {
	thread := m.thread
	if thread == "" {
		thread = fmt.Sprintf("t%d", m.uid)
	}
	subject := m.subject
	if subject == "" {
		subject = "Hej"
	}
	from := m.from
	if from == "" {
		from = "bo@example.org"
	}
	to := m.to
	if to == nil {
		to = []string{"anna@example.org"}
	}
	class := m.class
	if class == "" {
		class = model.InboxFocused
	}
	r := model.MessageRow{
		UID: m.uid, Thread: model.ThreadID(thread), From: model.Address{Name: "Bo", Email: from},
		Subject: subject, Preview: fmt.Sprintf("preview %d", m.uid), Date: minutes(m.minutes),
		IsRead: m.read, IsFlagged: m.flagged, InboxClass: class, MessageIDHeader: m.header, EmailID: m.emailID,
	}
	for _, e := range to {
		r.To = append(r.To, model.Address{Email: e})
	}
	return r
}

func minutes(m float64) time.Time {
	return time.Unix(1_700_000_000, 0).Add(time.Duration(m * float64(time.Minute))).UTC()
}

func (f *fixture) upsert(folder model.FolderID, ms ...msg) []model.MessageID {
	f.t.Helper()
	rows := make([]model.MessageRow, len(ms))
	for i, m := range ms {
		rows[i] = m.row()
	}
	ids, err := f.s.UpsertMessages(ctx, folder, rows)
	f.must(err)
	return ids
}

func (f *fixture) message(id model.MessageID) (model.MessageRow, bool) {
	f.t.Helper()
	m, err := f.s.Message(ctx, id)
	if errors.Is(err, ErrNoSuchMessage) {
		return model.MessageRow{}, false
	}
	f.must(err)
	return m, true
}

func (f *fixture) list(q ListQuery) []model.MessageRow {
	f.t.Helper()
	rows, err := f.s.List(ctx, q, Cursor{}, 50)
	f.must(err)
	return rowsOf(rows)
}

// rowsOf is a list's messages.
func rowsOf(list []ListRow) []model.MessageRow {
	out := make([]model.MessageRow, 0, len(list))
	for _, r := range list {
		out = append(out, r.Row)
	}
	return out
}

func (f *fixture) search(text string) []model.MessageRow {
	f.t.Helper()
	rows, err := f.s.Search(ctx, "", text, SearchFilter{}, 10)
	f.must(err)
	return rows
}

func (f *fixture) pending() []PendingAction {
	f.t.Helper()
	p, err := f.s.Pending(ctx, f.account.ID, 100)
	f.must(err)
	return p
}

func (f *fixture) enqueue(a model.Action) int64 {
	f.t.Helper()
	id, err := f.s.Enqueue(ctx, a)
	f.must(err)
	return id
}

func (f *fixture) folderIndex(folder model.FolderID) map[uint32]model.MessageID {
	f.t.Helper()
	idx, err := f.s.FolderIndexRange(ctx, folder, 1, math.MaxUint32, math.MaxInt)
	f.must(err)
	return idx
}

func ids(rows []model.MessageRow) []model.MessageID {
	var out []model.MessageID
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

func subjects(rows []model.MessageRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Subject)
	}
	return out
}

func uids(rows []model.MessageRow) []uint32 {
	var out []uint32
	for _, r := range rows {
		out = append(out, r.UID)
	}
	slices.Sort(out)
	return out
}

var allInboxes = ListQuery{}

func TestAllAccountsMergesInboxesNewestFirst(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Work", "anna@work.example", 1)
	otherInbox := f.folderOf(other.ID, model.FolderInbox)
	f.upsert(f.inbox.ID, msg{uid: 1, minutes: 1}, msg{uid: 2, minutes: 2})
	f.upsert(otherInbox.ID, msg{uid: 1, minutes: 3})
	f.upsert(f.sent.ID, msg{uid: 1, minutes: 9})
	rows := f.list(allInboxes)
	var got []time.Time
	accounts := map[model.AccountID]bool{}
	for _, r := range rows {
		got = append(got, r.Date)
		accounts[r.Account] = true
	}
	if !slices.Equal(got, []time.Time{minutes(3), minutes(2), minutes(1)}) {
		t.Fatalf("got %v", got)
	}
	if len(accounts) != 2 {
		t.Fatalf("accounts %v", accounts)
	}
}

func TestAThreadCollapsesToItsNewestWithItsCount(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID,
		msg{uid: 1, thread: "T", subject: "old", minutes: 1}, msg{uid: 2, thread: "T", subject: "new", minutes: 5},
		msg{uid: 3, thread: "T", subject: "mid", minutes: 3}, msg{uid: 4, thread: "U", minutes: 2})
	rows := f.list(allInboxes)
	if len(rows) != 2 || rows[0].Subject != "new" || rows[0].ThreadCount != 3 {
		t.Fatalf("got %+v", rows)
	}
	thread, err := f.s.Thread(ctx, f.account.ID, "T", 0)
	f.must(err)
	if !slices.Equal(subjects(thread), []string{"old", "mid", "new"}) {
		t.Fatalf("got %v", subjects(thread))
	}
}

func TestAListPagesBeforeACursor(t *testing.T) {
	f := newFixture(t)
	for i := range 5 {
		f.upsert(f.inbox.ID, msg{uid: uint32(i + 1), minutes: float64(i)})
	}
	listed, err := f.s.List(ctx, ListQuery{Folder: f.inbox.ID}, Cursor{}, 2)
	f.must(err)
	first := rowsOf(listed)
	last := first[len(first)-1]
	listed, err = f.s.List(ctx, ListQuery{Folder: f.inbox.ID}, Cursor{Date: last.Date, ID: last.ID}, 10)
	f.must(err)
	rest := rowsOf(listed)
	if !slices.Equal(uids(first), []uint32{4, 5}) || !slices.Equal(uids(rest), []uint32{1, 2, 3}) {
		t.Fatalf("first %v rest %v", uids(first), uids(rest))
	}
}

func TestFilterUnreadAndFlagged(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, read: true, flagged: true}, msg{uid: 2}, msg{uid: 3, read: true, class: model.InboxOther})
	got := func(filter ListFilter, class model.InboxClass) []uint32 {
		return uids(f.list(ListQuery{Folder: f.inbox.ID, Class: class, Filter: filter}))
	}
	if !slices.Equal(got(FilterUnread, ""), []uint32{2}) || !slices.Equal(got(FilterFlagged, ""), []uint32{1}) ||
		!slices.Equal(got(FilterAll, model.InboxOther), []uint32{3}) || !slices.Equal(got(FilterAll, model.InboxFocused), []uint32{1, 2}) {
		t.Fatal("a filter let the wrong mail through")
	}
	if f.folderOf(f.account.ID, model.FolderInbox).Unread != 1 {
		t.Fatal("the unread count is wrong")
	}
}

func TestSetBodyReindexes(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	if m, _ := f.message(id); m.HasBody {
		t.Fatal("a body before one was set")
	}
	raw := []byte("From: bo@example.org\r\n\r\nHär kommer din räkning för oktober.\r\n")
	f.must(f.s.SetBody(ctx, id, raw, BodyFacts{IndexText: "Här kommer din räkning för oktober."}))
	hits := f.search("räkning")
	if !slices.Equal(ids(hits), []model.MessageID{id}) || !hits[0].HasBody {
		t.Fatalf("got %+v", hits)
	}
	body, err := f.s.Body(ctx, id)
	if err != nil || string(body) != string(raw) {
		t.Fatalf("body %q %v", body, err)
	}
	if len(f.search("saknas")) != 0 || len(f.search(`"; DROP`)) != 0 {
		t.Fatal("a search found what is not there")
	}
	// An upsert of the same message keeps the body and its index.
	f.upsert(f.inbox.ID, msg{uid: 1})
	if len(f.search("räkning")) != 1 {
		t.Fatal("an upsert lost the body's index")
	}
	// A permanent delete removes the index entry.
	f.enqueue(model.Move(id, model.FolderTrash))
	f.enqueue(model.Delete(id))
	if len(f.search("räkning")) != 0 {
		t.Fatal("a deleted message is still found")
	}
}

func TestABodyTellsWhatTheHeadersCouldNot(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.must(f.s.SetBody(ctx, id, []byte("x"), BodyFacts{Read: true, HasAttachment: true, IsInvitation: true}))
	m, _ := f.message(id)
	if !m.HasAttachment || !m.IsInvitation {
		t.Fatalf("got %+v", m)
	}
	// The headers alone never lower an invitation.
	f.upsert(f.inbox.ID, msg{uid: 1})
	if m, _ := f.message(id); !m.IsInvitation {
		t.Fatal("an upsert lowered the invitation")
	}
}

// A body read whole gives the row the preview made from it, empty too, in place of the one the
// sync made; facts that ask for no new preview leave the row's.
func TestABodyGivesItsRowItsPreview(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2}, msg{uid: 3})
	f.must(f.s.SetBody(ctx, got[0], []byte("x"), BodyFacts{Read: true, RefreshPreview: true, Preview: "Your key expires"}))
	f.must(f.s.SetBody(ctx, got[1], []byte("y"), BodyFacts{Read: true, RefreshPreview: true}))
	f.must(f.s.SetBody(ctx, got[2], []byte("z"), BodyFacts{Read: true, Preview: "not this"}))
	for i, want := range []string{"Your key expires", "", "preview 3"} {
		if m, _ := f.message(got[i]); m.Preview != want {
			t.Errorf("%d: preview %q, want %q", i, m.Preview, want)
		}
	}
}

// TestAProtectedMessageKeepsWhatItWasOpenedTo: once opened, a protected message shows its inner
// subject and preview, and a sync's outer headers never overwrite them.
func TestAProtectedMessageKeepsWhatItWasOpenedTo(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1, subject: "..."}, msg{uid: 2, subject: "..."})
	opened, closed := got[0], got[1]
	f.must(f.s.SetBody(ctx, opened, []byte("x"), BodyFacts{Protected: true, Decrypted: true, Subject: "Lön", Preview: "Hemligt", IndexText: "hemligt"}))
	f.must(f.s.SetBody(ctx, closed, []byte("y"), BodyFacts{Protected: true}))
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "..."}, msg{uid: 2, subject: "..."})
	m, _ := f.message(opened)
	if m.Subject != "Lön" || m.Preview != "Hemligt" || !m.IsProtected || !m.IsDecrypted {
		t.Fatalf("opened: %+v", m)
	}
	c, _ := f.message(closed)
	if c.Preview != "" || !c.IsProtected || c.IsDecrypted {
		t.Fatalf("closed: %+v", c)
	}
}

func TestRemoveMessagesDropsRowsAndIndex(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	f.must(f.s.SetBody(ctx, got[0], []byte("x"), BodyFacts{IndexText: "räkning"}))
	f.must(f.s.RemoveMessages(ctx, f.inbox.ID, []uint32{1, 99}))
	if !maps.Equal(f.folderIndex(f.inbox.ID), map[uint32]model.MessageID{2: got[1]}) {
		t.Fatalf("got %v", f.folderIndex(f.inbox.ID))
	}
	if len(f.search("räkning")) != 0 || !slices.Equal(ids(f.search("preview")), []model.MessageID{got[1]}) {
		t.Fatal("the index kept a removed message")
	}
}

func TestRemovingManyUIDsAtOnce(t *testing.T) {
	f := newFixture(t)
	var ms []msg
	var all []uint32
	for i := range 1200 {
		ms = append(ms, msg{uid: uint32(i + 1)})
		all = append(all, uint32(i+1))
	}
	f.upsert(f.inbox.ID, ms...)
	f.must(f.s.RemoveMessages(ctx, f.inbox.ID, all))
	if len(f.folderIndex(f.inbox.ID)) != 0 {
		t.Fatal("messages left")
	}
}

func TestRemoveMessageDropsOneUnnumberedRow(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 0, header: "a@example.org"}, msg{uid: 0, header: "b@example.org"})
	f.must(f.s.SetBody(ctx, got[0], []byte("x"), BodyFacts{IndexText: "räkning"}))
	f.must(f.s.RemoveMessage(ctx, got[0]))
	if _, ok := f.message(got[0]); ok {
		t.Fatal("the message is still there")
	}
	if _, ok := f.message(got[1]); !ok {
		t.Fatal("the other message went too")
	}
	if len(f.search("räkning")) != 0 {
		t.Fatal("the index kept it")
	}
}

func TestSetUIDRenumbersOneRow(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 5}, msg{uid: 6})
	f.must(f.s.SetUID(ctx, got[0], 9))
	if !maps.Equal(f.folderIndex(f.inbox.ID), map[uint32]model.MessageID{9: got[0], 6: got[1]}) {
		t.Fatalf("got %v", f.folderIndex(f.inbox.ID))
	}
}

func TestUpdateFlagsDoesNotEnqueue(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.must(f.s.UpdateFlags(ctx, id, true, true))
	if m, _ := f.message(id); !m.IsRead || !m.IsFlagged {
		t.Fatalf("got %+v", m)
	}
	if len(f.pending()) != 0 {
		t.Fatal("a server's flags were queued")
	}
}

func TestCorrespondentsAreWhoTheOwnerWroteTo(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.sent.ID, msg{uid: 1, from: "anna@example.org", to: []string{"Cy@Example.org"}})
	got, err := f.s.Correspondents(ctx, f.account.ID)
	f.must(err)
	if !maps.Equal(got, map[string]bool{"cy@example.org": true}) {
		t.Fatalf("got %v", got)
	}
}

func TestAnOverrideResortsHeldMail(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 5, from: "Åsa@Example.org"})[0]
	f.must(f.s.SetOverride(ctx, "ÅSA@example.org", model.InboxOther))
	got, err := f.s.Overrides(ctx)
	f.must(err)
	if !maps.Equal(got, map[string]model.InboxClass{"åsa@example.org": model.InboxOther}) {
		t.Fatalf("got %v", got)
	}
	if m, _ := f.message(id); m.InboxClass != model.InboxOther {
		t.Fatal("held mail was not resorted")
	}
}

// The rest of a sender's sort, written after a later sort of them changed the override, leaves
// their mail where the later one put it.
func TestASortsRestYieldsToALaterSort(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.sent.ID, msg{uid: 1, from: "bo@example.org"})[0]
	if _, _, err := f.s.SortSender(ctx, "bo@example.org", model.InboxOther); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.s.SortSender(ctx, "bo@example.org", model.InboxFocused); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.SortRest(ctx, "bo@example.org", model.InboxOther, nil))
	if m, _ := f.message(id); m.InboxClass != model.InboxFocused {
		t.Fatalf("the earlier sort's rest sorted it into %s", m.InboxClass)
	}
}

// TestASendersAddressKeepsItsCase: sorting by sender still ignores it.
func TestASendersAddressKeepsItsCase(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, from: "Anna.Lind@Example.org"})[0]
	if m, _ := f.message(id); m.From.Email != "Anna.Lind@Example.org" {
		t.Fatalf("got %q", m.From.Email)
	}
	f.must(f.s.SetOverride(ctx, "anna.lind@example.org", model.InboxOther))
	if m, _ := f.message(id); m.InboxClass != model.InboxOther {
		t.Fatal("the override missed")
	}
}

func TestUpsertReturnsIDsInInputOrder(t *testing.T) {
	f := newFixture(t)
	first := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	again := f.upsert(f.inbox.ID, msg{uid: 2}, msg{uid: 1})
	slices.Reverse(again)
	if !slices.Equal(first, again) {
		t.Fatalf("first %v again %v", first, again)
	}
}

func TestUpsertMatchesAPlaceholderByMessageID(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, header: "<m@example.org>"})[0]
	f.enqueue(model.Move(id, model.FolderArchive))
	back := f.upsert(f.archive.ID, msg{uid: 5, header: "<m@example.org>"})
	if !slices.Equal(back, []model.MessageID{id}) {
		t.Fatalf("got %v", back)
	}
	if m, _ := f.message(id); m.UID != 5 {
		t.Fatalf("uid %d", m.UID)
	}
	if !maps.Equal(f.folderIndex(f.archive.ID), map[uint32]model.MessageID{5: id}) {
		t.Fatal("the index is wrong")
	}
}

// TestUpsertKeepsRowsInTheFolderGiven: a row naming another account's message or folder is
// stored in the folder given, under its account.
func TestUpsertKeepsRowsInTheFolderGiven(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Work", "anna@work.example", 1)
	theirs := f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1})[0]
	r := msg{uid: 2}.row()
	r.ID, r.Account, r.Folder = theirs, other.ID, f.folderOf(other.ID, model.FolderInbox).ID
	got, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{r})
	f.must(err)
	m, _ := f.message(got[0])
	if got[0] == theirs || m.Account != f.account.ID || m.Folder != f.inbox.ID {
		t.Fatalf("got %+v", m)
	}
	if _, err := f.s.UpsertMessages(ctx, 999, []model.MessageRow{r}); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("a missing folder: %v", err)
	}
}

func TestThreadLookupByMessageIDAcrossBatches(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, thread: "T1", header: "<a@example.org>"})
	f.upsert(f.inbox.ID, msg{uid: 2, thread: "T2", header: "<b@example.org>"})
	for header, want := range map[string]model.ThreadID{"<a@example.org>": "T1", "<b@example.org>": "T2", "<zz@example.org>": ""} {
		got, ok, err := f.s.ThreadOf(ctx, f.account.ID, header)
		f.must(err)
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q %v", header, got, ok)
		}
	}
}

// A stored message is found by its account and Message-ID; another account's is not.
func TestAMessageIsFoundByItsMessageID(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, thread: "T1", header: "a@example.org"})
	other := f.addAccount("Work", "anna@work.example", 1)
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 2, thread: "T2", header: "b@example.org"})
	m, ok, err := f.s.MessageWithHeader(ctx, f.account.ID, "a@example.org")
	f.must(err)
	if !ok || m.MessageIDHeader != "a@example.org" || m.Account != f.account.ID {
		t.Errorf("got %+v %v", m, ok)
	}
	if _, ok, err := f.s.MessageWithHeader(ctx, f.account.ID, "b@example.org"); err != nil || ok {
		t.Errorf("another account's: %v %v", ok, err)
	}
}

// TestAnEarlierReplyJoinsTheThreadOfWhatItAnswers: a reply stored before the message it answers
// started a thread alone; the answered message gathers it.
func TestAnEarlierReplyJoinsTheThreadOfWhatItAnswers(t *testing.T) {
	f := newFixture(t)
	reply := msg{uid: 2, thread: "subject:hej", header: "<r@example.org>"}.row()
	reply.References = []string{"<root@example.org>"}
	got, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{reply})
	f.must(err)
	f.upsert(f.inbox.ID, msg{uid: 1, thread: "<root@example.org>", header: "<root@example.org>"})
	if m, _ := f.message(got[0]); m.Thread != "<root@example.org>" {
		t.Fatalf("got %q", m.Thread)
	}
}

// TestAReplyThreadedBeforeItsBatchWasStoredJoinsWhatItAnswers: a reply's thread is chosen before
// its batch is written, so it can name a thread that an earlier row of the same batch gathers into
// another; stored, it joins the thread of the message it answers.
func TestAReplyThreadedBeforeItsBatchWasStoredJoinsWhatItAnswers(t *testing.T) {
	f := newFixture(t)
	middle := msg{uid: 1, thread: "subject:hej", header: "<p2@example.org>"}.row()
	middle.References = []string{"<p1@example.org>"}
	_, err := f.s.UpsertMessages(ctx, f.sent.ID, []model.MessageRow{middle})
	f.must(err)
	late := msg{uid: 2, thread: "subject:hej", header: "<p3@example.org>"}.row()
	late.References = []string{"<p2@example.org>"}
	root := msg{uid: 1, thread: "<p1@example.org>", header: "<p1@example.org>"}.row()
	got, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{root, late})
	f.must(err)
	if m, _ := f.message(got[1]); m.Thread != "<p1@example.org>" {
		t.Fatalf("the late reply is in %q", m.Thread)
	}
}

func TestDropFolderMessagesDropsRows(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1})
	f.upsert(f.sent.ID, msg{uid: 1})
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 77))
	if len(f.list(allInboxes)) != 0 {
		t.Fatal("the folder's mail is still there")
	}
	hits := f.search("preview")
	if len(hits) != 1 || hits[0].Folder != f.sent.ID {
		t.Fatalf("got %+v", hits)
	}
	if f.folderOf(f.account.ID, model.FolderInbox).UIDValidity != 77 {
		t.Fatal("the folder kept its old UIDVALIDITY")
	}
}

// A drop for a renumbering seen against the folder's old UIDVALIDITY drops nothing once the folder
// has another: a sync that renumbered it and brought its mail in meanwhile keeps what it brought.
func TestARenumberingIsDroppedOnlyFromTheNumberingItWasSeenAgainst(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 5, 0))
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 77))
	fresh := f.upsert(f.inbox.ID, msg{uid: 1})
	dropped, err := f.s.DropFolderMessagesFrom(ctx, f.inbox.ID, 5, 77)
	f.must(err)
	if dropped {
		t.Error("a folder numbered anew was dropped again")
	}
	if _, ok := f.message(fresh[0]); !ok {
		t.Fatal("the mail a sync brought in after the renumbering went")
	}
	dropped, err = f.s.DropFolderMessagesFrom(ctx, f.inbox.ID, 77, 78)
	f.must(err)
	if _, ok := f.message(fresh[0]); !dropped || ok {
		t.Fatalf("a renumbering seen against the folder's own numbering dropped %v, its mail still held %v", dropped, ok)
	}
}

func TestDropFolderMessagesKeepsUnnumberedRows(t *testing.T) {
	f := newFixture(t)
	got := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 0, header: "draft@example.org"})
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 77))
	if _, ok := f.message(got[0]); ok {
		t.Fatal("a numbered row stayed")
	}
	if _, ok := f.message(got[1]); !ok {
		t.Fatal("an unnumbered row went")
	}
}

func TestDropFolderMessagesForgetsTheUIDsActionsWereQueuedWith(t *testing.T) {
	f := newFixture(t)
	a := f.upsert(f.inbox.ID, msg{uid: 7})[0]
	b := f.upsert(f.sent.ID, msg{uid: 8})[0]
	f.enqueue(model.SetFlagged(a, true))
	f.enqueue(model.SetFlagged(b, true))
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 77))
	for _, p := range f.pending() {
		if p.SourceFolder == f.inbox.ID && p.SourceUID != 0 || p.SourceFolder == f.sent.ID && p.SourceUID != 8 {
			t.Fatalf("got %+v", p)
		}
	}
}

func TestAFolderRemembersHowFarBackItIsHeld(t *testing.T) {
	f := newFixture(t)
	held := func(folder model.FolderID) time.Time {
		at, err := f.s.HeldSince(ctx, folder)
		f.must(err)
		return at
	}
	if !held(f.inbox.ID).IsZero() {
		t.Fatal("held since before it was set")
	}
	day := time.Unix(1_700_000_000, 0).UTC()
	f.must(f.s.SetHeldSince(ctx, f.inbox.ID, day))
	if !held(f.inbox.ID).Equal(day) || !held(f.sent.ID).IsZero() {
		t.Fatal("held since is wrong")
	}
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, f.folders(f.account.ID)))
	if !held(f.inbox.ID).Equal(day) {
		t.Fatal("a folder list from the server lost it")
	}
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 77))
	if !held(f.inbox.ID).IsZero() {
		t.Fatal("a renumbered folder did not start over")
	}
}

func TestUnreadCountCountsUnreadInboxMailOfEveryAccount(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Bo", "bo@example.org", 1)
	f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2, read: true})
	f.upsert(f.sent.ID, msg{uid: 3})
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, class: model.InboxOther})
	all, err := f.s.UnreadCount(ctx, false)
	f.must(err)
	focused, err := f.s.UnreadCount(ctx, true)
	f.must(err)
	if all != 2 || focused != 1 {
		t.Fatalf("all %d focused %d", all, focused)
	}
	unread, err := f.s.UnreadMessages(ctx, f.inbox.ID, 10)
	f.must(err)
	if len(unread) != 1 {
		t.Fatalf("got %v", unread)
	}
}

// A page of the unread mail is its newest, as the unread list shows it.
func TestUnreadMessagesGivesTheNewestPage(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 3}, msg{uid: 2, minutes: 2}, msg{uid: 3, minutes: 1}, msg{uid: 4, read: true})
	page, err := f.s.UnreadMessages(ctx, f.inbox.ID, 2)
	f.must(err)
	if !slices.Equal(page, []model.MessageID{ids[0], ids[1]}) {
		t.Fatalf("got %v of %v", page, ids)
	}
	if none, err := f.s.UnreadMessages(ctx, f.inbox.ID, 0); err != nil || len(none) != 0 {
		t.Fatalf("a page of none gave %v, %v", none, err)
	}
}

func TestNothingUnreadIsZero(t *testing.T) {
	f := newFixture(t)
	if n, err := f.s.UnreadCount(ctx, false); n != 0 || err != nil {
		t.Fatalf("got %d %v", n, err)
	}
}

// A row with values the store never writes is read without a panic, as its defaults.
func TestAStoredRowWithNonsenseIsReadAsDefaults(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	_, err := f.s.db.Exec(`UPDATE message SET inbox_class = 'weird', not_sent = 'nope', to_json = 'not json', uid = -5 WHERE id = ?`, id)
	f.must(err)
	_, err = f.s.db.Exec(`UPDATE folder SET kind = 'attic', uid_validity = -1 WHERE id = ?`, f.inbox.ID)
	f.must(err)
	m, ok := f.message(id)
	if !ok || m.InboxClass != model.InboxFocused || m.NotSent != "" || len(m.To) != 0 || m.UID != 0 {
		t.Fatalf("got %+v", m)
	}
	if folder := f.folderOf(f.account.ID, model.FolderOther); folder.ID != f.inbox.ID || folder.UIDValidity != 0 {
		t.Fatalf("got %+v", folder)
	}
}

func TestAnAccountIsSavedReadAndRemoved(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Bo", "bo@example.org", 1)
	f.upsert(f.inbox.ID, msg{uid: 1})
	id := f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, subject: "bos"})[0]
	f.enqueue(model.SetRead(id, true))
	got, err := f.s.Account(ctx, other.ID)
	f.must(err)
	if !reflect.DeepEqual(got, other) {
		t.Fatalf("got %+v", got)
	}
	f.must(f.s.RemoveAccount(ctx, other.ID))
	if _, err := f.s.Account(ctx, other.ID); !errors.Is(err, ErrNoSuchAccount) {
		t.Fatalf("got %v", err)
	}
	all, err := f.s.Accounts(ctx)
	f.must(err)
	if len(all) != 1 || all[0].ID != f.account.ID {
		t.Fatalf("got %+v", all)
	}
	if len(f.folders(other.ID)) != 0 || len(f.search("preview")) != 1 {
		t.Fatal("the account's folders or mail stayed")
	}
	var queued int
	f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM pending_action`).Scan(&queued))
	if queued != 0 {
		t.Fatal("the account's queue stayed")
	}
}

func TestAccountsAreInTheirOrder(t *testing.T) {
	f := newFixture(t)
	b := makeAccount("B", "b@example.org", 2)
	a := makeAccount("A", "a@example.org", 1)
	f.must(f.s.SaveAccount(ctx, b))
	f.must(f.s.SaveAccount(ctx, a))
	all, err := f.s.Accounts(ctx)
	f.must(err)
	var emails []string
	for _, x := range all {
		emails = append(emails, x.Email)
	}
	if !slices.Equal(emails, []string{"anna@example.org", "a@example.org", "b@example.org"}) {
		t.Fatalf("got %v", emails)
	}
}

func TestABrokenAccountIsNotSaved(t *testing.T) {
	f := newFixture(t)
	a := makeAccount("A", "a@example.org", 1)
	a.ColorIndex = 99
	if err := f.s.SaveAccount(ctx, a); !errors.Is(err, model.ErrInvalidAccount) {
		t.Fatalf("got %v", err)
	}
}

func TestAnUnknownProviderSurvivesASave(t *testing.T) {
	f := newFixture(t)
	a := makeAccount("Anna", "x@example.org", 1)
	a.Provider = "yahoo-future"
	f.must(f.s.SaveAccount(ctx, a))
	read, err := f.s.Account(ctx, a.ID)
	f.must(err)
	read.DisplayName = "Anna L"
	f.must(f.s.SaveAccount(ctx, read))
	again, _ := f.s.Account(ctx, a.ID)
	if again.Provider != "yahoo-future" || again.DisplayName != "Anna L" {
		t.Fatalf("got %+v", again)
	}
}

func TestAccountProviderAndProtocolsRoundTrip(t *testing.T) {
	f := newFixture(t)
	a := makeAccount("Anna", "x@example.org", 1)
	a.Auth, a.CalendarVia, a.ContactsVia = model.AuthOAuth, model.CalendarViaGraph, model.ContactsViaGraph
	f.must(f.s.SaveAccount(ctx, a))
	read, err := f.s.Account(ctx, a.ID)
	f.must(err)
	if read.Auth != model.AuthOAuth || read.CalendarVia != model.CalendarViaGraph || read.ContactsVia != model.ContactsViaGraph {
		t.Fatalf("got %+v", read)
	}
}

func TestAnUnknownAuthReadsAsPassword(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.db.Exec(`UPDATE account SET data = json_set(data, '$.auth', 'kerberos')`)
	f.must(err)
	read, err := f.s.Account(ctx, f.account.ID)
	f.must(err)
	if read.Auth != model.AuthPassword {
		t.Fatalf("got %q", read.Auth)
	}
}

// An account kept by 0.2.3, with the provider id it had then, reads as a standard account and is
// saved again as one.
func TestAnAccountKeptAsTheOwnServerReadsAsStandard(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.db.Exec(`UPDATE account SET data = json_set(data, '$.provider', 'own-server')`)
	f.must(err)
	read, err := f.s.Account(ctx, f.account.ID)
	f.must(err)
	if read.Provider != model.Standard {
		t.Fatalf("read as %q", read.Provider)
	}
	f.must(f.s.SaveAccount(ctx, read))
	var kept string
	f.must(f.s.db.QueryRow(`SELECT json_extract(data, '$.provider') FROM account WHERE id = ?`, string(read.ID)).Scan(&kept))
	if kept != string(model.Standard) {
		t.Fatalf("saved as %q", kept)
	}
}

// TestAnUnreadableAccountIsSkipped: a damaged row is left out, never a panic or a failed list.
func TestAnUnreadableAccountIsSkipped(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.db.Exec(`INSERT INTO account (id, email, sort_order, data) VALUES ('x', 'x@example.org', 9, 'not json')`)
	f.must(err)
	all, err := f.s.Accounts(ctx)
	f.must(err)
	if len(all) != 1 {
		t.Fatalf("got %+v", all)
	}
	if _, err := f.s.Account(ctx, "x"); err == nil {
		t.Fatal("a damaged account was read")
	}
}

// UnreadCountIn is the folder's unread messages, and no other folder's.
func TestUnreadCountInCountsTheFolder(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2, read: true}, msg{uid: 3})
	f.upsert(f.trash.ID, msg{uid: 1})
	n, err := f.s.UnreadCountIn(ctx, f.inbox.ID)
	f.must(err)
	if n != 2 {
		t.Errorf("%d unread", n)
	}
}
