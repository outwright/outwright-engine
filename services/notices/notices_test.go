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

func (s *store) ClaimNew(_ context.Context, a model.AccountID, kind string, _ time.Time) ([]model.MessageRow, error) {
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
	// Three, not ten: the summary past the limit is shown with a handful of mails.
	a := notices.New(notices.Config{Store: s, Show: shows, Locale: locale(lang), Now: func() time.Time { return now }, Limit: 3})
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

// TestNewMailNotices is the Mac daemon's notifications for new Inbox mail: each account's new mail
// claimed once and shown as notices, the rest past the limit as one summary, a protected subject
// never shown, Other dropped while Focused is on, Do Not Disturb, and in front only a chime.
func TestNewMailNotices(t *testing.T) {
	f := newFixture("en_US")
	work := f.account("a1", "Work", "pat@example.org")
	home := f.account("a2", "Home", "kim@example.org")
	sv := newFixture("sv_SE")
	svWork := sv.account("a1", "Work", "pat@example.org")

	if !t.Run("new mail is shown once, nothing new is silent", func(t *testing.T) {
		f.announce(t)
		if len(f.shows.Shown()) != 0 || f.shows.Chimes() != 0 {
			t.Fatalf("nothing new showed %+v", f.shows.Shown())
		}
		f.arrive(work, 2, nil)
		f.announce(t)
		f.announce(t)
		shown := f.shows.Shown()
		if len(shown) != 1 || len(shown[0]) != 2 {
			t.Fatalf("shown %+v", shown)
		}
		n := shown[0][1]
		if n.Title != "Sender 1" || n.Body != "subject 1" || n.Thread != string(work) || n.Info["account"] != string(work) ||
			n.Info["message"] == "" || n.ID == shown[0][0].ID {
			t.Fatalf("notice %+v", n)
		}
	}) {
		return
	}
	if !t.Run("past the limit the rest are one summary before the newest", func(t *testing.T) {
		f.arrive(work, 5, nil)
		f.announce(t)
		shown := f.shows.Shown()
		if len(shown) != 2 || len(shown[1]) != 4 {
			t.Fatalf("shown %d batches", len(shown))
		}
		summary := shown[1][0]
		if _, ok := summary.Info["message"]; ok || !strings.Contains(summary.Title, "2") {
			t.Fatalf("summary %+v", summary)
		}
		if last := shown[1][3]; last.Body != "subject 4" {
			t.Fatalf("the newest is not last: %+v", last)
		}
	}) {
		return
	}
	if !t.Run("a protected subject is never shown", func(t *testing.T) {
		sv.arrive(svWork, 2, func(i int, r *model.MessageRow) {
			r.IsProtected, r.IsDecrypted, r.Subject = true, i == 1, "secret plans"
			r.From = model.Address{}
		})
		sv.announce(t)
		for _, n := range sv.shows.Shown()[0] {
			if strings.Contains(n.Body, "secret") || n.Body == "" || n.Title != "Work" {
				t.Fatalf("notice %+v", n)
			}
		}
	}) {
		return
	}
	if !t.Run("Other is dropped while Focused is on, shown with it off", func(t *testing.T) {
		before := len(f.shows.Shown())
		f.arrive(work, 2, func(i int, r *model.MessageRow) {
			if i == 0 {
				r.InboxClass = model.InboxOther
			}
		})
		f.announce(t)
		shown := f.shows.Shown()
		if len(shown) != before+1 || len(shown[before]) != 1 || shown[before][0].Body != "subject 1" {
			t.Fatalf("shown %+v", shown)
		}
		f.store.focused = false
		f.arrive(work, 1, func(_ int, r *model.MessageRow) { r.InboxClass = model.InboxOther })
		f.announce(t)
		if got := f.shows.Shown(); len(got) != before+2 {
			t.Fatalf("Other not shown with Focused off: %+v", got)
		}
		f.store.focused = true
	}) {
		return
	}
	if !t.Run("Do Not Disturb shows nothing now and nothing later", func(t *testing.T) {
		before, chimes := len(f.shows.Shown()), f.shows.Chimes()
		f.store.quiet = now.Add(time.Hour)
		f.arrive(work, 1, nil)
		f.shows.SetAppInFront(true)
		f.announce(t)
		f.store.quiet = now.Add(-time.Minute)
		f.announce(t)
		f.shows.SetAppInFront(false)
		if len(f.shows.Shown()) != before || f.shows.Chimes() != chimes {
			t.Fatalf("shown %+v, chimes %d", f.shows.Shown(), f.shows.Chimes())
		}
	}) {
		return
	}
	if !t.Run("in front it chimes once for the lot and shows no notice", func(t *testing.T) {
		before, chimes := len(f.shows.Shown()), f.shows.Chimes()
		f.arrive(work, 2, nil)
		f.arrive(home, 1, nil)
		f.shows.SetAppInFront(true)
		f.announce(t)
		f.shows.SetAppInFront(false)
		if len(f.shows.Shown()) != before || f.shows.Chimes() != chimes+1 {
			t.Fatalf("shown %+v, chimes %d", f.shows.Shown(), f.shows.Chimes())
		}
	}) {
		return
	}
	t.Run("a kick runs the claim in the background", func(t *testing.T) {
		before := len(f.shows.Shown())
		run, stop := context.WithCancel(ctx)
		defer stop()
		go f.a.Run(run)
		f.arrive(work, 1, nil)
		f.a.Kick()
		wait.Until(t, "the claim kicked showed the mail", func() bool { return len(f.shows.Shown()) > before })
	})
}

var _ platform.Announcer = (*fake.Announcer)(nil)
