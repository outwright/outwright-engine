// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
	"github.com/outwright/outwright-engine/store"
)

// servers is a fake IMAP and SMTP server on loopback, and an account on them.
type servers struct {
	imap    *imapserver.Server
	smtp    *smtpserver.Server
	account model.Account
}

func startServers(t *testing.T) servers {
	t.Helper()
	i := imapserver.Start(t, imapserver.Options{})
	s := smtpserver.Start(t, smtpserver.Options{})
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), imapserver.User,
		model.Endpoint{Host: i.Host(), Port: i.Port(), Security: plain},
		model.Endpoint{Host: s.Host(), Port: s.Port(), Security: plain})
	return servers{imap: i, smtp: s, account: a}
}

// harness is a service on a store of its own, with fake servers on loopback.
type harness struct {
	servers
	service *accounts.Service
	secrets *fake.Secrets
	dbPath  string
	login   *atomic.Pointer[func()]
}

// whenLogin runs f at the next IMAP sign-ins until fresh clears it.
func (h harness) whenLogin(f func()) { h.login.Store(&f) }

// fresh is the harness as a step begins: no account, no secret, no hook.
func (h harness) fresh(t *testing.T) {
	t.Helper()
	h.login.Store(nil)
	h.secrets.Err = nil
	for _, a := range h.list(t) {
		if err := h.service.Store.RemoveAccount(context.Background(), a.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.secrets.RemoveAll(); err != nil {
		t.Fatal(err)
	}
}

func newHarness(t *testing.T) harness {
	t.Helper()
	h := harness{servers: startServers(t), secrets: &fake.Secrets{}, login: &atomic.Pointer[func()]{}}
	h.imap.OnLogin(func() {
		if f := h.login.Load(); f != nil {
			(*f)()
		}
	})
	h.dbPath = filepath.Join(t.TempDir(), "engine.db")
	st, err := store.Open(h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.service = &accounts.Service{
		Store: st, Secrets: h.secrets, Providers: accounts.NewRegistry(accounts.Standard{}), DoH: &fakes.DoH{},
		// No DAV server anywhere, and nothing asked off this computer.
		Probe: (&probe{}).ask,
	}
	return h
}

// request is an AddRequest for the fakes' account on the given servers.
func (h harness) request(password string) accounts.AddRequest {
	imapAt, smtpAt := h.account.IMAP, h.account.SMTP
	return accounts.AddRequest{
		Email: imapserver.User, DisplayName: "J K", Password: model.NewSecret(password), IMAP: &imapAt, SMTP: &smtpAt,
	}
}

func (h harness) list(t *testing.T) []model.Account {
	t.Helper()
	all, err := h.service.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// outsideHarness is a harness whose address's SRV records name the fakes on 127.0.0.1, outside
// its domain, served over TLS from the fakes' own CA.
func outsideHarness(t *testing.T) harness {
	t.Helper()
	ca := fakes.NewCA(t)
	h := newHarness(t)
	h.imap = imapserver.Start(t, imapserver.Options{TLS: ca.ServerConfig(t)})
	h.smtp = smtpserver.Start(t, smtpserver.Options{TLS: ca.ServerConfig(t)})
	r := &fakes.DoH{}
	r.SetSRV("_imaps._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: h.imap.Port()})
	r.SetSRV("_submissions._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: h.smtp.Port()})
	h.service.DoH = r
	h.service.TLS = lineconn.Options{RootCAs: ca.Pool()}
	return h
}

// leaver records the accounts it was told are leaving, and whether each could still sign in then.
type leaver struct {
	secrets platform.Secrets
	left    []model.Account
	signIn  []bool
	// refuses is what Leaving answers.
	refuses error
}

func (l *leaver) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	return nil, false, accounts.ErrCannotSay
}

func (l *leaver) Leaving(_ context.Context, a model.Account) error {
	_, ok, _ := l.secrets.Get(accounts.PasswordKey(a.ID))
	l.left, l.signIn = append(l.left, a), append(l.signIn, ok)
	return l.refuses
}

type fixedToken string

func (f fixedToken) AccessToken(context.Context, model.Account, accounts.Resource) (model.Secret, error) {
	return model.NewSecret(string(f)), nil
}

func text(v string) *string { return &v }

func (h harness) password(t *testing.T, id model.AccountID) string {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	v, ok, err := accounts.ReadSecret(h.secrets, accounts.PasswordKey(id), a)
	if err != nil || !ok {
		t.Fatalf("no password kept: %v", err)
	}
	return v.Reveal()
}

// browserProvider is an OAuth provider for the tests whose accounts sign in in the browser, over
// the fake authorization server, with their mail on the fake mail servers.
type browserProvider struct {
	client  oauth.Client
	tokens  *accounts.Tokens
	servers accounts.Servers
}

func (p browserProvider) ID() model.ProviderID { return testProvider }

func (p browserProvider) Tokens() accounts.TokenSource { return p.tokens }

func (p browserProvider) OAuth() oauth.Client { return p.client }

func (p browserProvider) Scopes(r accounts.Resource) []string { return testScopes(r) }

func (p browserProvider) Servers() accounts.Servers { return p.servers }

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

// withMailVia is the harness with its provider bringing its accounts' mail over via, its Graph at
// graphBase.
func (h signInHarness) withMailVia(via model.MailVia, graphBase string) signInHarness {
	h.provider.servers.MailVia, h.provider.servers.Graph = via, graphBase
	h.service.Providers = accounts.NewRegistry(accounts.Standard{}, h.provider)
	return h
}

// The tests' provider's scopes: example.org resources.
var (
	testMailScopes  = []string{"offline_access", "openid", "email", "https://mail.example.org/all"}
	testGraphScopes = []string{"offline_access", "https://graph.example.org/all"}
)

func testScopes(r accounts.Resource) []string {
	if r == accounts.ResourceGraph {
		return testGraphScopes
	}
	return testMailScopes
}

// clock is a test's now: the real one moved by an offset.
type clock struct{ offset atomic.Int64 }

func (c *clock) now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

func (c *clock) move(d time.Duration) {
	c.offset.Store(int64(d))
}

// oauthHarness is a fake token endpoint, a client of it, and an account signed in to it (its
// refresh token in secrets).
type oauthHarness struct {
	server  *oauthserver.Server
	client  oauth.Client
	secrets *fake.Secrets
	account model.Account
	signIn  oauth.Tokens
	clock   *clock
}

func newOAuth(t *testing.T) oauthHarness {
	t.Helper()
	s := oauthserver.Start(t, oauthserver.Config{})
	h := oauthHarness{
		server: s, secrets: &fake.Secrets{}, account: loopbackAccount(), clock: &clock{},
		client: oauth.Client{Authorize: s.Authorize, Token: s.Token, ClientID: s.ClientID(), Redirect: "http://127.0.0.1:4711/", Scopes: testMailScopes},
	}
	h.signIn = signedIn(t, s, h.client)
	if err := accounts.KeepSignIn(h.secrets, h.account, h.signIn); err != nil {
		t.Fatal(err)
	}
	return h
}

// signedIn signs in to the fake as the browser would: a request, a code for its challenge, the
// exchange.
func signedIn(t *testing.T, s *oauthserver.Server, c oauth.Client) oauth.Tokens {
	t.Helper()
	r := oauth.NewRequest()
	code := s.IssueCode(oauth.Challenge(r.Verifier), c.Redirect)
	tokens, err := c.Exchange(context.Background(), code, r.Verifier, testMailScopes)
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}

// loopbackAccount is an OAuth account on the fake servers' host, as a harness's service has it.
func loopbackAccount() model.Account {
	at := model.Endpoint{Host: "127.0.0.1"}
	a := model.NewAccount(model.NewAccountID(), imapserver.User, at, at)
	a.Auth = model.AuthOAuth
	return a
}

func (h oauthHarness) tokens(secrets secretStore) *accounts.Tokens {
	return &accounts.Tokens{
		Secrets: secrets, Refresher: accounts.OAuthRefresher{Client: h.client, Scopes: testScopes}, Now: h.clock.now,
	}
}

func (h oauthHarness) source() *accounts.Tokens { return h.tokens(h.secrets) }

// secretStore is the secret store a Tokens is given.
type secretStore interface {
	Get(key string) (model.Secret, bool, error)
	Set(key string, v model.Secret) error
	Remove(key string) error
}

// resourceRefresher answers a renewal with a token naming its resource, and records how many ran
// at once.
type resourceRefresher struct {
	mu                  sync.Mutex
	running, most       int
	calls               []accounts.Resource
	refuse, unreachable bool
	// refuseOnly refuses this resource's renewals alone, as a consent the sign-in never gave.
	refuseOnly accounts.Resource
	// identity is the id token's answer on each renewal; nil is none.
	identity *oauth.Identity
	// hold, when set, keeps every renewal from answering until it is closed.
	hold chan struct{}
	t    testing.TB
}

func (r *resourceRefresher) Refresh(_ context.Context, _ model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.mu.Lock()
	r.running++
	r.most = max(r.most, r.running)
	r.calls = append(r.calls, res)
	hold := r.hold
	r.mu.Unlock()
	if hold != nil {
		wait.Recv(r.t, "the renewals released", hold)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.running--
	if r.refuse || res == r.refuseOnly {
		return oauth.Tokens{}, oauth.ErrInvalidGrant
	}
	if r.unreachable {
		return oauth.Tokens{}, oauth.ErrTransport
	}
	n := len(r.calls)
	return oauth.Tokens{
		Access: model.NewSecret(fmt.Sprintf("%s-%d", res, n)), Refresh: model.NewSecret(fmt.Sprintf("refresh-%d", n)),
		Expires: time.Now().Add(time.Hour), Scopes: []string{fmt.Sprintf("%s.granted-%d", res, n)},
		Identity: r.identity,
	}, nil
}

func (r *resourceRefresher) set(f func(*resourceRefresher)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r)
}

// holdRenewals holds every renewal until the answer is called (or the test ends).
func (r *resourceRefresher) holdRenewals(t *testing.T) (release func()) {
	hold := make(chan struct{})
	r.set(func(r *resourceRefresher) { r.hold, r.t = hold, t })
	release = sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	return release
}

func (r *resourceRefresher) snapshot() (most int, calls []accounts.Resource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.most, slices.Clone(r.calls)
}

func resourceTokens(t *testing.T, r *resourceRefresher) (*accounts.Tokens, model.Account) {
	t.Helper()
	secrets := &fake.Secrets{}
	id := loopbackAccount()
	if err := secrets.Set(accounts.RefreshKey(id.ID), model.NewSecret("refresh-0")); err != nil {
		t.Fatal(err)
	}
	return &accounts.Tokens{Secrets: secrets, Refresher: r}, id
}

func token(t *testing.T, s accounts.TokenSource, id model.Account, r accounts.Resource) model.Secret {
	t.Helper()
	tok, err := s.AccessToken(context.Background(), id, r)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// failingWrites refuses the next write, as a locked keychain would.
type failingWrites struct {
	*fake.Secrets
	failNext atomic.Bool
}

var errLocked = errors.New("locked")

func (f *failingWrites) Set(key string, v model.Secret) error {
	if f.failNext.Swap(false) {
		return errLocked
	}
	return f.Secrets.Set(key, v)
}

const testProvider model.ProviderID = "example-oauth"

// tokenProvider is an OAuth provider for the tests, renewing over the fake.
type tokenProvider struct{ tokens *accounts.Tokens }

func (p tokenProvider) ID() model.ProviderID { return testProvider }

func (p tokenProvider) Tokens() accounts.TokenSource { return p.tokens }

func accepted(attempts []fakes.TokenAttempt) []bool {
	out := make([]bool, len(attempts))
	for i, a := range attempts {
		out[i] = a.Accepted
	}
	return out
}

// ownHarness is the accounts harness with the standard provider renewing own servers' tokens,
// the fake browser, and a fake authorization server.
type ownHarness struct {
	harness
	auth    *oauthserver.Server
	browser *fake.Browser
}

func newOwn(t *testing.T, c oauthserver.Config) ownHarness {
	t.Helper()
	if c.Grant == nil {
		// An own server grants what is asked unless the owner turns a scope down.
		c.Grant = func(asked string) string { return asked }
	}
	h := ownHarness{harness: newHarness(t), auth: oauthserver.Start(t, c), browser: &fake.Browser{Visit: true}}
	h.service.Providers = accounts.NewRegistry(accounts.NewStandard(h.secrets, h.service.Store))
	h.service.Browser = h.browser
	return h
}

// discovery is where the fakes' mail servers are.
func (h ownHarness) discovery() accounts.Discovery {
	return accounts.Discovery{IMAP: h.account.IMAP, SMTP: h.account.SMTP}
}

// resource is a fake JMAP or DAV endpoint at path whose 401 names its protected-resource metadata
// (RFC 9728), which names issuer; its URL.
func resource(t *testing.T, path, issuer string) string {
	t.Helper()
	var base string
	srv := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		p, _, _ := strings.Cut(r.Path, "?")
		switch p {
		case path:
			return httpserver.Response{Status: 401, Header: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + base + `/meta` + path + `"`}}
		case "/meta" + path:
			return httpserver.JSON(200, `{"resource":"`+base+path+`","authorization_servers":["`+issuer+`"]}`)
		}
		return httpserver.Response{Status: 404}
	})
	base = srv.URL
	return base + path
}

// document serves a Client ID Metadata Document for a loopback redirect; its URL.
func document(t *testing.T) string {
	t.Helper()
	var base string
	srv := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		return httpserver.JSON(200, `{"client_id":"`+base+`/client","client_name":"Outwright","redirect_uris":["http://127.0.0.1/"],`+
			`"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none"}`)
	})
	base = srv.URL
	return base + "/client"
}

func (h ownHarness) find(t *testing.T, jmap, calDAV string) accounts.OAuthOffer {
	t.Helper()
	offer, ok := h.service.FindOAuth(context.Background(), "me@example.org", h.discovery(), jmap, calDAV, "", false)
	if !ok {
		t.Fatal("no offer found")
	}
	return offer
}

func (h ownHarness) signInOwn(t *testing.T, email string, offer accounts.OAuthOffer, existing *model.Account) model.Account {
	t.Helper()
	a, err := h.service.SignInOwn(context.Background(), email, offer, existing)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// renewed is the account's credential from a standard provider that holds no token yet, as after
// the engine starts again.
func (h ownHarness) renewed(t *testing.T, a model.Account) (accounts.Credential, error) {
	t.Helper()
	h.service.Providers = accounts.NewRegistry(accounts.NewStandard(h.secrets, h.service.Store))
	return h.service.Credentials(context.Background(), a)
}

// hosts are the hosts each token sign-in named ("" for XOAUTH2).
func hosts(attempts []fakes.TokenAttempt) []string {
	out := []string{}
	for _, a := range attempts {
		out = append(out, a.Host)
	}
	return out
}

// withoutScope grants what is asked but scope, as an owner turning it down on the consent page.
func withoutScope(scope string) func(string) string {
	return func(asked string) string {
		return strings.Join(slices.DeleteFunc(strings.Fields(asked), func(s string) bool { return s == scope }), " ")
	}
}

// gatedResource is resource whose endpoint answers only once gate returns.
func gatedResource(t *testing.T, path, issuer string, gate func()) string {
	t.Helper()
	var base string
	srv := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		p, _, _ := strings.Cut(r.Path, "?")
		switch p {
		case path:
			gate()
			return httpserver.Response{Status: 401, Header: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + base + `/meta` + path + `"`}}
		case "/meta" + path:
			return httpserver.JSON(200, `{"resource":"`+base+path+`","authorization_servers":["`+issuer+`"]}`)
		}
		return httpserver.Response{Status: 404}
	})
	base = srv.URL
	return base + path
}

