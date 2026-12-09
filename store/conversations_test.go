// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// recountConversations is every conversation row as the messages make it, counted afresh: one
// row per folder, thread and view (all, and each message's own class), one line each, sorted.
const recountConversations = `WITH v AS (
		SELECT id, account, folder, thread, 'all' AS view, date, is_read, is_flagged, has_attachment FROM message
		UNION ALL
		SELECT id, account, folder, thread, inbox_class, date, is_read, is_flagged, has_attachment FROM message
	), r AS (
		SELECT *,
			FIRST_VALUE(id) OVER w AS n, FIRST_VALUE(date) OVER w AS nd,
			FIRST_VALUE(CASE WHEN is_read = 0 THEN id END) OVER wu AS nu,
			FIRST_VALUE(CASE WHEN is_read = 0 THEN date END) OVER wu AS nud,
			FIRST_VALUE(CASE WHEN is_flagged != 0 THEN id END) OVER wf AS nf,
			FIRST_VALUE(CASE WHEN is_flagged != 0 THEN date END) OVER wf AS nfd,
			FIRST_VALUE(CASE WHEN has_attachment != 0 THEN id END) OVER wa AS na,
			FIRST_VALUE(CASE WHEN has_attachment != 0 THEN date END) OVER wa AS nad
		FROM v
		WINDOW w AS (PARTITION BY folder, thread, view ORDER BY date DESC, id DESC),
			wu AS (PARTITION BY folder, thread, view ORDER BY is_read = 0 DESC, date DESC, id DESC),
			wf AS (PARTITION BY folder, thread, view ORDER BY is_flagged != 0 DESC, date DESC, id DESC),
			wa AS (PARTITION BY folder, thread, view ORDER BY has_attachment != 0 DESC, date DESC, id DESC)
	)
	SELECT folder || '|' || thread || '|' || view || '|' || account || '|' || MAX(n) || '|' || MAX(nd) || '|' || MIN(id)
		|| '|' || COUNT(*) || '|' || SUM(is_read = 0) || '|' || SUM(is_flagged != 0) || '|' || SUM(has_attachment != 0)
		|| '|' || COALESCE(MAX(nu), '-') || '|' || COALESCE(MAX(nud), '-') || '|' || COALESCE(MAX(nf), '-')
		|| '|' || COALESCE(MAX(nfd), '-') || '|' || COALESCE(MAX(na), '-') || '|' || COALESCE(MAX(nad), '-')
	FROM r GROUP BY folder, thread, view ORDER BY 1`

// keptConversations is the conversation rows the store keeps, as recountConversations makes them.
const keptConversations = `SELECT folder || '|' || thread || '|' || view || '|' || account || '|' || newest || '|' || newest_date
		|| '|' || first || '|' || count || '|' || unread || '|' || flagged || '|' || attached
		|| '|' || COALESCE(newest_unread, '-') || '|' || COALESCE(newest_unread_date, '-')
		|| '|' || COALESCE(newest_flagged, '-') || '|' || COALESCE(newest_flagged_date, '-')
		|| '|' || COALESCE(newest_attached, '-') || '|' || COALESCE(newest_attached_date, '-')
	FROM conversation ORDER BY 1`

// recountFolders is each folder's unread mail counted afresh: all of it, the Focused and the Other.
const recountFolders = `SELECT f.id || '|' || COUNT(m.id) || '|' || COALESCE(SUM(m.inbox_class = 'focused'), 0)
		|| '|' || COALESCE(SUM(m.inbox_class = 'other'), 0)
	FROM folder f LEFT JOIN message m ON m.folder = f.id AND m.is_read = 0 GROUP BY f.id ORDER BY 1`

// keptFolders is each folder's kept counters, as recountFolders makes them.
const keptFolders = `SELECT id || '|' || unread_count || '|' || unread_focused || '|' || unread_other FROM folder ORDER BY 1`

func lines(t *testing.T, s *Store, query string) []string {
	t.Helper()
	rows, err := s.db.Query(query)
	mustOK(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		mustOK(t, rows.Scan(&line))
		out = append(out, line)
	}
	mustOK(t, rows.Err())
	return out
}

// sameAsRecount fails the test when a kept conversation row or folder counter differs from what a
// recount of the messages gives.
func sameAsRecount(t *testing.T, s *Store, after string) {
	t.Helper()
	if want, got := lines(t, s, recountConversations), lines(t, s, keptConversations); !slices.Equal(want, got) {
		t.Fatalf("after %s the conversations differ from a recount:\n%s", after, difference(want, got))
	}
	if want, got := lines(t, s, recountFolders), lines(t, s, keptFolders); !slices.Equal(want, got) {
		t.Fatalf("after %s the folders' counts differ from a recount:\n%s", after, difference(want, got))
	}
}

