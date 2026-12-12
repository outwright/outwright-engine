// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// browserProvider is an OAuth provider for the tests whose accounts sign in in the browser, over
// the fake authorization server, with their mail on the fake mail servers.
type browserProvider struct {
	client  oauth.Client
	tokens  *accounts.Tokens
	servers accounts.Servers
}

func (p browserProvider) ID() model.ProviderID                  { return testProvider }
func (p browserProvider) Tokens() accounts.TokenSource          { return p.tokens }
func (p browserProvider) OAuth() oauth.Client                   { return p.client }
func (p browserProvider) Scopes(r accounts.Resource) []string   { return testScopes(r) }
func (p browserProvider) Servers() accounts.Servers             { return p.servers }
func (p browserProvider) withRedirect(r string) browserProvider { p.client.Redirect = r; return p }

// signInHarness is a service with the browser provider registered, the fake browser and the
// fake authorization server.
type signInHarness struct {
	harness
	server   *oauthserver.Server
	browser  *fake.Browser
	provider browserProvider
}

func newSignIn(t *testing.T) signInHarness {
	t.Helper()
	h := signInHarness{harness: newHarness(t), server: oauthserver.Start(t, oauthserver.Config{Address: "jk@example.org"}), browser: &fake.Browser{Visit: true}}
	h.provider = browserProvider{
		client: oauth.Client{Authorize: h.server.Authorize, Token: h.server.Token, ClientID: h.server.ClientID(), Scopes: testMailScopes},
		servers: accounts.Servers{
			IMAP: h.account.IMAP, SMTP: h.account.SMTP, CalendarVia: model.CalendarViaGraph, ContactsVia: model.ContactsViaGraph,
		},
	}
	h.provider.tokens = &accounts.Tokens{
		Secrets: h.secrets, Refresher: accounts.OAuthRefresher{Client: h.provider.client, Scopes: testScopes},
	}
	h.service.Providers.Register(h.provider)
	h.service.Browser = h.browser
	return h
}

func (h signInHarness) signIn(t *testing.T, email string) model.Account {
	t.Helper()
	a, err := h.service.SignIn(context.Background(), testProvider, email)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// nothingKept checks that a failed sign-in kept no account and no secret.
func (h signInHarness) nothingKept(t *testing.T) {
	t.Helper()
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts kept: %d", len(all))
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("secrets kept: %v", keys)
	}
}

func TestASignInInTheBrowserKeepsTheAccount(t *testing.T) {
	h := newSignIn(t)
	a := h.signIn(t, "jk@example.org")
	if a.Email != "jk@example.org" || a.User != "jk@example.org" || a.DisplayName != "G Ekström" ||
		a.Auth != model.AuthOAuth || a.Provider != testProvider || a.IMAP != h.account.IMAP || a.SMTP != h.account.SMTP ||
		a.CalendarVia != model.CalendarViaGraph || a.ContactsVia != model.ContactsViaGraph {
		t.Errorf("account = %+v", a)
	}
	if all := h.list(t); len(all) != 1 || all[0].ID != a.ID {
		t.Fatalf("accounts = %+v", all)
	}
	if refresh, ok, _ := h.secrets.Get(accounts.RefreshKey(a.ID)); !ok || refresh.IsZero() {
		t.Error("no refresh token kept")
	}
	// The sign-in's own token is held: the first sync needs no renewal.
	issued := h.server.Issued()
	c, err := h.service.Credentials(context.Background(), a)
	if err != nil || c.AccessToken.Reveal() != issued[len(issued)-1] || h.server.Requests() != 1 {
		t.Errorf("credential: %v, %d token requests", err, h.server.Requests())
	}
	// And it signs in to the mail servers.
	h.imap.AcceptToken(c.AccessToken.Reveal(), "")
	h.smtp.AcceptToken(c.AccessToken.Reveal(), "jk@example.org")
	if err := accounts.Check(context.Background(), a, c, lineconn.Options{}); err != nil {
		t.Errorf("check: %v", err)
	}
}

// The browser is shown the authorize URL: the provider's, PKCE, the address as a hint, and a
// redirect to this computer.
func TestTheBrowserIsShownTheAuthorizeURL(t *testing.T) {
	h := newSignIn(t)
	h.signIn(t, "jk@example.org")
	opened := h.browser.Opened()
	if len(opened) != 1 {
		t.Fatalf("opened %d pages", len(opened))
	}
	u, err := url.Parse(opened[0])
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	redirect, _ := url.Parse(q.Get("redirect_uri"))
	if u.Scheme+"://"+u.Host+u.Path != h.server.Authorize || q.Get("login_hint") != "jk@example.org" ||
		q.Get("code_challenge") == "" || q.Has("code_verifier") || redirect == nil || redirect.Hostname() != "127.0.0.1" {
		t.Errorf("opened %s", u.Redacted())
	}
}

