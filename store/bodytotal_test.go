// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// heldSum is what every body held comes to, summed row by row: what BodyBytes answers.
func (f *fixture) heldSum() int64 {
	f.t.Helper()
	var n int64
	f.must(f.s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(`+bodyBytesOf("message")+`), 0) FROM message
		WHERE body IS NOT NULL`).Scan(&n))
	return n
}

// What the bodies held come to stays what they sum to through every way a body comes and goes:
// kept alone or in a group with its twins, kept again, let go of to make room, its message removed,
// its account removed.
func TestTheBodiesHeldAreCountedThroughEveryChange(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Bo", "bo@example.org", 1)
	r := rand.New(rand.NewPCG(237, 1))
	var ids []model.MessageID
	for i := range 40 {
		folder := f.inbox.ID
		if i%3 == 0 {
			folder = f.archive.ID
		}
		if i%5 == 0 {
			folder = f.folderOf(other.ID, model.FolderInbox).ID
		}
		ids = append(ids, f.upsert(folder, msg{uid: uint32(100 + i), minutes: float64(i), emailID: "gm:" + string(rune('a'+i%7))})...)
	}
	body := func() []byte {
		return append([]byte("From: bo@example.org\r\n\r\n"), bytes.Repeat([]byte("x"), 1+r.IntN(5000))...)
	}
	check := func(step string) {
		t.Helper()
		got, err := f.s.BodyBytes(ctx)
		f.must(err)
		if want := f.heldSum(); got != want {
			t.Fatalf("after %s: the bodies held come to %d, they sum to %d", step, got, want)
		}
	}
	check("nothing held")
	for i, id := range ids[:20] {
		f.must(f.s.SetBody(ctx, id, body(), BodyFacts{Read: true, IndexText: "x"}))
		if i%4 == 0 {
			f.must(f.s.SetBody(ctx, id, body(), BodyFacts{Read: true, IndexText: "x"}))
		}
	}
	check("bodies kept and kept again")
	var group []BodyWrite
	for _, id := range ids[20:] {
		group = append(group, BodyWrite{ID: id, Raw: body(), Facts: BodyFacts{Read: true, IndexText: "x"}})
	}
	_, err := f.s.SetBodiesWritten(ctx, group)
	f.must(err)
	check("a group with its twins")
	rule := DropRule{Before: minutes(1000), Now: minutes(1000), Accounts: []model.AccountID{f.account.ID, other.ID}, Spared: minutes(0)}
	for range 5 {
		_, _, err := f.s.DropOldestBody(ctx, rule)
		f.must(err)
	}
	check("bodies let go of")
	for _, id := range ids[:6] {
		f.must(f.s.RemoveMessage(ctx, id))
	}
	check("messages removed")
	f.must(f.s.RemoveAccount(ctx, other.ID))
	check("an account removed")
}