const (
	calendarsScope = "urn:ietf:params:oauth:scope:calendars"
	mailScope      = "urn:ietf:params:oauth:scope:mail"
)

// lookups is a LookupOAuth that answers offer (none when its scopes are empty) and keeps how it
// was asked.
type lookups struct {
	mu     sync.Mutex
	offer  accounts.OAuthOffer
	probes []bool
	jmaps  []string
}

func (l *lookups) look(_ context.Context, _ string, _ accounts.Discovery, jmap, _, _ string, probeIMAP bool) (accounts.OAuthOffer, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.probes = append(l.probes, probeIMAP)
	l.jmaps = append(l.jmaps, jmap)
	return l.offer, len(l.offer.Scopes) > 0
}

func (l *lookups) jmapAsked() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.jmaps)
}

func (l *lookups) asked() []bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.probes)
}

func (l *lookups) answer(scopes ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.offer = accounts.OAuthOffer{Scopes: scopes}
}

// offerHarness is the accounts harness with a password account, its daily check's lookup answered
// by lookups, and a clock that moves when told.
type offerHarness struct {
	harness
	look    *lookups
	now     time.Time
	account model.Account
	told    []model.AccountID
}

func newOfferHarness(t *testing.T, shape func(*accounts.AddRequest)) *offerHarness {
	t.Helper()
	h := &offerHarness{harness: newHarness(t), look: &lookups{}, now: time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)}
	h.service.LookupOAuth = h.look.look
	h.service.Now = func() time.Time { return h.now }
	h.service.OAuthOfferChanged = func(id model.AccountID) { h.told = append(h.told, id) }
	r := h.request(imapserver.Password)
	if shape != nil {
		shape(&r)
	}
	a, err := h.service.Add(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	h.account = a
	return h
}

