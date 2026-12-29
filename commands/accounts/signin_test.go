// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/accounts/accountstest"
	"github.com/outwright/outwright-engine/services/fault"
	"github.com/outwright/outwright-engine/services/gmail"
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

// ownServer is the fixture's address on its own server, whose calendars' address is a fake
// endpoint naming auth as its authorization server (RFC 9728), the standard provider renewing own
// servers' tokens, and the fake browser following every page.
type ownServer struct {
	*changeFixture
	auth    *oauthserver.Server
	browser *accountstest.Browser
	// looked is how many requests the calendars' endpoint and its metadata had.
	looked *atomic.Int32
	// cal is the calendars' endpoint, whose metadata names auth.
	cal string
}

func newOwnServer(t *testing.T, c oauthserver.Config) ownServer {
	t.Helper()
	f := ownServer{changeFixture: newChangeFixture(t), browser: &accountstest.Browser{Visit: true}, looked: &atomic.Int32{}}
	if c.Grant == nil {
		// An own server grants what is asked unless the owner turns a scope down.
		c.Grant = func(asked string) string { return asked }
	}
	f.auth = oauthserver.Start(t, c)
	f.env.Discover("example.org", f.imap.Host(), f.imap.Port(), f.smtp.Host(), f.smtp.Port())
	f.env.Accounts.LookupOAuth = nil
	f.env.Accounts.Browser = f.browser
	f.env.Accounts.Providers = accounts.NewRegistry(accounts.NewStandard(f.env.Secrets(), f.env.Accounts.Store))
	var base string
	srv := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		f.looked.Add(1)
		switch r.Path {
		case "/dav/cal":
			return httpserver.Response{Status: 401, Header: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + base + `/meta/dav/cal"`}}
		case "/meta/dav/cal":
			return httpserver.JSON(200, `{"resource":"`+base+`/dav/cal","authorization_servers":["`+f.auth.Issuer()+`"]}`)
		}
		return httpserver.Response{Status: 404}
	})
	base = srv.URL
	f.cal = base + "/dav/cal"
	f.env.Accounts.Probe = func(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
		if u.String() == "https://example.org/.well-known/caldav" {
			found, _ := url.Parse(base + "/dav/cal")
			return found, true, true
		}
		return nil, false, true
	}
	return f
}

// failedWith is the failure err is and the reason its payload gives.
func failedWith(t *testing.T, err error) (code, reason string) {
	t.Helper()
	var fail *commands.Failure
	if !errors.As(err, &fail) {
		t.Fatalf("err %v", err)
	}
	var said struct{ Reason string }
	_ = json.Unmarshal(fail.Payload, &said)
	return fail.Code, said.Reason
}

// own is an own server whose sign-in offer is as c says, found as the add's offer is.
func (f ownServer) offerFound() {
	f.env.Accounts.LookupOAuth = func(ctx context.Context, email string, d accounts.Discovery, _, _, _ string, _ bool) (accounts.OAuthOffer, bool) {
		return f.env.Accounts.FindOAuth(ctx, email, d, "", f.cal, "", false)
	}
}

