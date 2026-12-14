// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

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
}

func (r *resourceRefresher) Refresh(_ context.Context, _ model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.mu.Lock()
	r.running++
	r.most = max(r.most, r.running)
	r.calls = append(r.calls, res)
	hold := r.hold
	r.mu.Unlock()
	if hold != nil {
		<-hold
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
	r.set(func(r *resourceRefresher) { r.hold = hold })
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

func TestEachResourceHoldsItsOwnToken(t *testing.T) {
	r := &resourceRefresher{}
	s, id := resourceTokens(t, r)
	mail := token(t, s, id, accounts.ResourceMail)
	graph := token(t, s, id, accounts.ResourceGraph)
	if mail.Reveal() == graph.Reveal() {
		t.Error("one token for both resources")
	}
	if again := token(t, s, id, accounts.ResourceGraph); again.Reveal() != graph.Reveal() {
		t.Error("the graph token was not held")
	}
	if _, calls := r.snapshot(); !slices.Equal(calls, []accounts.Resource{accounts.ResourceMail, accounts.ResourceGraph}) {
		t.Errorf("calls = %v", calls)
	}
}

func TestOneRenewalAtATimePerAccount(t *testing.T) {
	r := &resourceRefresher{}
	s, id := resourceTokens(t, r)
	release := r.holdRenewals(t)
	var wg sync.WaitGroup
	for _, res := range []accounts.Resource{accounts.ResourceMail, accounts.ResourceGraph} {
		wg.Go(func() { token(t, s, id, res) })
	}
	// Both callers wait while the first renewal is held: a second renewal begun beside it is seen.
	wait.Until(t, "both callers waiting on a renewal", func() bool { return s.RenewalWaiters() == 2 })
	release()
	wait.Returns(t, "both callers answered", wg.Wait)
	most, calls := r.snapshot()
	if most != 1 || s.MostRenewing() != 1 || len(calls) != 2 || calls[0] == calls[1] {
		t.Errorf("most %d at once (%d begun), calls %v", most, s.MostRenewing(), calls)
	}
}

// Renewals that keep failing, asked for by many callers on both resources: still one at a time.
func TestFailingRenewalsNeverOverlap(t *testing.T) {
	r := &resourceRefresher{unreachable: true}
	s, id := resourceTokens(t, r)
	release := r.holdRenewals(t)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Go(func() {
			<-start
			res := accounts.ResourceMail
			if i%2 == 1 {
				res = accounts.ResourceGraph
			}
			_, _ = s.AccessToken(context.Background(), id, res)
		})
	}
	close(start)
	// Every caller waits while the first renewal is held: a second renewal begun beside it is seen.
	wait.Until(t, "every caller waiting on a renewal", func() bool { return s.RenewalWaiters() == 60 })
	release()
	wait.Returns(t, "every caller answered", wg.Wait)
	if most, _ := r.snapshot(); most != 1 || s.MostRenewing() != 1 {
		t.Errorf("%d renewals at once (%d begun)", most, s.MostRenewing())
	}
}

func TestAGraphInvalidateLeavesTheMailTokenHeld(t *testing.T) {
	r := &resourceRefresher{}
	s, id := resourceTokens(t, r)
	mail := token(t, s, id, accounts.ResourceMail)
	graph := token(t, s, id, accounts.ResourceGraph)
	s.Hold(id.ID, accounts.ResourceGraph, oauth.Tokens{Access: graph, Expires: time.Now().Add(time.Hour)})
	if !s.Invalidate(id.ID, accounts.ResourceGraph, graph) {
		t.Fatal("the graph token was kept")
	}
	if again := token(t, s, id, accounts.ResourceGraph); again.Reveal() == graph.Reveal() {
		t.Error("the refused graph token was handed out again")
	}
	if again := token(t, s, id, accounts.ResourceMail); again.Reveal() != mail.Reveal() {
		t.Error("the mail token went with the graph one")
	}
}

func TestARefusedRefreshBlocksBothResources(t *testing.T) {
	r := &resourceRefresher{refuse: true}
	s, id := resourceTokens(t, r)
	if _, err := s.AccessToken(context.Background(), id, accounts.ResourceGraph); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("graph: %v", err)
	}
	r.set(func(r *resourceRefresher) { r.refuse = false })
	if _, err := s.AccessToken(context.Background(), id, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("mail: %v", err)
	}
	if _, calls := r.snapshot(); len(calls) != 1 {
		t.Errorf("the refused refresh token was tried again: %v", calls)
	}
}

