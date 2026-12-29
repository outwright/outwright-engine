// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// An account is added, checked, changed, given addresses and a signature, and removed or reset,
// on one service with one set of fake servers.
func TestAccountLifecycle(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	ownDomain := func(t *testing.T) harness {
		t.Helper()
		h.fresh(t)
		return h
	}

	if !t.Run("a correct password adds the account and keeps the password only in the secret store", func(t *testing.T) {
		ownDomain(t)
		const password = "Zq7-unmistakable-pass-41x"
		h.imap.AcceptPassword(password)
		h.smtp.AcceptPassword(password)
		t.Cleanup(func() { h.imap.AcceptPassword(imapserver.Password); h.smtp.AcceptPassword(imapserver.Password) })
		logins, auths := h.imap.LoginAttempts(), h.smtp.AuthAttempts()
		a, err := h.service.Add(ctx, h.request(password))
		if err != nil {
			t.Fatal(err)
		}
		if a.Email != imapserver.User || a.DisplayName != "J K" || a.Provider != model.Standard || a.Auth != model.AuthPassword {
			t.Errorf("account = %+v", a)
		}
		if all := h.list(t); len(all) != 1 || all[0].ID != a.ID {
			t.Errorf("List = %+v", all)
		}
		if got, ok, err := accounts.ReadSecret(h.secrets, accounts.PasswordKey(a.ID), a); err != nil || !ok || got.Reveal() != password {
			t.Errorf("the password is not kept: %v %v", ok, err)
		}
		if h.imap.LoginAttempts()-logins != 1 || h.smtp.AuthAttempts()-auths != 1 {
			t.Error("the servers were not each signed in to once")
		}
		if c, err := h.service.Credentials(ctx, a); err != nil || c.Password.Reveal() != password || !c.AccessToken.IsZero() {
			t.Errorf("credentials: %v", err)
		}
		if err := h.service.Store.Checkpoint(ctx); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{h.dbPath, h.dbPath + "-wal"} {
			if data, err := os.ReadFile(path); err == nil && bytes.Contains(data, []byte(password)) {
				t.Errorf("the password is in %s", path)
			}
		}
	}) {
		return
	}

	if !t.Run("a wrong password is stopped by IMAP, SMTP is never contacted, nothing is kept", func(t *testing.T) {
		ownDomain(t)
		auths := h.smtp.AuthAttempts()
		if _, err := h.service.Add(ctx, h.request("wrong-pass")); err == nil {
			t.Fatal("a wrong password was taken")
		}
		if h.smtp.AuthAttempts() != auths || len(h.list(t)) != 0 || len(h.secrets.Keys()) != 0 {
			t.Error("a failed add left something behind")
		}
	}) {
		return
	}

	if !t.Run("no password connects to nothing", func(t *testing.T) {
		ownDomain(t)
		sessions := len(h.imap.SessionStarts())
		if _, err := h.service.Add(ctx, h.request("")); !errors.Is(err, accounts.ErrNoPassword) {
			t.Fatalf("err = %v", err)
		}
		if len(h.imap.SessionStarts()) != sessions {
			t.Error("connected without a password")
		}
	}) {
		return
	}

	if !t.Run("servers off the domain wait for consent, then are used", func(t *testing.T) {
		o := outsideHarness(t)
		req := accounts.AddRequest{Email: imapserver.User, Password: model.NewSecret(imapserver.Password)}
		_, err := o.service.Add(ctx, req)
		var consent *accounts.NeedsConsentError
		if !errors.Is(err, accounts.ErrNeedsConsent) || !errors.As(err, &consent) || !slices.Equal(consent.Hosts, []string{"127.0.0.1"}) {
			t.Fatalf("err = %v", err)
		}
		if len(o.imap.SessionStarts()) != 0 || o.smtp.AuthAttempts() != 0 || len(o.list(t)) != 0 || len(o.secrets.Keys()) != 0 {
			t.Error("something went out or was kept before the owner agreed")
		}
		req.ConsentOutsideDomain = true
		a, err := o.service.Add(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		want := model.Endpoint{Host: "127.0.0.1", Port: o.imap.Port(), Security: string(lineconn.TLS)}
		if a.IMAP != want || a.SMTP.Port != o.smtp.Port() || o.imap.LoginAttempts() != 1 {
			t.Errorf("account = %+v", a)
		}
	}) {
		return
	}

	if !t.Run("a provider's servers, a chosen provider, an unknown provider", func(t *testing.T) {
		g, r := gmailHarness(t)
		a, err := g.service.Add(ctx, accounts.AddRequest{Email: imapserver.User, Password: model.NewSecret(" " + imapserver.Password + "\n")})
		if err != nil || a.Provider != "gmail" || a.IMAP != g.account.IMAP || a.CalDAV != "https://dav.example.org/cal/" {
			t.Fatalf("gmail account %+v: %v", a, err)
		}
		if got, _, _ := accounts.ReadSecret(g.secrets, accounts.PasswordKey(a.ID), a); got.Reveal() != imapserver.Password {
			t.Errorf("the pasted password was kept with its padding: %q", got.Reveal())
		}
		if _, err := g.service.Add(ctx, accounts.AddRequest{Email: imapserver.User, Password: model.NewSecret("wrong")}); err == nil {
			t.Error("a refused app password was taken")
		}
		if own, err := g.service.Add(ctx, g.request(imapserver.Password)); err != nil || own.Provider != model.Standard {
			t.Errorf("given servers: %+v %v", own, err)
		}
		r.SetMX("example.org") // the domain no longer says Gmail
		if _, err := g.service.Add(ctx, accounts.AddRequest{Email: imapserver.User, Password: model.NewSecret(imapserver.Password), Provider: "gmail"}); err != nil {
			t.Errorf("a chosen password provider: %v", err)
		}
		before := len(g.list(t))
		if _, err := g.service.Add(ctx, accounts.AddRequest{Email: imapserver.User, Password: model.NewSecret(imapserver.Password), Provider: "elsewhere"}); !errors.Is(err, accounts.ErrNoSuchPasswordProvider) {
			t.Errorf("an unknown provider: %v", err)
		}
		if len(g.list(t)) != before {
			t.Error("an unknown provider added an account")
		}
	}) {
		return
	}

	if !t.Run("a sign-in check by kind of account", func(t *testing.T) {
		s := h.servers
		a := s.account
		a.IMAP.Security = "none"
		if err := accounts.Check(ctx, a, accounts.Credential{Password: model.NewSecret(imapserver.Password)}, lineconn.Options{}); !errors.Is(err, accounts.ErrUnknownSecurity) {
			t.Errorf("an unknown security: %v", err)
		}
		oauth := s.account
		oauth.Auth, oauth.Provider = model.AuthOAuth, "example-oauth"
		h.imap.AcceptToken("access-token", "")
		h.smtp.AcceptToken("access-token", smtpserver.User)
		if err := accounts.Check(ctx, oauth, accounts.Credential{AccessToken: model.NewSecret("access-token")}, lineconn.Options{}); err != nil {
			t.Errorf("XOAUTH2: %v", err)
		}
		if _, err := h.service.Credentials(ctx, oauth); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("an OAuth account without a token source: %v", err)
		}
		h.service.Providers.Register(stubProvider{id: "example-oauth", tokens: fixedToken("access")})
		if c, err := h.service.Credentials(ctx, oauth); err != nil || c.AccessToken.Reveal() != "access" || !c.Password.IsZero() {
			t.Errorf("its provider's token: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a change is kept, other servers are checked first, an absent account fails", func(t *testing.T) {
		ownDomain(t)
		a := h.added(t)
		logins := h.imap.LoginAttempts()
		kept, err := h.service.Change(ctx, a.ID, accounts.Edit{DisplayName: text("Göran"), User: text("")})
		if err != nil || kept.Account.DisplayName != "Göran" || h.list(t)[0].User != a.Email || h.imap.LoginAttempts() != logins {
			t.Fatalf("name change: %+v %v", kept, err)
		}
		gone := a.IMAP
		gone.Port = 1
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &gone, Label: text("Work")}); err == nil {
			t.Fatal("servers nobody answers on were kept")
		}
		if got := h.list(t)[0]; got.IMAP != a.IMAP || got.Label != "" {
			t.Errorf("a refused change left %+v", got)
		}
		other := imapserver.Start(t, imapserver.Options{})
		at := a.IMAP
		at.Port = other.Port()
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at}); err != nil || other.LoginAttempts() != 1 {
			t.Errorf("the new server was not checked: %v", err)
		}
		if _, err := h.service.Change(ctx, model.NewAccountID(), accounts.Edit{Label: text("X")}); !errors.Is(err, accounts.ErrNoSuchAccount) {
			t.Errorf("an absent account: %v", err)
		}
		browser := model.Account{Auth: model.AuthOAuth}
		secret := model.NewSecret("x")
		if err := accounts.CheckEdit(browser, accounts.Edit{User: text("u")}); !errors.Is(err, accounts.ErrProviderOwns) {
			t.Errorf("a browser sign-in's user: %v", err)
		}
		if err := accounts.CheckEdit(browser, accounts.Edit{Password: &secret}); !errors.Is(err, accounts.ErrSignsInInBrowser) {
			t.Errorf("a browser sign-in's password: %v", err)
		}
		if err := accounts.CheckEdit(browser, accounts.Edit{Label: text("Work")}); err != nil {
			t.Errorf("a name: %v", err)
		}
	}) {
		return
	}

	if !t.Run("what changes while a change is checked is kept, a moved or removed account is not overwritten", func(t *testing.T) {
		ownDomain(t)
		a := h.added(t)
		secret := model.NewSecret(imapserver.Password)
		h.whenLogin(func() {
			if err := h.service.SetSignature(ctx, a.ID, "-- \nJK"); err != nil {
				t.Error(err)
			}
			if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "sales@example.org"}, true); err != nil {
				t.Error(err)
			}
		})
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Label: text("Work"), Password: &secret}); err != nil {
			t.Fatal(err)
		}
		if got := h.list(t)[0]; got.Label != "Work" || got.Signature != "-- \nJK" || len(got.Addresses) != 1 {
			t.Errorf("accounts = %+v", got)
		}

		other, third := imapserver.Start(t, imapserver.Options{}), imapserver.Start(t, imapserver.Options{})
		other.OnLogin(func() {
			moved := h.list(t)[0]
			moved.IMAP.Port = third.Port()
			if err := h.service.Store.SaveAccount(ctx, moved); err != nil {
				t.Error(err)
			}
		})
		at := a.IMAP
		at.Port = other.Port()
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at}); !errors.Is(err, accounts.ErrChangedMeanwhile) {
			t.Errorf("a checked server that moved meanwhile: %v", err)
		}
		if got := h.list(t)[0]; got.IMAP.Port != third.Port() {
			t.Errorf("the other change was overwritten: %+v", got.IMAP)
		}

		if err := h.service.Store.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		h.whenLogin(func() {
			_ = h.service.Store.RemoveAccount(ctx, a.ID)
			_ = h.secrets.Remove(accounts.PasswordKey(a.ID))
		})
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Label: text("Again"), Password: &secret}); !errors.Is(err, accounts.ErrNoSuchAccount) {
			t.Errorf("a removed account: %v", err)
		}
		if len(h.list(t)) != 0 || len(h.secrets.Keys()) != 0 {
			t.Error("a change brought the removed account or its password back")
		}
	}) {
		return
	}

	if !t.Run("a new password is checked with its servers, forgets push refusals, and goes back if it cannot be kept", func(t *testing.T) {
		ownDomain(t)
		a := h.added(t)
		other := imapserver.Start(t, imapserver.Options{})
		other.AcceptPassword("new secret")
		h.smtp.AcceptPassword("new secret")
		t.Cleanup(func() { h.smtp.AcceptPassword(imapserver.Password) })
		at := a.IMAP
		at.Port = other.Port()
		secret := model.NewSecret("new secret")
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &secret}); err == nil {
			t.Fatal("a password the kept servers refuse was kept")
		}
		if h.password(t, a.ID) != imapserver.Password {
			t.Fatal("the refused password was kept")
		}
		if err := h.service.Store.SetPushRetry(ctx, store.PushRetry{Account: a.ID, Refused: "push_refused"}); err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at, Password: &secret}); err != nil {
			t.Fatal(err)
		}
		if h.password(t, a.ID) != "new secret" || h.list(t)[0].IMAP != at {
			t.Error("the password and the servers were not kept together")
		}
		if _, ok, err := h.service.Store.PushRetry(ctx, a.ID); err != nil || ok {
			t.Errorf("a push refusal outlived the new password: %v", err)
		}
		blank := model.NewSecret("")
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &blank}); !errors.Is(err, accounts.ErrBlankPassword) {
			t.Errorf("a blank password: %v", err)
		}
		h.secrets.Err = errors.New("the keychain is locked")
		back := a.IMAP
		if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &back, Label: text("Work"), Password: &secret}); err == nil {
			t.Error("a password that cannot be kept was answered kept")
		}
		h.secrets.Err = nil
		if got := h.list(t)[0]; got.IMAP != at || got.Label != "" {
			t.Errorf("the account is not as it was: %+v", got)
		}
	}) {
		return
	}

	if !t.Run("a default signature is given once, replaced while unchanged, never over an own one", func(t *testing.T) {
		ownDomain(t)
		bare, own := h.keep(t, "a@example.org", ""), h.keep(t, "b@example.org", "Anna")
		if err := h.service.SetDefaultSignature(ctx, "Pat at home"); err != nil {
			t.Fatal(err)
		}
		if h.signatureOf(t, bare.ID) != "Pat at home" || h.signatureOf(t, own.ID) != "Anna" {
			t.Fatalf("given %q and %q", h.signatureOf(t, bare.ID), h.signatureOf(t, own.ID))
		}
		if err := h.service.SetSignature(ctx, bare.ID, ""); err != nil {
			t.Fatal(err)
		}
		if err := h.service.SetDefaultSignature(ctx, "Pat, from the Mac"); err != nil {
			t.Fatal(err)
		}
		if h.signatureOf(t, bare.ID) != "" {
			t.Error("a cleared signature was filled again")
		}
		carrying := h.keep(t, "c@example.org", "Pat, from the Mac")
		carrying.SignatureIsDefault = true
		if err := h.service.Store.SaveAccount(ctx, carrying); err != nil {
			t.Fatal(err)
		}
		if err := h.service.SetDefaultSignature(ctx, "Pat again"); err != nil {
			t.Fatal(err)
		}
		if got := h.stored(t, carrying.ID); got.Signature != "Pat again" || !got.SignatureIsDefault {
			t.Errorf("the account carrying the default: %q", got.Signature)
		}
		if err := h.service.SetSignature(ctx, carrying.ID, "Pat again"); err != nil {
			t.Fatal(err)
		}
		if h.stored(t, carrying.ID).SignatureIsDefault {
			t.Error("a signature the owner wrote is still marked as the default")
		}
		added := h.added(t)
		if got := h.stored(t, added.ID); got.Signature != "Pat again" || !got.SignatureIsDefault {
			t.Errorf("a new account got %q", got.Signature)
		}
		if err := h.service.SetDefaultSignature(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if got := h.stored(t, added.ID); got.Signature != "" || !got.SignatureIsDefault {
			t.Errorf("after clearing the default: %q", got.Signature)
		}
		if got, err := h.service.DefaultSignature(ctx); err != nil || got != "" {
			t.Errorf("the default reads %q %v", got, err)
		}
	}) {
		return
	}

	if !t.Run("sender addresses are checked with the server, kept, updated and removed", func(t *testing.T) {
		ownDomain(t)
		a := h.added(t)
		add := func(email string, fromSource bool) error {
			return h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: email, Name: "Info"}, fromSource)
		}
		if err := add("info@example.org", false); err != nil || len(h.addresses(t, a.ID)) != 1 || len(h.smtp.Received()) != 0 {
			t.Fatalf("an accepted address: %v", err)
		}
		h.smtp.RefuseSender("no@example.org", 553)
		var refused *accounts.SenderRefusedError
		if err := add("no@example.org", false); !errors.Is(err, accounts.ErrSenderRefused) || !errors.As(err, &refused) || refused.Code != 553 {
			t.Errorf("a refused address: %v", err)
		}
		h.smtp.RefuseSender("later@example.org", 451)
		if err := add("later@example.org", false); !errors.Is(err, accounts.ErrSenderUnchecked) || errors.Is(err, accounts.ErrSenderRefused) {
			t.Errorf("a transient answer: %v", err)
		}
		auths := h.smtp.AuthAttempts()
		if err := add("no@example.org", true); err != nil || h.smtp.AuthAttempts() != auths {
			t.Errorf("an address the source accepted was checked: %v", err)
		}
		if err := add("INFO@example.org", false); !errors.Is(err, accounts.ErrSenderExists) {
			t.Errorf("twice: %v", err)
		}
		if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "x\r\n@example.org"}, false); !errors.Is(err, model.ErrInvalidAccount) {
			t.Errorf("a broken address: %v", err)
		}
		change := model.SenderAddress{Email: "Info@example.org", Name: "Inf", Signature: "-- I", OwnSignature: true}
		if err := h.service.UpdateAddress(ctx, a.ID, change); err != nil {
			t.Fatal(err)
		}
		if got := h.addresses(t, a.ID)[0]; got.Email != "info@example.org" || got.Name != "Inf" || !got.OwnSignature {
			t.Errorf("updated: %+v", got)
		}
		if err := h.service.RemoveAddress(ctx, a.ID, "nobody@example.org"); !errors.Is(err, accounts.ErrNoSuchSender) {
			t.Errorf("an unknown address: %v", err)
		}
		if err := h.service.RemoveAddress(ctx, a.ID, "INFO@example.org"); err != nil || len(h.addresses(t, a.ID)) != 1 {
			t.Errorf("removed: %v", err)
		}

		h.smtp.OnMailFrom(func() {
			h.smtp.OnMailFrom(nil)
			if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "first@example.org"}, true); err != nil {
				t.Error(err)
			}
		})
		if err := add("second@example.org", false); err != nil || len(h.addresses(t, a.ID)) != 3 {
			t.Errorf("an address added while checking was lost: %v", err)
		}

		saved := h.stored(t, a.ID)
		saved.SMTP.Port = 1
		if err := h.service.Store.SaveAccount(ctx, saved); err != nil {
			t.Fatal(err)
		}
		if err := add("third@example.org", false); !errors.Is(err, accounts.ErrSenderUnchecked) {
			t.Errorf("an uncheckable server: %v", err)
		}
		saved.MailVia = model.MailViaGraph
		if err := h.service.Store.SaveAccount(ctx, saved); err != nil {
			t.Fatal(err)
		}
		if err := add("fourth@example.org", false); err != nil {
			t.Errorf("a Graph mail account is checked over SMTP: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a change and a removal take turns, and a waiting change can be cancelled", func(t *testing.T) {
		ownDomain(t)
		a := h.added(t)
		inside, held := make(chan struct{}, 1), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		t.Cleanup(release)
		h.whenLogin(func() {
			inside <- struct{}{}
			wait.Recv(t, "the change released", held)
		})
		secret := model.NewSecret(imapserver.Password)
		changed, removed := make(chan error, 1), make(chan error, 1)
		go func() { _, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &secret}); changed <- err }()
		wait.Recv(t, "the change under way", inside)
		cctx, cancel := context.WithCancel(ctx)
		cancelled := make(chan error, 1)
		go func() { _, err := h.service.Change(cctx, a.ID, accounts.Edit{Label: text("Work")}); cancelled <- err }()
		wait.Until(t, "the second change waiting", func() bool { return h.service.WaitingForTurn() == 1 })
		cancel()
		if err := wait.Recv(t, "the cancelled change", cancelled); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		go func() { removed <- h.service.Remove(ctx, a.ID) }()
		wait.Until(t, "the removal waiting", func() bool { return h.service.WaitingForTurn() == 1 })
		if len(removed) != 0 || h.list(t)[0].Label != "" {
			t.Fatal("the removal or the cancelled change did not wait")
		}
		release()
		if err := wait.Recv(t, "the change", changed); err != nil {
			t.Fatal(err)
		}
		if err := wait.Recv(t, "the removal", removed); err != nil {
			t.Fatal(err)
		}
		if len(h.secrets.Keys()) != 0 {
			t.Errorf("secrets left behind: %v", h.secrets.Keys())
		}
		h.login.Store(nil)
	}) {
		return
	}

	if !t.Run("a removal takes the secrets, tells a leaver first, and leaves the account if a secret cannot be taken", func(t *testing.T) {
		ownDomain(t)
		l := &leaver{secrets: h.secrets}
		h.service.Sources = append(h.service.Sources, l)
		t.Cleanup(func() { h.service.Sources = nil })
		a, other := h.added(t), h.added(t)
		if err := h.secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("refresh")); err != nil {
			t.Fatal(err)
		}
		if err := h.service.Remove(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if all := h.list(t); len(all) != 1 || all[0].ID != other.ID || !slices.Equal(h.secrets.Keys(), []string{accounts.PasswordKey(other.ID)}) {
			t.Errorf("accounts %+v, secrets %v", all, h.secrets.Keys())
		}
		if len(l.left) != 1 || l.left[0].ID != a.ID || !l.signIn[0] {
			t.Errorf("the leaver was told %+v, could sign in %v", l.left, l.signIn)
		}
		l.refuses = errors.New("not this one")
		if err := h.service.Remove(ctx, other.ID); !errors.Is(err, l.refuses) || len(h.list(t)) != 1 || h.password(t, other.ID) == "" {
			t.Fatalf("a removal a source refuses: %v", err)
		}
		l.refuses = nil
		h.secrets.Err = errors.New("the keychain refused")
		if err := h.service.Leave(ctx, other.ID); err == nil {
			t.Fatal("leaving with a secret that cannot be taken answered no error")
		}
		h.secrets.Err = nil
		if leaving, err := h.service.Store.Leaving(ctx); err != nil || len(h.list(t)) != 1 || len(leaving) != 0 {
			t.Errorf("the account is not as it was: %+v %v", leaving, err)
		}
		if err := h.service.Leave(ctx, other.ID); err != nil {
			t.Fatal(err)
		}
		if err := h.service.Store.RunUpkeep(ctx, store.UpkeepOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := h.service.FinishRemoval(ctx, other.ID, nil); err != nil {
			t.Errorf("finishing a removal the upkeep finished: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a reset waits for a change, keeps the secrets, and has the sources forget the account", func(t *testing.T) {
		ownDomain(t)
		a := h.added(t)
		if err := h.secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("refresh")); err != nil {
			t.Fatal(err)
		}
		inside, held := make(chan struct{}, 1), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		t.Cleanup(release)
		h.whenLogin(func() {
			inside <- struct{}{}
			wait.Recv(t, "the change released", held)
		})
		secret := model.NewSecret(imapserver.Password)
		changed, reset := make(chan error, 1), make(chan error, 1)
		go func() { _, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &secret}); changed <- err }()
		wait.Recv(t, "the change under way", inside)
		var mu sync.Mutex
		drops := 0
		go func() {
			reset <- h.service.Reset(ctx, a.ID, func(context.Context) error { mu.Lock(); drops++; mu.Unlock(); return nil })
		}()
		wait.Until(t, "the reset waiting", func() bool { return h.service.WaitingForTurn() == 1 })
		mu.Lock()
		early := drops
		mu.Unlock()
		release()
		wait.Recv(t, "the change", changed)
		if err := wait.Recv(t, "the reset", reset); err != nil || early != 0 || drops != 1 {
			t.Errorf("reset: %v, dropped %d before and %d in all", err, early, drops)
		}
		for _, key := range []string{accounts.PasswordKey(a.ID), accounts.RefreshKey(a.ID)} {
			if _, ok, _ := h.secrets.Get(key); !ok {
				t.Errorf("the reset took %s", key)
			}
		}
		h.login.Store(nil)
	}) {
		return
	}
}
