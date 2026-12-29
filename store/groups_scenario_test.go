// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// smallLargeStore is a store of three accounts, each with an Inbox, Sent, Archive and two folders of
// the owner's, two messages in each, its bulk writes in groups of 3 rows.
func smallLargeStore(t *testing.T) *Store {
	t.Helper()
	s := open(t, t.TempDir()+"/outwright.db")
	paths := []string{"INBOX", "Sent", "Archive", "Projects", "Receipts"}
	kinds := []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderArchive, model.FolderOther, model.FolderOther}
	for i := range 3 {
		a := makeAccount(fmt.Sprintf("Owner %d", i+1), fmt.Sprintf("owner%d@example.org", i+1), i)
		mustOK(t, s.SaveAccount(ctx, a))
		given := make([]model.Folder, len(paths))
		for k, path := range paths {
			given[k] = model.Folder{Account: a.ID, Path: path, Name: path, Kind: kinds[k], UIDValidity: 1, Delimiter: "/"}
		}
		mustOK(t, s.ReplaceFolders(ctx, a.ID, given))
		folders, err := s.Folders(ctx, a.ID)
		mustOK(t, err)
		for k, f := range folders {
			addMail(t, s, f.ID, 2, 1, fmt.Sprintf("p%d@example.org", k), fmt.Sprintf("a%d-%s", i, f.Path), model.InboxFocused)
		}
	}
	fixGroups(s, 3)
	s.pool.FirstPage, s.pool.BulkPage = 3, 3
	return s
}

const sender = "bulk@example.org"