func TestATokenIsReusedUntilFiveMinutesBeforeItExpires(t *testing.T) {
	h := newOAuth(t)
	s := h.source()
	first := token(t, s, h.account, accounts.ResourceMail)
	asked := h.server.Requests()
	h.clock.move(3600*time.Second - 320*time.Second)
	if again := token(t, s, h.account, accounts.ResourceMail); again.Reveal() != first.Reveal() || h.server.Requests() != asked {
		t.Fatal("renewed more than five minutes before it expires")
	}
	h.clock.move(3600*time.Second - 280*time.Second)
	if second := token(t, s, h.account, accounts.ResourceMail); second.Reveal() == first.Reveal() || h.server.Requests() != asked+1 {
		t.Fatal("not renewed within five minutes of expiring")
	}
}

// A token that lives less than the five minutes is still reused for half its life.
func TestAShortLivedTokenIsReused(t *testing.T) {
	h := newOAuth(t)
	h.server.Script(oauthserver.Answer("short", "scripted-refresh", 120))
	s := h.source()
	if tok := token(t, s, h.account, accounts.ResourceMail); tok.Reveal() != "short" {
		t.Fatal("not the scripted token")
	}
	asked := h.server.Requests()
	h.clock.move(30 * time.Second)
	if tok := token(t, s, h.account, accounts.ResourceMail); tok.Reveal() != "short" || h.server.Requests() != asked {
		t.Fatal("a short-lived token was renewed at once")
	}
}

// A fresh sign-in's token, refused, renews even right after an earlier renewal.
func TestARefusedSignInTokenRenewsRightAfterARenewal(t *testing.T) {
	h := newOAuth(t)
	s := h.source()
	token(t, s, h.account, accounts.ResourceMail)
	s.Hold(h.account.ID, accounts.ResourceMail, h.signIn)
	if !s.Invalidate(h.account.ID, accounts.ResourceMail, h.signIn.Access) {
		t.Fatal("the sign-in's token was kept")
	}
}

func TestConcurrentCallersShareOneRenewal(t *testing.T) {
	h := newOAuth(t)
	s := h.source()
	before := h.server.Requests()
	got := make(chan string, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { got <- token(t, s, h.account, accounts.ResourceMail).Reveal() })
	}
	wg.Wait()
	close(got)
	seen := map[string]bool{}
	for tok := range got {
		seen[tok] = true
	}
	if len(seen) != 1 || h.server.Requests() != before+1 {
		t.Errorf("%d tokens from %d renewals", len(seen), h.server.Requests()-before)
	}
}

// Two IMAP connections and a sender of one account needing a new token at once: one renewal,
// and all three get its token (OAuthSyncTests' syncsOfOneAccountShareOneRefresh).
func TestOneRenewalForThreeAtOnce(t *testing.T) {
	h := newOAuth(t)
	h.server.Script(oauthserver.Answer("shared-access", "scripted-refresh", 3600))
	svc, a := h.service(t)
	before := h.server.Requests()
	got := make(chan string, 3)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			c, err := svc.Credentials(context.Background(), a)
			if err != nil {
				t.Error(err)
				return
			}
			got <- c.AccessToken.Reveal()
		})
	}
	wg.Wait()
	close(got)
	for tok := range got {
		if tok != "shared-access" {
			t.Errorf("token %q", tok)
		}
	}
	if n := h.server.Requests() - before; n != 1 {
		t.Errorf("%d renewals", n)
	}
}

