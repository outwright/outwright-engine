// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// manyFrom is n messages from bo, numbered from uid 1.
func manyFrom(n int) []msg {
	out := make([]msg, n)
	for i := range out {
		out[i] = msg{uid: uint32(i + 1), from: "bo@example.org"}
	}
	return out
}

// count is the answer of a count query.
func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	f.must(f.s.db.QueryRowContext(ctx, query, args...).Scan(&n))
	return n
}

// leftAtLastWrite is how many messages query counted as the last write of op began.
func (f *fixture) leftAtLastWrite(op, query string, args ...any) func() int {
	f.t.Helper()
	last := -1
	f.s.WatchGate(func(e GateEvent) {
		if e.Op == op && !e.Leave {
			last = f.count(query, args...)
		}
	})
	f.t.Cleanup(func() { f.s.WatchGate(nil) })
	return func() int { return last }
}

// Removing an account with more mail than one page of the removal reads removes all of it, and
// the people its mail counted go with it.
func TestRemovingAnAccountRemovesMoreThanOnePage(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	other := f.addAccount("Eva", "eva@example.org", 1)
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, from: "bo@example.org"})
	f.upsert(f.inbox.ID, manyFrom(23)...)
	if n := f.count(`SELECT received FROM person WHERE address = 'bo@example.org'`); n != 24 {
		t.Fatalf("the sender's mail counted %d, want 24: the test proves nothing", n)
	}
	left := f.leftAtLastWrite("remove account", `SELECT count(*) FROM message WHERE account = ?`, string(f.account.ID))
	f.must(f.s.RemoveAccount(ctx, f.account.ID))
	if n := left(); n != 0 {
		t.Errorf("the last write removed %d messages at once", n)
	}
	if n := f.count(`SELECT count(*) FROM message WHERE account = ?`, string(f.account.ID)); n != 0 {
		t.Errorf("%d messages left", n)
	}
	if n := f.count(`SELECT received FROM person WHERE address = 'bo@example.org'`); n != 1 {
		t.Errorf("the sender's mail counted %d, want the other account's 1", n)
	}
}

// Deleting a folder with more mail than one page reads deletes all of it, and its people with it.
func TestDeletingAFolderDeletesMoreThanOnePage(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	work := f.create("Work", nil)
	f.done()
	f.upsert(work.ID, manyFrom(23)...)
	left := f.leftAtLastWrite("delete folder", `SELECT count(*) FROM message WHERE folder = ?`, int64(work.ID))
	f.must(f.s.DeleteFolder(ctx, work.ID))
	if n := left(); n != 0 {
		t.Errorf("the last write deleted %d messages at once", n)
	}
	if n := f.count(`SELECT count(*) FROM message`); n != 0 {
		t.Errorf("%d messages left", n)
	}
	if n := f.count(`SELECT count(*) FROM person WHERE address = 'bo@example.org'`); n != 0 {
		t.Errorf("the sender is still counted (%d rows)", n)
	}
}

// A folder gone from the server takes all its mail with it, however much, and its people.
func TestAGoneFolderDropsMoreThanOnePage(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	sent := make([]msg, 23)
	for i := range sent {
		sent[i] = msg{uid: uint32(i + 1), from: "anna@example.org", to: []string{"bo@example.org"}}
	}
	f.upsert(f.sent.ID, sent...)
	f.upsert(f.inbox.ID, msg{uid: 1, from: "anna@example.org", to: []string{"bo@example.org"}})
	if n := f.count(`SELECT sent FROM person WHERE address = 'bo@example.org'`); n != 23 {
		t.Fatalf("the mail to bo counted %d, want 23: the test proves nothing", n)
	}
	var keep []model.Folder
	for _, k := range standardFolders(f.account.ID) {
		if k.Kind != model.FolderSent {
			keep = append(keep, k)
		}
	}
	left := f.leftAtLastWrite("replace folders", `SELECT count(*) FROM message WHERE folder = ?`, int64(f.sent.ID))
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, keep))
	if n := left(); n != 0 {
		t.Errorf("the last write dropped %d messages at once", n)
	}
	if n := f.count(`SELECT count(*) FROM message WHERE folder = ?`, int64(f.sent.ID)); n != 0 {
		t.Errorf("%d messages left", n)
	}
	if n := f.count(`SELECT sent FROM person WHERE address = 'bo@example.org'`); n != 0 {
		t.Errorf("the mail to bo still counts %d sent", n)
	}
}

// A renumbered folder drops all its numbered mail, however much, in groups before the last write.
func TestARenumberedFolderDropsMoreThanOnePageInGroups(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	f.upsert(f.inbox.ID, manyFrom(23)...)
	left := f.leftAtLastWrite("drop folder messages", `SELECT count(*) FROM message WHERE folder = ?`, int64(f.inbox.ID))
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 2))
	if n := f.count(`SELECT count(*) FROM message`); n != 0 {
		t.Errorf("%d messages left", n)
	}
	if n := left(); n != 0 {
		t.Errorf("the last write dropped %d messages at once", n)
	}
}

// Removing an account tells how far it has got: the account's messages, counted up page after
// page from none to all of them, never going back.
func TestRemovingAnAccountTellsHowFarItHasGot(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	other := f.addAccount("Eva", "eva@example.org", 1)
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, from: "bo@example.org"})
	f.upsert(f.inbox.ID, manyFrom(23)...)
	type step struct{ done, total int }
	var told []step
	f.must(f.s.RemoveAccountTelling(ctx, f.account.ID, func(done, total int) { told = append(told, step{done, total}) }))
	if len(told) < 2 {
		t.Fatalf("told %v, want the start and a step at least", told)
	}
	if first := told[0]; first != (step{0, 23}) {
		t.Errorf("first told %+v, want none of 23 done", first)
	}
	if last := told[len(told)-1]; last != (step{23, 23}) {
		t.Errorf("last told %+v, want all 23 done", last)
	}
	for i := 1; i < len(told); i++ {
		if told[i].done < told[i-1].done {
			t.Errorf("went back from %+v to %+v", told[i-1], told[i])
		}
	}
}

// Mail that leaves the account while it is removed (a sync's expunge) is not waited for: the last
// it tells is all deleted.
func TestRemovingAnAccountEndsDoneWhenMailLeftMeanwhile(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 5)
	f.upsert(f.inbox.ID, manyFrom(23)...)
	type step struct{ done, total int }
	var told []step
	f.must(f.s.RemoveAccountTelling(ctx, f.account.ID, func(done, total int) {
		if len(told) == 0 {
			_, err := f.s.db.ExecContext(ctx, `DELETE FROM message WHERE account = ? AND uid > 20`, string(f.account.ID))
			f.must(err)
		}
		told = append(told, step{done, total})
	}))
	if last := told[len(told)-1]; last != (step{20, 20}) {
		t.Errorf("last told %+v, want all 20 left deleted", last)
	}
}
