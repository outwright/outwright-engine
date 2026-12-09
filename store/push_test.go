// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func registration(f *fixture, sub string) PushRegistration {
	return PushRegistration{Subscription: sub, PushURL: "https://push.example.org/v1/push/" + sub,
		Account: f.account, Method: "jmap", Handle: "h-" + sub}
}

// A registration reads back as saved, by its subscription and by its account, and goes with its
// renewal mark.
func TestPushRegistrationRoundTrip(t *testing.T) {
	f := newFixture(t)
	r := registration(f, "sub1")
	r.Address = "https://push.example.org/v1/channels/c1/plain"
	f.must(f.s.SavePushRegistration(ctx, r))
	got, ok, err := f.s.PushRegistration(ctx, "sub1")
	if err != nil || !ok || got.Handle != "h-sub1" || got.Method != "jmap" || got.Address != r.Address ||
		got.PushURL != r.PushURL || got.Account.ID != f.account.ID || got.Account.Email != f.account.Email {
		t.Fatalf("got %+v %v %v", got, ok, err)
	}
	all, err := f.s.PushRegistrations(ctx)
	if err != nil || len(all) != 1 || all[0].Subscription != "sub1" {
		t.Fatalf("all %+v %v", all, err)
	}
	f.must(f.s.StartPushRenewals(ctx, "sub1"))
	f.must(f.s.RemovePushRegistration(ctx, "sub1"))
	if _, ok, _ := f.s.PushRegistration(ctx, "sub1"); ok {
		t.Fatal("still there")
	}
	if claimed, _ := f.s.ClaimPushRenewal(ctx, "sub1", time.Now(), time.Hour); claimed {
		t.Fatal("the renewal mark outlived its registration")
	}
}

// A registration takes the account as it was last changed; another account's change leaves it.
func TestPushRegistrationTakesTheChangedAccount(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SavePushRegistration(ctx, registration(f, "sub1")))
	renamed := f.account
	renamed.DisplayName = "Anna Lind"
	f.must(f.s.UpdatePushAccount(ctx, renamed))
	other := makeAccount("Bo", "bo@example.org", 1)
	f.must(f.s.UpdatePushAccount(ctx, other))
	got, _, err := f.s.PushRegistration(ctx, "sub1")
	if err != nil || got.Account.DisplayName != "Anna Lind" || got.Handle != "h-sub1" {
		t.Fatalf("got %+v %v", got, err)
	}
}

// An issued address and the dropped flag are kept per account and go when told.
func TestPushIssuedAndDropped(t *testing.T) {
	f := newFixture(t)
	issued := PushIssued{Account: f.account, Subscription: "sub2", PushURL: "https://push.example.org/v1/push/sub2",
		Method: "worker", Handle: "c1", Address: "https://push.example.org/v1/channels/c1/plain"}
	f.must(f.s.SavePushIssued(ctx, issued))
	got, ok, err := f.s.PushIssuedFor(ctx, f.account.ID)
	if err != nil || !ok || !reflect.DeepEqual(got, issued) {
		t.Fatalf("got %+v %v %v", got, ok, err)
	}
	f.must(f.s.RemovePushIssued(ctx, f.account.ID))
	if _, ok, _ := f.s.PushIssuedFor(ctx, f.account.ID); ok {
		t.Fatal("issued still there")
	}
	if dropped, _ := f.s.PushDropped(ctx, f.account.ID); dropped {
		t.Fatal("dropped before it was")
	}
	f.must(f.s.SetPushDropped(ctx, f.account.ID, true))
	if dropped, _ := f.s.PushDropped(ctx, f.account.ID); !dropped {
		t.Fatal("not dropped")
	}
	f.must(f.s.SetPushDropped(ctx, f.account.ID, false))
	if dropped, _ := f.s.PushDropped(ctx, f.account.ID); dropped {
		t.Fatal("still dropped")
	}
}

// The device record is one, replaced and forgotten whole.
func TestPushDeviceRecord(t *testing.T) {
	f := newFixture(t)
	if _, ok, err := f.s.PushDevice(ctx); ok || err != nil {
		t.Fatalf("a device before one was set: %v", err)
	}
	f.must(f.s.SetPushDevice(ctx, PushDevice{ID: "d1", Token: []byte{1, 2}}))
	f.must(f.s.SetPushDevice(ctx, PushDevice{ID: "d1", Token: []byte{3}}))
	got, ok, err := f.s.PushDevice(ctx)
	if err != nil || !ok || got.ID != "d1" || !bytes.Equal(got.Token, []byte{3}) {
		t.Fatalf("got %+v %v %v", got, ok, err)
	}
	f.must(f.s.ForgetPushDevice(ctx))
	if _, ok, _ := f.s.PushDevice(ctx); ok {
		t.Fatal("not forgotten")
	}
}

// A renewal is due once per period: a subscription without a mark never is, a started one is at
// once, then not again until the period has passed (or the last one is dated in the future).
func TestPushRenewalIsClaimedPerPeriod(t *testing.T) {
	f := newFixture(t)
	now := time.Unix(1_800_000_000, 0)
	if ok, err := f.s.ClaimPushRenewal(ctx, "sub1", now, time.Hour); ok || err != nil {
		t.Fatalf("claimed without a mark: %v", err)
	}
	f.must(f.s.StartPushRenewals(ctx, "sub1"))
	steps := []struct {
		at   time.Time
		want bool
	}{{now, true}, {now.Add(30 * time.Minute), false}, {now.Add(time.Hour), true}, {now.Add(-time.Hour), true}}
	for _, s := range steps {
		if ok, err := f.s.ClaimPushRenewal(ctx, "sub1", s.at, time.Hour); ok != s.want || err != nil {
			t.Fatalf("at %v: %v %v, want %v", s.at, ok, err, s.want)
		}
	}
	// Starting one already known leaves its last renewal.
	f.must(f.s.StartPushRenewals(ctx, "sub1"))
	if ok, _ := f.s.ClaimPushRenewal(ctx, "sub1", now.Add(-time.Hour+time.Minute), time.Hour); ok {
		t.Fatal("starting again reset the mark")
	}
}

// Two renewals at once for one subscription: one claims it.
func TestRenewalClaimedOnce(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.StartPushRenewals(ctx, "sub1"))
	now := time.Now()
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := f.s.ClaimPushRenewal(ctx, "sub1", now, 12*time.Hour); ok && err == nil {
				claimed.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := claimed.Load(); n != 1 {
		t.Fatalf("claimed %d times", n)
	}
}

// A registration row that does not read (an account that is not JSON, an empty handle) is passed
// over, never an error.
func TestPushRegistrationsSkipRowsThatDoNotRead(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SavePushRegistration(ctx, registration(f, "sub1")))
	if _, err := f.s.db.Exec(`INSERT INTO push_registration (subscription, account, account_data, push_url, method, handle, address)
		VALUES ('bad', 'x', 'not json', 'u', 'm', 'h', '')`); err != nil {
		t.Fatal(err)
	}
	all, err := f.s.PushRegistrations(ctx)
	if err != nil || len(all) != 1 || all[0].Subscription != "sub1" {
		t.Fatalf("all %+v %v", all, err)
	}
	if _, ok, err := f.s.PushRegistration(ctx, "bad"); ok || err != nil {
		t.Fatalf("the bad row read: %v", err)
	}
}