func TestARenewalRotatesTheStoredRefreshToken(t *testing.T) {
	h := newOAuth(t)
	token(t, h.source(), h.account, accounts.ResourceMail)
	rotated, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(h.account.ID), h.account)
	if rotated.Reveal() == h.signIn.Refresh.Reveal() {
		t.Fatal("the rotated refresh token was not kept")
	}
	// The rotated token is the one that works from now on.
	h.server.Revoke(h.signIn.Refresh.Reveal())
	token(t, h.source(), h.account, accounts.ResourceMail)
}

func TestARevokedRefreshNeedsSignIn(t *testing.T) {
	h := newOAuth(t)
	h.server.Revoke(h.signIn.Refresh.Reveal())
	s := h.source()
	if _, err := s.AccessToken(context.Background(), h.account, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	asked := h.server.Requests()
	// Asked again, for either resource, it does not go back to the server with the refused token.
	for _, r := range []accounts.Resource{accounts.ResourceMail, accounts.ResourceGraph} {
		if _, err := s.AccessToken(context.Background(), h.account, r); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("again: %v", err)
		}
	}
	if h.server.Requests() != asked {
		t.Error("the refused refresh token was sent again")
	}
	// Signing in again brings the account back.
	again := signedIn(t, h.server, h.client)
	if err := accounts.KeepSignIn(h.secrets, h.account, again); err != nil {
		t.Fatal(err)
	}
	token(t, s, h.account, accounts.ResourceMail)
}

func TestConditionalAccessNeedsSignIn(t *testing.T) {
	for _, code := range []string{"interaction_required", "login_required"} {
		h := newOAuth(t)
		h.server.Script(httpserver.JSON(400, `{"error":"`+code+`"}`))
		if _, err := h.source().AccessToken(context.Background(), h.account, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("%s: %v", code, err)
		}
	}
}

func TestAnUnreachableTokenEndpointIsTriedAgainNextTime(t *testing.T) {
	h := newOAuth(t)
	// A token POST answered 503 without a Retry-After is not sent again (the server may have
	// taken it), so the 503 reaches the source.
	h.server.Script(httpserver.JSON(503, "busy"))
	s := h.source()
	_, err := s.AccessToken(context.Background(), h.account, accounts.ResourceMail)
	var e *oauth.Error
	if !errors.As(err, &e) || e.Kind != oauth.KindHTTP || e.Status != 503 || errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	token(t, s, h.account, accounts.ResourceMail)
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

func TestAFailedSecretWriteRenewsAgainNextTime(t *testing.T) {
	h := newOAuth(t)
	secrets := &failingWrites{Secrets: h.secrets}
	s := h.tokens(secrets)
	secrets.failNext.Store(true)
	if _, err := s.AccessToken(context.Background(), h.account, accounts.ResourceMail); !errors.Is(err, errLocked) {
		t.Fatalf("err = %v", err)
	}
	asked := h.server.Requests()
	// The rotated token was not kept, so the next call renews and keeps it this time.
	token(t, s, h.account, accounts.ResourceMail)
	if h.server.Requests() != asked+1 {
		t.Error("no second renewal")
	}
	// The fake rotates on every renewal but does not retire the old token, so the first
	// renewal's lost successor does no harm here; the kept one is the second renewal's.
	if kept, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(h.account.ID), h.account); kept.Reveal() == h.signIn.Refresh.Reveal() {
		t.Error("the rotated refresh token was not kept")
	}
}

func TestASignInWithoutARefreshTokenIsNotKept(t *testing.T) {
	secrets := &fake.Secrets{}
	err := accounts.KeepSignIn(secrets, loopbackAccount(), oauth.Tokens{Access: model.NewSecret("a")})
	if !errors.Is(err, oauth.ErrMalformed) || len(secrets.Keys()) != 0 {
		t.Fatalf("err = %v, keys %v", err, secrets.Keys())
	}
}

func TestTheRefreshTokenIsKeptApartFromThePassword(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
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
	if err := h.service.Remove(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("left: %v", keys)
	}
}

// --- The token as IMAP and SMTP take it (OAuthSyncTests) ---