func difference(want, got []string) string {
	var b strings.Builder
	for _, w := range want {
		if !slices.Contains(got, w) {
			fmt.Fprintf(&b, "  missing %s\n", w)
		}
	}
	for _, g := range got {
		if !slices.Contains(want, g) {
			fmt.Fprintf(&b, "  extra   %s\n", g)
		}
	}
	return b.String()
}

// mailStore is a store of two accounts, each with an Inbox, Sent, Trash and Archive, holding n
// messages over the folders, in threads of one to a few, of both classes, some read, flagged or
// with files.
type mailStore struct {
	*fixture
	rnd     *rand.Rand
	folders map[model.AccountID][]model.Folder
	uid     uint32
	thread  int
	// keepKinds leaves the folders' kinds as they are, so each account keeps one Inbox.
	keepKinds bool
}

func newMailStore(t *testing.T, seed uint64, n int) *mailStore {
	t.Helper()
	f := newFixture(t)
	work := f.addAccount("Work", "anna@work.example", 1)
	m := &mailStore{fixture: f, rnd: rand.New(rand.NewPCG(seed, seed+1)), folders: map[model.AccountID][]model.Folder{
		f.account.ID: f.folders(f.account.ID), work.ID: f.folders(work.ID),
	}}
	for range n {
		m.insert()
	}
	return m
}

func (m *mailStore) accounts() []model.AccountID {
	out := make([]model.AccountID, 0, len(m.folders))
	for a := range m.folders {
		out = append(out, a)
	}
	slices.Sort(out)
	return out
}

func (m *mailStore) anyFolder() model.Folder {
	a := m.accounts()[m.rnd.IntN(len(m.folders))]
	return m.folders[a][m.rnd.IntN(len(m.folders[a]))]
}

// threadOf is a thread name: mostly one already used, so threads grow.
func (m *mailStore) threadOf() string {
	if m.thread == 0 || m.rnd.IntN(3) == 0 {
		m.thread++
	}
	return fmt.Sprintf("t%03d", 1+m.rnd.IntN(m.thread))
}

func (m *mailStore) insert() {
	m.t.Helper()
	folder := m.anyFolder()
	m.uid++
	class := model.InboxFocused
	if m.rnd.IntN(3) == 0 {
		class = model.InboxOther
	}
	r := model.MessageRow{UID: m.uid, Thread: model.ThreadID(m.threadOf()), From: model.Address{Email: "bo@example.org"},
		To: []model.Address{{Email: "anna@example.org"}}, Subject: "Hej",
		Date: minutes(float64(m.rnd.IntN(500))), IsRead: m.rnd.IntN(2) == 0, IsFlagged: m.rnd.IntN(5) == 0,
		HasAttachment: m.rnd.IntN(4) == 0, InboxClass: class}
	_, err := m.s.UpsertMessages(ctx, folder.ID, []model.MessageRow{r})
	m.must(err)
}

// anyMessage is a held message's id, account and folder; false when none is held.
func (m *mailStore) anyMessage() (id int64, account string, folder int64, ok bool) {
	m.t.Helper()
	err := m.s.db.QueryRow(`SELECT id, account, folder FROM message ORDER BY id LIMIT 1 OFFSET
		(SELECT ABS(?) % MAX(1, COUNT(*)) FROM message)`, m.rnd.Int64()).Scan(&id, &account, &folder)
	return id, account, folder, err == nil
}

func (m *mailStore) exec(query string, args ...any) {
	m.t.Helper()
	_, err := m.s.db.Exec(query, args...)
	m.must(err)
}