// A registration whose loopback redirect is named localhost is answered at localhost.
func TestTheRegistrationNamesTheLoopbackHost(t *testing.T) {
	h := newSignIn(t)
	h.service.Providers = accounts.NewRegistry(accounts.Standard{}, h.provider.withRedirect("http://localhost"))
	h.signIn(t, "jk@example.org")
	q, _ := url.Parse(h.browser.Opened()[0])
	if redirect, _ := url.Parse(q.Query().Get("redirect_uri")); redirect == nil || redirect.Hostname() != "localhost" {
		t.Errorf("redirect %v", redirect)
	}
}

func TestASignInCancelledWhileWaitingKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	h.browser.Visit = false
	ctx, cancel := context.WithCancel(context.Background())
	h.browser.OnOpen = func(string) { cancel() }
	_, err := h.service.SignIn(ctx, testProvider, "jk@example.org")
	if !errors.Is(err, oauth.ErrCancelled) {
		t.Fatalf("err = %v", err)
	}
	h.nothingKept(t)
	if h.server.Requests() != 0 {
		t.Error("a token was asked for")
	}
}

func TestASignInWithNoAnswerInTimeKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	h.browser.Visit = false
	// A timeout that has passed by the time the sign-in waits, as one the owner let run out.
	h.service.SignInTimeout = time.Nanosecond
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, oauth.ErrTimedOut) {
		t.Fatalf("err = %v", err)
	}
	h.nothingKept(t)
}

// A redirect with someone else's state is turned away and keeps nothing; the sign-in goes on and
// takes the right one after it.
func TestAWrongStateIsTurnedAwayAndTheSignInGoesOn(t *testing.T) {
	h := newSignIn(t)
	h.browser.Visit = false
	forgedStatus := make(chan int, 1)
	h.browser.OnOpen = func(page string) {
		u, _ := url.Parse(page)
		forged, _ := url.Parse(u.Query().Get("redirect_uri"))
		forged.RawQuery = url.Values{"code": {"stolen"}, "state": {"someone-else"}}.Encode()
		status := 0
		if resp, err := http.Get(forged.String()); err == nil {
			status = resp.StatusCode
			resp.Body.Close()
		}
		forgedStatus <- status
		if resp, err := http.Get(page); err == nil {
			resp.Body.Close()
		}
	}
	a, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org")
	if err != nil || a.Email != "jk@example.org" {
		t.Fatalf("account %+v, err = %v", a, err)
	}
	if status := <-forgedStatus; status != http.StatusBadRequest {
		t.Errorf("the forged redirect was answered %d", status)
	}
}

func TestADeclinedSignInKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	h.server.RefuseAuthorize("access_denied")
	_, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org")
	if !errors.Is(err, &oauth.Error{Kind: oauth.KindRefused, Code: "access_denied"}) {
		t.Fatalf("err = %v", err)
	}
	h.nothingKept(t)
}

func TestABrowserThatDoesNotOpenKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	h.browser.Err = errors.New("no browser")
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, h.browser.Err) {
		t.Fatalf("err = %v", err)
	}
	h.nothingKept(t)
	h.service.Browser = nil
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrNoBrowser) {
		t.Fatalf("no browser: %v", err)
	}
}

// A sign-in that names nobody (no id token) keeps nothing.
func TestASignInNamingNoAddressKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	h.server.Script(oauthserver.Answer("a", "r", 3600))
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrNoAddress) {
		t.Fatalf("err = %v", err)
	}
	h.nothingKept(t)
}

// An answer without a refresh token (no offline_access) cannot keep the account signed in.
func TestASignInWithoutARefreshTokenKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	h.server.Script(httpserver.JSON(200, `{"token_type":"Bearer","access_token":"a","expires_in":3600,"id_token":"e30.eyJwcmVmZXJyZWRfdXNlcm5hbWUiOiJqa0BleGFtcGxlLm9yZyJ9.c2ln"}`))
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, oauth.ErrMalformed) {
		t.Fatalf("err = %v", err)
	}
	h.nothingKept(t)
}

func TestNoTokenIsInTheStoreFile(t *testing.T) {
	h := newSignIn(t)
	a := h.signIn(t, "jk@example.org")
	refresh, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(a.ID), a)
	issued := h.server.Issued()
	for _, path := range []string{h.dbPath, h.dbPath + "-wal"} {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{refresh.Reveal(), issued[0]} {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s holds a token", path)
			}
		}
	}
}

