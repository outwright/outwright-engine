// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// An account that signs in in the browser, over the fake authorization server: what the browser
// is shown, what is kept when it works and nothing when it does not, and signing in again.
func TestBrowserSignIn(t *testing.T) {
	ctx := context.Background()
	h := newSignIn(t)
	step := func(t *testing.T) signInHarness {
		t.Helper()
		h.fresh(t)
		h.browser.Visit, h.browser.Err, h.browser.OnOpen = true, nil, nil
		h.service.Browser, h.service.SignInTimeout = h.browser, 0
		h.service.Providers = accounts.NewRegistry(accounts.Standard{}, h.provider)
		return h
	}

	if !t.Run("a sign-in keeps the account, its token first, and shows the browser the authorize URL", func(t *testing.T) {
		step(t)
		a := h.signIn(t, "jk@example.org")
		if a.Email != "jk@example.org" || a.User != "jk@example.org" || a.DisplayName != "G Ekström" || a.Auth != model.AuthOAuth ||
			a.Provider != testProvider || a.IMAP != h.account.IMAP || a.CalendarVia != model.CalendarViaGraph || a.Tenant != "tenant-1" {
			t.Errorf("account = %+v", a)
		}
		if all := h.list(t); len(all) != 1 || all[0].ID != a.ID || all[0].Tenant != "tenant-1" {
			t.Fatalf("accounts = %+v", all)
		}
		if refresh, ok, _ := h.secrets.Get(accounts.RefreshKey(a.ID)); !ok || refresh.IsZero() {
			t.Error("no refresh token kept")
		}
		issued := h.server.Issued()
		requests := h.server.Requests()
		c, err := h.service.Credentials(ctx, a)
		if err != nil || c.AccessToken.Reveal() != issued[len(issued)-1] || h.server.Requests() != requests {
			t.Errorf("the sign-in's token was not held: %v", err)
		}
		h.imap.AcceptToken(c.AccessToken.Reveal(), "")
		h.smtp.AcceptToken(c.AccessToken.Reveal(), "jk@example.org")
		if err := accounts.Check(ctx, a, c, lineconn.Options{}); err != nil {
			t.Errorf("check: %v", err)
		}
		opened := h.browser.Opened()
		u, _ := url.Parse(opened[len(opened)-1])
		q := u.Query()
		redirect, _ := url.Parse(q.Get("redirect_uri"))
		if u.Scheme+"://"+u.Host+u.Path != h.server.Authorize || q.Get("login_hint") != "jk@example.org" || q.Get("code_challenge") == "" ||
			q.Has("code_verifier") || redirect == nil || redirect.Hostname() != "127.0.0.1" {
			t.Errorf("opened %s", u.Redacted())
		}
		h.service.Providers = accounts.NewRegistry(accounts.Standard{}, h.provider.withRedirect("http://localhost"))
		h.signIn(t, "other@example.org")
		opened = h.browser.Opened()
		u, _ = url.Parse(opened[len(opened)-1])
		if redirect, _ := url.Parse(u.Query().Get("redirect_uri")); redirect == nil || redirect.Hostname() != "localhost" {
			t.Errorf("the registration's loopback host is not named: %v", redirect)
		}
	}) {
		return
	}

	if !t.Run("a sign-in that is cancelled, times out, is declined, has no browser or a wrong state keeps nothing", func(t *testing.T) {
		step(t)
		h.browser.Visit = false
		cx, cancel := context.WithCancel(ctx)
		h.browser.OnOpen = func(string) { cancel() }
		requests := h.server.Requests()
		if _, err := h.service.SignIn(cx, testProvider, "jk@example.org"); !errors.Is(err, oauth.ErrCancelled) || h.server.Requests() != requests {
			t.Errorf("cancelled: %v", err)
		}
		h.nothingKept(t)
		h.browser.OnOpen = nil
		h.service.SignInTimeout = time.Nanosecond
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, oauth.ErrTimedOut) {
			t.Errorf("timed out: %v", err)
		}
		h.nothingKept(t)
		h.service.SignInTimeout = 0

		h.server.RefuseAuthorize("access_denied")
		h.browser.Visit = true
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "access_denied"}) {
			t.Errorf("declined: %v", err)
		}
		h.nothingKept(t)
		h.server.RefuseAuthorize("")

		h.browser.Err = errors.New("no browser")
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, h.browser.Err) {
			t.Errorf("a browser that does not open: %v", err)
		}
		h.browser.Err = nil
		h.service.Browser = nil
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrNoBrowser) {
			t.Errorf("no browser: %v", err)
		}
		h.nothingKept(t)
		h.service.Browser = h.browser
		for _, p := range []model.ProviderID{model.Standard, "gone"} {
			if _, err := h.service.SignIn(ctx, p, "jk@example.org"); !errors.Is(err, accounts.ErrProviderUnavailable) {
				t.Errorf("%s: %v", p, err)
			}
		}

		h.browser.Visit = false
		status := make(chan int, 1)
		h.browser.OnOpen = func(page string) {
			u, _ := url.Parse(page)
			forged, _ := url.Parse(u.Query().Get("redirect_uri"))
			forged.RawQuery = url.Values{"code": {"stolen"}, "state": {"someone-else"}}.Encode()
			code := 0
			if resp, err := http.Get(forged.String()); err == nil {
				code = resp.StatusCode
				resp.Body.Close()
			}
			status <- code
			if resp, err := http.Get(page); err == nil {
				resp.Body.Close()
			}
		}
		if a, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); err != nil || a.Email != "jk@example.org" {
			t.Fatalf("a wrong state stopped the sign-in: %v", err)
		}
		if got := wait.Recv(t, "the forged redirect answered", status); got != http.StatusBadRequest {
			t.Errorf("the forged redirect was answered %d", got)
		}
	}) {
		return
	}

	if !t.Run("an answer with no address or no refresh token, or an account the store refuses, keeps nothing", func(t *testing.T) {
		step(t)
		h.server.Script(oauthserver.Answer("a", "r", 3))
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrNoAddress) {
			t.Errorf("no address: %v", err)
		}
		h.server.Script(httpserver.JSON(200, `{"token_type":"Bearer","access_token":"a","expires_in":3600,"id_token":"e30.eyJwcmVmZXJyZWRfdXNlcm5hbWUiOiJqa0BleGFtcGxlLm9yZyJ9.c2ln"}`))
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, oauth.ErrMalformed) {
			t.Errorf("no refresh token: %v", err)
		}
		h.nothingKept(t)
		db, err := sql.Open("sqlite", h.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON account BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); err == nil {
			t.Error("the account was kept")
		}
		h.nothingKept(t)
		if _, err := db.Exec(`DROP TRIGGER refuse`); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}

	if !t.Run("signing in again keeps the account and its signature, takes the new tenant, forgets push refusals, reprobes blocks", func(t *testing.T) {
		step(t)
		first := h.signIn(t, "jk@example.org")
		first.Signature, first.Tenant = "kept", "old"
		if err := h.service.Store.SaveAccount(ctx, first); err != nil {
			t.Fatal(err)
		}
		refresh, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(first.ID), first)
		h.server.Revoke(refresh.Reveal())
		h.provider.tokens.Forget(first.ID)
		if _, err := h.service.Credentials(ctx, first); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("revoked: %v", err)
		}
		st := h.service.Store
		if err := st.SetPushRetry(ctx, store.PushRetry{Account: first.ID, Refused: "push_refused"}); err != nil {
			t.Fatal(err)
		}
		at := time.Unix(1_700_000_000, 0)
		if err := st.BlockSender(ctx, string(first.ID), "a@example.org", at); err != nil {
			t.Fatal(err)
		}
		if err := st.SetBlockPath(ctx, string(first.ID), model.BlockPathEngine, false); err != nil {
			t.Fatal(err)
		}
		changes, _ := st.BlockChanges(ctx, string(first.ID))
		if err := st.SettleBlocks(ctx, string(first.ID), []string{"a@example.org"}, changes, at); err != nil {
			t.Fatal(err)
		}
		again := h.signIn(t, "JK@example.org")
		if again.ID != first.ID || again.Signature != "kept" || again.Tenant != "tenant-1" || len(h.list(t)) != 1 {
			t.Errorf("again = %+v", again)
		}
		if _, err := h.service.Credentials(ctx, again); err != nil {
			t.Errorf("after signing in again: %v", err)
		}
		if r, ok, err := st.PushRetry(ctx, first.ID); err != nil || ok {
			t.Errorf("a push refusal outlived the sign-in: %+v %v", r, err)
		}
		if p, _, err := st.BlockPath(ctx, string(first.ID)); err != nil || p != model.BlockPathUndecided {
			t.Errorf("block path %q %v", p, err)
		}
		if c, err := st.BlockChanges(ctx, string(first.ID)); err != nil || len(c) != 1 || c[0].Address != "a@example.org" || c[0].Remove {
			t.Errorf("block changes %+v %v", c, err)
		}
	}) {
		return
	}

	if !t.Run("signing in as another address, or over another provider's account, is refused and keeps nothing", func(t *testing.T) {
		step(t)
		earlier := model.NewAccount(model.NewAccountID(), "earlier@example.org", h.account.IMAP, h.account.SMTP)
		earlier.DisplayName, earlier.Auth, earlier.Provider = "Earlier", model.AuthOAuth, testProvider
		if err := h.service.Store.SaveAccount(ctx, earlier); err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.SignIn(ctx, testProvider, "Earlier@example.org"); !errors.Is(err, accounts.ErrOtherAccount) {
			t.Errorf("another address: %v", err)
		}
		if all := h.list(t); len(all) != 1 || len(h.secrets.Keys()) != 0 {
			t.Errorf("accounts %+v, secrets %v", all, h.secrets.Keys())
		}
		if _, err := h.service.Credentials(ctx, earlier); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("the account holds a token: %v", err)
		}
		own := h.account
		own.Email = "jk@example.org"
		if err := h.service.Store.SaveAccount(ctx, own); err != nil {
			t.Fatal(err)
		}
		if _, err := h.service.SignIn(ctx, testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrAlreadyAdded) || len(h.secrets.Keys()) != 0 {
			t.Errorf("another provider's address: %v", err)
		}
	}) {
		return
	}

	if !t.Run("the provider's way of carrying mail is kept once and never changed, a Graph account exchanges for Graph", func(t *testing.T) {
		step(t)
		for via, want := range map[model.MailVia]model.MailVia{"": model.MailViaIMAP, model.MailViaIMAP: model.MailViaIMAP, model.MailViaGraph: model.MailViaGraph} {
			g := step(t).withMailVia(via, "")
			a := g.signIn(t, "jk@example.org")
			if stored, err := g.service.Store.Account(ctx, a.ID); err != nil || a.MailVia != want || stored.MailVia != want {
				t.Errorf("provider's %q: signed in %q, stored %q (%v)", via, a.MailVia, stored.MailVia, err)
			}
		}
		step(t)
		g := h.withMailVia(model.MailViaIMAP, "")
		a := g.signIn(t, "jk@example.org")
		g = g.withMailVia(model.MailViaGraph, "")
		if again := g.signIn(t, "jk@example.org"); again.ID != a.ID || again.MailVia != model.MailViaIMAP {
			t.Errorf("signed in again: %+v", again)
		}
		if err := g.service.DecideMailVia(ctx); err != nil {
			t.Fatal(err)
		}
		if stored, _ := g.service.Store.Account(ctx, a.ID); stored.MailVia != model.MailViaIMAP {
			t.Errorf("stored %q", stored.MailVia)
		}

		step(t)
		g = h.withMailVia(model.MailViaGraph, "")
		undecided := model.NewAccount(model.NewAccountID(), "a@example.org", h.account.IMAP, h.account.SMTP)
		undecided.Provider, undecided.Auth, undecided.MailVia = testProvider, model.AuthOAuth, ""
		elsewhere := model.NewAccount(model.NewAccountID(), "b@example.org", h.account.IMAP, h.account.SMTP)
		elsewhere.Provider, elsewhere.Auth, elsewhere.MailVia = "not-in-this-build", model.AuthOAuth, ""
		kept := model.NewAccount(model.NewAccountID(), "d@example.org", h.account.IMAP, h.account.SMTP)
		kept.Provider, kept.Auth, kept.MailVia = testProvider, model.AuthOAuth, model.MailViaIMAP
		for _, x := range []model.Account{undecided, elsewhere, kept} {
			if err := g.service.Store.SaveAccount(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if err := g.service.DecideMailVia(ctx); err != nil {
				t.Fatal(err)
			}
			for id, want := range map[model.AccountID]model.MailVia{undecided.ID: model.MailViaGraph, elsewhere.ID: model.MailViaIMAP, kept.ID: model.MailViaIMAP} {
				if got, err := g.service.Store.Account(ctx, id); err != nil || got.MailVia != want {
					t.Errorf("%s is %q, not %q (%v)", got.Email, got.MailVia, want, err)
				}
			}
		}

		step(t)
		g = h.withMailVia(model.MailViaGraph, "")
		a = g.signIn(t, "jk@example.org")
		asked := strings.Fields(g.server.Scopes()[len(g.server.Scopes())-1])
		for _, want := range append(slices.Clone(testGraphScopes), "openid", "email") {
			if !slices.Contains(asked, want) {
				t.Errorf("the exchange did not ask %q: %v", want, asked)
			}
		}
		issued := g.server.Issued()
		requests := g.server.Requests()
		if tok, err := g.provider.tokens.AccessToken(ctx, a, accounts.ResourceGraph); err != nil || tok.Reveal() != issued[len(issued)-1] || g.server.Requests() != requests {
			t.Errorf("graph token: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a stale copy is read anew; a go-back to a password during a renewal keeps no refresh token", func(t *testing.T) {
		own := newSwitch(t, asked, false, false)
		now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
		own.service.Now = func() time.Time { return now }
		look := &lookups{}
		look.answer(mailScope)
		own.service.LookupOAuth = look.look
		stale := own.switched(t)
		if _, err := own.service.Change(ctx, own.account.ID, withPassword(imapserver.Password)); err != nil {
			t.Fatal(err)
		}
		now = now.Add(25 * time.Hour)
		own.service.CheckOAuthOffer(ctx, stale)
		if a, err := own.service.Store.Account(ctx, own.account.ID); err != nil {
			t.Fatal(err)
		} else if on, err := own.service.ServerSignIn(ctx, a); err != nil || !on {
			t.Errorf("the server's page is no longer a choice: %v %v", on, err)
		}

		g := newSwitch(t, asked, false, false)
		gate := &gatedSecrets{Secrets: g.secrets, key: accounts.RefreshKey(g.account.ID), entered: make(chan struct{}), release: make(chan struct{}), t: t}
		std := accounts.NewStandard(gate, g.service.Store)
		tokens, ok := std.Tokens().(*accounts.Tokens)
		if !ok {
			t.Fatalf("tokens = %T", std.Tokens())
		}
		told := &forgetTold{Tokens: tokens, forgot: make(chan struct{})}
		g.service.Providers = accounts.NewRegistry(toldStandard{Standard: std, tokens: told})
		a := g.switched(t)
		gate.mu.Lock()
		gate.armed = true
		gate.mu.Unlock()
		cx := wait.Context(t)
		renewed, changed := make(chan error, 1), make(chan error, 1)
		go func() { _, err := told.AccessToken(cx, a, accounts.ResourceSubmission); renewed <- err }()
		wait.Recv(t, "the renewal writing its refresh token", gate.entered)
		go func() {
			_, err := g.service.Change(cx, g.account.ID, withPassword(imapserver.Password))
			changed <- err
		}()
		wait.Recv(t, "the switch forgetting the account's tokens", told.forgot)
		close(gate.release)
		if err := wait.Recv(t, "the switch", changed); err != nil {
			t.Fatal(err)
		}
		wait.Recv(t, "the renewal", renewed)
		if _, ok, _ := g.secrets.Get(accounts.RefreshKey(g.account.ID)); ok {
			t.Error("a refresh token is kept beside the password")
		}
	}) {
		return
	}

	if !t.Run("an old account's refresh keeps calendars and contacts, and the refresh token sits apart from the password", func(t *testing.T) {
		const consentOnly = "https://graph.example.org/Mail.ReadWrite"
		server := oauthserver.Start(t, oauthserver.Config{})
		client := oauth.Client{Authorize: server.Authorize, Token: server.Token, ClientID: server.ClientID(), Redirect: "http://127.0.0.1:4711/", Scopes: append(slices.Clone(testMailScopes), consentOnly)}
		old := signedIn(t, server, client)
		secrets := &fake.Secrets{}
		id := loopbackAccount()
		if err := accounts.KeepSignIn(secrets, id, old); err != nil {
			t.Fatal(err)
		}
		tokens := &accounts.Tokens{Secrets: secrets, Refresher: accounts.OAuthRefresher{Client: client, Scopes: testScopes}}
		if _, err := tokens.AccessToken(ctx, id, accounts.ResourceGraph); err != nil {
			t.Fatal(err)
		}
		if granted, err := tokens.GrantedScopes(ctx, id, accounts.ResourceGraph); err != nil || accounts.HasScope(granted, consentOnly) {
			t.Errorf("granted %q, %v", granted, err)
		}
		for _, asked := range server.Scopes()[1:] {
			if slices.Contains(strings.Fields(asked), consentOnly) {
				t.Errorf("a refresh asked for %q", asked)
			}
		}

		step(t)
		a := h.account
		if err := h.service.Store.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		_ = h.secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret("pw"))
		_ = h.secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("rt"))
		pw, _, _ := h.secrets.Get(accounts.PasswordKey(a.ID))
		rt, _, _ := h.secrets.Get(accounts.RefreshKey(a.ID))
		if pw.Reveal() != "pw" || rt.Reveal() != "rt" {
			t.Fatal("one overwrote the other")
		}
		if err := h.service.Remove(ctx, a.ID); err != nil || len(h.secrets.Keys()) != 0 {
			t.Errorf("left: %v %v", h.secrets.Keys(), err)
		}
		if err := h.service.Store.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		b := step(t).added(t)
		db, err := sql.Open("sqlite", h.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON account_setting BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
			t.Fatal(err)
		}
		label, off := "Work", false
		if _, err := h.service.Change(ctx, b.ID, accounts.Edit{Label: &label, UseJMAP: &off}); err == nil {
			t.Error("a change whose Use JMAP is refused was kept")
		}
		if got := h.list(t)[0]; got.Label != b.Label {
			t.Errorf("the label is %q after a change that failed", got.Label)
		}
		_, _ = db.Exec(`DROP TRIGGER refuse`)
	}) {
		return
	}
}