// Every bulk write of the owner's and of a sync runs in groups, each its own transaction, and ends
// where the one statement it replaces ended.
func TestBulkWritesRunInGroups(t *testing.T) {
	s := smallLargeStore(t)
	p := places(t, s)
	check := func(w *transactions, op string, parts ...int) {
		t.Helper()
		w.size = 3
		w.check(t, op, parts...)
	}
	inbox := p[0].folders["INBOX"]

	if !t.Run("new mail, a sender sorted by hand and a contact's mail go in groups", func(t *testing.T) {
		w := watch(s)
		addMail(t, s, inbox.ID, 8, 900_000, sender, "bulk", model.InboxOther)
		check(w, "upsert messages", 8)
		const sorted = "sorted@example.org"
		addMail(t, s, inbox.ID, 8, 905_000, sorted, "sorted", model.InboxOther)
		addMail(t, s, p[1].folders["INBOX"].ID, 5, 905_000, sorted, "sorted", model.InboxOther)
		w = watch(s)
		mustOK(t, s.SetOverride(OwnerFirst(ctx), sorted, model.InboxFocused))
		check(w, "set override", 13)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE from_key = ? AND inbox_class != 'focused'`, sorted); n != 0 {
			t.Fatalf("%d messages not sorted", n)
		}
		a, err := s.Account(ctx, p[0].account)
		mustOK(t, err)
		a.CardDAV = "https://dav.example.org/"
		mustOK(t, s.SaveAccount(ctx, a))
		mustOK(t, s.ReplaceAddressBooks(ctx, p[0].account, []BookListing{{Href: "/book/", Name: "Book"}}))
		books, err := s.AddressBooks(ctx, p[0].account)
		mustOK(t, err)
		_, err = s.CreateContact(ctx, model.ContactDetails{GivenName: "Bulk", Emails: []model.Labeled{{Value: sender}}}, nil, books[0].ID)
		mustOK(t, err)
		w = watch(s)
		moved, err := s.FocusContactsMail(ctx, p[0].account)
		mustOK(t, err)
		check(w, "focus contacts' mail", 8)
		if moved != 8 {
			t.Fatalf("%d moved", moved)
		}
		// New mail from the contact is told known, a sender at a time, whatever its letters' case.
		known, err := s.SenderCheck(ctx, p[0].account)
		mustOK(t, err)
		if ok, err := known(ctx, strings.ToUpper(sender)); err != nil || !ok {
			t.Fatalf("the contact is not known: %v", err)
		}
		if ok, err := known(ctx, "stranger@example.org"); err != nil || ok {
			t.Fatalf("a stranger is known: %v", err)
		}
	}) {
		return
	}

	if !t.Run("expunge, a thread merge and a folder adopted go in groups", func(t *testing.T) {
		index, err := s.FolderIndexRange(ctx, inbox.ID, 1, math.MaxUint32, math.MaxInt)
		mustOK(t, err)
		uids := make([]uint32, 0, len(index))
		for uid := range index {
			uids = append(uids, uid)
		}
		w := watch(s)
		mustOK(t, s.RemoveMessages(ctx, inbox.ID, uids))
		check(w, "remove messages", len(uids))
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, inbox.ID); n != 0 {
			t.Fatalf("%d messages left", n)
		}
		// The answers came first, each starting a thread of its own; the mail they answer joins them.
		addMail(t, s, inbox.ID, 7, 910_000, sender, "answers", model.InboxFocused, "<root@example.org>")
		w = watch(s)
		_, err = s.UpsertMessages(ctx, inbox.ID, []model.MessageRow{{UID: 990_000, Thread: "root",
			From: model.Address{Email: "root@example.org"}, Subject: "Root", Date: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
			InboxClass: model.InboxFocused, MessageIDHeader: "<root@example.org>"}})
		mustOK(t, err)
		check(w, "merge threads", 7)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE thread = 'root'`); n != 8 {
			t.Fatalf("%d in the thread, want 8", n)
		}
		target := p[0].folders["Projects"]
		was := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, target.ID)
		made, err := s.CreateFolder(ctx, p[0].account, "Made here", "Made here", nil, "")
		mustOK(t, err)
		addMail(t, s, made.ID, 7, 920_000, sender, "made", model.InboxFocused)
		w = watch(s)
		mustOK(t, s.AdoptFolder(ctx, made.ID, "Projects"))
		check(w, "adopt folder", 7)
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, target.ID); n != was+7 {
			t.Fatalf("%d in the folder, want %d", n, was+7)
		}
	}) {
		return
	}

	if !t.Run("a folder gone, renumbered, retired or deleted goes in groups", func(t *testing.T) {
		gone, moving := p[0].folders["Receipts"], p[0].folders["Projects"]
		addMail(t, s, gone.ID, 7, 930_000, sender, "gone", model.InboxFocused)
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, gone.ID)
		w := watch(s)
		retired, err := s.RepathFolders(ctx, p[0].account, map[model.FolderID]string{moving.ID: "Receipts"}, "/")
		mustOK(t, err)
		check(w, "repath folders", n)
		if len(retired) != 1 || len(retired[0].Removed) != n {
			t.Fatalf("retired %d", len(retired))
		}

		other := p[1].folders["Receipts"]
		addMail(t, s, other.ID, 7, 930_000, sender, "renumbered", model.InboxFocused)
		n = count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, other.ID)
		w = watch(s)
		mustOK(t, s.DropFolderMessages(ctx, other.ID, 99))
		check(w, "drop folder messages", n)
		if count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, other.ID) != 0 {
			t.Fatal("the folder was not dropped")
		}

		third := p[2].folders["Receipts"]
		addMail(t, s, third.ID, 7, 930_000, sender, "deleted", model.InboxFocused)
		n = count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, third.ID)
		w = watch(s)
		mustOK(t, s.DeleteFolder(OwnerFirst(ctx), third.ID))
		check(w, "delete folder", n)

		var given []model.Folder
		for path, f := range p[1].folders {
			if path != "Projects" {
				given = append(given, f)
			}
		}
		n = count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ?`, p[1].folders["Projects"].ID)
		w = watch(s)
		mustOK(t, s.ReplaceFolders(ctx, p[1].account, given))
		check(w, "replace folders", n)

		index, err := s.FolderIndexRange(ctx, p[1].folders["Archive"].ID, 1, math.MaxUint32, math.MaxInt)
		mustOK(t, err)
		addMail(t, s, p[1].folders["Archive"].ID, 6, 940_000, sender, "numbered", model.InboxFocused)
		index, err = s.FolderIndexRange(ctx, p[1].folders["Archive"].ID, 1, math.MaxUint32, math.MaxInt)
		mustOK(t, err)
		keep := map[model.MessageID]Renumbered{}
		next := uint32(1)
		for _, id := range index {
			if id%2 == 0 {
				keep[id] = Renumbered{UID: next, EmailID: fmt.Sprintf("e%d", next)}
				next++
			}
		}
		w = watch(s)
		mustOK(t, s.RenumberFolder(ctx, p[1].folders["Archive"].ID, 77, keep))
		check(w, "renumber folder", len(index)-len(keep), len(keep), len(keep))
	}) {
		return
	}

	if !t.Run("an account pointed at another mailbox, then removed, goes in groups", func(t *testing.T) {
		var parts []int
		for _, f := range p[2].folders {
			parts = append(parts, count(t, s, `SELECT COUNT(*) FROM message WHERE folder = ? AND uid > 0`, f.ID))
		}
		left, err := s.Account(ctx, p[2].account)
		mustOK(t, err)
		w := watch(s)
		mustOK(t, s.ChangeAccount(ctx, p[2].account, func(a model.Account) (model.Account, error) {
			a.IMAP.Host = "other.example.org"
			return a, nil
		}))
		check(w, "change account", parts...)
		// A folder list from a syncer of the mailbox the account left is refused, and changes nothing.
		kept := count(t, s, `SELECT COUNT(*) FROM folder WHERE account = ?`, string(p[2].account))
		if err := s.ReplaceFolders(model.WithMailbox(ctx, left), p[2].account, nil); !errors.Is(err, ErrNoSuchFolder) {
			t.Fatalf("a folder list of the mailbox the account left answered %v", err)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM folder WHERE account = ?`, string(p[2].account)); n != kept {
			t.Fatalf("the folder list of the mailbox the account left changed %d folders to %d", kept, n)
		}
		if n := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ? AND uid > 0`, string(p[2].account)); n != 0 {
			t.Fatalf("%d messages of the old mailbox stayed", n)
		}
		n := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(p[2].account))
		w = watch(s)
		mustOK(t, s.RemoveAccount(ctx, p[2].account))
		check(w, "remove account", n)
		if count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(p[2].account)) != 0 {
			t.Fatal("the account's mail stayed")
		}
	}) {
		return
	}

	if !t.Run("a removal cut off resumes, shows nowhere meanwhile, and a failing one blocks no other upkeep", func(t *testing.T) {
		id := p[0].account
		total := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(id))
		cut, cancel := context.WithCancel(OwnerFirst(ctx))
		err := s.RemoveAccountTelling(cut, id, func(done, _ int) {
			if done > 0 {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a removal cut off answered %v", err)
		}
		if _, err := s.Account(ctx, id); !errors.Is(err, ErrNoSuchAccount) {
			t.Fatalf("a leaving account read as %v", err)
		}
		leaving, err := s.Leaving(ctx)
		mustOK(t, err)
		if len(leaving) != 1 || leaving[0].Total != total || leaving[0].Deleted <= 0 || leaving[0].Deleted >= total {
			t.Fatalf("leaving %+v, want the account part way through its %d messages", leaving, total)
		}
		rows, err := s.List(ctx, ListQuery{}, Cursor{}, 500)
		mustOK(t, err)
		for _, r := range rows {
			if r.Row.Account == id {
				t.Fatal("the leaving account's mail is in the Inboxes' list")
			}
		}
		left := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(id))
		var first []int
		mustOK(t, s.RemoveAccountTelling(OwnerFirst(ctx), id, func(done, all int) {
			if first == nil {
				first = []int{done, all}
			}
		}))
		if first == nil || first[0] != total-left || first[1] != total {
			t.Fatalf("the second removal began at %v, want [%d %d]", first, total-left, total)
		}
		if count(t, s, `SELECT COUNT(*) FROM account WHERE id = ?`, string(id)) != 0 {
			t.Fatal("the account stayed")
		}
		// A removal that fails is tried again at the next run, and keeps the other work from none.
		failing := p[1].account
		refill(t, s)
		_, err = s.db.Exec(`CREATE TRIGGER refuse_removal BEFORE DELETE ON message WHEN OLD.account = '` + string(failing) + `'
			BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		mustOK(t, err)
		mustOK(t, s.LeaveAccount(ctx, failing))
		if err := s.RunUpkeep(ctx, UpkeepOptions{}); err == nil {
			t.Fatal("an upkeep whose removal failed answered no error")
		}
		if n := count(t, s, `SELECT COUNT(*) FROM conversation_fill WHERE done = 0`); n != 0 {
			t.Fatalf("%d accounts left unfilled behind the failed removal", n)
		}
	}) {
		return
	}

	t.Run("each operation sizes its groups from its own cost, a new one starts small", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		g := &groupSizer{rows: 1000, lo: minGroup, hi: maxGroup, now: func() time.Time { return now }}
		took := func(rows int, d time.Duration) { _ = g.group(rows, func() error { now = now.Add(d); return nil }) }
		took(1000, 2*maxHold)
		if got := g.size(); got != 125 {
			t.Fatalf("after a group eight times over: %d rows, want 125", got)
		}
		took(125, maxHold/400)
		if got := g.size(); got != 500 {
			t.Fatalf("after a quick group: %d rows, want 500", got)
		}
		took(500, 100*time.Second)
		if got := g.size(); got != minGroup {
			t.Fatalf("after a very slow group: %d rows, want %d", got, minGroup)
		}
		real := open(t, t.TempDir()+"/outwright.db")
		frozen := time.Unix(1_700_000_000, 0)
		real.newSizer = func() *groupSizer { return newGroupSizer(func() time.Time { return frozen }) }
		a := makeAccount("Owner", "owner@example.org", 0)
		mustOK(t, real.SaveAccount(ctx, a))
		mustOK(t, real.ReplaceFolders(ctx, a.ID, []model.Folder{{Account: a.ID, Path: "INBOX", Name: "INBOX", Kind: model.FolderInbox, UIDValidity: 1, Delimiter: "/"}}))
		folders, err := real.Folders(ctx, a.ID)
		mustOK(t, err)
		addMail(t, real, folders[0].ID, 32, 1, sender, "bulk", model.InboxFocused)
		grown := 0
		real.sizersMu.Lock()
		for k, g := range real.sizers {
			if k.op == "upsert messages" {
				grown = g.size()
			}
		}
		real.sizersMu.Unlock()
		if grown <= firstGroup {
			t.Fatalf("cheap writes did not grow their group: %d", grown)
		}
		if got := real.sizer(classFirst, "remove account").size(); got > firstGroup {
			t.Fatalf("a removal starts with %d rows, want at most %d", got, firstGroup)
		}
	})
}
