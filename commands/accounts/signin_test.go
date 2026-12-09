// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/accounts/accountstest"
)

// browserID is the test's provider whose accounts sign in in the browser.
const browserID model.ProviderID = "browser-test"

// notes is a client that keeps every progress note it is told.
type notes struct {
	owner
	mu   sync.Mutex
	said []string
}

func (n *notes) Progress(note string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.said = append(n.said, note)
}

func (n *notes) all() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.said, "\n")
}

type signInFixture struct {
	*changeFixture
	oauth    *oauthserver.Server
	browser  *accountstest.Browser
	provider *accountstest.Provider
}

// newSignInFixture is the fixture with the browser provider registered, claiming the addresses of
// example.org, and the fake browser following every page it is shown.
func newSignInFixture(t *testing.T) *signInFixture {
	t.Helper()
	f := &signInFixture{changeFixture: newChangeFixture(t)}
	f.oauth = oauthserver.Start(t, oauthserver.Config{Address: imapserver.User, Name: "G Ekström",
		OnIssue: func(access, _ string) {
			f.imap.AcceptToken(access, "")
			f.smtp.AcceptToken(access, imapserver.User)
		}})
	plain := "plain-loopback"
	f.provider, f.browser = accountstest.Register(f.env.Accounts, f.env.Secrets(), accountstest.Options{
		ID: browserID, Authorize: f.oauth.Authorize, Token: f.oauth.Token, ClientID: f.oauth.ClientID(),
		IMAP:   model.Endpoint{Host: f.imap.Host(), Port: f.imap.Port(), Security: plain},
		SMTP:   model.Endpoint{Host: f.smtp.Host(), Port: f.smtp.Port(), Security: plain},
		Domain: "example.org",
	})
	return f
}

// secrets is every token the fake issued, and the state of every page the browser was shown.
func (f *signInFixture) secrets(t *testing.T) []string {
	t.Helper()
	out := f.oauth.Issued()
	for _, page := range f.browser.Opened() {
		u, err := url.Parse(page)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, u.Query().Get("state"), u.RawQuery)
	}
	return out
}

func (f *signInFixture) noSecretIn(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range f.secrets(t) {
		if s != "" && strings.Contains(text, s) {
			t.Errorf("%s carries a token, the state or the authorize URL: %q", what, text)
		}
	}
}

// Signing in by command opens the browser, says so with the sign-in's host only, and answers the
// account kept, which is synced from then on.
func TestASignInByCommandKeepsTheAccount(t *testing.T) {
	f := newSignInFixture(t)
	n := &notes{}
	res, err := f.run("accounts.signin", map[string]string{"email": imapserver.User, "provider": string(browserID)}, n)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[accountscmd.AddAnswer](t, res).Account
	if got.Address != imapserver.User || got.SenderName != "G Ekström" || got.Provider != string(browserID) || got.ID == "" {
		t.Fatalf("answered %+v", got)
	}
	if list := f.list(); len(list) != 1 || list[0].ID != got.ID {
		t.Fatalf("accounts %+v", list)
	}
	if _, synced := f.env.Coordinator.Syncer(model.AccountID(got.ID)); !synced {
		t.Error("the coordinator was not told of the account")
	}
	authorize, _ := url.Parse(f.oauth.Authorize)
	if said := n.all(); !strings.Contains(said, "browser") || !strings.Contains(said, authorize.Hostname()) {
		t.Errorf("progress %q", said)
	}
	b, _ := json.Marshal(res.Payload)
	f.noSecretIn(t, "the progress", n.all())
	f.noSecretIn(t, "the answer", res.Answer+string(b))
	if strings.Contains(n.all(), "?") || strings.Contains(n.all(), authorize.Path) {
		t.Errorf("the progress names more than the host: %q", n.all())
	}
	if check, err := f.run("accounts.check", map[string]string{"id": got.ID}, nil); err != nil || !payload[accountscmd.CheckAnswer](t, check).OK {
		t.Errorf("check %+v, %v", check.Payload, err)
	}
}