func (h *offerHarness) check(t *testing.T) {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), h.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.service.CheckOAuthOffer(context.Background(), a)
}

// switchHarness is an own-server harness with a password account on the fakes, whose authorization
// server grants as grant says; refuse leaves the IMAP server refusing every token.
type switchHarness struct {
	ownHarness
	account model.Account
	cal     *davserver.CalDAV
}

func newSwitch(t *testing.T, grant func(string) string, refuse bool, calDAV bool) *switchHarness {
	t.Helper()
	h := &switchHarness{ownHarness: ownHarness{harness: newHarness(t), browser: &fake.Browser{Visit: true}}}
	h.service.Providers = accounts.NewRegistry(accounts.NewStandard(h.secrets, h.service.Store))
	h.service.Browser = h.browser
	h.imap.OfferOAuthBearer("")
	h.smtp.OfferOAuthBearer("")
	h.auth = oauthserver.Start(t, oauthserver.Config{Issuer: true, Registration: true, Username: "someone-else", Grant: grant,
		OnIssue: func(access, _ string) {
			if !refuse {
				h.imap.AcceptToken(access, imapserver.User)
			}
			h.smtp.AcceptToken(access, imapserver.User)
			if h.cal != nil {
				h.cal.AcceptToken(access)
			}
		}})
	r := h.request(imapserver.Password)
	if calDAV {
		h.cal = davserver.StartCalDAV(t, davserver.Options{})
		h.cal.AddCalendar("Work", davserver.Calendar{})
		r.CalDAV = h.cal.URL("/calendars/").String()
	}
	a, err := h.service.Add(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if calDAV && (a.CalDAV == "" || a.CalDAVOff) {
		t.Fatalf("calendars not on: %+v", a)
	}
	h.account = a
	return h
}

// offer is the authorization server's offer, asking for calendars too.
func (h *switchHarness) offer(t *testing.T) accounts.OAuthOffer {
	t.Helper()
	offer, ok := h.service.FindOAuth(context.Background(), imapserver.User, h.discovery(),
		resource(t, "/.well-known/jmap", h.auth.Issuer()), "", "", false)
	if !ok {
		t.Fatal("no offer found")
	}
	offer.Scopes = append(offer.Scopes, calendarsScope)
	return offer
}

// asked grants every scope asked for.
func asked(scope string) string { return scope }

// unchanged fails when the account is not the password account it was, its password kept and no
// refresh token beside it.
func (h *switchHarness) unchanged(t *testing.T) {
	t.Helper()
	all := h.list(t)
	if len(all) != 1 || all[0].Auth != model.AuthPassword || all[0].OAuth != nil {
		t.Errorf("accounts = %+v", all)
	}
	if p, ok, _ := h.secrets.Get(accounts.PasswordKey(h.account.ID)); !ok || p.IsZero() {
		t.Error("the password is gone")
	}
	if _, ok, _ := h.secrets.Get(accounts.RefreshKey(h.account.ID)); ok {
		t.Error("a refresh token kept")
	}
}

// probe remembers every URL probed and answers for the ones in answers; the ones in silent, or
// every one when deaf, get no answer at all (the network down).
type probe struct {
	mu      sync.Mutex
	answers map[string]string
	silent  map[string]bool
	deaf    bool
	asked   []string
}

func (p *probe) ask(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, u.String())
	if p.deaf || p.silent[u.String()] {
		return nil, false, false
	}
	answer, ok := p.answers[u.String()]
	if !ok {
		return nil, false, true
	}
	found, err := url.Parse(answer)
	return found, err == nil, true
}