// Signing in again to an account that needs it keeps the account and its settings, and its sync
// goes on with the new sign-in.
func TestSigningInAgainKeepsTheAccount(t *testing.T) {
	h := newSignIn(t)
	first := h.signIn(t, "jk@example.org")
	first.Signature = "kept"
	if err := h.service.Store.SaveAccount(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	refresh, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(first.ID), first)
	h.server.Revoke(refresh.Reveal())
	h.provider.tokens.Forget(first.ID)
	if _, err := h.service.Credentials(context.Background(), first); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("revoked: %v", err)
	}
	again := h.signIn(t, "JK@example.org")
	if again.ID != first.ID || again.Signature != "kept" || len(h.list(t)) != 1 {
		t.Errorf("again = %+v", again)
	}
	if _, err := h.service.Credentials(context.Background(), again); err != nil {
		t.Errorf("after signing in again: %v", err)
	}
}

// Signing in again forgets what push renewal kept of the account's failures: a refusal while the
// sign-in was gone (or without consent) no longer holds, and push is made again at once.
func TestSigningInAgainForgetsPushRefusals(t *testing.T) {
	h := newSignIn(t)
	first := h.signIn(t, "jk@example.org")
	ctx := context.Background()
	if err := h.service.Store.SetPushRetry(ctx, store.PushRetry{Account: first.ID, Refused: "push_refused"}); err != nil {
		t.Fatal(err)
	}
	h.signIn(t, "jk@example.org")
	if r, ok, err := h.service.Store.PushRetry(ctx, first.ID); err != nil || ok {
		t.Errorf("kept %+v, %v", r, err)
	}
}

// Asked to sign an account in again, the owner signs in as someone else: ErrOtherAccount, and
// nothing is kept, neither another account nor a refresh token (signInAgainAsAnotherAddressChangesNothing).
func TestSigningInAgainAsAnotherAddressKeepsNothing(t *testing.T) {
	h := newSignIn(t)
	earlier := model.NewAccount(model.NewAccountID(), "earlier@example.org", h.account.IMAP, h.account.SMTP)
	earlier.DisplayName, earlier.Auth, earlier.Provider = "Earlier", model.AuthOAuth, testProvider
	if err := h.service.Store.SaveAccount(context.Background(), earlier); err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.SignIn(context.Background(), testProvider, "Earlier@example.org"); !errors.Is(err, accounts.ErrOtherAccount) {
		t.Fatalf("err = %v", err)
	}
	if all := h.list(t); len(all) != 1 || all[0].ID != earlier.ID {
		t.Errorf("accounts = %+v", all)
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("secrets kept: %v", keys)
	}
	if _, err := h.service.Credentials(context.Background(), earlier); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Errorf("the account holds a token: %v", err)
	}
}

// An address already added on another provider (the owner's own server) is not taken over.
func TestAnAddressOfAnotherProviderIsNotTakenOver(t *testing.T) {
	h := newSignIn(t)
	own := h.account
	own.Email = "jk@example.org"
	if err := h.service.Store.SaveAccount(context.Background(), own); err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrAlreadyAdded) {
		t.Fatalf("err = %v", err)
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("secrets kept: %v", keys)
	}
}

// The owner's own server signs in with a password, and a provider the build does not carry with
// nothing: neither opens the browser.
func TestOnlyABrowserProviderSignsIn(t *testing.T) {
	h := newSignIn(t)
	for _, p := range []model.ProviderID{model.Standard, "gone"} {
		if _, err := h.service.SignIn(context.Background(), p, "jk@example.org"); !errors.Is(err, accounts.ErrProviderUnavailable) {
			t.Errorf("%s: %v", p, err)
		}
	}
	if n := len(h.browser.Opened()); n != 0 {
		t.Errorf("%d pages opened", n)
	}
}

// A store that refuses the account leaves no refresh token behind.
func TestAnAccountTheStoreRefusesKeepsNoToken(t *testing.T) {
	h := newSignIn(t)
	db, err := sql.Open("sqlite", h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON account BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); err == nil {
		t.Fatal("the account was kept")
	}
	h.nothingKept(t)
}

// withMailVia is the harness with its provider bringing its accounts' mail over via, its Graph at
// graphBase.
func (h signInHarness) withMailVia(via model.MailVia, graphBase string) signInHarness {
	h.provider.servers.MailVia, h.provider.servers.Graph = via, graphBase
	h.service.Providers = accounts.NewRegistry(accounts.Standard{}, h.provider)
	return h
}