const testProvider model.ProviderID = "example-oauth"

// tokenProvider is an OAuth provider for the tests, renewing over the fake.
type tokenProvider struct{ tokens *accounts.Tokens }

func (p tokenProvider) ID() model.ProviderID         { return testProvider }
func (p tokenProvider) Tokens() accounts.TokenSource { return p.tokens }

// service is a service with the harness's provider, and an OAuth account of it on the fake mail
// servers, which take the tokens the fake issues.
func (h oauthHarness) service(t *testing.T) (*accounts.Service, model.Account) {
	t.Helper()
	m := newHarness(t)
	m.service.Secrets = h.secrets
	m.service.Providers.Register(tokenProvider{tokens: h.source()})
	a := m.account
	a.ID = h.account.ID
	a.Auth = model.AuthOAuth
	a.Provider = testProvider
	return m.service, a
}

// An OAuth account signs in to IMAP and SMTP with its renewed token (microsoftAccountSyncsInbox
// and microsoftAccountSendsMail, as far as signing in).
func TestAnOAuthAccountSignsInWithItsRenewedToken(t *testing.T) {
	h := newOAuth(t)
	h.server.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600))
	m := newHarness(t)
	m.service.Secrets = h.secrets
	m.service.Providers.Register(tokenProvider{tokens: h.source()})
	m.imap.AcceptToken("fresh-access", "")
	m.smtp.AcceptToken("fresh-access", imapserver.User)
	a := m.account
	a.ID, a.Auth, a.Provider = h.account.ID, model.AuthOAuth, testProvider
	c, err := m.service.Credentials(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.Check(context.Background(), a, c, lineconn.Options{}); err != nil {
		t.Fatal(err)
	}
	for _, attempts := range [][]bool{accepted(m.imap.TokenAttempts()), accepted(m.smtp.TokenAttempts())} {
		if !slices.Equal(attempts, []bool{true}) {
			t.Errorf("attempts %v", attempts)
		}
	}
	if m.imap.LoginAttempts() != 0 {
		t.Errorf("a password was tried: %d", m.imap.LoginAttempts())
	}
}

// A revoked sign-in answers "needs sign-in" and asks the server no more, nor the mail servers.
func TestARevokedSignInNeedsSignInWithoutAskingAgain(t *testing.T) {
	h := newOAuth(t)
	h.server.Revoke(h.signIn.Refresh.Reveal())
	svc, a := h.service(t)
	if _, err := svc.Credentials(context.Background(), a); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	asked := h.server.Requests()
	if _, err := svc.Credentials(context.Background(), a); !errors.Is(err, accounts.ErrNeedsSignIn) || h.server.Requests() != asked {
		t.Fatalf("again: %v, %d requests", err, h.server.Requests()-asked)
	}
}

// A second caller refused the same old token must not wipe the new one.
func TestTwoCallersRefusedTheSameTokenRenewOnce(t *testing.T) {
	h := newOAuth(t)
	h.server.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600))
	s := h.source()
	s.Hold(h.account.ID, accounts.ResourceMail, h.signIn)
	old := token(t, s, h.account, accounts.ResourceMail)
	before := h.server.Requests()
	s.Invalidate(h.account.ID, accounts.ResourceMail, old)
	renewed := token(t, s, h.account, accounts.ResourceMail)
	s.Invalidate(h.account.ID, accounts.ResourceMail, old)
	again := token(t, s, h.account, accounts.ResourceMail)
	if renewed.Reveal() != "fresh-access" || again.Reveal() != renewed.Reveal() || h.server.Requests() != before+1 {
		t.Errorf("renewed %v, again same %v, %d renewals", renewed.Reveal() == "fresh-access", again.Reveal() == renewed.Reveal(), h.server.Requests()-before)
	}
}