// change makes one random change of the messages, as sync, the owner or threading would, and
// names it.
func (m *mailStore) change() string {
	m.t.Helper()
	id, account, folder, ok := m.anyMessage()
	op := m.rnd.IntN(12)
	if !ok {
		op = 0
	}
	if op == 10 && m.keepKinds {
		op = 4
	}
	switch op {
	case 0:
		m.insert()
		return "an insert"
	case 1:
		m.must(m.s.RemoveMessage(ctx, model.MessageID(id)))
		return "a delete"
	case 2:
		var to model.Folder
		for _, f := range m.folders[model.AccountID(account)] {
			if f.ID != model.FolderID(folder) && (to.ID == 0 || m.rnd.IntN(2) == 0) {
				to = f
			}
		}
		m.uid++
		m.exec(`UPDATE message SET folder = ?, uid = ? WHERE id = ?`, int64(to.ID), m.uid, id)
		return "a move"
	case 3:
		m.exec(`UPDATE message SET inbox_class = CASE inbox_class WHEN 'other' THEN 'focused' ELSE 'other' END WHERE id = ?`, id)
		return "a class change"
	case 4:
		m.exec(`UPDATE message SET is_read = 1 - is_read WHERE id = ?`, id)
		return "a read change"
	case 5:
		m.exec(`UPDATE message SET is_flagged = 1 - is_flagged WHERE id = ?`, id)
		return "a flag change"
	case 6:
		m.exec(`UPDATE message SET has_attachment = 1 - has_attachment WHERE id = ?`, id)
		return "an attachment change"
	case 7:
		m.exec(`UPDATE message SET thread = ? WHERE account = ? AND thread = (SELECT thread FROM message WHERE id = ?)`,
			m.threadOf(), account, id)
		return "a thread merge"
	case 8:
		m.thread++
		m.exec(`UPDATE message SET thread = ? WHERE id = ?`, fmt.Sprintf("t%03d", m.thread), id)
		return "a thread split"
	case 9:
		m.exec(`UPDATE message SET date = ? WHERE id = ?`, minutes(float64(m.rnd.IntN(500))).UnixNano(), id)
		return "a date change"
	case 10:
		kinds := []model.FolderKind{model.FolderInbox, model.FolderOther, model.FolderArchive}
		m.exec(`UPDATE folder SET kind = ? WHERE id = ?`, string(kinds[m.rnd.IntN(len(kinds))]), folder)
		return "a folder's kind changed"
	default:
		m.must(m.s.UpdateFlags(ctx, model.MessageID(id), m.rnd.IntN(2) == 0, m.rnd.IntN(2) == 0))
		return "flags from the server"
	}
}

// Whatever changes the messages, the conversations and the folders' unread counts kept on write
// are what a recount of the messages gives.
func TestConversationsMatchARecount(t *testing.T) {
	t.Parallel()
	conversationsMatchARecount(t, 11, 50)
}

// conversationsMatchARecount is TestConversationsMatchARecount over the given number of random
// changes, chosen by seed.
func conversationsMatchARecount(t *testing.T, seed uint64, changes int) {
	t.Helper()
	m := newMailStore(t, seed, 300)
	sameAsRecount(t, m.s, "the store was filled")
	for i := range changes {
		what := m.change()
		sameAsRecount(t, m.s, fmt.Sprintf("change %d, %s", i, what))
	}
}

// listed is a list's rows as the test compares them: id, count and first message.
func listed(rows []ListRow) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%d×%d^%d", r.Row.ID, r.Row.ThreadCount, r.First))
	}
	return out
}

// listAll is every row of a list, a page of seven at a time.
func listAll(t *testing.T, s *Store, q ListQuery) []ListRow {
	t.Helper()
	return listAllBy(t, s, q, 7)
}

// listAllBy is every row of a list, a page of n at a time.
func listAllBy(t *testing.T, s *Store, q ListQuery, n int) []ListRow {
	t.Helper()
	var out []ListRow
	var at Cursor
	for range 100_000 {
		page, err := s.List(ctx, q, at, n)
		mustOK(t, err)
		out = append(out, page...)
		if len(page) < n {
			return out
		}
		last := page[len(page)-1].Row
		at = Cursor{Date: last.Date, ID: last.ID}
	}
	t.Fatal("the list never ended")
	return nil
}

// listedToday is a list as the store listed it before conversations were kept: today's query, the
// first message of each row's thread found as ThreadFirst found it.
func listedToday(t *testing.T, s *Store, q ListQuery) []string {
	t.Helper()
	rows, err := s.listToday(ctx, q, Cursor{}, maxRows)
	mustOK(t, err)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		var first int64
		mustOK(t, s.db.QueryRow(`SELECT id FROM message WHERE account = ? AND thread = ? ORDER BY (folder = ?) DESC, id LIMIT 1`,
			string(r.Account), string(r.Thread), int64(r.Folder)).Scan(&first))
		out = append(out, fmt.Sprintf("%d×%d^%d", r.ID, r.ThreadCount, first))
	}
	return out
}