// An account signed in keeps the mail type its provider gives, IMAP when it gives none.
func TestSignInStoresTheProvidersMailVia(t *testing.T) {
	for via, want := range map[model.MailVia]model.MailVia{
		"": model.MailViaIMAP, model.MailViaIMAP: model.MailViaIMAP, model.MailViaGraph: model.MailViaGraph,
	} {
		h := newSignIn(t).withMailVia(via, "")
		a := h.signIn(t, "jk@example.org")
		stored, err := h.service.Store.Account(context.Background(), a.ID)
		if err != nil || a.MailVia != want || stored.MailVia != want {
			t.Errorf("provider's %q: signed in %q, stored %q (%v)", via, a.MailVia, stored.MailVia, err)
		}
	}
}

// A provider that later brings its mail another way changes no account kept: neither signing in
// again nor deciding the undecided ones.
func TestAStoredMailViaIsNeverChangedByTheProvider(t *testing.T) {
	h := newSignIn(t).withMailVia(model.MailViaIMAP, "")
	a := h.signIn(t, "jk@example.org")
	h = h.withMailVia(model.MailViaGraph, "")
	ctx := context.Background()
	if again := h.signIn(t, "jk@example.org"); again.ID != a.ID || again.MailVia != model.MailViaIMAP {
		t.Errorf("signed in again: %+v", again)
	}
	if err := h.service.DecideMailVia(ctx); err != nil {
		t.Fatal(err)
	}
	if stored, err := h.service.Store.Account(ctx, a.ID); err != nil || stored.MailVia != model.MailViaIMAP {
		t.Errorf("stored %q (%v)", stored.MailVia, err)
	}
}

// An account whose mail comes over Graph signs in for Graph: the code is redeemed for Graph's
// scopes with the id token's, never mail's, and that token is held for Graph.
func TestSignInOfAGraphMailAccountExchangesForGraph(t *testing.T) {
	h := newSignIn(t).withMailVia(model.MailViaGraph, "")
	a := h.signIn(t, "jk@example.org")
	asked := h.server.Scopes()
	if len(asked) != 1 {
		t.Fatalf("token requests: %q", asked)
	}
	got := strings.Fields(asked[0])
	for _, want := range append(slices.Clone(testGraphScopes), "openid", "email") {
		if !slices.Contains(got, want) {
			t.Errorf("exchange asked %q, not %q", got, want)
		}
	}
	for _, mail := range testMailScopes {
		if !slices.Contains(testGraphScopes, mail) && mail != "openid" && mail != "email" && slices.Contains(got, mail) {
			t.Errorf("exchange asked for mail's %q", mail)
		}
	}
	issued := h.server.Issued()
	token, err := h.provider.tokens.AccessToken(context.Background(), a, accounts.ResourceGraph)
	if err != nil || token.Reveal() != issued[len(issued)-1] || h.server.Requests() != 1 {
		t.Errorf("graph token: %v, %d token requests", err, h.server.Requests())
	}
}

func TestASignInKeepsTheTenant(t *testing.T) {
	h := newSignIn(t)
	a := h.signIn(t, "jk@example.org")
	if a.Tenant != "tenant-1" {
		t.Errorf("tenant = %q", a.Tenant)
	}
	if all := h.list(t); len(all) != 1 || all[0].Tenant != "tenant-1" {
		t.Errorf("kept = %+v", all)
	}
}

func TestASignInAgainKeepsTheNewTenant(t *testing.T) {
	h := newSignIn(t)
	a := h.signIn(t, "jk@example.org")
	a.Tenant = "old"
	if err := h.service.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	again := h.signIn(t, "jk@example.org")
	if again.Tenant != "tenant-1" {
		t.Errorf("tenant = %q", again.Tenant)
	}
	if all := h.list(t); len(all) != 1 || all[0].Tenant != "tenant-1" {
		t.Errorf("kept = %+v", all)
	}
}

// A token whose id names a tenant but no address signs nobody in.
func TestASignInWithoutAnAddressIsRefusedEvenWithATenant(t *testing.T) {
	h := newSignIn(t)
	h.server.Script(httpserver.JSON(200, `{"access_token":"a","refresh_token":"r","token_type":"Bearer","expires_in":60,"id_token":"e30.`+
		base64.RawURLEncoding.EncodeToString([]byte(`{"tid":"t-1"}`))+`.c2ln"}`))
	if _, err := h.service.SignIn(context.Background(), testProvider, "jk@example.org"); !errors.Is(err, accounts.ErrNoAddress) {
		t.Errorf("err = %v", err)
	}
	h.nothingKept(t)
}
