// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package notices_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/notices"
)

var ctx = context.Background()

// store is the mail the announcer claims: each account's new Inbox mail, handed out once.
type store struct {
	accounts map[model.AccountID]model.Account
	fresh    map[model.AccountID][]model.MessageRow
	focused  bool
	quiet    time.Time
}

func newStore() *store {
	return &store{accounts: map[model.AccountID]model.Account{}, fresh: map[model.AccountID][]model.MessageRow{}, focused: true}
}

func (s *store) MarkedAccounts(_ context.Context, kind string) ([]model.AccountID, error) {
	if kind != "notices" {
		return nil, fmt.Errorf("kind %q", kind)
	}
	var out []model.AccountID
	for id := range s.accounts {
		out = append(out, id)
	}
	return out, nil
}

func (s *store) ClaimNewInbox(_ context.Context, a model.AccountID, kind string, _ time.Time) ([]model.MessageRow, error) {
	rows := s.fresh[a]
	delete(s.fresh, a)
	return rows, nil
}

func (s *store) Account(_ context.Context, id model.AccountID) (model.Account, error) {
	return s.accounts[id], nil
}
func (s *store) Focused(context.Context) (bool, error)           { return s.focused, nil }
func (s *store) DoNotDisturb(context.Context) (time.Time, error) { return s.quiet, nil }

type locale string

func (l locale) Locale() string { return string(l) }

var now = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

type fixture struct {
	store *store
	shows *fake.Announcer
	a     *notices.Announcer
}

func newFixture(lang string) *fixture {
	s, shows := newStore(), &fake.Announcer{}
	a := notices.New(notices.Config{Store: s, Show: shows, Locale: locale(lang), Now: func() time.Time { return now }})
	return &fixture{store: s, shows: shows, a: a}
}

func (f *fixture) account(id, name, email string) model.AccountID {
	f.store.accounts[model.AccountID(id)] = model.Account{ID: model.AccountID(id), DisplayName: "Pat Doe", Label: name, Email: email}
	return model.AccountID(id)
}

func (f *fixture) arrive(a model.AccountID, n int, set func(i int, r *model.MessageRow)) {
	for i := range n {
		r := model.MessageRow{Account: a, Subject: fmt.Sprintf("subject %d", i),
			From: model.Address{Name: fmt.Sprintf("Sender %d", i), Email: "s@example.org"}}
		r.ID = model.MessageID(100 + i)
		if set != nil {
			set(i, &r)
		}
		f.store.fresh[a] = append(f.store.fresh[a], r)
	}
}

func (f *fixture) announce(t *testing.T) {
	t.Helper()
	if err := f.a.AnnounceOnce(ctx); err != nil {
		t.Fatal(err)
	}
}

// New mail is shown at once, each message under its sender with its subject, grouped by its
// account, and a click on it names the account and the message; claimed, it is not shown again.
func TestNewMailIsShownOnce(t *testing.T) {
	f := newFixture("en_US")
	a := f.account("a1", "Work", "pat@example.org")
	f.arrive(a, 2, nil)
	f.announce(t)
	f.announce(t)
	shown := f.shows.Shown()
	if len(shown) != 1 || len(shown[0]) != 2 {
		t.Fatalf("shown %+v", shown)
	}
	n := shown[0][1]
	if n.Title != "Sender 1" || n.Body != "subject 1" || n.Thread != string(a) || n.Info["account"] != string(a) ||
		n.Info["message"] == "" || n.ID == shown[0][0].ID {
		t.Fatalf("notice %+v", n)
	}
}

// Past ten, the newest ten are shown each its own and the rest as one summary before them, which
// names no message.
func TestPastTenTheRestAreOneSummary(t *testing.T) {
	f := newFixture("en_US")
	a := f.account("a1", "Work", "pat@example.org")
	f.arrive(a, 13, nil)
	f.announce(t)
	shown := f.shows.Shown()
	if len(shown) != 1 || len(shown[0]) != 11 {
		t.Fatalf("shown %d batches, first %d", len(shown), len(shown[0]))
	}
	summary := shown[0][0]
	if _, ok := summary.Info["message"]; ok || !strings.Contains(summary.Title, "3") {
		t.Fatalf("summary %+v", summary)
	}
	if last := shown[0][10]; last.Body != "subject 12" {
		t.Fatalf("the newest is not last: %+v", last)
	}
}

