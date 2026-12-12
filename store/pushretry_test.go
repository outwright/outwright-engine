// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
	"time"
)

// A retry record reads back as kept, is replaced by the next, is forgotten on demand and goes with
// its account.
func TestPushRetryRoundTripsAndGoesWithItsAccount(t *testing.T) {
	f := newFixture(t)
	next := time.Unix(1_800_000_000, 0)
	r := PushRetry{Account: f.account.ID, Failures: 2, NotSetUp: 1, Next: next, Refused: "push_refused", EvidenceAt: next.Add(-time.Hour)}
	f.must(f.s.SetPushRetry(ctx, r))
	got, ok, err := f.s.PushRetry(ctx, f.account.ID)
	if err != nil || !ok || got.Failures != 2 || got.NotSetUp != 1 || !got.Next.Equal(next) || got.Refused != "push_refused" ||
		!got.EvidenceAt.Equal(next.Add(-time.Hour)) || got.Account != f.account.ID {
		t.Fatalf("got %+v %v %v", got, ok, err)
	}
	r.Failures = 3
	f.must(f.s.SetPushRetry(ctx, r))
	if got, _, _ := f.s.PushRetry(ctx, f.account.ID); got.Failures != 3 {
		t.Fatalf("not replaced: %+v", got)
	}
	f.must(f.s.ForgetPushRetry(ctx, f.account.ID))
	if _, ok, _ := f.s.PushRetry(ctx, f.account.ID); ok {
		t.Fatal("not forgotten")
	}
	f.must(f.s.SetPushRetry(ctx, r))
	f.must(f.s.RemoveAccount(ctx, f.account.ID))
	if _, ok, _ := f.s.PushRetry(ctx, f.account.ID); ok {
		t.Fatal("outlived its account")
	}
}

// The evidence claim is had once an every: a second at once is refused, one after the every is had,
// and it answers the check before it. Keeping the other fields never moves it.
func TestPushEvidenceIsClaimedOnceAnEvery(t *testing.T) {
	f := newFixture(t)
	at := time.Unix(1_800_000_000, 0)
	claimed, previous, err := f.s.ClaimPushEvidence(ctx, f.account.ID, at, time.Hour)
	if err != nil || !claimed || !previous.IsZero() {
		t.Fatalf("first: %v %v %v", claimed, previous, err)
	}
	if claimed, _, _ := f.s.ClaimPushEvidence(ctx, f.account.ID, at.Add(time.Minute), time.Hour); claimed {
		t.Fatal("claimed twice within the every")
	}
	f.must(f.s.SetPushRetry(ctx, PushRetry{Account: f.account.ID, Failures: 1}))
	claimed, previous, _ = f.s.ClaimPushEvidence(ctx, f.account.ID, at.Add(time.Hour), time.Hour)
	if !claimed || !previous.Equal(at) {
		t.Fatalf("after the every: %v %v (keeping the other fields moved it)", claimed, previous)
	}
	if r, _, _ := f.s.PushRetry(ctx, f.account.ID); r.Failures != 1 {
		t.Fatalf("the claim changed the other fields: %+v", r)
	}
}