func (p *probe) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

var services = []struct {
	name    string
	service accounts.DAVService
}{{"carddav", accounts.CardDAV}, {"caldav", accounts.CalDAV}}

func davAccount(email, imapHost string) model.Account {
	return model.NewAccount(model.NewAccountID(), email,
		model.Endpoint{Host: imapHost, Port: 993, Security: "tls"},
		model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
}

func find(service accounts.DAVService, a model.Account, r doh.Resolver, p accounts.Probe) (accounts.DAVFound, bool) {
	found, ok, _ := accounts.FindDAV(context.Background(), service, a, r, p)
	return found, ok
}

// byHost answers every request with the status set for its host, else 404, and remembers each.
type byHost struct {
	mu       sync.Mutex
	statuses map[string]int
	seen     []*http.Request
}

func (b *byHost) RoundTrip(r *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seen = append(b.seen, r)
	status, ok := b.statuses[r.URL.Hostname()]
	if !ok {
		status = 404
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func (b *byHost) requests() []*http.Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.seen)
}

// realProbe is dav.ProbeWellKnown over a transport that answers by host.
func realProbe(t http.RoundTripper) accounts.Probe {
	h := &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, u *url.URL) (*url.URL, bool, bool) { return dav.ProbeWellKnown(ctx, h, u) }
}

