// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
	"time"
)

// now is the time the marks are set in these tests: the messages' dates are around it.
var markTime = minutes(0)

func uidsOf(f *fixture, kind string, now time.Time) []uint32 {
	f.t.Helper()
	rows, err := f.s.ClaimNewInbox(ctx, f.account.ID, kind, now)
	f.must(err)
	var out []uint32
	for _, r := range rows {
		out = append(out, r.UID)
	}
	return out
}

// The unread mail above the mark is claimed once, oldest first; read mail is passed over and the
// mark moves past it all the same.
func TestClaimAnnouncesUnreadAboveMark(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 10})
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, markTime))
	f.upsert(f.inbox.ID, msg{uid: 12, read: true, minutes: 2}, msg{uid: 11, minutes: 1}, msg{uid: 13, minutes: 3})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 2 || got[0] != 11 || got[1] != 13 {
		t.Fatalf("claimed %v, want [11 13]", got)
	}
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 0 {
		t.Fatalf("claimed again: %v", got)
	}
}

// A renumbered Inbox announces nothing: the mark starts again at its newest message.
func TestClaimAfterRenumberAnnouncesNothing(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 1, 0))
	f.upsert(f.inbox.ID, msg{uid: 5})
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, markTime))
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 2, 0))
	f.upsert(f.inbox.ID, msg{uid: 6, minutes: 1}, msg{uid: 7, minutes: 2})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 0 {
		t.Fatalf("a renumbered Inbox announced %v", got)
	}
	f.upsert(f.inbox.ID, msg{uid: 8, minutes: 3})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 1 || got[0] != 8 {
		t.Fatalf("after the restart claimed %v, want [8]", got)
	}
}

// Mail dated well before the mark was set is old mail brought in late: not announced, and the
// mark passes it.
func TestClaimSkipsLateOldMail(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, markTime))
	f.upsert(f.inbox.ID, msg{uid: 13, minutes: -120}, msg{uid: 14, minutes: -30})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 1 || got[0] != 14 {
		t.Fatalf("claimed %v, want [14]", got)
	}
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 0 {
		t.Fatalf("the late mail came back: %v", got)
	}
}

// Without a mark (notifications off) nothing is announced; forgetting the mark ends them.
func TestNoMarkNoNotices(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 0 {
		t.Fatalf("claimed %v with no mark", got)
	}
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, markTime))
	f.must(f.s.ForgetMark(ctx, f.account.ID, MarkNotices))
	f.upsert(f.inbox.ID, msg{uid: 2, minutes: 1})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 0 {
		t.Fatalf("claimed %v after forgetting", got)
	}
}

// The notices' and the pushes' marks are kept apart: claiming one leaves the other.
func TestMarksAreKeptApart(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkNotices, markTime))
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkPushes, markTime))
	f.upsert(f.inbox.ID, msg{uid: 3, minutes: 1})
	if got := uidsOf(f, MarkNotices, markTime); len(got) != 1 {
		t.Fatalf("notices %v", got)
	}
	if got := uidsOf(f, MarkPushes, markTime); len(got) != 1 {
		t.Fatalf("pushes %v", got)
	}
}

// Mail the pushes missed is unread Inbox mail above the pushes' mark, dated after the mark (less
// the slack) and before the time asked about: newer mail may still have its push on the way, and
// read mail, mail below the mark and old mail brought in late are no sign of a missed push.
func TestMissedByPushAnswersOnlyMailAboveTheMarkAndOlderThanBefore(t *testing.T) {
	f := newFixture(t)
	missed := func(before time.Time) bool {
		f.t.Helper()
		got, err := f.s.MissedByPush(ctx, f.account.ID, time.Time{}, before)
		f.must(err)
		return got
	}
	f.upsert(f.inbox.ID, msg{uid: 10})
	if missed(minutes(60)) {
		t.Fatal("missed without a mark")
	}
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkPushes, markTime))
	f.upsert(f.inbox.ID, msg{uid: 11, read: true, minutes: 2}, msg{uid: 12, minutes: -120})
	if missed(minutes(60)) {
		t.Fatal("read mail, or old mail brought in late, taken as missed")
	}
	f.upsert(f.inbox.ID, msg{uid: 13, minutes: 10})
	if missed(minutes(10)) {
		t.Fatal("mail not older than before taken as missed")
	}
	if !missed(minutes(11)) {
		t.Fatal("unread mail above the mark not missed")
	}
	if _, err := f.s.ClaimNewInbox(ctx, f.account.ID, MarkPushes, markTime); err != nil {
		t.Fatal(err)
	}
	if missed(minutes(60)) {
		t.Fatal("mail a push claimed taken as missed")
	}
}

// Mail dated before since (the last check) is no sign of a missed push any more: it was looked at.
func TestMissedByPushLeavesMailBeforeSince(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.MarkNewest(ctx, f.account.ID, MarkPushes, markTime))
	f.upsert(f.inbox.ID, msg{uid: 11, minutes: 5})
	if got, err := f.s.MissedByPush(ctx, f.account.ID, minutes(6), minutes(60)); err != nil || got {
		t.Fatalf("mail before since taken as missed: %v %v", got, err)
	}
	if got, _ := f.s.MissedByPush(ctx, f.account.ID, minutes(4), minutes(60)); !got {
		t.Fatal("mail after since not missed")
	}
}
