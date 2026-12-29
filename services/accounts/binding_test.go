// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// A secret is kept for the hosts it may be sent to, and an account's turn to talk to its servers
// is held by one caller at a time.
func TestSecretBindingAndLock(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)

	if !t.Run("a secret is given only to the mail hosts it was kept for, bound on first use", func(t *testing.T) {
		h.fresh(t)
		a := h.added(t)
		for _, other := range []model.Account{repointed(a, "imap.example.org", a.SMTP.Host), repointed(a, a.IMAP.Host, "smtp.example.org")} {
			if _, err := h.service.Credentials(ctx, other); !errors.Is(err, accounts.ErrNoPassword) {
				t.Errorf("servers %s, %s: %v", other.IMAP.Host, other.SMTP.Host, err)
			}
		}
		if c, err := h.service.Credentials(ctx, a); err != nil || c.Password.Reveal() != imapserver.Password {
			t.Fatalf("its own servers: %v", err)
		}
		// A password kept before there was a binding is bound by the first read.
		if err := h.secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(imapserver.Password)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.Credentials(ctx, a); err != nil {
			t.Fatalf("an unbound password: %v", err)
		}
		if _, err := h.service.Credentials(ctx, repointed(a, "imap.example.org", "smtp.example.org")); !errors.Is(err, accounts.ErrNoPassword) {
			t.Errorf("once read it is bound: %v", err)
		}

		o := newOAuth(t)
		if _, err := o.source().AccessToken(ctx, repointed(o.account, "imap.example.net", o.account.SMTP.Host), accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("a refresh token for other servers: %v", err)
		}
		unbound := &fake.Secrets{}
		if err := unbound.Set(accounts.RefreshKey(o.account.ID), o.signIn.Refresh); err != nil {
			t.Fatal(err)
		}
		if _, err := o.tokens(unbound).AccessToken(ctx, o.account, accounts.ResourceMail); err != nil {
			t.Fatalf("an unbound refresh token: %v", err)
		}
		if _, err := o.tokens(unbound).AccessToken(ctx, repointed(o.account, "imap.example.net", "smtp.example.net"), accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("renewed, it is bound: %v", err)
		}
		readSecretSeeds(t, func(held string) { checkReadSecret(t, held) })
	}) {
		return
	}

	if !t.Run("changed servers take the password along, the servers left do not", func(t *testing.T) {
		h.fresh(t)
		a := h.added(t)
		other := imapserver.Start(t, imapserver.Options{})
		at := a.IMAP
		at.Host, at.Port = "localhost", other.Port()
		kept, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at})
		if err != nil {
			t.Fatal(err)
		}
		if c, err := h.service.Credentials(ctx, kept.Account); err != nil || c.Password.Reveal() != imapserver.Password {
			t.Errorf("the owner's new servers: %v", err)
		}
		if _, err := h.service.Credentials(ctx, a); !errors.Is(err, accounts.ErrNoPassword) {
			t.Errorf("the servers left: %v", err)
		}
	}) {
		return
	}

	if !t.Run("DAV hosts bind like mail hosts: kept for, added later on the domain, version 1 records, the owner's new address", func(t *testing.T) {
		secrets := &fake.Secrets{}
		a := boundDAVAccount()
		if err := accounts.KeepSecret(secrets, accounts.PasswordKey(a.ID), a, model.NewSecret("hunter2")); err != nil {
			t.Fatal(err)
		}
		cal, card := a, a
		cal.CalDAV, card.CardDAV = "https://dav.example.net/cal/", "https://dav.example.net/card/"
		if given(t, secrets, cal) || given(t, secrets, card) || !given(t, secrets, a) {
			t.Error("the secret is given for another DAV host, or not for its own")
		}

		later := &fake.Secrets{}
		bare := boundDAVAccount()
		bare.CalDAV, bare.CardDAV = "", ""
		if err := accounts.KeepSecret(later, accounts.PasswordKey(bare.ID), bare, model.NewSecret("hunter2")); err != nil {
			t.Fatal(err)
		}
		off, on := bare, bare
		off.CalDAV, on.CalDAV = "https://dav.example.net/cal/", "https://dav.example.org/cal/"
		moved := on
		moved.CalDAV = "https://cal.example.org/"
		if given(t, later, off) || !given(t, later, on) || given(t, later, moved) {
			t.Error("a DAV host added later is bound only on the account's domain, and once")
		}

		v1 := &fake.Secrets{}
		old := boundDAVAccount()
		old.CalDAV = "https://dav.example.net/cal/"
		record := `{"v":1,"secret":"hunter2","imap":"imap.example.org","smtp":"smtp.example.org"}`
		if err := v1.Set(accounts.PasswordKey(old.ID), model.NewSecret(record)); err != nil {
			t.Fatal(err)
		}
		evil := old
		evil.CalDAV = "https://evil.example.net/cal/"
		if !given(t, v1, old) || given(t, v1, evil) {
			t.Error("a version 1 record binds the DAV hosts on first use")
		}

		h.fresh(t)
		own := h.added(t)
		address := "https://dav.example.net/cal/"
		kept, err := h.service.Change(ctx, own.ID, accounts.Edit{CalDAV: &address})
		if err != nil {
			t.Fatal(err)
		}
		if c, err := h.service.Credentials(ctx, kept.Account); err != nil || c.Password.Reveal() != imapserver.Password {
			t.Errorf("the owner's new CalDAV address: %v", err)
		}
		other := kept.Account
		other.CalDAV = "https://evil.example.net/cal/"
		if _, err := h.service.Credentials(ctx, other); !errors.Is(err, accounts.ErrNoPassword) {
			t.Errorf("another CalDAV address: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a given DAV address is kept as given, refused if not HTTPS, accepted on loopback by name", func(t *testing.T) {
		for _, text := range []string{"http://localhost:8080/dav/", "http://localhost.:8080/dav/", "http://127.0.0.2/dav/"} {
			if _, err := accounts.GivenDAV(text); err != nil {
				t.Errorf("%s: %v", text, err)
			}
		}
		if _, err := accounts.GivenDAV("http://example.org/dav/"); err == nil {
			t.Error("plain http to another computer taken")
		}
	}) {
		return
	}

	if !t.Run("the lock: shared per account, in order, the owner seen waiting, a wait that ends gives up", func(t *testing.T) {
		var locks accounts.Locks
		if locks.For("a") != locks.For("a") || locks.For("a") == locks.For("b") {
			t.Fatal("one lock per account expected")
		}
		var l accounts.Lock
		if err := l.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		order := make(chan int, 3)
		for i := range 3 {
			go func() {
				if err := l.Acquire(ctx); err == nil {
					order <- i
					l.Release()
				}
			}()
			wait.Until(t, fmt.Sprintf("waiter %d queued", i), func() bool { return l.Waiting() == i+1 })
		}
		if l.OwnerWaiting() {
			t.Fatal("the background's waits counted as the owner's")
		}
		l.Release()
		for want := range 3 {
			if got := wait.Recv(t, "the turn handed on", order); got != want {
				t.Fatalf("turn %d went to waiter %d", want, got)
			}
		}

		if err := l.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		gone, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- l.AcquireFirst(gone) }()
		wait.Until(t, "the owner's wait seen", l.OwnerWaiting)
		cancel()
		if err := wait.Recv(t, "the given-up wait", done); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if l.OwnerWaiting() {
			t.Error("a given-up wait still counts")
		}
		if err := l.Acquire(gone); err == nil {
			t.Error("an ended wait got the turn")
		}
		late, stop := context.WithDeadline(ctx, time.Now())
		defer stop()
		if err := l.Acquire(late); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a timed-out wait: %v", err)
		}
		next := make(chan error, 1)
		go func() { next <- l.Acquire(ctx) }()
		wait.Until(t, "the next in line queued", func() bool { return l.Waiting() == 1 })
		if len(next) != 0 {
			t.Fatal("the turn was taken while its holder had it")
		}
		l.Release()
		if err := wait.Recv(t, "the turn handed on", next); err != nil {
			t.Fatal(err)
		}
		l.Release()
		if err := locks.For("a").Acquire(ctx); err != nil {
			t.Fatal(err)
		}
		if err := locks.For("b").Acquire(wait.Context(t)); err != nil {
			t.Errorf("another account waited: %v", err)
		}
	}) {
		return
	}
}