// The fakes speak plain HTTP on loopback: the probe asks there, and finds nothing anywhere else.
func plainLoopback(ctx context.Context, u *url.URL) (*url.URL, bool, bool) {
	if u.Hostname() != "127.0.0.1" {
		return nil, false, true
	}
	plain := *u
	plain.Scheme = "http"
	return dav.ProbeWellKnown(ctx, nil, &plain)
}

func port(t *testing.T, u *url.URL) uint16 {
	t.Helper()
	n, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n)
}

// The account for CollectionsExist: its mail hosts on loopback.
func localAccount() model.Account {
	local := model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plainLoopbackOnly"}
	return model.NewAccount(model.NewAccountID(), "jk@example.org", local, local)
}

func exist(service accounts.DAVService, at *url.URL, password string) (bool, bool) {
	return accounts.CollectionsExist(context.Background(), service, at.String(), localAccount(), model.NewSecret(password), nil)
}

type stubProvider struct {
	id     model.ProviderID
	tokens accounts.TokenSource
}

func (s stubProvider) ID() model.ProviderID { return s.id }

func (s stubProvider) Tokens() accounts.TokenSource { return s.tokens }

// claimingProvider claims the addresses of one domain, after looking up its mail exchangers.
type claimingProvider struct {
	stubProvider
	domain string
}