// Signing in: whose an address is, signing in in the browser and again, why a sign-in fails, and
// the offer an own server makes.
func TestSigningIn(t *testing.T) {
	f := newSignInFixture(t)
	var id model.AccountID
	if !t.Run("the provider of an address is told without looking up what an agent chose", func(t *testing.T) {
		f.env.Accounts.Providers.Register(gmail.Provider{})
		resolver := &fakes.DoH{}
		f.env.Accounts.DoH = resolver
		f.env.Accounts.Providers.Register(accountstest.MXProvider{})
		for email, want := range map[string]accountscmd.ProviderAnswer{
			imapserver.User:     {Provider: string(browserID), OAuth: true},
			"anna@example.net":  {Provider: string(model.Standard)},
			"me@gmail.com":      {Provider: "gmail"},
			"x@chosen-by.agent": {Provider: string(model.Standard)},
		} {
			res, err := f.run("accounts.provider", map[string]string{"email": email}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := payload[accountscmd.ProviderAnswer](t, res); got.Provider != want.Provider || got.OAuth != want.OAuth {
				t.Errorf("%s: %+v", email, got)
			}
		}
		if asked := resolver.Asked(); len(asked) != 0 {
			t.Errorf("looked up %v", asked)
		}
		for name, class := range map[string]protocol.Class{"accounts.signin": protocol.ClassAccounts, "accounts.provider": protocol.ClassRead} {
			if s, _ := f.registry.Lookup(name); s.Class != class {
				t.Errorf("%s is %s", name, s.Class)
			}
		}
		s, _ := f.registry.Lookup("accounts.signin")
		if ask := s.Confirm(commands.Request{Params: map[string]string{"email": imapserver.User}}); !strings.Contains(ask.Text, imapserver.User) {
			t.Errorf("asked %+v", ask)
		}
	}) {
		return
	}
	if !t.Run("a sign-in by command opens the browser, says so with the host only and keeps the account, which is synced from then on", func(t *testing.T) {
		n := &notes{}
		res, err := f.run("accounts.signin", map[string]string{"email": imapserver.User, "provider": string(browserID)}, n)
		if err != nil {
			t.Fatal(err)
		}
		got := payload[accountscmd.AddAnswer](t, res).Account
		if got.Address != imapserver.User || got.SenderName != "G Ekström" || got.Provider != string(browserID) || got.ID == "" {
			t.Fatalf("answered %+v", got)
		}
		id = model.AccountID(got.ID)
		if list := f.list(); len(list) != 1 || list[0].ID != got.ID {
			t.Fatalf("accounts %+v", list)
		}
		if _, synced := f.env.Coordinator.Syncer(id); !synced {
			t.Error("the coordinator was not told of the account")
		}
		authorize, _ := url.Parse(f.oauth.Authorize)
		if said := n.all(); !strings.Contains(said, "browser") || !strings.Contains(said, authorize.Hostname()) || strings.Contains(said, "?") || strings.Contains(said, authorize.Path) {
			t.Errorf("progress %q", said)
		}
		b, _ := json.Marshal(res.Payload)
		f.noSecretIn(t, "the progress", n.all())
		f.noSecretIn(t, "the answer", res.Answer+string(b))
		if check, err := f.run("accounts.check", map[string]string{"id": got.ID}, nil); err != nil || !payload[accountscmd.CheckAnswer](t, check).OK {
			t.Errorf("check %+v, %v", check.Payload, err)
		}
	}) {
		return
	}
	if !t.Run("an address the provider claims signs in without a provider named, and where none does nothing is opened", func(t *testing.T) {
		if _, err := f.run("accounts.remove", map[string]string{"id": string(id)}, nil); err != nil {
			t.Fatal(err)
		}
		res, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.AddAnswer](t, res).Account; got.Provider != string(browserID) {
			t.Errorf("answered %+v", got)
		}
		id = model.AccountID(payload[accountscmd.AddAnswer](t, res).Account.ID)
		opened := len(f.browser.Opened())
		_, err = f.run("accounts.signin", map[string]string{"email": "anna@example.net"}, nil)
		var fail *commands.Failure
		if failCode(err) != protocol.CodeResolveFailed || !errors.As(err, &fail) || fail.Use != "accounts.add" {
			t.Errorf("an own server's address: %v", err)
		}
		if _, err := f.run("accounts.signin", map[string]string{"email": imapserver.User, "provider": "no-such"}, nil); failCode(err) != protocol.CodeResolveFailed {
			t.Errorf("an unknown provider: %v", err)
		}
		if len(f.browser.Opened()) != opened {
			t.Error("a browser was opened")
		}
		// An add without a password signs in where the provider does, and needs one where it does not.
		if _, err := f.run("accounts.add", map[string]string{"email": "anna@example.net"}, &notes{}); failCode(err) != protocol.CodeResolveFailed {
			t.Errorf("no password for a password account: %v", err)
		}
	}) {
		return
	}
	if !t.Run("signing in again restores an account the provider revoked, and as another address is refused", func(t *testing.T) {
		a, err := f.env.Accounts.Store.Account(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		refresh, _, _ := accounts.ReadSecret(f.env.Secrets(), accounts.RefreshKey(id), a)
		f.oauth.Revoke(refresh.Reveal())
		if err := f.provider.DropHeld(context.Background(), a); err != nil {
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
		if check, err = f.run("accounts.check", map[string]string{"id": string(id)}, nil); err != nil || !payload[accountscmd.CheckAnswer](t, check).OK {
			t.Errorf("check after %+v, %v", check.Payload, err)
		}
		earlier := model.NewAccount(model.NewAccountID(), "earlier@example.org", model.Endpoint{Host: f.imap.Host(), Port: f.imap.Port(), Security: "plain-loopback"},
			model.Endpoint{Host: f.smtp.Host(), Port: f.smtp.Port(), Security: "plain-loopback"})
		earlier.DisplayName, earlier.Auth, earlier.Provider = "Earlier", model.AuthOAuth, browserID
		if err := f.env.Accounts.Store.SaveAccount(context.Background(), earlier); err != nil {
			t.Fatal(err)
		}
		if _, err := f.run("accounts.signin", map[string]string{"email": "earlier@example.org", "provider": string(browserID)}, nil); failCode(err) != protocol.CodeRefused {
			t.Errorf("as another address: %v", err)
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": string(id)}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": string(earlier.ID)}, nil); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("a failed sign-in keeps nothing and tells no secret, a browser that fails tells no URL, and the failure says why in its payload", func(t *testing.T) {
		f.browser.Visit = false
		f.browser.OnOpen = func(page string) {
			u, _ := url.Parse(page)
			redirect, _ := url.Parse(u.Query().Get("redirect_uri"))
			redirect.RawQuery = url.Values{"code": {"stolen-code"}, "state": {u.Query().Get("state")}, "error": {"access_denied"}}.Encode()
			if resp, err := http.Get(redirect.String()); err == nil {
				_ = resp.Body.Close()
			}
		}
		_, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, &notes{})
		if err == nil {
			t.Fatal("signed in")
		}
		f.noSecretIn(t, "the error", err.Error())
		if strings.Contains(err.Error(), "stolen-code") || strings.Contains(err.Error(), "http") {
			t.Errorf("the error %q", err)
		}
		if len(f.list()) != 0 || len(f.env.Secrets().Keys()) != 0 {
			t.Errorf("kept %d accounts, secrets %v", len(f.list()), f.env.Secrets().Keys())
		}
		f.browser.Visit, f.browser.OnOpen = true, nil
		f.browser.Err = errors.New("could not open " + f.oauth.Authorize + "?state=leaked")
		if _, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil); err == nil || strings.Contains(err.Error(), "leaked") || strings.Contains(err.Error(), f.oauth.Authorize) {
			t.Errorf("a browser that fails: %v", err)
		}
		f.browser.Err = nil
		for refusal, want := range map[string]struct{ code, reason string }{
			"access_denied":       {protocol.CodeDeclined, "declined"},
			"consent_required":    {protocol.CodeServerFailed, "needs_approval"},
			"unauthorized_client": {protocol.CodeServerFailed, "needs_approval"},
			"server_error":        {protocol.CodeServerFailed, "failed"},
		} {
			f.oauth.RefuseAuthorize(refusal)
			_, err := f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
			if code, reason := failedWith(t, err); code != want.code || reason != want.reason {
				t.Errorf("%s: %s %q", refusal, code, reason)
			}
		}
		// Our registration refused at a provider of ours is a fault of ours: its own reason, told once an
		// hour; the owner's side (a declined sign-in, an organisation that must approve) and a provider
		// that is not ours tell none.
		var told []string
		now := time.Unix(1_800_000_000, 0)
		f.env.Accounts.Fault = fault.New(fault.Config{Now: func() time.Time { return now }, Told: func(kind, _ string) bool { told = append(told, kind); return true }})
		ours := accountstest.New(f.env.Secrets(), accountstest.Options{
			ID: "microsoft", Authorize: f.oauth.Authorize, Token: f.oauth.Token, ClientID: f.oauth.ClientID(), Domain: "outlook.example.net"})
		f.env.Accounts.Providers.Register(ours)
		signInAs := func(address string) error {
			_, err := f.run("accounts.signin", map[string]string{"email": address}, nil)
			return err
		}
		for _, c := range []struct {
			code, description, reason string
			faults                    []string
		}{
			{"invalid_client", "", "registration", []string{"signin.microsoft.registration"}},
			{"invalid_request", "AADSTS50011: the redirect URI does not match", "registration", []string{"signin.microsoft.registration"}},
			{"invalid_scope", "", "registration", []string{"signin.microsoft.registration"}},
			{"unsupported_response_type", "", "registration", []string{"signin.microsoft.registration"}},
			{"unauthorized_client", "AADSTS700016: application not found in the directory", "registration", []string{"signin.microsoft.registration"}},
			{"unauthorized_client", "AADSTS50194: not configured as multi-tenant", "registration", []string{"signin.microsoft.registration"}},
			{"unauthorized_client", "AADSTS65001: the user has not consented", "needs_approval", nil},
			{"unauthorized_client", "", "needs_approval", nil},
			{"consent_required", "", "needs_approval", nil},
			{"access_denied", "", "declined", nil},
			{"server_error", "", "failed", nil},
		} {
			now = now.Add(fault.Every)
			told = nil
			f.oauth.RefuseAuthorizeWith(c.code, c.description)
			_, reason := failedWith(t, signInAs("jo@outlook.example.net"))
			kinds := told
			if reason != c.reason || !slices.Equal(kinds, c.faults) {
				t.Errorf("%s %q: reason %q, faults %v", c.code, c.description, reason, kinds)
			}
		}
		told = nil
		now = now.Add(fault.Every)
		f.oauth.RefuseAuthorizeWith("invalid_client", "")
		_ = signInAs("jo@outlook.example.net")
		told = nil
		_ = signInAs("jo@outlook.example.net")
		if len(told) != 0 {
			t.Errorf("a second within the hour told %v", told)
		}
		now = now.Add(fault.Every)
		f.oauth.RefuseAuthorizeWith("invalid_client", "")
		if _, reason := failedWith(t, signInAs(imapserver.User)); reason != "failed" || len(told) != 0 {
			t.Errorf("a provider that is not ours: reason %q, faults %v", reason, told)
		}
		f.oauth.RefuseAuthorize("")
		f.oauth.Script(httpserver.Response{Status: 500})
		_, err = f.run("accounts.signin", map[string]string{"email": imapserver.User}, nil)
		if _, reason := failedWith(t, err); reason != "failed" {
			t.Errorf("a provider's HTTP error is reason %q", reason)
		}
	}) {
		return
	}
	own := newOwnServer(t, oauthserver.Config{Issuer: true, Registration: true, Username: "jo"})
	if !t.Run("an own server that offers OAuth signs in in the browser with the offer discover found, keeping the form's choices, and asks the servers given", func(t *testing.T) {
		res, err := own.run("accounts.discover", map[string]string{"email": "me@example.org"}, nil)
		if err != nil || !payload[accountscmd.DiscoverAnswer](t, res).OAuth {
			t.Fatalf("no OAuth found: %v", err)
		}
		if got := payload[map[string]any](t, res); got["oauth"] != true {
			t.Errorf("answered %v", got)
		}
		looked := own.looked.Load()
		res, err = own.run("accounts.signin", map[string]string{"email": "me@example.org", "provider": string(model.Standard),
			"calendars": protocol.BoolNo, "use_jmap": protocol.BoolNo}, nil)
		if err != nil {
			t.Fatalf("signin: %v", err)
		}
		a := own.stored(model.AccountID(payload[accountscmd.AddAnswer](t, res).Account.ID))
		if a.Email != "me@example.org" || a.Auth != model.AuthOAuth || a.Provider != model.Standard || a.User != "jo" || a.OAuth == nil || a.OAuth.Issuer != own.auth.Issuer() {
			t.Errorf("kept %+v", a)
		}
		if n := own.looked.Load(); n != looked {
			t.Errorf("the servers were looked up again: %d requests more", n-looked)
		}
		if !a.CalDAVOff || a.CalDAV != own.cal || a.OAuth == nil || slices.Contains(a.OAuth.Scopes, "urn:ietf:params:oauth:scope:calendars") {
			t.Errorf("calendars %q off %v, oauth %+v", a.CalDAV, a.CalDAVOff, a.OAuth)
		}
		if on, err := own.env.Accounts.UseJMAP(context.Background(), a.ID); err != nil || on {
			t.Errorf("use JMAP %v: %v", on, err)
		}
		if _, err := own.run("accounts.remove", map[string]string{"id": string(a.ID)}, nil); err != nil {
			t.Fatal(err)
		}
		looked = own.looked.Load()
		_, err = own.run("accounts.signin", map[string]string{"email": "me@example.org", "provider": string(model.Standard),
			"caldav": strings.TrimSuffix(own.cal, "/dav/cal") + "/elsewhere/"}, nil)
		if failCode(err) != protocol.CodeResolveFailed || own.looked.Load() == looked || len(own.list()) != 0 {
			t.Errorf("servers given: %v", err)
		}
		_, err = own.run("accounts.signin", map[string]string{"email": "me@example.org", "provider": string(model.Standard), "imap": "\x00", "smtp": "smtp.example.org"}, nil)
		if failCode(err) != protocol.CodeResolveFailed {
			t.Errorf("a bad server: %v", err)
		}
	}) {
		return
	}
	if !t.Run("an own server that offers no OAuth signs nothing in and opens no browser", func(t *testing.T) {
		none := newOwnServer(t, oauthserver.Config{Issuer: true})
		res, err := none.run("accounts.discover", map[string]string{"email": "me@example.org"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[map[string]any](t, res); got["oauth"] != nil || got["caldav"] == nil {
			t.Errorf("answered %v", got)
		}
		if _, err := none.run("accounts.signin", map[string]string{"email": "me@example.org", "provider": string(model.Standard)}, nil); failCode(err) != protocol.CodeResolveFailed ||
			len(none.browser.Opened()) != 0 || len(none.list()) != 0 {
			t.Errorf("signed in: %v", err)
		}
	}) {
		return
	}
	if !t.Run("an older app's dismissal of the offer changes nothing, and the switch to the browser keeps the password where it is refused, not granted, unreachable or the server fails", func(t *testing.T) {
		grant := func(s string) string { return s }
		sw := newOwnServer(t, oauthserver.Config{Issuer: true, Registration: true, Grant: grant})
		sw.offerFound()
		res, err := sw.run("accounts.add", sw.params(imapserver.Password), nil)
		if err != nil {
			t.Fatal(err)
		}
		id := model.AccountID(payload[accountscmd.AddAnswer](t, res).Account.ID)
		before := sw.stored(id)
		res, err = sw.run("accounts.signin_offer.dismiss", map[string]string{"account": string(id)}, nil)
		if err != nil || payload[accountscmd.AddAnswer](t, res).Account.ID != string(id) || !reflect.DeepEqual(sw.stored(id), before) {
			t.Errorf("dismiss: %v", err)
		}
		if s, _ := sw.registry.Lookup("accounts.signin_offer.dismiss"); !s.NotForAgents || s.CLIPath != "" {
			t.Errorf("command %+v", s.Command)
		}
		switchBack := func(f ownServer, id model.AccountID) *commands.Failure {
			t.Helper()
			_, err := f.run("accounts.signin", map[string]string{"email": imapserver.User, "provider": string(model.Standard)}, nil)
			var fail *commands.Failure
			if !errors.As(err, &fail) {
				t.Fatalf("err = %v", err)
			}
			if a := f.stored(id); a.Auth != model.AuthPassword || a.OAuth != nil {
				t.Errorf("account changed: %+v", a)
			}
			return fail
		}
		fail := switchBack(sw, id)
		var why struct {
			NotGranted []string `json:"not_granted"`
			Reason     string   `json:"reason"`
		}
		if err := json.Unmarshal(fail.Payload, &why); err != nil || fail.Code != protocol.CodeRefused || !slices.Contains(why.NotGranted, "mail") || len(sw.browser.Opened()) != 1 {
			t.Errorf("not granted: %s %s", fail.Code, fail.Payload)
		}
		sw.auth.Script(httpserver.Response{Status: 500})
		if fail := switchBack(sw, id); json.Unmarshal(fail.Payload, &why) != nil || why.Reason != "server_error" {
			t.Errorf("a token server's error: %s", fail.Payload)
		}
		gone, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closed := "http://" + gone.Addr().String() + "/cal/"
		_ = gone.Close()
		unreachable := newOwnServer(t, oauthserver.Config{Issuer: true, Registration: true, Grant: grant})
		unreachable.offerFound()
		params := unreachable.params(imapserver.Password)
		params["caldav"] = closed
		res, err = unreachable.run("accounts.add", params, nil)
		if err != nil {
			t.Fatal(err)
		}
		uid := model.AccountID(payload[accountscmd.AddAnswer](t, res).Account.ID)
		fail = switchBack(unreachable, uid)
		why.Reason = ""
		if json.Unmarshal(fail.Payload, &why) != nil || fail.Code != protocol.CodeServerFailed || why.Reason != "unreachable" {
			t.Errorf("unreachable: %s %s", fail.Code, fail.Payload)
		}
		if _, ok, _ := unreachable.env.Secrets().Get(accounts.PasswordKey(uid)); !ok {
			t.Error("the password is gone")
		}
		broken := newOwnServer(t, oauthserver.Config{Issuer: true, RegistrationNotRouted: true})
		broken.offerFound()
		res, err = broken.run("accounts.add", broken.params(imapserver.Password), nil)
		if err != nil {
			t.Fatal(err)
		}
		fail = switchBack(broken, model.AccountID(payload[accountscmd.AddAnswer](t, res).Account.ID))
		why.Reason = ""
		if json.Unmarshal(fail.Payload, &why) != nil || fail.Code != protocol.CodeServerFailed || why.Reason != "server_error" || len(broken.browser.Opened()) != 0 {
			t.Errorf("a server error: %s %s", fail.Code, fail.Payload)
		}
	}) {
		return
	}
	t.Run("a sign-in again asks for the calendars and contacts only where they are on", func(t *testing.T) {
		sides := newOwnServer(t, oauthserver.Config{Issuer: true, Registration: true})
		var asked []string
		sides.env.Accounts.LookupOAuth = func(_ context.Context, _ string, _ accounts.Discovery, _, calDAV, cardDAV string, _ bool) (accounts.OAuthOffer, bool) {
			asked = append(asked, calDAV, cardDAV)
			return accounts.OAuthOffer{}, false
		}
		params := sides.params(imapserver.Password)
		params["caldav"], params["calendars"] = sides.cal, protocol.BoolNo
		if _, err := sides.run("accounts.add", params, nil); err != nil {
			t.Fatal(err)
		}
		_, _ = sides.run("accounts.signin", map[string]string{"email": imapserver.User, "provider": string(model.Standard)}, nil)
		if len(asked) != 2 || asked[0] != "" {
			t.Errorf("asked with calendars %q", asked)
		}
	})
}