// listQueries is every list of the store: each folder's and every Inbox's, in every view and with
// every filter.
func listQueries(t *testing.T, s *Store) []ListQuery {
	t.Helper()
	var folders []model.FolderID
	rows, err := s.db.Query(`SELECT id FROM folder ORDER BY id`)
	mustOK(t, err)
	for rows.Next() {
		var id int64
		mustOK(t, rows.Scan(&id))
		folders = append(folders, model.FolderID(id))
	}
	mustOK(t, rows.Err())
	rows.Close()
	var out []ListQuery
	for _, folder := range append([]model.FolderID{0}, folders...) {
		for _, class := range []model.InboxClass{"", model.InboxFocused, model.InboxOther} {
			for _, filter := range []ListFilter{FilterAll, FilterUnread, FilterFlagged, FilterAttachments} {
				out = append(out, ListQuery{Folder: folder, Class: class, Filter: filter})
			}
		}
	}
	return out
}

// sameAsToday fails the test when a list differs from today's query's.
func sameAsToday(t *testing.T, s *Store, after string) {
	t.Helper()
	sameAsTodayIn(t, s, after, listQueries(t, s))
}

// sameAsTodaySome is sameAsToday for n of the lists, chosen by rnd.
func sameAsTodaySome(t *testing.T, s *Store, after string, rnd *rand.Rand, n int) {
	t.Helper()
	all := listQueries(t, s)
	rnd.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	sameAsTodayIn(t, s, after, all[:min(n, len(all))])
}

func sameAsTodayIn(t *testing.T, s *Store, after string, queries []ListQuery) {
	t.Helper()
	for _, q := range queries {
		if want, got := listedToday(t, s, q), listed(listAll(t, s, q)); !slices.Equal(want, got) {
			t.Fatalf("after %s the list %+v differs from today's:\n want %v\n  got %v", after, q, want, got)
		}
	}
}

// Every list read from the conversations is the list today's query gives, in every folder and
// every Inbox together, every view and filter, page by page, whatever changes the messages.
func TestListAsToday(t *testing.T) {
	t.Parallel()
	listAsToday(t, 5, 50)
}

// listAsToday is TestListAsToday over the given number of random changes, chosen by seed.
func listAsToday(t *testing.T, seed uint64, changes int) {
	t.Helper()
	m := newMailStore(t, seed, 200)
	m.keepKinds = true
	sameAsToday(t, m.s, "the store was filled")
	for i := range changes {
		what := m.change()
		sameAsTodaySome(t, m.s, fmt.Sprintf("change %d, %s", i, what), m.rnd, 20)
	}
	sameAsToday(t, m.s, "the changes")
}

// A thread with mail in Focused and in Other is one row in each view, and the count shown is the
// thread's messages in the folder, of both classes, whether Focused is on or off.
func TestConversationAcrossClasses(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID,
		msg{uid: 1, thread: "T", minutes: 1, class: model.InboxFocused},
		msg{uid: 2, thread: "T", minutes: 2, class: model.InboxOther},
		msg{uid: 3, thread: "T", minutes: 3, class: model.InboxFocused})
	for _, folder := range []model.FolderID{f.inbox.ID, 0} {
		for _, c := range []struct {
			class  model.InboxClass
			newest model.MessageID
		}{{"", ids[2]}, {model.InboxFocused, ids[2]}, {model.InboxOther, ids[1]}} {
			rows, err := f.s.List(ctx, ListQuery{Folder: folder, Class: c.class}, Cursor{}, 50)
			f.must(err)
			if len(rows) != 1 || rows[0].Row.ID != c.newest || rows[0].Row.ThreadCount != 3 || rows[0].First != ids[0] {
				t.Fatalf("folder %d, view %q: got %v", folder, c.class, listed(rows))
			}
		}
	}
}

// With a filter, a thread's row is its newest message matching it, in the order of that message's
// date, as today.
func TestFilteredListKeepsTodaysOrder(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID,
		msg{uid: 1, thread: "A", minutes: 1}, msg{uid: 2, thread: "A", minutes: 5, read: true},
		msg{uid: 3, thread: "B", minutes: 3})
	for _, folder := range []model.FolderID{f.inbox.ID, 0} {
		unread, err := f.s.List(ctx, ListQuery{Folder: folder, Filter: FilterUnread}, Cursor{}, 50)
		f.must(err)
		if got := listed(unread); !slices.Equal(got, []string{
			fmt.Sprintf("%d×1^%d", ids[2], ids[2]), fmt.Sprintf("%d×2^%d", ids[0], ids[0])}) {
			t.Fatalf("unread in %d: %v", folder, got)
		}
		all, err := f.s.List(ctx, ListQuery{Folder: folder}, Cursor{}, 50)
		f.must(err)
		if got := listed(all); !slices.Equal(got, []string{
			fmt.Sprintf("%d×2^%d", ids[1], ids[0]), fmt.Sprintf("%d×1^%d", ids[2], ids[2])}) {
			t.Fatalf("all in %d: %v", folder, got)
		}
	}
}