func (claimingProvider) Knows(string) bool { return false }

func (c claimingProvider) Claims(ctx context.Context, r doh.Resolver, email string) bool {
	d, ok := accounts.Domain(email)
	if !ok {
		return false
	}
	_, _ = r.MX(ctx, d)
	return d == c.domain
}

// gmailHarness is a harness whose address's domain sends its mail to Google, with the Gmail
// provider registered on the fakes in place of Google's servers.
func gmailHarness(t *testing.T) (harness, *fakes.DoH) {
	t.Helper()
	h := newHarness(t)
	r := &fakes.DoH{}
	r.SetMX("example.org", doh.MX{Host: "aspmx.l.google.com.", Preference: 1})
	h.service.DoH = r
	h.service.Providers.Register(gmail.Provider{IMAP: h.account.IMAP, SMTP: h.account.SMTP,
		CalDAV: "https://dav.example.org/cal/", CardDAV: "https://dav.example.org/card/"})
	return h, r
}

// switched is a source whose one item is there or not, as a test sets it.
type switched struct {
	mu sync.Mutex
	on bool
}

func (s *switched) set(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on = on
}

func (s *switched) Attention(context.Context, model.AccountID) ([]model.AttentionItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return nil, nil
	}
	return []model.AttentionItem{{ID: "test.on"}}, nil
}

