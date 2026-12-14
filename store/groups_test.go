// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// A group's next size follows what a row of the last one cost, aiming at a quarter of the bound:
// a group far over it shrinks in proportion, one far under grows, at most fourfold, never under
// the least or over the most. A new operation's first group is small.
func TestGroupSizerSizesFromWhatARowCost(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }
	if got := newGroupSizer(clock).size(); got > 16 {
		t.Fatalf("a new operation's first group is %d rows, want at most 16", got)
	}
	g := &groupSizer{rows: 1000, lo: minGroup, hi: maxGroup, now: clock}
	took := func(rows int, d time.Duration) { _ = g.group(rows, func() error { now = now.Add(d); return nil }) }

	took(1000, 2*maxHold) // eight times the aim: an eighth of the rows
	if got := g.size(); got != 125 {
		t.Fatalf("after a group eight times over %d rows, want 125", got)
	}
	took(125, maxHold/4) // on the aim: kept
	if got := g.size(); got != 125 {
		t.Fatalf("after a group on the aim %d rows, want 125", got)
	}
	took(125, maxHold/400) // a hundredth of the aim: fourfold at most
	if got := g.size(); got != 500 {
		t.Fatalf("after a quick group %d rows, want 500", got)
	}
	took(500, 100*time.Second)
	if got := g.size(); got != minGroup {
		t.Fatalf("after a very slow group %d rows, want the least, %d", got, minGroup)
	}
	for range 30 {
		took(g.size(), 0)
	}
	if got := g.size(); got != maxGroup {
		t.Fatalf("after quick groups %d rows, want the most, %d", got, maxGroup)
	}
}

// A removal's first group is small, however large the owner's cheap bulk writes have grown
// their own: a message deleted costs far more than one sorted, so a size learned from another
// write would hold the write gate for minutes on a phone.
func TestARemovalsFirstGroupIsSmallAfterCheapWritesGrewTheirs(t *testing.T) {
	ctx := OwnerFirst(context.Background())
	s := largeStore(t)
	frozen := time.Unix(1_700_000_000, 0)
	s.sizersMu.Lock()
	s.sizers, s.newSizer = nil, func() *groupSizer { return newGroupSizer(func() time.Time { return frozen }) }
	s.sizersMu.Unlock()
	p := places(t, s)
	const sender = "bulk@example.org"
	addMail(t, s, p[1].folders["INBOX"].ID, 450, 900_000, sender, "bulk", model.InboxFocused)
	for i := range 6 {
		class := model.InboxOther
		if i%2 == 1 {
			class = model.InboxFocused
		}
		mustOK(t, s.SetOverride(ctx, sender, class))
	}
	w := watch(s)
	mustOK(t, s.RemoveAccount(ctx, p[0].account))
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, e := range w.seen {
		if e.Op == "remove account" && e.Rows > 0 {
			if e.Rows > 16 {
				t.Fatalf("the removal's first group held %d rows, want at most 16", e.Rows)
			}
			return
		}
	}
	t.Fatal("the removal wrote no group")
}

// largeStore is a store of three accounts, each with an Inbox, Sent, Archive and two folders of
// the owner's, holding 1,500 messages over them, its bulk writes in groups of 100 rows.
func largeStore(t *testing.T) *Store {
	t.Helper()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	paths := []string{"INBOX", "Sent", "Archive", "Projects", "Receipts"}
	kinds := []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderArchive, model.FolderOther, model.FolderOther}
	for i := range 3 {
		a := makeAccount(fmt.Sprintf("Owner %d", i+1), fmt.Sprintf("owner%d@example.org", i+1), i)
		mustOK(t, s.SaveAccount(context.Background(), a))
		given := make([]model.Folder, len(paths))
		for k, path := range paths {
			given[k] = model.Folder{Account: a.ID, Path: path, Name: path, Kind: kinds[k], UIDValidity: 1, Delimiter: "/"}
		}
		mustOK(t, s.ReplaceFolders(context.Background(), a.ID, given))
		folders, err := s.Folders(context.Background(), a.ID)
		mustOK(t, err)
		held := map[string]int{"INBOX": 300, "Sent": 100, "Archive": 100, "Projects": 150, "Receipts": 150}
		for k, f := range folders {
			n := held[f.Path]
			addMail(t, s, f.ID, n, 1, fmt.Sprintf("p%d@example.org", k), fmt.Sprintf("a%d-%s", i, f.Path), model.InboxFocused)
		}
	}
	fixGroups(s, 100)
	return s
}