// A list narrowed to threads gives those threads' rows only.
func TestThreadsNarrowingStays(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID,
		msg{uid: 1, thread: "A", minutes: 1}, msg{uid: 2, thread: "B", minutes: 2}, msg{uid: 3, thread: "C", minutes: 3})
	refs := []ThreadRef{{Account: f.account.ID, Thread: "A"}, {Account: f.account.ID, Thread: "C"}}
	for _, folder := range []model.FolderID{f.inbox.ID, 0} {
		rows, err := f.s.List(ctx, ListQuery{Folder: folder, Threads: refs}, Cursor{}, 50)
		f.must(err)
		if got := listed(rows); !slices.Equal(got, []string{
			fmt.Sprintf("%d×1^%d", ids[2], ids[2]), fmt.Sprintf("%d×1^%d", ids[0], ids[0])}) {
			t.Fatalf("in %d: %v", folder, got)
		}
	}
}

// secondInboxes gives each account of the store a second Inbox, as a server may.
func (m *mailStore) secondInboxes() {
	m.t.Helper()
	for _, a := range m.accounts() {
		given := append(standardFolders(a), model.Folder{Account: a, Path: "INBOX2", Name: "INBOX2",
			Kind: model.FolderInbox, UIDValidity: 1})
		m.must(m.s.ReplaceFolders(ctx, a, given))
		m.folders[a] = m.folders[a][:0]
		m.folders[a] = append(m.folders[a], m.fixture.folders(a)...)
	}
}

// A thread in two Inboxes of one account is one row of every Inbox together, the row today's
// query picks: its newest message there, the count of both, whatever the page size.
func TestTwoInboxesListAThreadOnce(t *testing.T) {
	f := newFixture(t)
	given := append(standardFolders(f.account.ID), model.Folder{Account: f.account.ID, Path: "INBOX2", Name: "INBOX2",
		Kind: model.FolderInbox, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, given))
	var second model.Folder
	for _, folder := range f.folders(f.account.ID) {
		if folder.Path == "INBOX2" {
			second = folder
		}
	}
	f.upsert(f.inbox.ID, msg{uid: 1, thread: "T", minutes: 1}, msg{uid: 2, thread: "U", minutes: 3})
	f.upsert(second.ID, msg{uid: 1, thread: "T", minutes: 5}, msg{uid: 2, thread: "T", minutes: 2})
	for _, n := range []int{1, 2, 50} {
		for _, q := range []ListQuery{{}, {Filter: FilterUnread}, {Class: model.InboxFocused}} {
			if want, got := listedToday(t, f.s, q), listed(listAllBy(t, f.s, q, n)); !slices.Equal(want, got) {
				t.Fatalf("%+v, pages of %d: want %v, got %v", q, n, want, got)
			}
		}
	}
	rows, err := f.s.List(ctx, ListQuery{}, Cursor{}, 50)
	f.must(err)
	if len(rows) != 2 || rows[0].Row.ThreadCount != 3 {
		t.Fatalf("got %v", listed(rows))
	}
}

// With two Inboxes in every account, every list is today's, page by page, whatever changes.
func TestTwoInboxesListAsToday(t *testing.T) {
	t.Parallel()
	twoInboxesListAsToday(t, 23, 50)
}

// twoInboxesListAsToday is TestTwoInboxesListAsToday over the given number of random changes,
// chosen by seed.
func twoInboxesListAsToday(t *testing.T, seed uint64, changes int) {
	t.Helper()
	m := newMailStore(t, seed, 0)
	m.keepKinds = true
	m.secondInboxes()
	for range 200 {
		m.insert()
	}
	sameAsToday(t, m.s, "the store was filled")
	for i := range changes {
		what := m.change()
		sameAsTodaySome(t, m.s, fmt.Sprintf("change %d, %s", i, what), m.rnd, 20)
	}
	for _, q := range listQueries(t, m.s) {
		if q.Folder != 0 {
			continue
		}
		if want, got := listedToday(t, m.s, q), listed(listAllBy(t, m.s, q, 1)); !slices.Equal(want, got) {
			t.Fatalf("%+v a row at a time: want %v, got %v", q, want, got)
		}
	}
}
