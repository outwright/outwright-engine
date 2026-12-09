// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// HTTPClient's identityObserver on main: a CalDAV or CardDAV server names its software in its
// Server header, read from one request to the account's address with its credential.
func TestADAVServerNamesItsSoftware(t *testing.T) {
	var authorized atomic.Bool
	dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorized.Store(r.Header.Get("Authorization") != "")
		w.Header().Set("Server", "Radicale/3.2.0")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(dav.Close)
	h := newHarness(t)
	if err := h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	a := h.account
	a.CalDAV = dav.URL + "/dav/"
	if got := h.service.DAVSoftware(context.Background(), a, accounts.CalDAV); got != "Radicale/3.2.0" {
		t.Errorf("calendars %q", got)
	}
	if !authorized.Load() {
		t.Error("asked without the credential")
	}
	// No address, or one that is off: nothing is asked.
	if got := h.service.DAVSoftware(context.Background(), a, accounts.CardDAV); got != "" {
		t.Errorf("contacts %q", got)
	}
	a.CalDAVOff = true
	if got := h.service.DAVSoftware(context.Background(), a, accounts.CalDAV); got != "" {
		t.Errorf("off %q", got)
	}
}

// What an account's servers run is answered from what was last learned of them, never waiting on
// a server: an account never asked answers what is known (nothing) at once and is asked in the
// background, once, and from then on answers what that learned without asking again.
func TestSoftwareFromLastConnect(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	var asked atomic.Int32
	release := make(chan struct{})
	mailID := func(ctx context.Context) (map[string]string, error) {
		asked.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[string]string{"name": "Dovecot", "version": "2.3.21"}, nil
	}
	letGo := sync.OnceFunc(func() { close(release) })
	t.Cleanup(letGo)
	// The server is held: the read answers all the same.
	var first accounts.Software
	wait.Returns(t, "the read answered while the server is held", func() {
		first = h.service.Software(context.Background(), a, mailID)
	})
	if first.MailName != "" {
		t.Errorf("answered %+v before anything was learned", first)
	}
	// Asked again while the server has not answered: no second check.
	h.service.Software(context.Background(), a, mailID)
	letGo()
	h.service.WaitSoftware()
	got := h.service.Software(context.Background(), a, mailID)
	if got.MailName != "Dovecot" || got.MailVersion != "2.3.21" {
		t.Errorf("answered %+v, want what the server said", got)
	}
	h.service.WaitSoftware()
	if n := asked.Load(); n != 1 {
		t.Errorf("the server was asked %d times", n)
	}
	// Another server for the account: what was learned of the old one is not its.
	moved := a
	moved.IMAP.Host = "mail.example.org"
	if got := h.service.Software(context.Background(), moved, func(context.Context) (map[string]string, error) {
		return nil, context.Canceled
	}); got.MailName != "" {
		t.Errorf("answered %+v for another server", got)
	}
	h.service.WaitSoftware()
}

// An answer says whether the servers are being asked after it, so a client that got what was kept
// before knows to ask again once they have answered: the read that starts a check says so, as does
// one while it runs; once it has ended, and while what was learned stands, none does.
func TestSoftwareSaysWhenTheServersAreBeingAsked(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	release := make(chan struct{})
	mailID := func(ctx context.Context) (map[string]string, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[string]string{"name": "Dovecot", "version": "2.3.21"}, nil
	}
	if first := h.service.Software(context.Background(), a, mailID); !first.Checking {
		t.Errorf("the read that started a check answered %+v", first)
	}
	if again := h.service.Software(context.Background(), a, mailID); !again.Checking {
		t.Errorf("a read while the check runs answered %+v", again)
	}
	close(release)
	h.service.WaitSoftware()
	if got := h.service.Software(context.Background(), a, mailID); got.Checking || got.MailName != "Dovecot" {
		t.Errorf("after the check answered %+v", got)
	}
	h.service.WaitSoftware()
}

// A read that starts a check says so however soon the check ends: one that ends before the read
// answers (a server without ID, a side that is off) must not leave it answering what was kept
// before as if nothing were being asked.
func TestSoftwareSaysSoWhenTheCheckEndsAtOnce(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	h.service.AfterSoftwareCheckStarts(h.service.WaitSoftware)
	got := h.service.Software(context.Background(), a, func(context.Context) (map[string]string, error) {
		return nil, nil
	})
	if !got.Checking {
		t.Errorf("the read that started a check answered %+v", got)
	}
}

// A check that learns only part (the mail server could not be asked, a DAV server failed) keeps
// what was learned before for the rest, and asks again soon rather than a day later; a whole
// answer stands for a day.
func TestSoftwareKeepsWhatAFailedCheckDidNotLearn(t *testing.T) {
	var down atomic.Bool
	dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Server", "Radicale/3.2.0")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(dav.Close)
	h := newHarness(t)
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	h.service.Now = func() time.Time { return now }
	a := h.added(t)
	a.CalDAV = dav.URL + "/dav/"
	var asked atomic.Int32
	mailID := func(context.Context) (map[string]string, error) {
		asked.Add(1)
		return map[string]string{"name": "Dovecot", "version": "2.3.21"}, nil
	}
	h.service.Software(context.Background(), a, mailID)
	h.service.WaitSoftware()
	// A day later the servers are asked again, and the calendars' does not answer.
	now = now.Add(25 * time.Hour)
	down.Store(true)
	h.service.Software(context.Background(), a, mailID)
	h.service.WaitSoftware()
	got := h.service.Software(context.Background(), a, mailID)
	h.service.WaitSoftware()
	if got.MailName != "Dovecot" || got.Calendars != "Radicale/3.2.0" {
		t.Errorf("answered %+v, want what was learned before", got)
	}
	// An hour on, the failed parts are asked about again.
	before := asked.Load()
	now = now.Add(time.Hour)
	down.Store(false)
	h.service.Software(context.Background(), a, mailID)
	h.service.WaitSoftware()
	if asked.Load() == before {
		t.Fatal("not asked again an hour after a failed check")
	}
	// A whole answer stands: an hour on, nobody is asked.
	before = asked.Load()
	now = now.Add(time.Hour)
	h.service.Software(context.Background(), a, mailID)
	h.service.WaitSoftware()
	if asked.Load() != before {
		t.Error("asked again an hour after a whole answer")
	}
}

// A check under way ends when the engine's work behind its answer is halted (a suspension), and
// keeps nothing.
func TestSoftwareCheckEndsAtHalt(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	behind := &model.Behind{}
	h.service.Behind = behind
	asked := make(chan struct{})
	h.service.Software(context.Background(), a, func(ctx context.Context) (map[string]string, error) {
		close(asked)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	wait.Recv(t, "the check under way", asked)
	if err := behind.Halt(wait.Context(t)); err != nil {
		t.Fatalf("the check outlived the halt: %v", err)
	}
	if _, ok, _ := h.service.Store.AccountSetting(context.Background(), a.ID, "server_software"); ok {
		t.Error("a check cut short kept something")
	}
}