// A protected message's subject is never shown, even once opened; the sender falls back to the
// address, then the account's name.
func TestAProtectedSubjectIsNeverShown(t *testing.T) {
	f := newFixture("sv_SE")
	a := f.account("a1", "Work", "pat@example.org")
	f.arrive(a, 2, func(i int, r *model.MessageRow) {
		r.IsProtected, r.IsDecrypted, r.Subject = true, i == 1, "secret plans"
		r.From = model.Address{}
	})
	f.announce(t)
	for _, n := range f.shows.Shown()[0] {
		if strings.Contains(n.Body, "secret") || n.Body == "" || n.Title != "Work" {
			t.Fatalf("notice %+v", n)
		}
	}
}

// While Focused Inbox is on only Focused mail is shown; the Other is claimed all the same.
func TestOtherIsDroppedWhileFocusedIsOn(t *testing.T) {
	f := newFixture("en_US")
	a := f.account("a1", "Work", "pat@example.org")
	f.arrive(a, 2, func(i int, r *model.MessageRow) {
		if i == 0 {
			r.InboxClass = model.InboxOther
		}
	})
	f.announce(t)
	if shown := f.shows.Shown(); len(shown) != 1 || len(shown[0]) != 1 || shown[0][0].Body != "subject 1" {
		t.Fatalf("shown %+v", shown)
	}
	f.store.focused = false
	f.arrive(a, 1, func(_ int, r *model.MessageRow) { r.InboxClass = model.InboxOther })
	f.announce(t)
	if shown := f.shows.Shown(); len(shown) != 2 {
		t.Fatalf("Other not shown with Focused off: %+v", shown)
	}
}

// Under Do Not Disturb nothing is shown or played, and what came meanwhile is not shown later.
func TestDoNotDisturbShowsNothingLater(t *testing.T) {
	f := newFixture("en_US")
	a := f.account("a1", "Work", "pat@example.org")
	f.store.quiet = now.Add(time.Hour)
	f.arrive(a, 1, nil)
	f.shows.SetAppInFront(true)
	f.announce(t)
	f.store.quiet = now.Add(-time.Minute)
	f.announce(t)
	if len(f.shows.Shown()) != 0 || f.shows.Chimes() != 0 {
		t.Fatalf("shown %+v, chimes %d", f.shows.Shown(), f.shows.Chimes())
	}
}

// With the app in front new mail chimes once for the lot and shows no notice.
func TestInFrontItChimesOnce(t *testing.T) {
	f := newFixture("en_US")
	a, b := f.account("a1", "Work", "pat@example.org"), f.account("a2", "Home", "kim@example.org")
	f.arrive(a, 2, nil)
	f.arrive(b, 1, nil)
	f.shows.SetAppInFront(true)
	f.announce(t)
	if len(f.shows.Shown()) != 0 || f.shows.Chimes() != 1 {
		t.Fatalf("shown %+v, chimes %d", f.shows.Shown(), f.shows.Chimes())
	}
}

// Nothing new is neither a notice nor a chime.
func TestNothingNewIsSilent(t *testing.T) {
	f := newFixture("en_US")
	f.account("a1", "Work", "pat@example.org")
	f.announce(t)
	f.shows.SetAppInFront(true)
	f.announce(t)
	if len(f.shows.Shown()) != 0 || f.shows.Chimes() != 0 {
		t.Fatalf("shown %+v, chimes %d", f.shows.Shown(), f.shows.Chimes())
	}
}

// A kick runs a claim in the background; kicks while one runs are one more claim, not many.
func TestKicksRunTheClaim(t *testing.T) {
	f := newFixture("en_US")
	a := f.account("a1", "Work", "pat@example.org")
	run, stop := context.WithCancel(ctx)
	defer stop()
	go f.a.Run(run)
	f.arrive(a, 1, nil)
	f.a.Kick()
	wait.Until(t, "the claim kicked showed the mail", func() bool { return len(f.shows.Shown()) > 0 })
	if len(f.shows.Shown()) != 1 {
		t.Fatalf("shown %+v", f.shows.Shown())
	}
}

var _ platform.Announcer = (*fake.Announcer)(nil)
