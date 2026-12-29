// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The owner's changes are kept in a queue and shown at once, then settled or failed against what
// the server holds; folder edits join the queue in the order made; the prefetch plan follows.
func TestTheQueueAndFolderEdits(t *testing.T) {
	f := newFixture(t)
	mail := f.upsert(f.inbox.ID, manyMsgs(1, 5)...)

	if !t.Run("a move, a delete and flag changes wait in order and show at once", func(t *testing.T) {
		f.enqueue(model.SetRead(mail[0], true))
		f.enqueue(model.SetFlagged(mail[1], true))
		f.enqueue(model.Move(mail[2], model.FolderArchive))
		f.enqueue(model.Move(mail[3], model.FolderTrash))
		f.enqueue(model.Delete(mail[3]))
		want := []model.Action{model.SetRead(mail[0], true), model.SetFlagged(mail[1], true), model.Move(mail[2], model.FolderArchive),
			model.Move(mail[3], model.FolderTrash), model.Delete(mail[3])}
		if got := actions(f.pending()); !sameActions(got, want) {
			t.Fatalf("queued %+v", got)
		}
		if m, _ := f.message(mail[0]); !m.IsRead {
			t.Fatal("a flag change is not shown")
		}
		if _, ok := f.message(mail[3]); ok {
			t.Fatal("a deleted message is still shown")
		}
		if q := f.pending()[2]; q.SourceFolder != f.inbox.ID || q.SourceUID != 3 {
			t.Fatalf("a move forgot where it came from: %+v", q)
		}
		f.done()
	}) {
		return
	}

	if !t.Run("changes made together leave what one by one leaves", func(t *testing.T) {
		together := newPeopleStore(t, 40, 40)
		filled(t, together.s)
		alone := twin(t, together.s)
		changes := ownersChanges(t, together, 6)
		queued, err := together.s.EnqueueAll(ctx, changes)
		f.must(err)
		for i, a := range changes {
			id, err := alone.Enqueue(ctx, a)
			f.must(err)
			if (id == 0) != (queued[i] == 0) {
				t.Fatalf("change %d (%s): queued %v together, %v alone", i, a.Kind, queued[i] != 0, id != 0)
			}
		}
		for _, q := range []string{keptMessages, keptConversations, keptFolders, keptPeople, keptPersonMessages, keptQueue} {
			if want, got := lines(t, alone, q), lines(t, together.s, q); !slices.Equal(want, got) {
				t.Fatalf("made together differs from one by one:\n%s", difference(want, got))
			}
		}
		sameAsRecount(t, together.s, "together")
		// A batch is made whole or not at all, and goes on past a change with nothing to do.
		a := f.upsert(f.inbox.ID, msg{uid: 50}, msg{uid: 51})
		if _, err := f.s.EnqueueAll(ctx, []model.Action{model.SetRead(a[0], true), model.SetRead(999, true)}); !errors.Is(err, ErrNoSuchMessage) {
			t.Fatalf("a batch with a message that is not there: %v", err)
		}
		if m, _ := f.message(a[0]); m.IsRead || len(f.pending()) != 0 {
			t.Fatal("half a batch was kept")
		}
		got, err := f.s.EnqueueAll(ctx, []model.Action{model.Move(a[0], model.FolderInbox), model.SetRead(a[1], true)})
		f.must(err)
		if got[0] != 0 || got[1] == 0 {
			t.Fatalf("queued %v", got)
		}
		f.done()
	}) {
		return
	}

	if !t.Run("a change that fails is counted, then discarded and the server's state is back", func(t *testing.T) {
		id := f.upsert(f.inbox.ID, msg{uid: 60})[0]
		f.enqueue(model.SetFlagged(id, true))
		q := f.pending()[0]
		for want := 1; want <= 2; want++ {
			n, err := f.s.Fail(ctx, q.ID, "refused")
			f.must(err)
			if n != want {
				t.Fatalf("failure %d counted as %d", want, n)
			}
		}
		if got := f.pending(); len(got) != 1 || got[0].Attempts != 2 || got[0].Code != "refused" {
			t.Fatalf("queued %+v", got)
		}
		f.must(f.s.UpdateFlags(ctx, id, false, false))
		f.must(f.s.Complete(ctx, q.ID))
		if m, _ := f.message(id); m.IsFlagged {
			t.Fatal("the server's version did not come back")
		}
		if got := f.pending(); len(got) != 0 {
			t.Fatalf("a discarded change stayed: %+v", got)
		}
	}) {
		return
	}

	if !t.Run("folder edits queue in order, and undo and restore bring folders back", func(t *testing.T) {
		work := f.create("Work", nil)
		home, err := f.s.CreateFolder(ctx, f.account.ID, "Home", "Home", nil, "")
		f.must(err)
		renamed, err := f.s.RenameFolder(ctx, work.ID, "Jobs", "Jobs", nil, "")
		f.must(err)
		if renamed.ID != work.ID || renamed.Path != "Jobs" {
			t.Fatalf("renamed %+v", renamed)
		}
		f.must(f.s.DeleteFolder(ctx, home.ID))
		var kinds []model.ActionKind
		for _, p := range f.pending() {
			kinds = append(kinds, p.Action.Kind)
		}
		if want := []model.ActionKind{model.ActionCreateFolder, model.ActionCreateFolder, model.ActionRenameFolder, model.ActionDeleteFolder}; !slices.Equal(kinds, want) {
			t.Fatalf("queued %v", kinds)
		}
		for _, bad := range []string{"", "Work/2026"} {
			if _, err := f.s.CreateFolder(ctx, f.account.ID, bad, bad, nil, ""); !errors.Is(err, ErrFolderName) {
				t.Fatalf("%q: %v", bad, err)
			}
		}
		if _, err := f.s.CreateFolder(ctx, f.account.ID, "Archive", "Archive", nil, ""); !errors.Is(err, ErrFolderTaken) {
			t.Fatalf("a sibling's name: %v", err)
		}
		f.done()
		year := f.create("2026", &work.ID)
		f.done()
		if year.Path != "Jobs/2026" {
			t.Fatalf("under Jobs: %q", year.Path)
		}
		for _, under := range []model.FolderID{work.ID, year.ID} {
			if _, err := f.s.RenameFolder(ctx, work.ID, "Jobs", "Jobs", ptr(under), ""); !errors.Is(err, ErrFolderParent) {
				t.Fatalf("under %d: %v", under, err)
			}
		}
		// A folder created and refused gives its mail back; a rename refused takes the old path back.
		moved := f.upsert(f.inbox.ID, msg{uid: 70})[0]
		box := f.create("Box", nil)
		created := f.pending()[0].ID
		f.enqueue(model.MoveTo(moved, box.ID))
		f.must(f.s.UndoFolderCreate(ctx, box.ID, created, nil))
		if row, _ := f.message(moved); row.Folder != f.inbox.ID || row.UID != 70 || len(f.pending()) != 0 {
			t.Fatalf("not back in the Inbox: %+v", row)
		}
		_, err = f.s.RenameFolder(ctx, work.ID, "Work", "Work", nil, "")
		f.must(err)
		f.must(f.s.UndoFolderRename(ctx, work.ID, "Jobs", "Work", "Jobs", f.pending()[0].ID, nil))
		if got := f.folder(year.ID); got.Path != "Jobs/2026" || f.folder(work.ID).Path != "Jobs" {
			t.Fatalf("after undo: %q", got.Path)
		}
		// A delete takes the subtree and its mail, and a restore brings the folders back.
		kept := f.upsert(year.ID, msg{uid: 1, subject: "Budget"})
		f.must(f.s.DeleteFolder(ctx, work.ID))
		if _, ok := f.message(kept[0]); ok || len(f.search("Budget")) != 0 {
			t.Fatal("the subfolder's mail stays")
		}
		deleted := f.pending()[0]
		f.must(f.s.RestoreFolders(ctx, f.account.ID, deleted.Action.Paths, nil, deleted.ID, nil))
		if got, err := f.s.Folder(ctx, work.ID); err != nil || got.Path != "Jobs" {
			t.Fatalf("restored %+v %v", got, err)
		}
	}) {
		return
	}

	if !t.Run("the journal keeps its newest entries, pages back and replays", func(t *testing.T) {
		id := model.NewAccountID()
		for i := range 6 {
			e := JournalEntry{Time: journalStart.Add(time.Duration(i) * time.Minute), Account: id, Area: "mail", Code: "imap.net.timeout",
				Class: []model.FailureClass{model.FailurePassing, model.FailureRefused}[i%2]}
			if _, err := f.s.AddJournalEntry(ctx, e, 4, journalStart.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		all, err := f.s.JournalEntries(ctx, journalStart.Add(time.Minute), 0, 100)
		f.must(err)
		if len(all) != 4 || !all[0].Time.Equal(journalStart.Add(5*time.Minute)) || all[0].Class != model.FailureRefused {
			t.Fatalf("entries %+v", all)
		}
		page, err := f.s.JournalEntries(ctx, journalStart.Add(time.Minute), all[1].ID, 2)
		f.must(err)
		if len(page) != 2 || page[0].ID != all[2].ID {
			t.Fatalf("page %+v", page)
		}
		if _, err := f.s.AddJournalEntry(ctx, JournalEntry{Time: journalStart.Add(time.Hour), Account: id, Area: "send"}, 10, journalStart.Add(30*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if n := journalRows(t, f.s); n != 1 {
			t.Fatalf("%d rows kept past the age, want 1", n)
		}
	}) {
		return
	}

	t.Run("the prefetch plan fetches the Inbox newest first, drops the oldest, and refuses a number out of its range", func(t *testing.T) {
		g := newFixture(t)
		inbox := g.upsert(g.inbox.ID, msg{uid: 1, minutes: 10, read: true}, msg{uid: 2, minutes: 20}, msg{uid: 3, minutes: 30},
			msg{uid: 4, minutes: 1}, msg{uid: 5, minutes: 50})
		archive := g.upsert(g.archive.ID, msg{uid: 1, minutes: 60}, msg{uid: 2, minutes: 15})
		g.must(g.s.SetBody(ctx, inbox[4], []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
		g.must(g.s.SetBody(ctx, inbox[0], []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
		got, err := g.s.BodiesToFetch(ctx, g.account.ID, minutes(5), minutes(5), 10, nil, 10)
		g.must(err)
		if want := []model.MessageID{inbox[2], inbox[1], archive[0], archive[1]}; !slices.Equal(got, want) {
			t.Fatalf("to fetch %v, want %v", got, want)
		}
		rule := DropRule{Before: minutes(40), Now: minutes(1000), Accounts: []model.AccountID{g.account.ID}, Spared: minutes(90)}
		if _, ok, err := g.s.DropOldestBody(ctx, rule); err != nil || !ok {
			t.Fatalf("drop: %v %v", ok, err)
		}
		if got, _ := g.s.BodiesToFetch(ctx, g.account.ID, minutes(5), minutes(5), 10, nil, 10); slices.Contains(got, inbox[0]) {
			t.Fatal("a body let go of was fetched ahead again")
		}
		g.must(g.s.SetDeviceSyncWindowDays(ctx, 30))
		for _, days := range []int{0, -1, MaxSyncWindowDays + 1} {
			if err := g.s.SetDeviceSyncWindowDays(ctx, days); !errors.Is(err, ErrSettingOutOfRange) {
				t.Fatalf("%d days: %v", days, err)
			}
		}
		g.must(g.s.SetDeviceFetchAheadMessageMB(ctx, 25))
		g.must(g.s.MarkUnfitAhead(ctx, inbox[2], minutes(1000)))
		g.must(g.s.SetDeviceFetchAheadMessageMB(ctx, 25))
		fetchable := func() bool {
			got, err := g.s.BodiesToFetch(ctx, g.account.ID, minutes(0), minutes(50), 25, nil, 10)
			g.must(err)
			return slices.Contains(got, inbox[2])
		}
		if fetchable() {
			t.Fatal("a setting set to its own value cleared a mark")
		}
		g.must(g.s.SetDeviceFetchAheadMessageMB(ctx, 50))
		if !fetchable() {
			t.Fatal("another value kept the mark")
		}
	})
}