// transactions is what the gate saw of the writes: each one's op and rows, in the order they left.
type transactions struct {
	mu   sync.Mutex
	seen []GateEvent
}

func watch(s *Store) *transactions {
	w := &transactions{}
	s.WatchGate(func(e GateEvent) {
		if e.Leave {
			w.mu.Lock()
			w.seen = append(w.seen, e)
			w.mu.Unlock()
		}
	})
	return w
}

// check fails unless op wrote each part of its rows in ceil(rows/100) transactions, and no
// transaction of the call held more than 100 rows.
func (w *transactions) check(t *testing.T, op string, parts ...int) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	groups := 0
	for _, e := range w.seen {
		if e.Rows > 100 {
			t.Errorf("%s: a transaction held %d rows", e.Op, e.Rows)
		}
		if e.Op == op && e.Rows > 0 {
			groups++
		}
	}
	want := 0
	for _, rows := range parts {
		want += (rows + 99) / 100
	}
	if groups != want {
		t.Errorf("%s: %v rows in %d transactions, want %d", op, parts, groups, want)
	}
}

func count(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// heldPlace is an account of the store and its folders by path.
type heldPlace struct {
	account model.AccountID
	folders map[string]model.Folder
}

func places(t *testing.T, s *Store) []heldPlace {
	t.Helper()
	accounts, err := s.Accounts(context.Background())
	mustOK(t, err)
	out := make([]heldPlace, 0, len(accounts))
	for _, a := range accounts {
		list, err := s.Folders(context.Background(), a.ID)
		mustOK(t, err)
		p := heldPlace{account: a.ID, folders: map[string]model.Folder{}}
		for _, f := range list {
			p.folders[f.Path] = f
		}
		out = append(out, p)
	}
	return out
}

// addMail adds n messages to folder from sender, numbered from uid on, in thread, each answering
// the Message-ID refs when given.
func addMail(t *testing.T, s *Store, folder model.FolderID, n int, uid uint32, sender, thread string,
	class model.InboxClass, refs ...string) []model.MessageID {
	t.Helper()
	rows := make([]model.MessageRow, n)
	for i := range rows {
		rows[i] = model.MessageRow{UID: uid + uint32(i), Thread: model.ThreadID(thread),
			From: model.Address{Name: "Bulk", Email: sender}, To: []model.Address{{Email: "owner1@example.org"}},
			Subject: "Bulk", Date: time.Date(2026, 11, 1, 0, 0, i, 0, time.UTC), InboxClass: class,
			MessageIDHeader: fmt.Sprintf("<%s-%d-%d@example.org>", thread, uid, i), References: refs}
	}
	ids, err := s.UpsertMessages(context.Background(), folder, rows)
	mustOK(t, err)
	return ids
}

// Every bulk write runs in groups the size the sizer gives, each its own transaction, and ends
// where the one statement it was ended.
func TestBulkPathsRunInGroups(t *testing.T) {
	ctx := context.Background()
	const sender = "bulk@example.org"

	t.Run("expunge", func(t *testing.T) {
		s := largeStore(t)
		inbox := places(t, s)[0].folders["INBOX"]
		index, err := s.FolderIndexRange(ctx, inbox.ID, 1, math.MaxUint32, math.MaxInt)
		mustOK(t, err)
		uids := make([]uint32, 0, len(index))
		for uid := range index {
			uids = append(uids, uid)
		}
		all := count(t, s, `SELECT COUNT(*) FROM message`)
		w := watch(s)
		mustOK(t, s.RemoveMessages(ctx, inbox.ID, uids))
		w.check(t, "remove messages", len(uids))
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, inbox.ID); n != 0 {
			t.Errorf("%d messages left", n)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM message`); n != all-len(uids) {
			t.Errorf("%d messages, want %d", n, all-len(uids))
		}
	})

	t.Run("new mail", func(t *testing.T) {
		s := largeStore(t)
		inbox := places(t, s)[0].folders["INBOX"]
		w := watch(s)
		addMail(t, s, inbox.ID, 450, 900_000, sender, "bulk", model.InboxFocused)
		w.check(t, "upsert messages", 450)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE from_key = ?`, sender); n != 450 {
			t.Errorf("%d messages written", n)
		}
	})

	t.Run("a sender sorted by hand", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)
		addMail(t, s, p[0].folders["INBOX"].ID, 250, 900_000, sender, "bulk", model.InboxFocused)
		addMail(t, s, p[1].folders["INBOX"].ID, 200, 900_000, sender, "bulk", model.InboxFocused)
		w := watch(s)
		mustOK(t, s.SetOverride(OwnerFirst(ctx), sender, model.InboxOther))
		w.check(t, "set override", 450)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE from_key = ? AND inbox_class != 'other'`, sender); n != 0 {
			t.Errorf("%d messages not sorted", n)
		}
	})

	t.Run("a contact's mail", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)[0]
		addMail(t, s, p.folders["INBOX"].ID, 450, 900_000, sender, "bulk", model.InboxOther)
		a, err := s.Account(ctx, p.account)
		mustOK(t, err)
		a.CardDAV = "https://dav.example.org/"
		mustOK(t, s.SaveAccount(ctx, a))
		mustOK(t, s.ReplaceAddressBooks(ctx, p.account, []BookListing{{Href: "/book/", Name: "Book"}}))
		books, err := s.AddressBooks(ctx, p.account)
		mustOK(t, err)
		_, err = s.CreateContact(ctx, model.ContactDetails{GivenName: "Bulk", Emails: []model.Labeled{{Value: sender}}}, nil, books[0].ID)
		mustOK(t, err)
		w := watch(s)
		n, err := s.FocusContactsMail(ctx, p.account)
		mustOK(t, err)
		w.check(t, "focus contacts' mail", 450)
		if n != 450 || count(t, s, `SELECT COUNT(*) FROM message WHERE from_key = ? AND inbox_class != 'focused'`, sender) != 0 {
			t.Errorf("%d moved", n)
		}
	})

	t.Run("a thread merge", func(t *testing.T) {
		s := largeStore(t)
		inbox := places(t, s)[0].folders["INBOX"]
		// The answers came first, each starting a thread of its own; the mail they answer joins them.
		addMail(t, s, inbox.ID, 450, 900_000, sender, "answers", model.InboxFocused, "<root@example.org>")
		w := watch(s)
		_, err := s.UpsertMessages(ctx, inbox.ID, []model.MessageRow{{UID: 990_000, Thread: "root",
			From: model.Address{Email: "root@example.org"}, Subject: "Root", Date: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			InboxClass: model.InboxFocused, MessageIDHeader: "<root@example.org>"}})
		mustOK(t, err)
		w.check(t, "merge threads", 450)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE thread = 'root'`); n != 451 {
			t.Errorf("%d in the thread, want 451", n)
		}
	})

	t.Run("a folder adopted", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)[0]
		target := p.folders["Projects"]
		was := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, target.ID)
		made, err := s.CreateFolder(ctx, p.account, "Made here", "Made here", nil, "")
		mustOK(t, err)
		addMail(t, s, made.ID, 450, 900_000, sender, "bulk", model.InboxFocused)
		w := watch(s)
		mustOK(t, s.AdoptFolder(ctx, made.ID, "Projects"))
		w.check(t, "adopt folder", 450)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, target.ID); n != was+450 {
			t.Errorf("%d in the folder, want %d", n, was+450)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM folder WHERE id = ?`, made.ID); n != 0 {
			t.Error("the folder made here stayed")
		}
	})

	t.Run("a folder gone from the server", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)[0]
		gone := p.folders["Receipts"]
		addMail(t, s, gone.ID, 450, 900_000, sender, "bulk", model.InboxFocused)
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, gone.ID)
		var given []model.Folder
		for path, f := range p.folders {
			if path != "Receipts" {
				given = append(given, f)
			}
		}
		w := watch(s)
		mustOK(t, s.ReplaceFolders(ctx, p.account, given))
		w.check(t, "replace folders", n)
		if count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, gone.ID)+count(t, s, `SELECT COUNT(*) FROM folder WHERE id = ?`, gone.ID) != 0 {
			t.Error("the folder or its mail stayed")
		}
	})

	t.Run("a folder renumbered", func(t *testing.T) {
		s := largeStore(t)
		f := places(t, s)[0].folders["Receipts"]
		addMail(t, s, f.ID, 450, 900_000, sender, "bulk", model.InboxFocused)
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, f.ID)
		w := watch(s)
		mustOK(t, s.DropFolderMessages(ctx, f.ID, 99))
		w.check(t, "drop folder messages", n)
		if count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, f.ID) != 0 ||
			count(t, s, `SELECT uid_validity FROM folder WHERE id = ?`, f.ID) != 99 {
			t.Error("the folder was not dropped")
		}
	})

	t.Run("a folder retired", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)[0]
		stale, moving := p.folders["Receipts"], p.folders["Projects"]
		addMail(t, s, stale.ID, 450, 900_000, sender, "bulk", model.InboxFocused)
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, stale.ID)
		w := watch(s)
		retired, err := s.RepathFolders(ctx, p.account, map[model.FolderID]string{moving.ID: "Receipts"}, "/")
		mustOK(t, err)
		w.check(t, "repath folders", n)
		if len(retired) != 1 || len(retired[0].Removed) != n {
			t.Errorf("retired %+v", len(retired))
		}
		if count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, stale.ID)+count(t, s, `SELECT COUNT(*) FROM folder WHERE id = ?`, stale.ID) != 0 {
			t.Error("the stale folder or its mail stayed")
		}
	})

	t.Run("a folder deleted by the owner", func(t *testing.T) {
		s := largeStore(t)
		f := places(t, s)[0].folders["Projects"]
		addMail(t, s, f.ID, 450, 900_000, sender, "bulk", model.InboxFocused)
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, f.ID)
		w := watch(s)
		mustOK(t, s.DeleteFolder(OwnerFirst(ctx), f.ID))
		w.check(t, "delete folder", n)
		if count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, f.ID)+count(t, s, `SELECT COUNT(*) FROM folder WHERE id = ?`, f.ID) != 0 {
			t.Error("the folder or its mail stayed")
		}
	})

	t.Run("an account removed", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)[0]
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(p.account))
		w := watch(s)
		mustOK(t, s.RemoveAccount(ctx, p.account))
		w.check(t, "remove account", n)
		if count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(p.account))+
			count(t, s, `SELECT COUNT(*) FROM account WHERE id = ?`, string(p.account)) != 0 {
			t.Error("the account or its mail stayed")
		}
	})

	t.Run("an account pointed at another mailbox", func(t *testing.T) {
		s := largeStore(t)
		p := places(t, s)[0]
		var parts []int
		for _, f := range p.folders {
			parts = append(parts, count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, f.ID))
		}
		w := watch(s)
		mustOK(t, s.ChangeAccount(ctx, p.account, func(a model.Account) (model.Account, error) {
			a.IMAP.Host = "other.example.org"
			return a, nil
		}))
		w.check(t, "change account", parts...)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ? AND uid > 0`, string(p.account)); n != 0 {
			t.Errorf("%d messages of the old mailbox stayed", n)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM folder WHERE account = ? AND uid_validity != 0`, string(p.account)); n != 0 {
			t.Errorf("%d folders kept the old mailbox's numbering", n)
		}
	})

	t.Run("a folder numbered anew", func(t *testing.T) {
		s := largeStore(t)
		f := places(t, s)[0].folders["INBOX"]
		index, err := s.FolderIndexRange(ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
		mustOK(t, err)
		keep := map[model.MessageID]Renumbered{}
		next := uint32(1)
		for _, id := range index {
			if id%2 == 0 {
				keep[id] = Renumbered{UID: next, EmailID: fmt.Sprintf("e%d", next)}
				next++
			}
		}
		w := watch(s)
		mustOK(t, s.RenumberFolder(ctx, f.ID, 77, keep))
		// What goes, then what stays unnumbered, then numbered anew, each in groups.
		w.check(t, "renumber folder", len(index)-len(keep), len(keep), len(keep))
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, f.ID); n != len(keep) {
			t.Errorf("%d messages held, want %d", n, len(keep))
		}
		for id, to := range keep {
			if got := count(t, s, `SELECT uid FROM message WHERE id = ?`, id); got != int(to.UID) {
				t.Fatalf("message %d numbered %d, want %d", id, got, to.UID)
			}
		}
		if count(t, s, `SELECT uid_validity FROM folder WHERE id = ?`, f.ID) != 77 {
			t.Error("the folder was not numbered anew")
		}
	})
}

// fixGroups has every bulk write of the store take groups of n rows.
func fixGroups(s *Store, n int) {
	s.sizersMu.Lock()
	defer s.sizersMu.Unlock()
	s.sizers = nil
	s.newSizer = func() *groupSizer { return &groupSizer{rows: n, lo: n, hi: n, now: time.Now} }
}