// A mail server refusing every token is not redeemed again within a minute of a renewal; after
// it, a refusal renews again.
func TestAMailTokenRefusedRightAfterARenewalIsKept(t *testing.T) {
	h := newOAuth(t)
	// The scripted refresh tokens are not the fake's own: every renewal here is scripted.
	h.server.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600),
		oauthserver.Answer("graph-access", "scripted-refresh", 3600), oauthserver.Answer("later-access", "scripted-refresh", 3600))
	s := h.source()
	fresh := token(t, s, h.account, accounts.ResourceMail)
	if s.Invalidate(h.account.ID, accounts.ResourceMail, fresh) {
		t.Fatal("a token renewed a moment ago was dropped")
	}
	if tok := token(t, s, h.account, accounts.ResourceMail); tok.Reveal() != "fresh-access" {
		t.Fatal("renewed again within the minute")
	}
	// Graph asks at most once per request, so it always gets its one renewal.
	graph := token(t, s, h.account, accounts.ResourceGraph)
	if !s.Invalidate(h.account.ID, accounts.ResourceGraph, graph) {
		t.Error("a refused graph token was kept")
	}
	h.clock.move(61 * time.Second)
	if !s.Invalidate(h.account.ID, accounts.ResourceMail, fresh) {
		t.Fatal("a minute later the refused token was kept")
	}
	if tok := token(t, s, h.account, accounts.ResourceMail); tok.Reveal() != "later-access" {
		t.Error("not renewed")
	}
}

func accepted(attempts []fakes.TokenAttempt) []bool {
	out := make([]bool, len(attempts))
	for i, a := range attempts {
		out[i] = a.Accepted
	}
	return out
}

// A removed account's access token goes with its refresh token.
func TestARemovedAccountsTokensGo(t *testing.T) {
	h := newOAuth(t)
	svc, a := h.service(t)
	if err := svc.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	p, _ := svc.Providers.Provider(testProvider)
	p.Tokens().(*accounts.Tokens).Hold(a.ID, accounts.ResourceMail, h.signIn)
	if err := svc.Remove(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Credentials(context.Background(), a); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
}

// gatedRefresher answers a renewal with a rotated refresh token once released, telling when it
// has started.
type gatedRefresher struct {
	started, release chan struct{}
	identity         *oauth.Identity
}

func (g gatedRefresher) Refresh(ctx context.Context, _ model.Secret, _ accounts.Resource) (oauth.Tokens, error) {
	close(g.started)
	<-g.release
	return oauth.Tokens{Access: model.NewSecret("late-access"), Refresh: model.NewSecret("late-refresh"),
		Expires: time.Now().Add(time.Hour), Identity: g.identity}, nil
}

// An account removed while its token is being renewed stays removed: the renewal's rotated
// refresh token is not kept, and its access token is not held.
func TestARenewalFinishingAfterRemoveKeepsNothing(t *testing.T) {
	m := newHarness(t)
	g := gatedRefresher{started: make(chan struct{}), release: make(chan struct{})}
	tokens := &accounts.Tokens{Secrets: m.service.Secrets, Refresher: g}
	m.service.Providers.Register(tokenProvider{tokens: tokens})
	a := m.account
	a.ID, a.Auth, a.Provider = model.NewAccountID(), model.AuthOAuth, testProvider
	if err := m.service.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := m.service.Secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("first-refresh")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := tokens.AccessToken(context.Background(), a, accounts.ResourceMail)
		done <- err
	}()
	<-g.started
	if err := m.service.Remove(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	if err := <-done; !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Errorf("the renewal's caller got %v", err)
	}
	if _, ok, _ := m.service.Secrets.Get(accounts.RefreshKey(a.ID)); ok {
		t.Error("the removed account's refresh token came back")
	}
	if _, err := tokens.AccessToken(context.Background(), a, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Errorf("a token is held for the removed account: %v", err)
	}
}

