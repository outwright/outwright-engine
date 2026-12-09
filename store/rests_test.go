// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// withBulkPage makes one page of a rest's read n rows for the test.
func withBulkPage(t *testing.T, n int) {
	t.Helper()
	was := bulkPage
	bulkPage = n
	t.Cleanup(func() { bulkPage = was })
}

// The rest of a sender's sort over more mail than one page of it reads sorts every message.
func TestASortsRestSortsMoreThanOnePage(t *testing.T) {
	f := newFixture(t)
	withBulkPage(t, 7)
	var rows []msg
	for i := range FirstPage + 30 {
		rows = append(rows, msg{uid: uint32(i + 1), from: "bo@example.org"})
	}
	ids := f.upsert(f.inbox.ID, rows...)
	if _, _, err := f.s.SortSender(ctx, "bo@example.org", model.InboxOther); err != nil {
		t.Fatal(err)
	}
	told := 0
	f.must(f.s.SortRest(ctx, "bo@example.org", model.InboxOther, func(p []Placed) { told += len(p) }))
	for _, id := range ids {
		if m, _ := f.message(id); m.InboxClass != model.InboxOther {
			t.Fatalf("message %d left in %s", id, m.InboxClass)
		}
	}
	if told == 0 {
		t.Error("no group of the rest was told")
	}
}

// The unread mail held when mark all read answered is read in pages below a bound, every one of
// them, and none that came after.
func TestUnreadHeldReadsBelowTheBound(t *testing.T) {
	f := newFixture(t)
	var rows []msg
	for i := range 20 {
		rows = append(rows, msg{uid: uint32(i + 1)})
	}
	ids := f.upsert(f.inbox.ID, rows...)
	held := ids[14]
	var got []model.MessageID
	below := held + 1
	for {
		page, err := f.s.UnreadHeld(ctx, f.inbox.ID, below, 4)
		f.must(err)
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
		below = page[len(page)-1]
	}
	if len(got) != 15 {
		t.Fatalf("got %d messages, want the 15 held", len(got))
	}
	for _, id := range got {
		if id > held {
			t.Fatalf("message %d came after the bound", id)
		}
	}
	every, err := f.s.UnreadHeld(ctx, 0, held+1, 100)
	f.must(err)
	if len(every) != 15 {
		t.Fatalf("every Inbox: got %d, want 15", len(every))
	}
}

// A rest owed is kept until it is paid, across a reopen.
func TestAnOwedRestIsKeptUntilPaid(t *testing.T) {
	f := newFixture(t)
	read := Rest{Kind: RestRead, Folder: f.inbox.ID, Held: 42}
	sort := Rest{Kind: RestSort, Sender: "bo@example.org", Class: model.InboxOther}
	readID, err := f.s.OweRest(ctx, read)
	f.must(err)
	_, err = f.s.OweRest(ctx, sort)
	f.must(err)
	f.must(f.s.Close())
	f.s = openConns(t, f.path, 1)
	owed, err := f.s.OwedRests(ctx)
	f.must(err)
	if len(owed) != 2 || owed[0].Kind != RestRead || owed[0].Folder != f.inbox.ID || owed[0].Held != 42 ||
		owed[1].Kind != RestSort || owed[1].Sender != "bo@example.org" || owed[1].Class != model.InboxOther {
		t.Fatalf("got %+v", owed)
	}
	f.must(f.s.RestPaid(ctx, readID))
	owed, err = f.s.OwedRests(ctx)
	f.must(err)
	if len(owed) != 1 || owed[0].Kind != RestSort {
		t.Fatalf("after paying: %+v", owed)
	}
}
