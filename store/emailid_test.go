// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// One mail in two folders (Gmail's Inbox and All Mail) is one row in its conversation: the copy
// outside the archive.
func TestThreadShowsOneCopyPerEmailID(t *testing.T) {
	f := newFixture(t)
	inInbox := f.upsert(f.inbox.ID, msg{uid: 1, thread: "t", emailID: "gm:1"})[0]
	f.upsert(f.archive.ID, msg{uid: 7, thread: "t", emailID: "gm:1"}, msg{uid: 8, thread: "t", minutes: 1})
	f.upsert(f.sent.ID, msg{uid: 3, thread: "t", minutes: 2})
	rows, err := f.s.Thread(ctx, f.account.ID, "t", 0)
	f.must(err)
	if len(rows) != 3 || rows[0].ID != inInbox || rows[0].ThreadCount != 3 {
		t.Fatalf("thread %+v", rows)
	}
}

// Search finds one mail once, though it is in two folders.
func TestSearchShowsOneCopyPerEmailID(t *testing.T) {
	f := newFixture(t)
	inInbox := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Kvitto", emailID: "gm:1"})[0]
	f.upsert(f.archive.ID, msg{uid: 7, subject: "Kvitto", emailID: "gm:1"}, msg{uid: 8, subject: "Kvitto igen"})
	got := f.search("kvitto")
	if len(got) != 2 || !(got[0].ID == inInbox || got[1].ID == inInbox) {
		t.Fatalf("found %+v", got)
	}
}

// A mail kept again without its id keeps the one it had.
func TestAnUpsertWithoutAnEmailIDKeepsIt(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, thread: "t", emailID: "gm:1"})
	f.upsert(f.archive.ID, msg{uid: 7, thread: "t", emailID: "gm:1"})
	f.upsert(f.archive.ID, msg{uid: 7, thread: "t"})
	rows, err := f.s.Thread(ctx, f.account.ID, "t", 0)
	f.must(err)
	if len(rows) != 1 || rows[0].Folder != f.inbox.ID {
		t.Fatalf("thread %+v", rows)
	}
}

// #140: a thread is named in each folder by its first message there, and opened by such a name it
// holds that folder's copy of a mail kept in several (a Gmail label's, not the Inbox's). A change
// names the thread in every folder holding it, so every list showing it hears of the change.
func TestAThreadIsNamedInEachFolderByItsFirstThere(t *testing.T) {
	f := newFixture(t)
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, thread: "t", emailID: "gm:1"}, msg{uid: 2, thread: "t", emailID: "gm:2", minutes: 1})
	label := f.upsert(f.sent.ID, msg{uid: 1, thread: "t", emailID: "gm:1"}, msg{uid: 2, thread: "t", emailID: "gm:2", minutes: 1})
	for folder, want := range map[model.FolderID]model.MessageID{f.inbox.ID: inbox[0], f.sent.ID: label[0]} {
		first, err := f.s.ThreadFirst(ctx, f.account.ID, "t", folder)
		f.must(err)
		if first != want {
			t.Errorf("first in %d: %d, want %d", folder, first, want)
		}
	}
	for _, c := range []struct {
		folder model.FolderID
		want   []model.MessageID
	}{{f.sent.ID, label}, {f.inbox.ID, inbox}, {0, inbox}} {
		rows, err := f.s.Thread(ctx, f.account.ID, "t", c.folder)
		f.must(err)
		var got []model.MessageID
		for _, r := range rows {
			got = append(got, r.ID)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("thread from %d: %v, want %v", c.folder, got, c.want)
		}
	}
	named, err := f.s.ThreadsOf(ctx, []model.MessageID{inbox[1]})
	f.must(err)
	if want := []model.MessageID{inbox[0], label[0]}; !slices.Equal(named, want) {
		t.Errorf("threads of %v, want %v", named, want)
	}
	leaving, err := f.s.ThreadsLeaving(ctx, []model.MessageID{label[0]})
	f.must(err)
	if want := []model.MessageID{inbox[0], label[0], label[1]}; !slices.Equal(leaving, want) {
		t.Errorf("threads leaving %v, want %v", leaving, want)
	}
}

// An id read is kept only while the folder is numbered as it was when read: a renumbered
// folder's uids name other mail.
func TestEmailIDsAreKeptOnlyInTheNumberingTheyWereReadIn(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderState(ctx, f.sent.ID, 5, 0))
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Kvitto", emailID: "gm:1"})
	f.upsert(f.sent.ID, msg{uid: 3, subject: "Kvitto"})
	f.must(f.s.SetEmailIDs(ctx, f.sent.ID, 4, map[uint32]string{3: "gm:1"}))
	if got := f.search("kvitto"); len(got) != 2 {
		t.Fatalf("kept in another numbering: %+v", got)
	}
	f.must(f.s.SetEmailIDs(ctx, f.sent.ID, 5, map[uint32]string{3: "gm:1"}))
	if got := f.search("kvitto"); len(got) != 1 {
		t.Fatalf("found %+v", got)
	}
}

// The copies a found mail could pair with are the account's numbered copies of the same
// Message-ID held without an id across folders, by folder; a found mail without an id of its own
// (a server that gives none) pairs with nothing.
func TestUnpairedCopiesAreTheSameMailsHeldWithoutAnID(t *testing.T) {
	f := newFixture(t)
	found := f.upsert(f.archive.ID, msg{uid: 7, header: "a@example.org", emailID: "gm:1"},
		msg{uid: 8, header: "b@example.org"}, msg{uid: 9, header: "c@example.org", emailID: "gm:3"})
	f.upsert(f.sent.ID, msg{uid: 3, header: "a@example.org"}, msg{uid: 4, header: "b@example.org"},
		msg{uid: 5, header: "c@example.org", emailID: "gm:3"}, msg{uid: 6, header: "d@example.org"})
	f.upsert(f.inbox.ID, msg{uid: 0, header: "a@example.org"})
	got, err := f.s.UnpairedCopies(ctx, found)
	f.must(err)
	if len(got) != 1 || got[0].Folder != f.sent.ID || !slices.Equal(got[0].UIDs, []uint32{3}) {
		t.Errorf("unpaired %+v", got)
	}
}

// A folder's numbering is taken only while it has none: a sync that numbered it meanwhile keeps
// its numbering and its mod-sequence.
func TestAUIDValidityIsAdoptedOnlyByAFolderWithoutOne(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderState(ctx, f.sent.ID, 0, 0))
	adopted, err := f.s.AdoptUIDValidity(ctx, f.sent.ID, 9)
	f.must(err)
	if !adopted {
		t.Fatal("not adopted")
	}
	f.must(f.s.SetFolderState(ctx, f.sent.ID, 9, 77))
	adopted, err = f.s.AdoptUIDValidity(ctx, f.sent.ID, 10)
	f.must(err)
	held, err := f.s.Folder(ctx, f.sent.ID)
	f.must(err)
	if adopted || held.UIDValidity != 9 || held.HighestModSeq != 77 {
		t.Errorf("adopted %v, held %+v", adopted, held)
	}
}