// What a resource's token was granted comes with the token: asking for it waits for the account's
// one renewal as a token does, and a token held answers without one.
func TestGrantedScopesGoesThroughTheAccountsOneRenewal(t *testing.T) {
	r := &resourceRefresher{}
	s, id := resourceTokens(t, r)
	var source accounts.TokenSource = s
	reader, ok := source.(accounts.ScopeReader)
	if !ok {
		t.Fatal("Tokens reads no scopes")
	}
	ctx := context.Background()
	release := r.holdRenewals(t)
	var wg sync.WaitGroup
	got := make([][]string, 4)
	for i := range 4 {
		wg.Go(func() {
			if i%2 == 0 {
				token(t, s, id, accounts.ResourceGraph)
				return
			}
			scopes, err := reader.GrantedScopes(ctx, id, accounts.ResourceGraph)
			if err != nil {
				t.Error(err)
			}
			got[i] = scopes
		})
	}
	// Every caller waits while the one renewal is held.
	wait.Until(t, "every caller waiting on the renewal", func() bool { return s.RenewalWaiters() == 4 })
	release()
	wait.Returns(t, "every caller answered", wg.Wait)
	most, calls := r.snapshot()
	if most != 1 || s.MostRenewing() != 1 || !slices.Equal(calls, []accounts.Resource{accounts.ResourceGraph}) {
		t.Fatalf("most %d at once (%d begun), calls %v", most, s.MostRenewing(), calls)
	}
	for _, i := range []int{1, 3} {
		if !slices.Equal(got[i], []string{"graph.granted-1"}) {
			t.Errorf("granted %q", got[i])
		}
	}
	if again, err := reader.GrantedScopes(ctx, id, accounts.ResourceGraph); err != nil || !slices.Equal(again, []string{"graph.granted-1"}) {
		t.Errorf("held: %q %v", again, err)
	}
	if _, calls := r.snapshot(); len(calls) != 1 {
		t.Errorf("renewed again for the scopes: %v", calls)
	}
	// A refused refresh token is a sign-in again here too.
	r.set(func(r *resourceRefresher) { r.refuse = true })
	if _, err := reader.GrantedScopes(ctx, id, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Errorf("refused: %v", err)
	}
}

// Graph names its scopes with or without its resource's address.
func TestHasScopeTakesBothForms(t *testing.T) {
	long := []string{"openid", "https://graph.microsoft.com/Mail.ReadWrite"}
	short := []string{"Mail.ReadWrite", "User.Read"}
	for _, c := range []struct {
		granted []string
		scope   string
		want    bool
	}{
		{long, "Mail.ReadWrite", true},
		{long, "https://graph.microsoft.com/Mail.ReadWrite", true},
		{short, "https://graph.microsoft.com/Mail.ReadWrite", true},
		{short, "Mail.ReadWrite", true},
		{short, "Mail.Read", false},
		{long, "Mail.Send", false},
		{nil, "Mail.ReadWrite", false},
		{[]string{"https://outlook.office.com/Mail.ReadWrite"}, "Mail.ReadWrite", false},
	} {
		if got := accounts.HasScope(c.granted, c.scope); got != c.want {
			t.Errorf("HasScope(%q, %q) = %v", c.granted, c.scope, got)
		}
	}
}

// An account signed in before a scope was asked for keeps getting Graph tokens for its calendars
// and contacts: a refresh asks for the resource's scopes only, never for one the sign-in asks for
// alone, and what was granted says the newer consent is missing.
func TestAnOldAccountsRefreshKeepsCalendarsAndContacts(t *testing.T) {
	const consentOnly = "https://graph.example.org/Mail.ReadWrite"
	server := oauthserver.Start(t, oauthserver.Config{})
	client := oauth.Client{Authorize: server.Authorize, Token: server.Token, ClientID: server.ClientID(),
		Redirect: "http://127.0.0.1:4711/", Scopes: append(slices.Clone(testMailScopes), consentOnly)}
	old := signedIn(t, server, client)
	secrets := &fake.Secrets{}
	id := loopbackAccount()
	if err := accounts.KeepSignIn(secrets, id, old); err != nil {
		t.Fatal(err)
	}
	tokens := &accounts.Tokens{Secrets: secrets, Refresher: accounts.OAuthRefresher{Client: client, Scopes: testScopes}}
	ctx := context.Background()
	if _, err := tokens.AccessToken(ctx, id, accounts.ResourceGraph); err != nil {
		t.Fatalf("graph token: %v", err)
	}
	granted, err := tokens.GrantedScopes(ctx, id, accounts.ResourceGraph)
	if err != nil || accounts.HasScope(granted, consentOnly) {
		t.Errorf("granted %q, %v", granted, err)
	}
	for _, asked := range server.Scopes()[1:] {
		if slices.Contains(strings.Fields(asked), consentOnly) {
			t.Errorf("a refresh asked for %q", asked)
		}
	}
}

