// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
)

const oauthProvider model.ProviderID = "example-oauth"

// oauthClock is the token cache's now: the real one moved by an offset.
type oauthClock struct{ offset atomic.Int64 }

func (c *oauthClock) now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

type tokenProvider struct{ tokens *accounts.Tokens }

func (p tokenProvider) ID() model.ProviderID { return oauthProvider }

func (p tokenProvider) Tokens() accounts.TokenSource { return p.tokens }

// oauthHarness is the mail harness's account signed in with tokens from a fake token endpoint.
type oauthHarness struct {
	*harness
	server *oauthserver.Server
	tokens *accounts.Tokens
	signIn oauth.Tokens
	clock  *oauthClock
}

// withOAuth makes the harness's account an OAuth one. seed: the sign-in's access token is held
// (as right after signing in) and both fakes take it.
func withOAuth(t *testing.T, h *harness, seed bool) *oauthHarness {
	t.Helper()
	s := oauthserver.Start(t, oauthserver.Config{})
	client := oauth.Client{Authorize: s.Authorize, Token: s.Token, ClientID: s.ClientID(), Redirect: "http://127.0.0.1:4711/",
		Scopes: []string{"offline_access", "https://mail.example.org/all"}}
	r := oauth.NewRequest()
	signIn, err := client.Exchange(ctx(), s.IssueCode(oauth.Challenge(r.Verifier), client.Redirect), r.Verifier, client.Scopes)
	must(t, err)
	must(t, h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	must(t, accounts.KeepSignIn(h.secrets, h.account, signIn))
	o := &oauthHarness{harness: h, server: s, signIn: signIn, clock: &oauthClock{}}
	o.tokens = &accounts.Tokens{Secrets: h.secrets, Now: o.clock.now,
		Refresher: accounts.OAuthRefresher{Client: client, Scopes: func(accounts.Resource) []string { return client.Scopes }}}
	h.accounts.Providers.Register(tokenProvider{tokens: o.tokens})
	h.account.Auth, h.account.Provider = model.AuthOAuth, oauthProvider
	must(t, h.store.SaveAccount(ctx(), h.account))
	if seed {
		o.tokens.Hold(h.account.ID, accounts.ResourceMail, signIn)
		h.imap.AcceptToken(signIn.Access.Reveal(), "")
		h.smtp.AcceptToken(signIn.Access.Reveal(), imapserver.User)
	}
	return o
}

func (o *oauthHarness) script(access ...string) {
	for _, a := range access {
		o.server.Script(oauthserver.Answer(a, "scripted-refresh", 3600))
	}
}

func acceptedOf(attempts []fakes.TokenAttempt) []bool {
	out := []bool{}
	for _, a := range attempts {
		out = append(out, a.Accepted)
	}
	return out
}

// standardTokens is the standard provider renewing the harness's tokens.
type standardTokens struct{ tokens *accounts.Tokens }

func (p standardTokens) ID() model.ProviderID { return model.Standard }

func (p standardTokens) Tokens() accounts.TokenSource { return p.tokens }

// refusedSignIn has the harness's account sign in with a password the server refuses.
func (h *harness) refusedSignIn() {
	h.t.Helper()
	must(h.t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
}

// noBackoff makes a watch that backs off a fault of the test: the wait is told on the returned
// channel and ends at once, so a watch trying again would show.
func noBackoff(c *Coordinator) <-chan time.Duration {
	asked := make(chan time.Duration, 64)
	c.backoff = func(d time.Duration) <-chan time.Time {
		select {
		case asked <- d:
		default:
		}
		done := make(chan time.Time, 1)
		done <- time.Time{}
		return done
	}
	return asked
}

func signInRefused(c *Coordinator, id model.AccountID) bool {
	err := c.LastError(id)
	return err != nil && asSync(err).Code() == "imap.authentication_failed"
}

// watchWaits is what the account's watch waits on, once it waits.
func watchWaits(t *testing.T, c *Coordinator, id model.AccountID) activity.Wait {
	t.Helper()
	var waits activity.Wait
	wait.Until(t, "the watch waiting", func() bool {
		for _, w := range c.Board().Work(id) {
			if w.Kind == activity.KindWatch && w.Waiting != "" {
				waits = w.Waiting
				return true
			}
		}
		return false
	})
	return waits
}
