// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// An owner's mailbox as the store keeps it: accounts and folders, mail in threads and lists, bodies,
// flags, moves, the queue of changes, drafts, search and the lists the owner keeps.
func TestMailboxInUse(t *testing.T) {
	f := newFixture(t)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	f.s.pool.FirstPage = 3
	work := f.addAccount("Work", "anna@work.example", 1)
	workInbox := f.folderOf(work.ID, model.FolderInbox)
	var ids8 []model.MessageID

	if !t.Run("accounts, folders and settings are kept in order, and an account turned off shows nothing", func(t *testing.T) {
		late := makeAccount("Late", "late@example.org", 5)
		f.must(f.s.SaveAccount(ctx, late))
		all, err := f.s.Accounts(ctx)
		f.must(err)
		if len(all) != 3 || all[0].ID != f.account.ID || all[1].ID != work.ID || all[2].ID != late.ID {
			t.Fatalf("accounts %+v", all)
		}
		if err := f.s.SaveAccount(ctx, func() model.Account { a := makeAccount("Bad", "bad@example.org", 9); a.ColorIndex = 99; return a }()); !errors.Is(err, model.ErrInvalidAccount) {
			t.Fatalf("a broken account was saved: %v", err)
		}
		f.must(f.s.SetAccountTenant(ctx, work.ID, "t-1"))
		if got, err := f.s.Account(ctx, work.ID); err != nil || got.Tenant != "t-1" || got.Email != work.Email {
			t.Fatalf("tenant: %+v %v", got, err)
		}
		f.must(f.s.RemoveAccount(ctx, late.ID))
		if len(f.folders(f.account.ID)) != 4 || f.folderOf(f.account.ID, model.FolderArchive).ID != f.archive.ID {
			t.Fatal("folders are not as saved")
		}
		f.must(f.s.SetSetting(ctx, "k", "v"))
		if v, ok, err := f.s.Setting(ctx, "k"); err != nil || !ok || v != "v" {
			t.Fatalf("setting %q %v %v", v, ok, err)
		}
		f.upsert(workInbox.ID, msg{uid: 1, subject: "work only", minutes: 1})
		f.must(f.s.SetAccountOff(ctx, work.ID, true))
		if rows := f.list(allInboxes); len(rows) != 0 {
			t.Fatalf("an account turned off shows %d rows", len(rows))
		}
		f.must(f.s.SetAccountOff(ctx, work.ID, false))
		if rows := f.list(allInboxes); len(rows) != 1 {
			t.Fatalf("an account turned on again shows %d rows", len(rows))
		}
	}) {
		return
	}

	if !t.Run("messages upsert in input order, and a reply threads to what it answers", func(t *testing.T) {
		rows := make([]model.MessageRow, 8)
		for i := range rows {
			thread := "T"
			if i >= 4 {
				thread = fmt.Sprintf("u%d", i)
			}
			rows[i] = msg{uid: uint32(i + 1), thread: thread, subject: fmt.Sprintf("m%d", i), minutes: float64(10 + i),
				header: fmt.Sprintf("<m%d@example.org>", i), read: i%2 == 0}.row()
			rows[i].EmailID = fmt.Sprintf("e%d", i)
		}
		var err error
		ids8, err = f.s.UpsertMessages(ctx, f.inbox.ID, rows)
		f.must(err)
		for i, id := range ids8 {
			if m, ok := f.message(id); !ok || m.UID != uint32(i+1) {
				t.Fatalf("id %d is not uid %d: %+v", id, i+1, m)
			}
		}
		// A reply with another thread id, to a message of T, joins T; the same rows again add none.
		reply := msg{uid: 20, thread: "fresh", subject: "re", minutes: 30}.row()
		reply.MessageIDHeader, reply.References = "<r@example.org>", []string{"<m0@example.org>"}
		again, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{reply, rows[3]})
		f.must(err)
		if m, _ := f.message(again[0]); m.Thread != "T" {
			t.Fatalf("the reply is in thread %q", m.Thread)
		}
		if again[1] != ids8[3] {
			t.Fatalf("a message stored again took id %d, not %d", again[1], ids8[3])
		}
		if got, ok, err := f.s.MessageWithHeader(ctx, f.account.ID, "<m2@example.org>"); err != nil || !ok || got.ID != ids8[2] {
			t.Fatalf("found by Message-ID: %+v %v %v", got, ok, err)
		}
	}) {
		return
	}

	if !t.Run("lists are newest first, collapse a thread to its newest, filter and page", func(t *testing.T) {
		rows := f.list(ListQuery{Folder: f.inbox.ID})
		if len(rows) != 5 || rows[0].Subject != "re" {
			t.Fatalf("%d rows, newest %q", len(rows), rows[0].Subject)
		}
		for _, r := range rows {
			if r.Thread == "T" && r.ThreadCount != 5 {
				t.Fatalf("thread count %d", r.ThreadCount)
			}
		}
		if all := f.list(allInboxes); len(all) != 6 || all[0].Account != f.account.ID {
			t.Fatalf("all Inboxes: %d rows", len(all))
		}
		if unread := f.list(ListQuery{Folder: f.inbox.ID, Filter: FilterUnread}); len(unread) < 2 {
			t.Fatalf("%d unread", len(unread))
		}
		page, err := f.s.List(ctx, ListQuery{Folder: f.inbox.ID}, Cursor{}, 3)
		f.must(err)
		first := rowsOf(page)
		last := first[len(first)-1]
		page, err = f.s.List(ctx, ListQuery{Folder: f.inbox.ID}, Cursor{Date: last.Date, ID: last.ID}, 3)
		f.must(err)
		if len(first) != 3 || len(page) != 2 || rowsOf(page)[0].ID == first[0].ID {
			t.Fatalf("pages of %d and %d", len(first), len(page))
		}
		// The owner's sort of a sender is seen on the first page at once, the rest follows in pages.
		f.s.pool.BulkPage = 2
		placed, held, err := f.s.SortSender(ctx, "bo@example.org", model.InboxOther)
		f.must(err)
		if len(placed) == 0 || len(placed) > 3 || held < 8 {
			t.Fatalf("%d sorted at once of %d held", len(placed), held)
		}
		told := 0
		f.must(f.s.SortRest(ctx, "bo@example.org", model.InboxOther, func(p []Placed) { told += len(p) }))
		if told == 0 {
			t.Fatal("no group of the rest was told")
		}
		for _, id := range ids8 {
			if m, _ := f.message(id); m.InboxClass != model.InboxOther {
				t.Fatalf("message %d left in %s", id, m.InboxClass)
			}
		}
		if other := f.list(ListQuery{Folder: f.inbox.ID, Class: model.InboxOther}); len(other) != 5 {
			t.Fatalf("%d in Other", len(other))
		}
	}) {
		return
	}

	if !t.Run("a body, its parts and attachment names are held and list reads never walk them", func(t *testing.T) {
		raw := []byte("From: bo@example.org\r\n\r\nHär kommer din räkning för oktober.\r\n")
		f.must(f.s.SetBody(ctx, ids8[0], raw, BodyFacts{IndexText: "Här kommer din räkning för oktober.", Read: true}))
		if m, _ := f.message(ids8[0]); !m.HasBody || !m.IsRead {
			t.Fatalf("held mark: %+v", m)
		}
		if got, err := f.s.Body(ctx, ids8[0]); err != nil || string(got) != string(raw) {
			t.Fatalf("body %q %v", got, err)
		}
		f.must(f.s.SetParts(ctx, ids8[1], []Part{{Section: "1", Data: []byte("part")}}))
		if parts, err := f.s.Parts(ctx, ids8[1]); err != nil || len(parts) != 1 {
			t.Fatalf("parts %v %v", parts, err)
		}
		if hits := f.search("räkning"); len(hits) != 1 || hits[0].ID != ids8[0] {
			t.Fatalf("found %v", ids(hits))
		}
	}) {
		return
	}

	if !t.Run("flags set one by one and in bulk agree, and the unread count follows", func(t *testing.T) {
		unread := f.folder(f.inbox.ID).Unread
		f.must(f.s.UpdateFlags(ctx, ids8[1], true, true))
		if got := f.folder(f.inbox.ID).Unread; got != unread-1 {
			t.Fatalf("unread %d, was %d", got, unread)
		}
		if len(f.pending()) != 0 {
			t.Fatal("the server's own flags were queued")
		}
		held, err := f.s.FlagsOf(ctx, ids8[2:4])
		f.must(err)
		writes := map[model.MessageID]FlagWrite{}
		for id, h := range held {
			to := h
			to.Read, to.Flagged = true, !h.Flagged
			writes[id] = FlagWrite{Was: h, To: to}
		}
		f.must(f.s.SetHeldFlags(ctx, writes))
		for id := range writes {
			if m, _ := f.message(id); !m.IsRead || m.IsFlagged != writes[id].To.Flagged {
				t.Fatalf("%d: %+v", id, m)
			}
		}
		if total, err := f.s.UnreadCount(ctx, false); err != nil || total == 0 {
			t.Fatalf("unread count %d %v", total, err)
		}
	}) {
		return
	}

	if !t.Run("a move, a delete and an expunge show at once and wait in the queue", func(t *testing.T) {
		f.enqueue(model.Move(ids8[4], model.FolderArchive))
		f.enqueue(model.Delete(ids8[5]))
		f.enqueue(model.SetRead(ids8[6], true))
		if rows := f.list(ListQuery{Folder: f.archive.ID}); len(rows) != 1 || rows[0].ID != ids8[4] {
			t.Fatalf("archive %+v", rows)
		}
		if m, _ := f.message(ids8[5]); m.Folder != f.trash.ID {
			t.Fatalf("a deleted message is in folder %d", m.Folder)
		}
		p := f.pending()
		if len(p) != 3 || p[0].SourceUID != 5 || p[0].SourceFolder != f.inbox.ID {
			t.Fatalf("queue %+v", p)
		}
		if _, err := f.s.Enqueue(ctx, model.SetRead(999, true)); !errors.Is(err, ErrNoSuchMessage) {
			t.Fatalf("a change for no message: %v", err)
		}
		if got := f.enqueue(model.Move(ids8[7], model.FolderInbox)); got != 0 {
			t.Fatalf("a move to where it is queued %d", got)
		}
		away, err := f.s.MovedAwayUIDs(ctx, f.inbox.ID)
		f.must(err)
		if !away[5] {
			t.Fatalf("moved away %v", away)
		}
		f.must(f.s.RemoveMessages(ctx, f.inbox.ID, []uint32{1}))
		if _, ok := f.message(ids8[0]); ok {
			t.Fatal("an expunged message is still there")
		}
		if hits := f.search("räkning"); len(hits) != 0 {
			t.Fatalf("an expunged message is still found: %v", ids(hits))
		}
	}) {
		return
	}

	if !t.Run("the server settles a change, one fails and is dropped, a move gets its uid", func(t *testing.T) {
		p := f.pending()
		f.must(f.s.SettleMove(ctx, ids8[4], 77))
		if m, _ := f.message(ids8[4]); m.UID != 77 {
			t.Fatalf("uid %d", m.UID)
		}
		f.must(f.s.Complete(ctx, p[0].ID))
		n, err := f.s.Fail(ctx, p[1].ID, "refused")
		f.must(err)
		if n != 1 {
			t.Fatalf("failures %d", n)
		}
		if got := f.pending(); len(got) != 2 || got[0].Attempts != 1 {
			t.Fatalf("queue %+v", got)
		}
		f.must(f.s.Complete(ctx, p[1].ID))
		f.must(f.s.Complete(ctx, p[2].ID))
		if len(f.pending()) != 0 {
			t.Fatal("the queue is not empty")
		}
	}) {
		return
	}

	if !t.Run("the queue is read beside a write holding the gate, and an unreadable change is still dropped", func(t *testing.T) {
		// Reading what is waiting (Reset account's question asks it) never queues behind a long write.
		queued := f.enqueue(model.Delete(ids8[5]))
		held, release := make(chan struct{}), make(chan struct{})
		var once, closing sync.Once
		let := func() { closing.Do(func() { close(release) }) }
		t.Cleanup(let)
		f.s.WatchGate(func(e GateEvent) {
			if !e.Leave {
				once.Do(func() {
					close(held)
					<-release
				})
			}
		})
		t.Cleanup(func() { f.s.WatchGate(nil) })
		var writing sync.WaitGroup
		writing.Go(func() { f.must(f.s.UpdateFlags(ctx, ids8[6], true, false)) })
		wait.Recv(t, "a write holding the gate", held)
		read := make(chan []PendingAction, 1)
		go func() {
			p, err := f.s.Pending(ctx, f.account.ID, 100)
			f.must(err)
			read <- p
		}()
		if got := wait.Recv(t, "the queue read while the write holds the gate", read); len(got) != 1 || got[0].ID != queued {
			t.Fatalf("queue %+v", got)
		}
		let()
		wait.Returns(t, "the write done", writing.Wait)
		f.s.WatchGate(nil)

		_, err := f.s.db.ExecContext(ctx, `UPDATE pending_action SET action = '{"kind":"no such change"}' WHERE id = ?`, queued)
		f.must(err)
		if got := f.pending(); len(got) != 0 {
			t.Fatalf("an unreadable change is read as %+v", got)
		}
		var left int
		f.must(f.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_action WHERE id = ?`, queued).Scan(&left))
		if left != 0 {
			t.Fatal("the unreadable change stays in the queue")
		}
	}) {
		return
	}

	if !t.Run("a draft sent twice queues one send, and a sealed draft reads back whole", func(t *testing.T) {
		id, err := f.keep(Draft{Body: []byte("confirmed"), Then: model.ActionSend})
		f.must(err)
		if second := f.enqueue(model.Send(id)); second != 0 {
			t.Fatalf("a second send queued as %d", second)
		}
		row, _ := f.message(id)
		if _, err := f.keep(Draft{Row: row, Body: []byte("rewritten"), Then: model.ActionSaveDraft}); !errors.Is(err, ErrSendPending) {
			t.Fatalf("a draft with a queued send was written again: %v", err)
		}
		f.enqueue(model.Delete(id))
		if got := actions(f.pending()); !sameActions(got, []model.Action{model.Delete(id)}) {
			t.Fatalf("deleting a draft left %+v", got)
		}
		sealed, err := f.keep(Draft{Row: model.MessageRow{Thread: "d2", Subject: "Quokka plans", InboxClass: model.InboxFocused},
			Body: []byte("Subject: Quokka plans\r\n\r\nThe numbat text"), Facts: BodyFacts{Read: true, IndexText: "The numbat text"},
			Protection: encrypting(), Then: model.ActionSaveDraft})
		f.must(err)
		if got := f.stored(sealed); got.sealedBody == nil || len(got.body) != 0 || f.fileHolds("numbat") {
			t.Fatalf("a sealed draft held plain: %+v", got)
		}
		if body, err := f.s.Body(ctx, sealed); err != nil || string(body) != "Subject: Quokka plans\r\n\r\nThe numbat text" {
			t.Fatalf("read back %q %v", body, err)
		}
		opened := f.upsert(f.inbox.ID, msg{uid: 40, subject: "Encrypted message"})[0]
		f.setBody(opened, []byte("-----BEGIN PGP MESSAGE-----"), BodyFacts{Read: true, Protected: true, Decrypted: true,
			Subject: "Inner budget", Preview: "Secret", IndexText: "zebrafinch"})
		if got := f.stored(opened); got.sealedSubject == nil || got.sealedPreview == nil || f.fileHolds("zebrafinch") || f.fileHolds("Inner budget") {
			t.Fatalf("a decrypted message held plain: %+v", got)
		}
		if hits := f.search("zebrafinch"); len(hits) != 1 || hits[0].ID != opened {
			t.Fatalf("sealed mail found by its fingerprints: %v", ids(hits))
		}
	}) {
		return
	}

	if !t.Run("search finds words, prefixes and recipients, pages them, and forgets what is removed", func(t *testing.T) {
		f.s.searchRare = 20
		var rows []model.MessageRow
		for i := range 8 {
			r := msg{uid: uint32(100 + i), subject: fmt.Sprintf("Faktura nummer %d", i), minutes: float64(100 + i),
				to: []string{"recipient@example.org"}}.row()
			rows = append(rows, r)
		}
		rows[3].Subject = "Faktura quokkaphant"
		rows[3].To = []model.Address{{Email: "carol@example.org"}}
		found, err := f.s.UpsertMessages(ctx, f.archive.ID, rows)
		f.must(err)
		if got, err := f.s.Search(ctx, "", "faktura", SearchFilter{}, 3); err != nil || len(got) != 3 {
			t.Fatalf("a page of a common word: %d %v", len(got), err)
		}
		if got := f.search("quokkaphant"); len(got) != 1 || got[0].ID != found[3] {
			t.Fatalf("a rare word: %v", ids(got))
		}
		if got := f.search("quokka"); len(got) < 2 {
			t.Fatalf("a prefix found %d", len(got))
		}
		if got := f.search("f"); len(got) == 0 {
			t.Fatal("a one-character prefix found nothing")
		}
		if got := f.search("faktura:q"); len(got) != 1 || got[0].ID != found[3] {
			t.Fatalf("a word ending in a one-character term: %v", ids(got))
		}
		if got := f.search("faktura quokkaphant:faktura:co"); len(got) != 0 {
			t.Fatalf("a word of several terms ending in a short one found %v", ids(got))
		}
		if got := f.search("quokkaphant …"); len(got) != 1 || got[0].ID != found[3] {
			t.Fatalf("a word without letters or digits narrowed the search: %v", ids(got))
		}
		if got := f.search("quokkaphant\x00"); len(got) != 1 || got[0].ID != found[3] {
			t.Fatalf("a word holding a NUL: %v", ids(got))
		}
		if got := f.search("… --"); len(got) != 0 {
			t.Fatalf("a search of no words found %v", ids(got))
		}
		if got, err := f.s.FindMail(ctx, MailSearch{To: []string{"carol"}}, Cursor{}, 10); err != nil || len(got) != 1 || got[0].ID != found[3] {
			t.Fatalf("a to: fragment: %v %v", ids(got), err)
		}
		f.must(f.s.RemoveMessage(ctx, found[3]))
		if got := f.search("quokkaphant"); len(got) != 0 {
			t.Fatalf("a removed message is found: %v", ids(got))
		}
	}) {
		return
	}

	if !t.Run("blocked senders, rules, auto-replies, marks and unsubscribed lists are kept per account", func(t *testing.T) {
		a := string(f.account.ID)
		f.must(f.s.BlockSender(ctx, a, "Spam@Example.org", time.Unix(1_700_000_000, 0)))
		if list, err := f.s.BlockedSenders(ctx, a); err != nil || len(list) != 1 || list[0].Address != "spam@example.org" {
			t.Fatalf("blocked %+v %v", list, err)
		}
		f.must(f.s.SetRule(a, "send", RuleAlways))
		if r, _ := f.s.Rule(a, "send"); r != RuleAlways {
			t.Fatalf("rule %q", r)
		}
		if err := f.s.SetRule(a, "send", "sometimes"); err == nil {
			t.Fatal("a rule that does not exist was stored")
		}
		f.must(f.s.MarkUnsubscribed(ctx, a, "news.example.org", time.Unix(1_700_000_000, 0)))
		if got, _ := f.s.Unsubscribed(ctx, a, "news.example.org"); !got {
			t.Fatal("an unsubscribed list is not kept")
		}
		if got, _ := f.s.Unsubscribed(ctx, string(work.ID), "news.example.org"); got {
			t.Fatal("an unsubscribed list leaked to another account")
		}
		f.must(f.s.MarkNewest(ctx, f.account.ID, "alerts", minutes(1)))
		if has, _ := f.s.HasMark(ctx, f.account.ID, "alerts"); !has {
			t.Fatal("a notice mark is not kept")
		}
		f.must(f.s.QueueAutoReplies(ctx, a, model.AutoReplySetting{}))
		if _, queued, err := f.s.AutoReplyChange(ctx, a); err != nil || !queued {
			t.Fatalf("auto-reply change %v %v", queued, err)
		}
	}) {
		return
	}

	t.Run("an account is reset and removed with its rows, queue and lists", func(t *testing.T) {
		a := string(f.account.ID)
		f.enqueue(model.SetRead(f.upsert(f.inbox.ID, msg{uid: 90})[0], true))
		f.must(f.s.RemoveAccount(ctx, f.account.ID))
		if _, err := f.s.Account(ctx, f.account.ID); !errors.Is(err, ErrNoSuchAccount) {
			t.Fatalf("the account stayed: %v", err)
		}
		for _, q := range []string{`SELECT COUNT(*) FROM pending_action WHERE account = ?`, `SELECT COUNT(*) FROM message WHERE account = ?`,
			`SELECT COUNT(*) FROM unsubscribed WHERE account = ?`, `SELECT COUNT(*) FROM blocked_sender WHERE account = ?`} {
			if n := count(t, f.s, q, a); n != 0 {
				t.Fatalf("%d rows stayed: %s", n, q)
			}
		}
		if rows := f.list(allInboxes); len(rows) != 1 || rows[0].Account != work.ID {
			t.Fatalf("what is listed after: %d rows", len(rows))
		}
	})
}