// stalled is a source that answers only when its ctx ends, with ctx's error, or when released.
type stalled struct {
	asked   chan struct{}
	release chan struct{}
	items   []model.AttentionItem
	ended   atomic.Bool
}

func (s *stalled) Attention(ctx context.Context, _ model.AccountID) ([]model.AttentionItem, error) {
	select {
	case s.asked <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		s.ended.Store(true)
		return nil, ctx.Err()
	case <-s.release:
		return s.items, nil
	}
}

// listing is an address source answering found, or that it cannot say.
type listing struct {
	found         []model.SenderAddress
	authoritative bool
	cannot        bool
}

func (l listing) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	if l.cannot {
		return nil, false, accounts.ErrCannotSay
	}
	return l.found, l.authoritative, nil
}

type failing struct{}

func (failing) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	return nil, false, errors.New("server gone")
}

// repointed is the account with its servers' hosts changed behind the engine's back, as in a copy
// of the store with another host written in.
func repointed(a model.Account, imapHost, smtpHost string) model.Account {
	a.IMAP.Host, a.SMTP.Host = imapHost, smtpHost
	return a
}

// boundDAVAccount is an account on example.org with its calendars and contacts on dav.example.org.
func boundDAVAccount() model.Account {
	a := model.NewAccount(model.NewAccountID(), "jk@example.org",
		model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}, model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	a.CalDAV, a.CardDAV = "https://dav.example.org/cal/", "https://dav.example.org/card/"
	return a
}

// given is whether the secret under the account's password key is given for a.
func given(t *testing.T, secrets *fake.Secrets, a model.Account) bool {
	t.Helper()
	v, ok, err := accounts.ReadSecret(secrets, accounts.PasswordKey(a.ID), a)
	if err != nil {
		t.Fatal(err)
	}
	return ok && v.Reveal() == "hunter2"
}

// gatedSecrets holds a write of key, once armed, until released: entered is told when one waits.
type gatedSecrets struct {
	platform.Secrets
	key     string
	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
	t       testing.TB
}

func (g *gatedSecrets) Set(key string, v model.Secret) error {
	g.mu.Lock()
	held := g.armed && key == g.key
	if held {
		g.armed = false
	}
	g.mu.Unlock()
	if held {
		close(g.entered)
		wait.Recv(g.t, "the write released", g.release)
	}
	return g.Secrets.Set(key, v)
}

// forgetTold is the standard provider's tokens, telling forgot when the account's are forgotten.
type forgetTold struct {
	*accounts.Tokens
	once   sync.Once
	forgot chan struct{}
}

func (f *forgetTold) Forget(id model.AccountID) {
	f.once.Do(func() { close(f.forgot) })
	f.Tokens.Forget(id)
}

type toldStandard struct {
	accounts.Standard
	tokens *forgetTold
}

func (s toldStandard) Tokens() accounts.TokenSource { return s.tokens }

func withPassword(p string) accounts.Edit {
	secret := model.NewSecret(p)
	return accounts.Edit{Password: &secret}
}

// slowWrites holds every write until released.
type slowWrites struct {
	*fake.Secrets
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	t       testing.TB
}

func (s *slowWrites) Set(key string, v model.Secret) error {
	s.once.Do(func() { close(s.entered) })
	wait.Recv(s.t, "the keychain released", s.release)
	return s.Secrets.Set(key, v)
}

// recordingRefresher is resourceRefresher, noting the refresh token each renewal was given.
type recordingRefresher struct {
	resourceRefresher
	mu    sync.Mutex
	given []string
}

func (r *recordingRefresher) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.mu.Lock()
	r.given = append(r.given, refresh.Reveal())
	r.mu.Unlock()
	return r.resourceRefresher.Refresh(ctx, refresh, res)
}

// oddAnswerRefresher answers its first renewal with an answer that would not do but carried a
// rotated refresh token (oauth.Error.Refresh), then as recordingRefresher.
type oddAnswerRefresher struct {
	recordingRefresher
	odd bool
}