// Without a provider, the provider that claims the address signs it in; an address no provider
// signing in in the browser claims is not signed in, and no browser is opened.
func TestASignInWithoutAProviderTakesTheOneThatClaimsTheAddress(t *testing.T) {
	f := newSignInFixture(t)
	res, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.AddAnswer](t, res).Account; got.Provider != string(browserID) {
		t.Errorf("answered %+v", got)
	}

	g := newSignInFixture(t)
	_, err = g.run("accounts.signin", map[string]string{"email": "anna@example.net"}, nil)
	var fail *commands.Failure
	if failCode(err) != protocol.CodeResolveFailed || !errors.As(err, &fail) || fail.Use != "accounts.add" {
		t.Errorf("an own server's address: %v", err)
	}
	if _, err := g.run("accounts.signin", map[string]string{"email": imapserver.User, "provider": "no-such"}, nil); failCode(err) != protocol.CodeResolveFailed {
		t.Errorf("an unknown provider: %v", err)
	}
	if n := len(g.browser.Opened()); n != 0 || len(g.list()) != 0 {
		t.Errorf("%d pages opened, %d accounts", n, len(g.list()))
	}
}

// An account whose sign-in the provider revoked needs signing in; accounts.signin signs the
// same account in again, and its servers take it.
func TestSigningInAgainRestoresAnAccountThatNeedsIt(t *testing.T) {
	f := newSignInFixture(t)
	ctx := context.Background()
	first, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := model.AccountID(payload[accountscmd.AddAnswer](t, first).Account.ID)
	a, err := f.env.Accounts.Store.Account(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	refresh, _, _ := accounts.ReadSecret(f.env.Secrets(), accounts.RefreshKey(id), a)
	f.oauth.Revoke(refresh.Reveal())
	if err := f.provider.DropHeld(ctx, a); err != nil {
		t.Fatal(err)
	}
	check, err := f.run("accounts.check", map[string]string{"id": string(id)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.CheckAnswer](t, check); got.OK || got.Code != protocol.CodeSignInNeeded {
		t.Fatalf("check before %+v", got)
	}

	again, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.AddAnswer](t, again).Account; got.ID != string(id) || len(f.list()) != 1 {
		t.Fatalf("signed in again as %+v", got)
	}
	if renewed, _, _ := accounts.ReadSecret(f.env.Secrets(), accounts.RefreshKey(id), a); renewed.IsZero() || renewed.Reveal() == refresh.Reveal() {
		t.Error("the refresh token is not the new sign-in's")
	}
	check, err = f.run("accounts.check", map[string]string{"id": string(id)}, nil)
	if err != nil || !payload[accountscmd.CheckAnswer](t, check).OK {
		t.Errorf("check after %+v, %v", check.Payload, err)
	}
}

// A sign-in the provider refuses keeps nothing, and its failure carries no URL, state or code.
func TestAFailedSignInKeepsNothingAndTellsNoSecret(t *testing.T) {
	f := newSignInFixture(t)
	f.browser.Visit = false
	f.browser.OnOpen = func(page string) {
		u, _ := url.Parse(page)
		redirect, _ := url.Parse(u.Query().Get("redirect_uri"))
		redirect.RawQuery = url.Values{"code": {"stolen-code"}, "state": {u.Query().Get("state")}, "error": {"access_denied"}}.Encode()
		if resp, err := http.Get(redirect.String()); err == nil {
			_ = resp.Body.Close()
		}
	}
	n := &notes{}
	_, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, n)
	var fail *commands.Failure
	if err == nil || errors.As(err, &fail) && fail.Code == "" {
		t.Fatalf("err %v", err)
	}
	f.noSecretIn(t, "the error", err.Error())
	if strings.Contains(err.Error(), "stolen-code") || strings.Contains(err.Error(), "http") {
		t.Errorf("the error %q", err)
	}
	if len(f.list()) != 0 || len(f.env.Secrets().Keys()) != 0 {
		t.Errorf("kept %d accounts, secrets %v", len(f.list()), f.env.Secrets().Keys())
	}
}

// A daemon whose browser cannot be opened fails the sign-in with its own words, never the
// browser's (which may name the page).
func TestABrowserThatFailsTellsNoURL(t *testing.T) {
	f := newSignInFixture(t)
	f.browser.Err = errors.New("could not open " + f.oauth.Authorize + "?state=leaked")
	_, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
	if err == nil || strings.Contains(err.Error(), "leaked") || strings.Contains(err.Error(), f.oauth.Authorize) {
		t.Errorf("err %v", err)
	}
}

// accounts.provider says whose an address is, and whether it signs in in the browser.
func TestTheProviderOfAnAddress(t *testing.T) {
	f := newSignInFixture(t)
	for email, want := range map[string]accountscmd.ProviderAnswer{
		imapserver.User:    {Provider: string(browserID), OAuth: true},
		"anna@example.net": {Provider: string(model.Standard), OAuth: false},
	} {
		res, err := f.run("accounts.provider", map[string]string{"email": email}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.ProviderAnswer](t, res); got != want {
			t.Errorf("%s: %+v", email, got)
		}
	}
}

