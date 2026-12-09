// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// TestFolderIndexReadsInBoundedPieces: a folder's span, a page of it, and the uids asked for, each
// read without the rest of the folder; a draft the server never numbered is in none of them.
func TestFolderIndexReadsInBoundedPieces(t *testing.T) {
	f := newFixture(t)
	if lo, hi, err := f.s.FolderSpan(ctx, f.inbox.ID); err != nil || lo != 0 || hi != 0 {
		t.Fatalf("empty span %d:%d %v", lo, hi, err)
	}
	ids := f.upsert(f.inbox.ID, msg{uid: 4}, msg{uid: 9}, msg{uid: 12}, msg{uid: 30}, msg{uid: 0, header: "<draft@example.org>"})
	f.upsert(f.sent.ID, msg{uid: 5})
	lo, hi, err := f.s.FolderSpan(ctx, f.inbox.ID)
	if err != nil || lo != 4 || hi != 30 {
		t.Errorf("span %d:%d %v", lo, hi, err)
	}
	page, err := f.s.FolderIndexRange(ctx, f.inbox.ID, 5, 30, 2)
	f.must(err)
	if got := slices.Sorted(maps.Keys(page)); !slices.Equal(got, []uint32{9, 12}) || page[9] != ids[1] {
		t.Errorf("page %v", page)
	}
	held, err := f.s.HeldUIDs(ctx, f.inbox.ID, []uint32{3, 4, 5, 30, 31})
	f.must(err)
	if got := slices.Sorted(maps.Keys(held)); !slices.Equal(got, []uint32{4, 30}) || held[30] != ids[3] {
		t.Errorf("held %v", held)
	}
}

// TestFlagsOfReadsWhatEachHolds: the flags of several messages in one read, one not held left out.
func TestFlagsOfReadsWhatEachHolds(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, read: true}, msg{uid: 2, flagged: true})
	got, err := f.s.FlagsOf(ctx, append(slices.Clone(ids), 99_999))
	f.must(err)
	if len(got) != 2 || !got[ids[0]].Read || got[ids[0]].Flagged || got[ids[1]].Read || !got[ids[1]].Flagged {
		t.Errorf("flags %+v", got)
	}
}

// TestSetHeldFlagsMatchesOneByOne: a page of flag changes written in one statement leaves the
// messages, their folder's unread count and its list as the same changes written one at a time.
func TestSetHeldFlagsMatchesOneByOne(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 9))
	for round := range 20 {
		one, batch := newFixture(t), newFixture(t)
		var ms []msg
		for i := range 30 {
			ms = append(ms, msg{uid: uint32(i + 1), thread: fmt.Sprintf("t%d", i%7), read: rnd.IntN(2) == 0,
				flagged: rnd.IntN(3) == 0, minutes: float64(i)})
		}
		oneIDs, batchIDs := one.upsert(one.inbox.ID, ms...), batch.upsert(batch.inbox.ID, ms...)
		held, err := batch.s.FlagsOf(ctx, batchIDs)
		batch.must(err)
		changes := map[model.MessageID]FlagWrite{}
		for i := range ms {
			if rnd.IntN(2) == 0 {
				continue
			}
			to := HeldFlags{Read: rnd.IntN(2) == 0, Flagged: rnd.IntN(2) == 0, Phishing: rnd.IntN(4) == 0}
			one.must(one.s.UpdateFlags(ctx, oneIDs[i], to.Read, to.Flagged))
			one.must(one.s.SetPhishing(ctx, oneIDs[i], to.Phishing))
			changes[batchIDs[i]] = FlagWrite{Was: held[batchIDs[i]], To: to}
		}
		batch.must(batch.s.SetHeldFlags(ctx, changes))

		a, err := one.s.FlagsOf(ctx, oneIDs)
		one.must(err)
		b, err := batch.s.FlagsOf(ctx, batchIDs)
		batch.must(err)
		for i := range oneIDs {
			if x, y := a[oneIDs[i]], b[batchIDs[i]]; x.Read != y.Read || x.Flagged != y.Flagged || x.Phishing != y.Phishing {
				t.Fatalf("round %d message %d: one by one %+v, in one %+v", round, i, x, y)
			}
		}
		x, err := one.s.UnreadCountIn(ctx, one.inbox.ID)
		one.must(err)
		y, err := batch.s.UnreadCountIn(ctx, batch.inbox.ID)
		batch.must(err)
		if x != y {
			t.Fatalf("round %d: unread %d one by one, %d in one", round, x, y)
		}
		if p, q := listShape(t, one), listShape(t, batch); !slices.Equal(p, q) {
			t.Fatalf("round %d: list %v one by one, %v in one", round, p, q)
		}
	}
}

// listShape is the Inbox's list as subjects, read and flagged marks and thread counts.
func listShape(t *testing.T, f *fixture) []string {
	t.Helper()
	rows, err := f.s.List(ctx, ListQuery{Folder: f.inbox.ID}, Cursor{}, 100)
	f.must(err)
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%d %v %v %d", r.Row.UID, r.Row.IsRead, r.Row.IsFlagged, r.Row.ThreadCount))
	}
	return out
}

// TestSetHeldFlagsKeepsAChangeMadeAfterTheRead: a page's marks are written only where the server's
// differ from what was read, and only while the message still holds what was read, so the owner's
// mark made between the read and the write stays.
func TestSetHeldFlagsKeepsAChangeMadeAfterTheRead(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	was, err := f.s.FlagsOf(ctx, ids)
	f.must(err)
	// Meanwhile the owner reads the first and reports the second as phishing.
	f.must(f.s.UpdateFlags(ctx, ids[0], true, false))
	f.must(f.s.SetPhishing(ctx, ids[1], true))
	// The page: the first flagged on the server, its read mark as read; the second as read.
	f.must(f.s.SetHeldFlags(ctx, map[model.MessageID]FlagWrite{
		ids[0]: {Was: was[ids[0]], To: HeldFlags{Flagged: true}},
		ids[1]: {Was: was[ids[1]], To: HeldFlags{Read: true}},
	}))
	got, err := f.s.FlagsOf(ctx, ids)
	f.must(err)
	if first := got[ids[0]]; !first.Read || !first.Flagged {
		t.Errorf("first: %+v, want the owner's read and the server's flag", first)
	}
	if second := got[ids[1]]; !second.Phishing || !second.Read {
		t.Errorf("second: %+v, want the phishing mark kept and the server's read", second)
	}
}