func (r *oddAnswerRefresher) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.mu.Lock()
	first := !r.odd
	r.odd = true
	r.mu.Unlock()
	if first {
		r.mu.Lock()
		r.given = append(r.given, refresh.Reveal())
		r.mu.Unlock()
		return oauth.Tokens{}, &oauth.Error{Kind: oauth.KindMalformed, Refresh: model.NewSecret("rotated-1")}
	}
	return r.recordingRefresher.Refresh(ctx, refresh, res)
}

// added is the harness's account, kept with its password.
func (h harness) added(t *testing.T) model.Account {
	t.Helper()
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (h harness) addresses(t *testing.T, id model.AccountID) []model.SenderAddress {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a.Addresses
}

func (h harness) keep(t *testing.T, email, signature string) model.Account {
	t.Helper()
	a := model.NewAccount(model.NewAccountID(), email, model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	a.Signature = signature
	if err := h.service.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func (h harness) signatureOf(t *testing.T, id model.AccountID) string {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a.Signature
}

func (h harness) stored(t *testing.T, id model.AccountID) model.Account {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// serverSignIn is the account's ServerSignIn as it is kept now.
func (h *offerHarness) serverSignIn(t *testing.T) bool {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), h.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	on, err := h.service.ServerSignIn(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	return on
}

// switched is the switch harness's account signed in on its server's page.
func (h *switchHarness) switched(t *testing.T) model.Account {
	t.Helper()
	a, err := h.service.SignInOwn(context.Background(), h.account.Email, h.offer(t), &h.account)
	if err != nil {
		t.Fatal(err)
	}
	if !accounts.UsesOAuthBearer(a) {
		t.Fatalf("not switched: %+v", a)
	}
	return a
}

// overJMAP makes the account's mail come over JMAP from a fake that takes password.
func (h *switchHarness) overJMAP(t *testing.T, password string) *jmapserver.Server {
	t.Helper()
	srv := jmapserver.New(t)
	srv.AcceptPassword(imapserver.User, password)
	h.service.JMAPHost = func(model.Account) string { return srv.URL() }
	if err := h.service.Store.ChangeAccount(context.Background(), h.account.ID, func(a model.Account) (model.Account, error) {
		a.MailVia = model.MailViaJMAP
		return a, nil
	}); err != nil {
		t.Fatal(err)
	}
	return srv
}

// stillOAuth fails when the account is not signed in on its server's page as before, its refresh
// token kept and no password beside it.
func (h *switchHarness) stillOAuth(t *testing.T) {
	t.Helper()
	all := h.list(t)
	if len(all) != 1 || !accounts.UsesOAuthBearer(all[0]) {
		t.Errorf("accounts = %+v", all)
	}
	if refresh, ok, _ := h.secrets.Get(accounts.RefreshKey(h.account.ID)); !ok || refresh.IsZero() {
		t.Error("the refresh token is gone")
	}
	if _, ok, _ := h.secrets.Get(accounts.PasswordKey(h.account.ID)); ok {
		t.Error("a password kept")
	}
}

// gatedRefresher is a refresher that holds its renewal until release is closed.
type gatedRefresher struct {
	started, release chan struct{}
	identity         *oauth.Identity
	t                testing.TB
}

func (g gatedRefresher) Refresh(context.Context, model.Secret, accounts.Resource) (oauth.Tokens, error) {
	close(g.started)
	wait.Recv(g.t, "the renewal released", g.release)
	return oauth.Tokens{Access: model.NewSecret("late-access"), Refresh: model.NewSecret("late-refresh"),
		Expires: time.Now().Add(time.Hour), Identity: g.identity}, nil
}

// readSecretSeeds are FuzzReadSecret's seeds, run as unit cases by TestReadSecretSeeds.
func readSecretSeeds(_ testing.TB, add func(held string)) {
	add(`{"v":1,"secret":"s","imap":"h","smtp":"h"}`)
	add(`{"v":2}`)
	add(`{`)
	add("hunter2")
}

func checkReadSecret(t *testing.T, held string) {
	secrets := &fake.Secrets{}
	a := model.NewAccount(model.NewAccountID(), "a@example.org", model.Endpoint{Host: "h"}, model.Endpoint{Host: "h"})
	if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret(held)); err != nil {
		t.Skip()
	}
	_, _, _ = accounts.ReadSecret(secrets, accounts.PasswordKey(a.ID), a)
}
