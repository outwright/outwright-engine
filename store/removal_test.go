// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"testing"
)

// A removal cut off part way (the phone app suspended) leaves the account leaving: gone from the
// accounts, listed as being removed with how far it got, and the store's upkeep deletes the rest
// and the account.
func TestARemovalCutOffIsFinishedByTheUpkeep(t *testing.T) {
	s := largeStore(t)
	id := places(t, s)[0].account
	total := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(id))
	ctx, cancel := context.WithCancel(OwnerFirst(context.Background()))
	err := s.RemoveAccountTelling(ctx, id, func(done, _ int) {
		if done > 0 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a removal cut off answered %v, want the cut", err)
	}
	accounts, err := s.Accounts(context.Background())
	mustOK(t, err)
	for _, a := range accounts {
		if a.ID == id {
			t.Fatal("a leaving account is still among the accounts")
		}
	}
	if _, err := s.Account(context.Background(), id); !errors.Is(err, ErrNoSuchAccount) {
		t.Fatalf("a leaving account read as %v, want none", err)
	}
	leaving, err := s.Leaving(context.Background())
	mustOK(t, err)
	if len(leaving) != 1 || leaving[0].ID != id || leaving[0].Total != total || leaving[0].Deleted <= 0 || leaving[0].Deleted >= total {
		t.Fatalf("leaving %+v, want the account part way through its %d messages", leaving, total)
	}
	mustOK(t, s.RunUpkeep(context.Background(), UpkeepOptions{}))
	if n := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(id)) +
		count(t, s, `SELECT COUNT(*) FROM account WHERE id = ?`, string(id)); n != 0 {
		t.Fatalf("%d of the account left after the upkeep", n)
	}
	if leaving, err := s.Leaving(context.Background()); err != nil || len(leaving) != 0 {
		t.Fatalf("leaving %+v, %v after the upkeep, want none", leaving, err)
	}
}

// Removing a leaving account again goes on from where the last removal stopped, telling so from
// its first step.
func TestRemovingALeavingAccountAgainGoesOnWhereItStopped(t *testing.T) {
	s := largeStore(t)
	id := places(t, s)[0].account
	total := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(id))
	ctx, cancel := context.WithCancel(OwnerFirst(context.Background()))
	_ = s.RemoveAccountTelling(ctx, id, func(done, _ int) {
		if done > 0 {
			cancel()
		}
	})
	left := count(t, s, `SELECT COUNT(*) FROM message WHERE account = ?`, string(id))
	var first []int
	mustOK(t, s.RemoveAccountTelling(OwnerFirst(context.Background()), id, func(done, all int) {
		if first == nil {
			first = []int{done, all}
		}
	}))
	if first == nil || first[0] != total-left || first[1] != total {
		t.Fatalf("the second removal began at %v, want [%d %d]", first, total-left, total)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM account WHERE id = ?`, string(id)); n != 0 {
		t.Fatal("the account stayed")
	}
}

// While an account is leaving, nothing of it shows where every account's mail or calendars do:
// not in the Inboxes' list, their unread mail or a search, not among the calendars, and no new
// event goes to its calendar.
func TestALeavingAccountShowsNowhere(t *testing.T) {
	ctx := context.Background()
	s := largeStore(t)
	p := places(t, s)
	id := p[0].account
	for i, pl := range p[:2] {
		a, err := s.Account(ctx, pl.account)
		mustOK(t, err)
		a.CalDAV = "https://dav.example.org/"
		mustOK(t, s.SaveAccount(ctx, a))
		mustOK(t, s.ReplaceCalendars(ctx, pl.account, []CalendarListing{{Href: "/c/", Name: "C" + string(rune('0'+i))}}))
	}
	mustOK(t, s.LeaveAccount(ctx, id))

	rows, err := s.List(ctx, ListQuery{}, Cursor{}, 500)
	mustOK(t, err)
	for _, r := range rows {
		if r.Row.Account == id {
			t.Fatal("the leaving account's mail is in the Inboxes' list")
		}
	}
	unread, err := s.UnreadMessages(ctx, 0, 10_000)
	mustOK(t, err)
	for _, m := range unread {
		if count(t, s, `SELECT COUNT(*) FROM message WHERE id = ? AND account = ?`, int64(m), string(id)) > 0 {
			t.Fatal("the leaving account's mail is among the Inboxes' unread")
		}
	}
	found, err := s.FindMail(ctx, MailSearch{}, Cursor{}, 5_000)
	mustOK(t, err)
	for _, m := range found {
		if m.Account == id {
			t.Fatal("a search finds the leaving account's mail")
		}
	}
	cals, err := s.AllCalendars(ctx)
	mustOK(t, err)
	for _, c := range cals {
		if c.AccountID == id {
			t.Fatal("the leaving account's calendar is among the calendars")
		}
	}
	if c, ok, err := s.DefaultCalendar(ctx); err != nil || !ok || c.AccountID == id {
		t.Fatalf("the default calendar is %+v, %v, %v; want the other account's", c, ok, err)
	}
}

// A removal the upkeep cannot get on with is tried again at its next run, and keeps none of the
// upkeep's other work from being done.
func TestARemovalThatFailsKeepsNoOtherUpkeepFromRunning(t *testing.T) {
	ctx := context.Background()
	s := largeStore(t)
	id := places(t, s)[0].account
	refill(t, s)
	_, err := s.db.Exec(`CREATE TRIGGER refuse_removal BEFORE DELETE ON message WHEN OLD.account = '` + string(id) + `'
		BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	mustOK(t, err)
	mustOK(t, s.LeaveAccount(ctx, id))
	if err := s.RunUpkeep(ctx, UpkeepOptions{}); err == nil {
		t.Fatal("an upkeep whose removal failed answered no error")
	}
	if n := count(t, s, `SELECT COUNT(*) FROM conversation_fill WHERE done = 0`); n != 0 {
		t.Fatalf("%d accounts left unfilled behind the failed removal", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM account WHERE id = ?`, string(id)); n != 1 {
		t.Fatal("the account went though its mail could not")
	}
}

// A store already at the newest numbered migration when removals became resumable (one a beta
// build migrated) gains what they need at its next open, and removes an account.
func TestAStoreFromBeforeResumableRemovalsRemovesAnAccount(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	_, err := f.s.db.Exec(`DROP TABLE account_leaving`)
	mustOK(t, err)
	mustOK(t, f.s.Close())
	f.s = open(t, f.path)
	mustOK(t, f.s.RemoveAccount(ctx, f.account.ID))
	if all, err := f.s.Accounts(ctx); err != nil || len(all) != 0 {
		t.Fatalf("accounts %+v, %v; want none", all, err)
	}
}