// accounts.provider reads, so it answers from the domains the providers know: no domain an agent
// chose is looked up.
func TestTheProviderOfAnAddressIsFoundWithoutALookup(t *testing.T) {
	f := newSignInFixture(t)
	resolver := &fakes.DoH{}
	f.env.Accounts.DoH = resolver
	f.env.Accounts.Providers.Register(accountstest.MXProvider{})
	for _, email := range []string{imapserver.User, "anna@chosen-by-an-agent.example"} {
		if _, err := f.run("accounts.provider", map[string]string{"email": email}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if asked := resolver.Asked(); len(asked) != 0 {
		t.Errorf("looked up %v", asked)
	}
}

// accounts.add without a password, once the owner said yes, looks the address's provider up and
// signs in in the browser where it does; an address that signs in with a password needs one.
func TestAddingWithoutAPasswordSignsInWhereTheProviderDoes(t *testing.T) {
	f := newSignInFixture(t)
	res, err := f.run("accounts.add", map[string]string{"email": imapserver.User}, &notes{})
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.AddAnswer](t, res).Account; got.Address != imapserver.User || got.Provider != string(browserID) {
		t.Fatalf("answered %+v", got)
	}
	if _, err := f.run("accounts.add", map[string]string{"email": "anna@example.net"}, &notes{}); failCode(err) != protocol.CodeResolveFailed {
		t.Errorf("no password for a password account: %v", err)
	}
	if len(f.list()) != 1 {
		t.Errorf("accounts %+v", f.list())
	}
}

// accounts.signin changes the accounts and asks the owner about the address; accounts.provider
// only reads.
func TestSignInIsAnAccountsChange(t *testing.T) {
	f := newSignInFixture(t)
	s, _ := f.registry.Lookup("accounts.signin")
	if s.Class != protocol.ClassAccounts || s.Confirm == nil {
		t.Fatalf("accounts.signin is %s", s.Class)
	}
	if ask := s.Confirm(commands.Request{Params: map[string]string{"email": imapserver.User}}); !strings.Contains(ask.Text, imapserver.User) {
		t.Errorf("asked %+v", ask)
	}
	if p, _ := f.registry.Lookup("accounts.provider"); p.Class != protocol.ClassRead {
		t.Errorf("accounts.provider is %s", p.Class)
	}
}

// Signing an account in again as another address is refused, saying so, and keeps nothing.
func TestSigningInAgainAsAnotherAddressIsRefused(t *testing.T) {
	f := newSignInFixture(t)
	earlier := model.NewAccount(model.NewAccountID(), "earlier@example.org", model.Endpoint{Host: f.imap.Host(), Port: f.imap.Port(), Security: "plain-loopback"},
		model.Endpoint{Host: f.smtp.Host(), Port: f.smtp.Port(), Security: "plain-loopback"})
	earlier.DisplayName, earlier.Auth, earlier.Provider = "Earlier", model.AuthOAuth, browserID
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), earlier); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.signin", map[string]string{"email": "earlier@example.org", "provider": string(browserID)}, nil); failCode(err) != protocol.CodeRefused {
		t.Errorf("err = %v", err)
	}
	if list := f.list(); len(list) != 1 || list[0].ID != string(earlier.ID) {
		t.Errorf("accounts %+v", list)
	}
}

// A failed sign-in says why in its payload's reason, so an app tells the owner apart that they
// declined, that their organisation must approve the app first, or that the provider could not be
// reached.
func TestAFailedSignInSaysWhy(t *testing.T) {
	for code, want := range map[string]struct{ code, reason string }{
		"access_denied":       {protocol.CodeDeclined, "declined"},
		"consent_required":    {protocol.CodeServerFailed, "needs_approval"},
		"unauthorized_client": {protocol.CodeServerFailed, "needs_approval"},
		"server_error":        {protocol.CodeServerFailed, "failed"},
	} {
		f := newSignInFixture(t)
		f.oauth.RefuseAuthorize(code)
		_, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
		var fail *commands.Failure
		if !errors.As(err, &fail) {
			t.Fatalf("%s: err %v", code, err)
		}
		var said struct{ Reason string }
		_ = json.Unmarshal(fail.Payload, &said)
		if fail.Code != want.code || said.Reason != want.reason {
			t.Errorf("%s: %s %q", code, fail.Code, said.Reason)
		}
	}
}