// An account that never consented to SMTP submission is refused a submission token, and that
// refusal is the submission's alone: its mail, calendars and contacts keep their tokens and
// renew as before.
func TestARefusedSubmissionTokenLeavesTheAccountSignedIn(t *testing.T) {
	r := &resourceRefresher{refuseOnly: accounts.ResourceSubmission}
	s, id := resourceTokens(t, r)
	held := token(t, s, id, accounts.ResourceGraph)
	for range 2 {
		if _, err := s.AccessToken(context.Background(), id, accounts.ResourceSubmission); !errors.Is(err, accounts.ErrSubmissionNotGranted) {
			t.Fatalf("submission: %v", err)
		}
	}
	if token(t, s, id, accounts.ResourceGraph).Reveal() != held.Reveal() {
		t.Error("the Graph token held was dropped")
	}
	token(t, s, id, accounts.ResourceMail)
	if _, calls := r.snapshot(); !slices.Equal(calls, []accounts.Resource{accounts.ResourceGraph,
		accounts.ResourceSubmission, accounts.ResourceSubmission, accounts.ResourceMail}) {
		t.Errorf("renewals %v", calls)
	}
}

func TestARenewalWithAnIdentityKeepsTheTenant(t *testing.T) {
	r := &resourceRefresher{identity: &oauth.Identity{Address: "a@example.org", Tenant: "t-1"}}
	s, id := resourceTokens(t, r)
	var mu sync.Mutex
	var kept []string
	s.KeepTenant = func(_ context.Context, got model.AccountID, tenant string) {
		mu.Lock()
		defer mu.Unlock()
		if got != id.ID {
			t.Errorf("account = %s", got)
		}
		kept = append(kept, tenant)
	}
	token(t, s, id, accounts.ResourceMail)
	token(t, s, id, accounts.ResourceGraph)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(kept, []string{"t-1"}) {
		t.Errorf("kept = %v", kept)
	}
}

func TestARenewalWithoutATenantKeepsNothing(t *testing.T) {
	r := &resourceRefresher{identity: &oauth.Identity{Address: "a@example.org"}}
	s, id := resourceTokens(t, r)
	s.KeepTenant = func(context.Context, model.AccountID, string) { t.Error("KeepTenant called") }
	token(t, s, id, accounts.ResourceMail)
	r.set(func(r *resourceRefresher) { r.identity = nil })
	token(t, s, id, accounts.ResourceGraph)
}

// An account removed while its token is renewed is not told a tenant: nothing writes it back.
func TestARenewalFinishingAfterRemoveKeepsNoTenant(t *testing.T) {
	m := newHarness(t)
	g := gatedRefresher{started: make(chan struct{}), release: make(chan struct{}),
		identity: &oauth.Identity{Tenant: "t-1"}}
	tokens := &accounts.Tokens{Secrets: m.service.Secrets, Refresher: g,
		KeepTenant: func(context.Context, model.AccountID, string) { t.Error("KeepTenant called for a removed account") }}
	m.service.Providers.Register(tokenProvider{tokens: tokens})
	a := m.account
	a.ID, a.Auth, a.Provider = model.NewAccountID(), model.AuthOAuth, testProvider
	if err := m.service.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := m.service.Secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("first-refresh")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := tokens.AccessToken(context.Background(), a, accounts.ResourceMail)
		done <- err
	}()
	<-g.started
	if err := m.service.Remove(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	close(g.release)
	<-done
}
