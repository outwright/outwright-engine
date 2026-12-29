// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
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
)

// Access tokens are renewed from the refresh token one account at a time and held until shortly
// before they expire; an own server's OAuth is found, signed in to, offered and switched to.
func TestTokensAndOAuth(t *testing.T) {
	ctx := context.Background()
	o := newOAuth(t)
	// each step signs in an account of its own on the one fake authorization server
	signedAccount := func(t *testing.T) oauthHarness {
		t.Helper()
		h := o
		h.account, h.clock, h.secrets = loopbackAccount(), &clock{}, &fake.Secrets{}
		h.signIn = signedIn(t, o.server, o.client)
		if err := accounts.KeepSignIn(h.secrets, h.account, h.signIn); err != nil {
			t.Fatal(err)
		}
		return h
	}

	if !t.Run("a renewal keeps the rotated refresh token first, and a failed write or odd answer keeps it held", func(t *testing.T) {
		h := signedAccount(t)
		token(t, h.source(), h.account, accounts.ResourceMail)
		if rotated, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(h.account.ID), h.account); rotated.Reveal() == h.signIn.Refresh.Reveal() {
			t.Fatal("the rotated refresh token was not kept")
		}
		h.server.Revoke(h.signIn.Refresh.Reveal())
		token(t, h.source(), h.account, accounts.ResourceMail) // the old token is not asked for again

		g := signedAccount(t)
		secrets := &failingWrites{Secrets: g.secrets}
		s := g.tokens(secrets)
		secrets.failNext.Store(true)
		if _, err := s.AccessToken(ctx, g.account, accounts.ResourceMail); !errors.Is(err, errLocked) {
			t.Fatalf("a failed write: %v", err)
		}
		asked := g.server.Requests()
		token(t, s, g.account, accounts.ResourceMail)
		if g.server.Requests() != asked+1 {
			t.Error("no second renewal after a failed write")
		}
		if kept, _, _ := accounts.ReadSecret(g.secrets, accounts.RefreshKey(g.account.ID), g.account); kept.Reveal() == g.signIn.Refresh.Reveal() {
			t.Error("the rotated refresh token was not kept after a retry")
		}

		id := loopbackAccount()
		plain := &fake.Secrets{}
		if err := accounts.KeepSecret(plain, accounts.RefreshKey(id.ID), id, model.NewSecret("refresh-0")); err != nil {
			t.Fatal(err)
		}
		r := &oddAnswerRefresher{}
		odd := &accounts.Tokens{Secrets: plain, Refresher: r}
		if _, err := odd.AccessToken(ctx, id, accounts.ResourceMail); err == nil {
			t.Fatal("an answer that would not do renewed the sign-in")
		}
		token(t, odd, id, accounts.ResourceMail)
		if len(r.given) != 2 || r.given[1] != "rotated-1" {
			t.Errorf("renewed with %v", r.given)
		}
		if err := accounts.KeepSignIn(&fake.Secrets{}, loopbackAccount(), oauth.Tokens{Access: model.NewSecret("a")}); !errors.Is(err, oauth.ErrMalformed) {
			t.Errorf("a sign-in without a refresh token: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a token is held until five minutes before it expires, a short one is held while it lasts", func(t *testing.T) {
		h := signedAccount(t)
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

		short := signedAccount(t)
		short.server.Script(oauthserver.Answer("short", "scripted-refresh", 120))
		ss := short.source()
		if token(t, ss, short.account, accounts.ResourceMail).Reveal() != "short" {
			t.Fatal("not the scripted token")
		}
		asked = short.server.Requests()
		short.clock.move(30 * time.Second)
		if token(t, ss, short.account, accounts.ResourceMail).Reveal() != "short" || short.server.Requests() != asked {
			t.Error("a short-lived token was renewed at once")
		}
	}) {
		return
	}

	if !t.Run("a refused refresh token needs a sign-in and is not sent again; an unreachable endpoint is tried again", func(t *testing.T) {
		h := signedAccount(t)
		h.server.Revoke(h.signIn.Refresh.Reveal())
		s := h.source()
		if _, err := s.AccessToken(ctx, h.account, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) || errors.Is(err, accounts.ErrNeverSignedIn) {
			t.Fatalf("err = %v", err)
		}
		asked := h.server.Requests()
		for _, r := range []accounts.Resource{accounts.ResourceMail, accounts.ResourceGraph} {
			if _, err := s.AccessToken(ctx, h.account, r); !errors.Is(err, accounts.ErrNeedsSignIn) {
				t.Fatalf("again: %v", err)
			}
		}
		if h.server.Requests() != asked {
			t.Error("the refused refresh token was sent again")
		}
		if err := accounts.KeepSignIn(h.secrets, h.account, signedIn(t, h.server, h.client)); err != nil {
			t.Fatal(err)
		}
		token(t, s, h.account, accounts.ResourceMail)

		for _, code := range []string{"interaction_required", "login_required"} {
			c := signedAccount(t)
			c.server.Script(httpserver.JSON(400, `{"error":"`+code+`"}`))
			if _, err := c.source().AccessToken(ctx, c.account, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
				t.Errorf("%s: %v", code, err)
			}
		}
		b := signedAccount(t)
		b.server.Script(httpserver.JSON(503, "busy"))
		bs := b.source()
		_, err := bs.AccessToken(ctx, b.account, accounts.ResourceMail)
		var e *oauth.Error
		if !errors.As(err, &e) || e.Kind != oauth.KindHTTP || e.Status != 503 || errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("an unreachable endpoint: %v", err)
		}
		token(t, bs, b.account, accounts.ResourceMail)
	}) {
		return
	}

	if !t.Run("a token refused a moment after a renewal is kept, one refused later is renewed", func(t *testing.T) {
		h := signedAccount(t)
		h.server.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600),
			oauthserver.Answer("graph-access", "scripted-refresh", 3600), oauthserver.Answer("later-access", "scripted-refresh", 3600))
		s := h.source()
		renewed := token(t, s, h.account, accounts.ResourceMail)
		if s.Invalidate(h.account.ID, accounts.ResourceMail, renewed) {
			t.Fatal("a token renewed a moment ago was dropped")
		}
		if token(t, s, h.account, accounts.ResourceMail).Reveal() != "fresh-access" {
			t.Fatal("renewed again within the minute")
		}
		graph := token(t, s, h.account, accounts.ResourceGraph)
		if !s.Invalidate(h.account.ID, accounts.ResourceGraph, graph) {
			t.Error("a refused graph token was kept")
		}
		h.clock.move(61 * time.Second)
		if !s.Invalidate(h.account.ID, accounts.ResourceMail, renewed) {
			t.Fatal("a minute later the refused token was kept")
		}
		if token(t, s, h.account, accounts.ResourceMail).Reveal() != "later-access" {
			t.Error("not renewed")
		}
		// the sign-in's own token is held: the first sync needs no renewal; refused, it is renewed
		g := signedAccount(t)
		gs := g.source()
		gs.Hold(g.account.ID, accounts.ResourceMail, g.signIn)
		if !gs.Invalidate(g.account.ID, accounts.ResourceMail, g.signIn.Access) {
			t.Error("the sign-in's token was kept after it was refused")
		}
	}) {
		return
	}

	if !t.Run("callers share one renewal, one at a time per account, and each resource holds its own token", func(t *testing.T) {
		h := signedAccount(t)
		s := h.source()
		before := h.server.Requests()
		got := make(chan string, 4)
		var wg sync.WaitGroup
		for range 4 {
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

		r := &resourceRefresher{}
		rs, id := resourceTokens(t, r)
		mail, graph := token(t, rs, id, accounts.ResourceMail), token(t, rs, id, accounts.ResourceGraph)
		if mail.Reveal() == graph.Reveal() || token(t, rs, id, accounts.ResourceGraph).Reveal() != graph.Reveal() {
			t.Error("each resource holds its own token")
		}
		rs.Hold(id.ID, accounts.ResourceGraph, oauth.Tokens{Access: graph, Expires: time.Now().Add(time.Hour)})
		if !rs.Invalidate(id.ID, accounts.ResourceGraph, graph) || token(t, rs, id, accounts.ResourceGraph).Reveal() == graph.Reveal() ||
			token(t, rs, id, accounts.ResourceMail).Reveal() != mail.Reveal() {
			t.Error("a refused graph token took the mail token along, or was handed out again")
		}

		slow := &resourceRefresher{}
		ss, sid := resourceTokens(t, slow)
		release := slow.holdRenewals(t)
		var group sync.WaitGroup
		for i := range 4 {
			group.Go(func() {
				if i%2 == 0 {
					token(t, ss, sid, accounts.ResourceMail)
				} else if scopes, err := ss.GrantedScopes(ctx, sid, accounts.ResourceGraph); err != nil || len(scopes) == 0 {
					t.Errorf("granted scopes: %v %v", scopes, err)
				}
			})
		}
		wait.Until(t, "every caller waiting on a renewal", func() bool { return ss.RenewalWaiters() == 4 })
		release()
		wait.Returns(t, "every caller answered", group.Wait)
		if most, _ := slow.snapshot(); most != 1 || ss.MostRenewing() != 1 {
			t.Errorf("%d renewals at once (%d begun)", most, ss.MostRenewing())
		}
	}) {
		return
	}

	if !t.Run("a refused refresh blocks both resources, a refused submission token leaves the account signed in, a tenant is kept", func(t *testing.T) {
		r := &resourceRefresher{refuse: true}
		s, id := resourceTokens(t, r)
		if _, err := s.AccessToken(ctx, id, accounts.ResourceGraph); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("graph: %v", err)
		}
		r.set(func(r *resourceRefresher) { r.refuse = false })
		if _, err := s.AccessToken(ctx, id, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("mail: %v", err)
		}
		if _, calls := r.snapshot(); len(calls) != 1 {
			t.Errorf("the refused refresh token was tried again: %v", calls)
		}

		sub := &resourceRefresher{refuseOnly: accounts.ResourceSubmission}
		ss, sid := resourceTokens(t, sub)
		held := token(t, ss, sid, accounts.ResourceGraph)
		for range 2 {
			if _, err := ss.AccessToken(ctx, sid, accounts.ResourceSubmission); !errors.Is(err, accounts.ErrSubmissionNotGranted) {
				t.Fatalf("submission: %v", err)
			}
		}
		if token(t, ss, sid, accounts.ResourceGraph).Reveal() != held.Reveal() {
			t.Error("the Graph token held was dropped")
		}
		token(t, ss, sid, accounts.ResourceMail)

		tenant := &resourceRefresher{identity: &oauth.Identity{Address: "a@example.org", Tenant: "t-1"}}
		ts, tid := resourceTokens(t, tenant)
		var kept []string
		ts.KeepTenant = func(_ context.Context, got model.AccountID, tenant string) {
			if got != tid.ID {
				t.Errorf("account = %s", got)
			}
			kept = append(kept, tenant)
		}
		token(t, ts, tid, accounts.ResourceMail)
		token(t, ts, tid, accounts.ResourceGraph)
		if !slices.Equal(kept, []string{"t-1"}) {
			t.Errorf("kept = %v", kept)
		}
		tenant.set(func(r *resourceRefresher) { r.identity = &oauth.Identity{Address: "a@example.org"} })
		ts.KeepTenant = func(context.Context, model.AccountID, string) { t.Error("KeepTenant called without a tenant") }
		ts.Forget(tid.ID)
		token(t, ts, tid, accounts.ResourceMail)
		for _, c := range []struct {
			granted []string
			scope   string
			want    bool
		}{
			{[]string{"openid", "https://graph.microsoft.com/Mail.ReadWrite"}, "Mail.ReadWrite", true},
			{[]string{"Mail.ReadWrite", "User.Read"}, "https://graph.microsoft.com/Mail.ReadWrite", true},
			{[]string{"Mail.ReadWrite"}, "Mail.Read", false},
			{[]string{"https://outlook.office.com/Mail.ReadWrite"}, "Mail.ReadWrite", false},
			{nil, "Mail.ReadWrite", false},
		} {
			if got := accounts.HasScope(c.granted, c.scope); got != c.want {
				t.Errorf("HasScope(%q, %q) = %v", c.granted, c.scope, got)
			}
		}
	}) {
		return
	}

	if !t.Run("a renewal finishing after the account is removed keeps nothing; a slow keychain does not block held tokens", func(t *testing.T) {
		m := newHarness(t)
		g := gatedRefresher{started: make(chan struct{}), release: make(chan struct{}), t: t, identity: &oauth.Identity{Tenant: "t-1"}}
		tokens := &accounts.Tokens{Secrets: m.service.Secrets, Refresher: g,
			KeepTenant: func(context.Context, model.AccountID, string) { t.Error("KeepTenant called for a removed account") }}
		m.service.Providers.Register(tokenProvider{tokens: tokens})
		a := m.account
		a.ID, a.Auth, a.Provider = model.NewAccountID(), model.AuthOAuth, testProvider
		if err := m.service.Store.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		if err := m.service.Secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("first-refresh")); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := tokens.AccessToken(ctx, a, accounts.ResourceMail); done <- err }()
		wait.Recv(t, "the renewal under way", g.started)
		if err := m.service.Remove(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		close(g.release)
		if err := wait.Recv(t, "the renewal's end", done); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("the renewal's caller got %v", err)
		}
		if _, ok, _ := m.service.Secrets.Get(accounts.RefreshKey(a.ID)); ok {
			t.Error("the removed account's refresh token came back")
		}
		if _, err := tokens.AccessToken(ctx, a, accounts.ResourceMail); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("a token is held for the removed account: %v", err)
		}

		slow := &slowWrites{Secrets: &fake.Secrets{}, entered: make(chan struct{}), release: make(chan struct{}), t: t}
		release := sync.OnceFunc(func() { close(slow.release) })
		t.Cleanup(release)
		renewing, held := loopbackAccount(), loopbackAccount()
		if err := accounts.KeepSecret(slow.Secrets, accounts.RefreshKey(renewing.ID), renewing, model.NewSecret("refresh-0")); err != nil {
			t.Fatal(err)
		}
		s := &accounts.Tokens{Secrets: slow, Refresher: &resourceRefresher{}}
		s.Hold(held.ID, accounts.ResourceMail, oauth.Tokens{Access: model.NewSecret("held"), Expires: time.Now().Add(time.Hour)})
		finished := make(chan struct{})
		go func() { defer close(finished); _, _ = s.AccessToken(ctx, renewing, accounts.ResourceMail) }()
		wait.Recv(t, "the rotated refresh token's write under way", slow.entered)
		var got model.Secret
		wait.Returns(t, "the held token answered while the keychain write is held", func() { got = token(t, s, held, accounts.ResourceMail) })
		if got.Reveal() != "held" {
			t.Errorf("token %q", got.Reveal())
		}
		release()
		wait.Recv(t, "the renewal's end", finished)
	}) {
		return
	}

	if !t.Run("an OAuth account signs in with its renewed token, and a removed account's tokens go", func(t *testing.T) {
		h := signedAccount(t)
		h.server.Script(oauthserver.Answer("fresh-access", "scripted-refresh", 3600))
		m := newHarness(t)
		m.service.Secrets = h.secrets
		m.service.Providers.Register(tokenProvider{tokens: h.source()})
		m.imap.AcceptToken("fresh-access", "")
		m.smtp.AcceptToken("fresh-access", imapserver.User)
		a := m.account
		a.ID, a.Auth, a.Provider = h.account.ID, model.AuthOAuth, testProvider
		c, err := m.service.Credentials(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		if err := accounts.Check(ctx, a, c, lineconn.Options{}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(accepted(m.imap.TokenAttempts()), []bool{true}) || !slices.Equal(accepted(m.smtp.TokenAttempts()), []bool{true}) || m.imap.LoginAttempts() != 0 {
			t.Error("the servers were not signed in to once each with the token")
		}
		if err := m.service.Store.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		p, _ := m.service.Providers.Provider(testProvider)
		p.Tokens().(*accounts.Tokens).Hold(a.ID, accounts.ResourceMail, h.signIn)
		if err := m.service.Remove(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := m.service.Credentials(ctx, a); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Errorf("a removed account's token: %v", err)
		}
	}) {
		return
	}

	if !t.Run("an own server's OAuth is found from JMAP, DAV or an IMAP probe, by registration before a client document", func(t *testing.T) {
		h := newOwn(t, oauthserver.Config{Issuer: true, Registration: true, ClientDocuments: true})
		jmap := resource(t, "/.well-known/jmap", h.auth.Issuer())
		offer := h.find(t, jmap, "")
		if offer.Server.Issuer != h.auth.Issuer() || offer.Server.Token != h.auth.Token || !slices.Contains(offer.Resources, jmap) ||
			!slices.Contains(offer.Resources, h.account.IMAP.Host) || !slices.Contains(offer.Scopes, mailScope) ||
			!slices.Contains(offer.Scopes, "offline_access") || slices.Contains(offer.Scopes, calendarsScope) {
			t.Errorf("from JMAP: %+v", offer)
		}
		dav := resource(t, "/dav/cal", h.auth.Issuer())
		if o := h.find(t, "", dav); o.Server.Issuer != h.auth.Issuer() || !slices.Contains(o.Resources, dav) || !slices.Contains(o.Scopes, calendarsScope) {
			t.Errorf("from DAV: %+v", o)
		}
		h.imap.OfferOAuthBearer(h.auth.Issuer() + "/.well-known/openid-configuration")
		if _, ok := h.service.FindOAuth(ctx, "me@example.org", h.discovery(), "", "", "", false); ok || h.imap.AuthenticateAttempts() != 0 {
			t.Error("IMAP was asked unasked")
		}
		if o, ok := h.service.FindOAuth(ctx, "me@example.org", h.discovery(), "", "", "", true); !ok || o.Server.Issuer != h.auth.Issuer() {
			t.Errorf("from the IMAP probe: %v %+v", ok, o)
		}
		h.service.ClientDocument = document(t)
		a := h.signInOwn(t, "me@example.org", offer, nil)
		if a.OAuth == nil || !a.OAuth.Registered || !slices.Contains(h.auth.Registered(), a.OAuth.ClientID) || len(h.auth.DocumentsFetched()) != 0 {
			t.Errorf("registration is not preferred: %+v", a.OAuth)
		}
		second := h.signInOwn(t, "b@example.org", offer, nil)
		if second.OAuth.ClientID == a.OAuth.ClientID || len(h.auth.Registered()) != 2 {
			t.Error("a registration per account was expected")
		}

		doc := newOwn(t, oauthserver.Config{Issuer: true, ClientDocuments: true})
		doc.service.ClientDocument = document(t)
		if b := doc.signInOwn(t, "me@example.org", doc.find(t, resource(t, "/.well-known/jmap", doc.auth.Issuer()), ""), nil); b.OAuth == nil || b.OAuth.Registered || b.OAuth.ClientID != doc.service.ClientDocument {
			t.Errorf("a client document: %+v", b.OAuth)
		}
		for name, c := range map[string]oauthserver.Config{"neither": {Issuer: true}, "documents, build has none": {Issuer: true, ClientDocuments: true}} {
			none := newOwn(t, c)
			if _, ok := none.service.FindOAuth(ctx, "me@example.org", none.discovery(), resource(t, "/.well-known/jmap", none.auth.Issuer()), "", "", true); ok {
				t.Errorf("%s: an offer", name)
			}
		}
	}) {
		return
	}

	if !t.Run("signing in to an own server keeps the account, the granted scopes and the token first, and refuses another user", func(t *testing.T) {
		h := newOwn(t, oauthserver.Config{Issuer: true, Registration: true, Username: "jo", Address: "someone@example.org", Rotate: true, Grant: withoutScope(calendarsScope)})
		jmap := resource(t, "/.well-known/jmap", h.auth.Issuer())
		offer := h.find(t, jmap, resource(t, "/dav/cal", h.auth.Issuer()))
		a := h.signInOwn(t, "me@example.org", offer, nil)
		if a.Email != "me@example.org" || a.User != "jo" || a.Auth != model.AuthOAuth || a.Provider != model.Standard || a.IMAP != h.account.IMAP ||
			a.OAuth == nil || a.OAuth.Issuer != h.auth.Issuer() || slices.Contains(a.OAuth.Scopes, calendarsScope) || !slices.Contains(a.OAuth.Scopes, mailScope) || a.CalDAV != "" {
			t.Fatalf("account = %+v", a)
		}
		if _, ok, _ := h.secrets.Get(accounts.PasswordKey(a.ID)); ok {
			t.Error("a password kept")
		}
		first, ok, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(a.ID), a)
		if !ok || first.IsZero() {
			t.Fatal("no refresh token kept")
		}
		opened, _ := url.Parse(h.browser.Opened()[0])
		if q := opened.Query(); q.Get("prompt") != "consent" || q.Get("login_hint") != "me@example.org" || !slices.Contains(q["resource"], jmap) {
			t.Errorf("authorize query = %v", q)
		}
		c, err := h.renewed(t, a)
		if err != nil || c.AccessToken.IsZero() {
			t.Fatalf("renewal: %v", err)
		}
		if asked := h.auth.Scopes(); strings.Contains(asked[len(asked)-1], calendarsScope) {
			t.Errorf("the renewal asked for what was not granted: %q", asked[len(asked)-1])
		}
		if kept, _, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(a.ID), a); kept.IsZero() || kept.Reveal() == first.Reveal() {
			t.Error("the rotated refresh token was not kept")
		}
		h.imap.OfferOAuthBearer("")
		h.imap.AcceptToken(c.AccessToken.Reveal(), "jo")
		h.smtp.OfferOAuthBearer("")
		h.smtp.AcceptToken(c.AccessToken.Reveal(), "jo")
		if err := accounts.Check(ctx, a, c, lineconn.Options{}); err != nil || slices.Contains(hosts(h.imap.TokenAttempts()), "") {
			t.Errorf("the OAUTHBEARER sign-in: %v", err)
		}

		other := oauthserver.Start(t, oauthserver.Config{Issuer: true, Registration: true, Username: "bo", Grant: func(asked string) string { return asked }})
		before, _, _ := h.secrets.Get(accounts.RefreshKey(a.ID))
		if _, err := h.service.SignInOwn(ctx, "me@example.org", h.find(t, resource(t, "/.well-known/jmap", other.Issuer()), ""), &a); !errors.Is(err, accounts.ErrOtherAccount) {
			t.Errorf("another user: %v", err)
		}
		if after, _, _ := h.secrets.Get(accounts.RefreshKey(a.ID)); after.Reveal() != before.Reveal() || h.list(t)[0].User != "jo" {
			t.Error("a refused sign-in changed the account")
		}

		noMail := newOwn(t, oauthserver.Config{Issuer: true, Registration: true, Username: "jo", Grant: withoutScope(mailScope)})
		_, err = noMail.service.SignInOwn(ctx, "me@example.org", noMail.find(t, resource(t, "/.well-known/jmap", noMail.auth.Issuer()), ""), nil)
		var ng *accounts.NotGrantedError
		if !errors.As(err, &ng) || !slices.Contains(ng.Sides, accounts.SideMail) || len(noMail.list(t)) != 0 {
			t.Errorf("no mail scope: %v", err)
		}
	}) {
		return
	}

	if !t.Run("an account brought here without its sign-in signs in by the device grant, approved elsewhere; a refusal, an expiry or no grant says so", func(t *testing.T) {
		h := newOwn(t, oauthserver.Config{Issuer: true, Registration: true, DeviceGrant: true, Username: "jo"})
		brought := model.NewAccount(model.NewAccountID(), "me@example.org", h.account.IMAP, h.account.SMTP)
		brought.User, brought.Auth, brought.Provider = "jo", model.AuthOAuth, model.Standard
		brought.OAuth = &model.OAuthServer{Issuer: h.auth.Issuer(), ClientID: "the-other-devices-client", Registered: true,
			Scopes: []string{mailScope}}
		if err := h.service.Store.SaveAccount(ctx, brought); err != nil {
			t.Fatal(err)
		}
		var waits []time.Duration
		var approvals []oauth.DeviceCode
		after := func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			switch len(waits) {
			case 1:
				h.auth.SlowDown()
			case 2:
				// A poll the server answers with a passing failure is polled again.
				h.auth.Script(httpserver.Response{Status: 503})
			case 4:
				h.auth.ApproveDevice()
			}
			fired := make(chan time.Time, 1)
			fired <- time.Time{}
			return fired
		}
		a, err := h.service.SignInOwnByDevice(ctx, brought, func(dc oauth.DeviceCode) error {
			approvals = append(approvals, dc)
			return nil
		}, after)
		if err != nil || len(approvals) != 1 || approvals[0].VerificationURIComplete != h.auth.DeviceVerification()+"?user_code="+oauthserver.DeviceUserCode ||
			approvals[0].UserCode != oauthserver.DeviceUserCode {
			t.Fatalf("signed in %+v, %v, approvals %+v", a, err, approvals)
		}
		if a.OAuth == nil || a.OAuth.ClientID == "the-other-devices-client" || !a.OAuth.Registered || !slices.Contains(a.OAuth.Scopes, mailScope) {
			t.Errorf("the account's client: %+v", a.OAuth)
		}
		if kept, ok, _ := accounts.ReadSecret(h.secrets, accounts.RefreshKey(a.ID), a); !ok || kept.IsZero() {
			t.Error("no refresh token kept")
		}
		// The interval, then five seconds more after slow_down.
		if len(waits) != 4 || waits[0] != 5*time.Second || waits[1] != 10*time.Second || waits[3] != 10*time.Second {
			t.Errorf("waits %v", waits)
		}

		for name, c := range map[string]struct {
			settle func()
			want   error
		}{
			"declined": {h.auth.DenyDevice, oauth.ErrDeviceDeclined},
			"expired":  {h.auth.ExpireDevice, oauth.ErrDeviceExpired},
		} {
			_, err := h.service.SignInOwnByDevice(ctx, brought, func(oauth.DeviceCode) error { return nil },
				func(time.Duration) <-chan time.Time {
					c.settle()
					fired := make(chan time.Time, 1)
					fired <- time.Time{}
					return fired
				})
			if !errors.Is(err, c.want) {
				t.Errorf("%s: %v", name, err)
			}
		}

		none := newOwn(t, oauthserver.Config{Issuer: true, Registration: true})
		brought.OAuth.Issuer = none.auth.Issuer()
		if _, err := none.service.SignInOwnByDevice(ctx, brought, func(oauth.DeviceCode) error {
			t.Error("approve asked of a server without the grant")
			return nil
		}, nil); !errors.Is(err, accounts.ErrNoDeviceGrant) {
			t.Errorf("no device grant: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a refused client or scope needs a sign-in, which keeps the token first; a moved token endpoint is followed", func(t *testing.T) {
		h := newOwn(t, oauthserver.Config{Issuer: true, Registration: true, Username: "jo"})
		offer := h.find(t, resource(t, "/.well-known/jmap", h.auth.Issuer()), "")
		a := h.signInOwn(t, "me@example.org", offer, nil)
		h.auth.Script(httpserver.JSON(400, `{"error":"invalid_scope"}`))
		if _, err := h.renewed(t, a); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("invalid scope: %v", err)
		}
		h.auth.Script(httpserver.JSON(401, `{"error":"invalid_client"}`))
		if _, err := h.renewed(t, a); !errors.Is(err, accounts.ErrNeedsSignIn) {
			t.Fatalf("invalid client: %v", err)
		}
		stored := h.list(t)[0]
		if stored.OAuth == nil || stored.OAuth.ClientID != "" {
			t.Fatalf("the refused client was kept: %+v", stored.OAuth)
		}
		h.secrets.Err = errors.New("the keychain is locked")
		if _, err := h.service.SignInOwn(ctx, "me@example.org", offer, &stored); err == nil {
			t.Fatal("signed in with no refresh token kept")
		}
		h.secrets.Err = nil
		if after := h.list(t)[0]; after.OAuth == nil || after.OAuth.ClientID != stored.OAuth.ClientID {
			t.Errorf("the client changed before the token was kept: %+v", after.OAuth)
		}
		again := h.signInOwn(t, "me@example.org", offer, &stored)
		if again.OAuth.ClientID == "" || again.OAuth.ClientID == a.OAuth.ClientID {
			t.Errorf("signed in again as %+v", again.OAuth)
		}
		if c, err := h.renewed(t, a); err != nil || c.AccessToken.IsZero() {
			t.Errorf("renewal from the old copy of the account: %v", err)
		}

		d := newOwn(t, oauthserver.Config{Issuer: true, ClientDocuments: true, Username: "jo"})
		d.service.ClientDocument = document(t)
		da := d.signInOwn(t, "me@example.org", d.find(t, resource(t, "/.well-known/jmap", d.auth.Issuer()), ""), nil)
		d.auth.Script(httpserver.JSON(401, `{"error":"invalid_client"}`))
		if _, err := d.renewed(t, da); !errors.Is(err, accounts.ErrNeedsSignIn) || d.list(t)[0].OAuth.ClientID != d.service.ClientDocument {
			t.Errorf("an invalid client document: %v", err)
		}

		m := newOwn(t, oauthserver.Config{Issuer: true, Registration: true, Username: "jo"})
		m.auth.SetExpiresIn(0)
		ma := m.signInOwn(t, "me@example.org", m.find(t, resource(t, "/.well-known/jmap", m.auth.Issuer()), ""), nil)
		if _, err := m.renewed(t, ma); err != nil {
			t.Fatalf("first renewal: %v", err)
		}
		m.auth.MoveToken()
		if c, err := m.service.Credentials(ctx, ma); err != nil || c.AccessToken.IsZero() {
			t.Errorf("renewal after the move: %v", err)
		}
	}) {
		return
	}

	if !t.Run("DAV hosts get an own OAuth token only for named resources, never mail hosts; a held offer lasts ten minutes; lookups ask at once and have a deadline", func(t *testing.T) {
		a := model.NewAccount("id", "me@example.org", model.Endpoint{Host: "mail.example.org", Port: 993}, model.Endpoint{Host: "smtp.example.org", Port: 465})
		a.Auth, a.User = model.AuthOAuth, "jo"
		a.OAuth = &model.OAuthServer{Issuer: "https://auth.example.org", ClientID: "c", Resources: []string{"https://dav.example.org/dav/", "https://dav.example.net/cal/", "mail.example.org", "smtp.example.org"}}
		parse := func(s string) *url.URL { u, _ := url.Parse(s); return u }
		if slices.Contains(accounts.DAVHosts(parse("https://other.example.org/dav/"), a), "other.example.org") ||
			!slices.Contains(accounts.DAVHosts(parse("https://dav.example.org/dav/"), a), "dav.example.org") {
			t.Error("the token goes to a host not named, or not to one named")
		}
		outside := parse("https://dav.example.net/cal/")
		a.CalDAVUnconfirmed = outside.String()
		unconfirmed := slices.Contains(accounts.DAVHosts(outside, a), "dav.example.net")
		a.CalDAV, a.CalDAVUnconfirmed = outside.String(), ""
		if unconfirmed || !slices.Contains(accounts.DAVHosts(outside, a), "dav.example.net") {
			t.Error("an unconfirmed outside host is given the token, or a confirmed one is not")
		}
		for _, at := range []string{"https://mail.example.org/dav/", "https://smtp.example.org/dav/"} {
			a.CalDAV = at
			if slices.Contains(accounts.DAVHosts(parse(at), a), parse(at).Hostname()) {
				t.Errorf("a mail host given the DAV token: %s", at)
			}
		}

		h := newOwn(t, oauthserver.Config{Issuer: true, Registration: true})
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		h.service.Now = func() time.Time { return now }
		if _, ok := h.service.OwnOAuth(ctx, "Me@example.org", h.discovery(), resource(t, "/dav/cal", h.auth.Issuer()), ""); !ok {
			t.Fatal("no offer found")
		}
		if offer, ok := h.service.HeldOAuth("me@example.org"); !ok || offer.Server.Issuer != h.auth.Issuer() {
			t.Fatalf("held %v", ok)
		}
		if _, ok := h.service.HeldOAuth("other@example.org"); ok {
			t.Error("an offer held for another address")
		}
		now = now.Add(10 * time.Minute)
		if _, ok := h.service.HeldOAuth("me@example.org"); ok {
			t.Error("an offer held past ten minutes")
		}

		var mu sync.Mutex
		asked := 0
		all, stop := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() { close(stop) })
		gate := func() {
			mu.Lock()
			if asked++; asked == 3 {
				close(all)
			}
			mu.Unlock()
			select {
			case <-all:
			case <-stop:
			}
		}
		g := newOwn(t, oauthserver.Config{Issuer: true, Registration: true})
		jmap := gatedResource(t, "/.well-known/jmap", g.auth.Issuer(), gate)
		cal, card := gatedResource(t, "/dav/cal", g.auth.Issuer(), gate), gatedResource(t, "/dav/card", g.auth.Issuer(), gate)
		g.service.JMAPHost = func(model.Account) string { return strings.TrimSuffix(jmap, "/.well-known/jmap") }
		g.service.SetOAuthAfter(func(time.Duration) <-chan time.Time { return nil })
		type found struct {
			offer accounts.OAuthOffer
			ok    bool
		}
		done := make(chan found, 1)
		go func() {
			offer, ok := g.service.OwnOAuth(ctx, "me@example.org", g.discovery(), cal, card)
			done <- found{offer, ok}
		}()
		if got := wait.Recv(t, "the endpoints asked at once", done); !got.ok || !slices.Contains(got.offer.Resources, jmap) || !slices.Contains(got.offer.Resources, cal) || !slices.Contains(got.offer.Resources, card) {
			t.Errorf("offer %v: %+v", got.ok, got.offer)
		}

		d := newOwn(t, oauthserver.Config{Issuer: true, Registration: true})
		hang, reached := make(chan struct{}), make(chan struct{}, 1)
		slowJMAP := gatedResource(t, "/.well-known/jmap", d.auth.Issuer(), func() {
			select {
			case reached <- struct{}{}:
			default:
			}
			wait.Recv(t, "the hung server released", hang)
		})
		t.Cleanup(func() { close(hang) }) // after the server's own, so it runs first
		d.service.JMAPHost = func(model.Account) string { return strings.TrimSuffix(slowJMAP, "/.well-known/jmap") }
		deadlines := make(chan chan time.Time, 1)
		d.service.SetOAuthAfter(func(time.Duration) <-chan time.Time {
			passed := make(chan time.Time, 1)
			deadlines <- passed
			return passed
		})
		gaveUp := make(chan bool, 1)
		go func() { _, ok := d.service.OwnOAuth(ctx, "me@example.org", d.discovery(), "", ""); gaveUp <- ok }()
		passed := wait.Recv(t, "the lookup started", deadlines)
		wait.Recv(t, "the JMAP server asked", reached)
		passed <- time.Time{}
		if ok := wait.Recv(t, "the lookup to give up", gaveUp); ok {
			t.Error("an offer from a server that never answered")
		}
	}) {
		return
	}

	if !t.Run("a daily check finds the server's page once a day, never probes IMAP, and offers no switch", func(t *testing.T) {
		h := newOfferHarness(t, nil)
		h.look.answer(mailScope, "offline_access")
		h.check(t)
		if !h.serverSignIn(t) || len(h.told) != 1 || h.told[0] != h.account.ID {
			t.Fatalf("page found %v, told %v", h.serverSignIn(t), h.told)
		}
		if asked := h.look.asked(); len(asked) != 1 || asked[0] {
			t.Errorf("the check asked %v (IMAP probe)", asked)
		}
		h.now = h.now.Add(23 * time.Hour)
		h.check(t)
		if len(h.look.asked()) != 1 {
			t.Error("looked again within a day")
		}
		h.now = h.now.Add(2 * time.Hour)
		h.look.answer()
		h.check(t)
		if len(h.look.asked()) != 2 || h.serverSignIn(t) || len(h.told) != 2 {
			t.Errorf("a page the servers no longer offer is still known, or not told: %v", h.told)
		}
		h.look.answer(mailScope)
		h.now = h.now.Add(25 * time.Hour)
		h.check(t)
		if !h.serverSignIn(t) || len(h.told) != 3 {
			t.Errorf("found again: told %v", h.told)
		}

		g := newOfferHarness(t, nil)
		g.service.JMAPHost = func(model.Account) string { return "https://jmap.example.org:8443" }
		g.look.answer(mailScope)
		g.check(t)
		g.service.OwnOAuth(ctx, g.account.Email, accounts.Discovery{IMAP: g.account.IMAP, SMTP: g.account.SMTP}, "", "")
		want := "https://jmap.example.org:8443/.well-known/jmap"
		if got := g.look.jmapAsked(); len(got) != 2 || got[0] != want || got[1] != want {
			t.Errorf("the JMAP host asked as %q", got)
		}
		c := newOfferHarness(t, func(r *accounts.AddRequest) { r.CalDAV = "https://dav.example.org/cal/" })
		c.look.answer(mailScope, "offline_access")
		c.check(t)
		if c.serverSignIn(t) {
			t.Error("the page is a choice without calendars covered")
		}
		c.now = c.now.Add(25 * time.Hour)
		c.look.answer(mailScope, calendarsScope, "offline_access")
		c.check(t)
		if !c.serverSignIn(t) {
			t.Error("the page is not a choice with every side covered")
		}
		left := newOfferHarness(t, nil)
		if err := left.secrets.Set(accounts.RefreshKey(left.account.ID), model.NewSecret("left-over")); err != nil {
			t.Fatal(err)
		}
		left.check(t)
		if _, ok, _ := left.secrets.Get(accounts.RefreshKey(left.account.ID)); ok || left.password(t, left.account.ID) != imapserver.Password {
			t.Error("a left-over refresh token was kept, or the password lost")
		}
	}) {
		return
	}

	if !t.Run("a switch removes the password only when everything is granted, and the account goes back to a password", func(t *testing.T) {
		h := newSwitch(t, asked, false, true)
		sw := h.switched(t)
		if len(h.list(t)) != 1 || sw.ID != h.account.ID || sw.Auth != model.AuthOAuth || sw.Provider != model.Standard || sw.OAuth == nil ||
			sw.User != h.account.User || sw.CalDAV != h.account.CalDAV {
			t.Fatalf("switched: %+v", sw)
		}
		if _, ok, _ := h.secrets.Get(accounts.PasswordKey(h.account.ID)); ok {
			t.Error("the password is still kept")
		}
		if refresh, ok, _ := h.secrets.Get(accounts.RefreshKey(h.account.ID)); !ok || refresh.IsZero() {
			t.Error("no refresh token kept")
		}
		var bearer bool
		for _, r := range h.cal.Requests() {
			bearer = bearer || strings.HasPrefix(r.Authorization, "Bearer ")
		}
		if !bearer {
			t.Error("the calendars' server was not asked with the token")
		}
		if on, err := h.service.ServerSignIn(ctx, sw); err != nil || !on {
			t.Errorf("the server's page is not a choice for a switched account: %v %v", on, err)
		}
		srv := h.overJMAP(t, imapserver.Password)
		kept, err := h.service.Change(ctx, h.account.ID, withPassword(imapserver.Password))
		if err != nil {
			t.Fatal(err)
		}
		if a := h.list(t)[0]; a.Auth != model.AuthPassword || a.OAuth != nil || kept.Was.Auth != model.AuthOAuth || h.password(t, h.account.ID) != imapserver.Password {
			t.Errorf("gone back: %+v", a)
		}
		if _, ok, _ := h.secrets.Get(accounts.RefreshKey(h.account.ID)); ok || !slices.Contains(srv.Requests(), "session") {
			t.Error("the refresh token is kept, or JMAP was not asked with the password")
		}
		if _, err := h.service.SignInOwn(ctx, h.account.Email, h.offer(t), &sw); !errors.Is(err, accounts.ErrChangedMeanwhile) {
			t.Errorf("signing in again on an account gone back to a password: %v", err)
		}
		h.unchanged(t)

		less := newSwitch(t, withoutScope(calendarsScope), false, true)
		var ng *accounts.NotGrantedError
		if _, err := less.service.SignInOwn(ctx, less.account.Email, less.offer(t), &less.account); !errors.As(err, &ng) || !slices.Equal(ng.Sides, []string{"calendars"}) {
			t.Errorf("granting less: %v", err)
		}
		less.unchanged(t)
		refused := newSwitch(t, asked, true, false)
		if _, err := refused.service.SignInOwn(ctx, refused.account.Email, refused.offer(t), &refused.account); !errors.As(err, &ng) || !slices.Equal(ng.Sides, []string{"mail"}) {
			t.Errorf("a server refusing the token: %v", err)
		}
		refused.unchanged(t)
		// The sheet closed once the server's page has sent its answer (the page says the sign-in is
		// done, and the owner may close it): the switch still goes through, all or nothing as ever.
		closed := newSwitch(t, asked, false, true)
		cut, cancel := context.WithCancel(ctx)
		closed.cal.BeforeNext(cancel)
		if a, err := closed.service.SignInOwn(cut, closed.account.Email, closed.offer(t), &closed.account); err != nil || !accounts.UsesOAuthBearer(a) {
			t.Errorf("a switch whose sheet closed after the answer: %+v, %v", a, err)
		}
		again := newSwitch(t, asked, false, false)
		first := again.switched(t)
		if a, err := again.service.SignInOwn(ctx, again.account.Email, again.offer(t), &first); err != nil || a.User != again.account.User {
			t.Errorf("a switched account signing in again: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a password a server refuses keeps the server sign-in, and only an own-server account takes one", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			refuse func(*switchHarness)
			server string
		}{
			{"imap", func(h *switchHarness) { h.imap.AcceptPassword("another") }, "imap"},
			{"smtp", func(h *switchHarness) { h.smtp.AcceptPassword("another") }, "smtp"},
			{"jmap", func(h *switchHarness) { h.overJMAP(t, "another") }, accounts.ServerJMAP},
			{"calendars", func(h *switchHarness) { h.cal.AcceptPassword("another") }, accounts.SideCalendars},
		} {
			h := newSwitch(t, asked, false, true)
			h.switched(t)
			c.refuse(h)
			_, err := h.service.Change(ctx, h.account.ID, withPassword(imapserver.Password))
			var ce *accounts.CheckError
			var pe *accounts.PasswordRefusedError
			switch {
			case errors.As(err, &ce):
				if ce.Server != c.server {
					t.Errorf("%s: refused by %q", c.name, ce.Server)
				}
			case errors.As(err, &pe):
				if pe.Server != c.server {
					t.Errorf("%s: refused by %q", c.name, pe.Server)
				}
			default:
				t.Errorf("%s: err = %v", c.name, err)
			}
			h.stillOAuth(t)
		}
		secret := model.NewSecret("x")
		at := model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}
		for _, provider := range []model.ProviderID{"microsoft", "gmail"} {
			a := model.Account{Provider: provider, Auth: model.AuthOAuth, OAuth: &model.OAuthServer{Issuer: "https://login.example.org"}}
			if err := accounts.CheckEdit(a, accounts.Edit{Password: &secret}); !errors.Is(err, accounts.ErrSignsInInBrowser) {
				t.Errorf("%s: %v", provider, err)
			}
			if on, err := (&accounts.Service{}).ServerSignIn(ctx, a); err != nil || on {
				t.Errorf("%s has the server's page as a choice: %v %v", provider, on, err)
			}
		}
		own := model.Account{Provider: model.Standard, Auth: model.AuthOAuth, OAuth: &model.OAuthServer{Issuer: "https://auth.example.org"}}
		if err := accounts.CheckEdit(own, accounts.Edit{Password: &secret}); err != nil {
			t.Errorf("own server: %v", err)
		}
		if err := accounts.CheckEdit(own, accounts.Edit{Password: &secret, IMAP: &at}); !errors.Is(err, accounts.ErrProviderOwns) {
			t.Errorf("own server with a server: %v", err)
		}
	}) {
		return
	}
}
