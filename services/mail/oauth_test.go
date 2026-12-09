// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The renewal of a refused access token (OAuthSyncTests' MicrosoftSyncTests).

const oauthProvider model.ProviderID = "example-oauth"

// oauthClock is the token cache's now: the real one moved by an offset.
type oauthClock struct{ offset atomic.Int64 }

func (c *oauthClock) now() time.Time { return time.Now().Add(time.Duration(c.offset.Load())) }

type tokenProvider struct{ tokens *accounts.Tokens }

func (p tokenProvider) ID() model.ProviderID         { return oauthProvider }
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

// An OAuth account syncs its Inbox and sends over XOAUTH2 with its token, never a password
// (microsoftAccountSyncsInbox, microsoftAccountSendsMail).
func TestAnOAuthAccountSyncsAndSendsWithItsToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("from the tenant"), "INBOX")
	withOAuth(t, h, true)
	s := h.synced()
	if rows := h.rows(model.FolderInbox); len(rows) != 1 || rows[0].Subject != "from the tenant" {
		t.Fatalf("inbox = %+v", rows)
	}
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || len(h.pending()) != 0 {
		t.Fatalf("%d received, %d pending", len(h.smtp.Received()), len(h.pending()))
	}
	for _, attempts := range [][]fakes.TokenAttempt{h.imap.TokenAttempts(), h.smtp.TokenAttempts()} {
		if len(attempts) == 0 || slices.Contains(acceptedOf(attempts), false) {
			t.Errorf("attempts %v", acceptedOf(attempts))
		}
	}
	if h.imap.LoginAttempts() != 0 {
		t.Error("a password was tried")
	}
}

// The held token looked valid but the server takes only a newer one: renewed once, and the sync
// goes on (rejectedTokenRefreshesOnce).
func TestARefusedIMAPTokenIsRenewedOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, true)
	h.imap.AcceptToken("fresh-access", "")
	o.script("fresh-access")
	before := o.server.Requests()
	must(t, h.syncer().SyncFolders(ctx()))
	if got := acceptedOf(h.imap.TokenAttempts()); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("attempts %v", got)
	}
	if o.server.Requests() != before+1 {
		t.Errorf("%d renewals", o.server.Requests()-before)
	}
}

// Refused again after the renewal: the server's refusal, without a third try; the sign-in
// itself still holds (aSecondRejectionFailsWithoutAThirdTry).
func TestASecondIMAPRefusalIsTheServersRefusal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, true)
	h.imap.AcceptToken("a token never issued", "")
	o.script("fresh-access")
	before := o.server.Requests()
	err := h.syncer().SyncFolders(ctx())
	if !errors.Is(err, imap.ErrAuthenticationFailed) || errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	if got := acceptedOf(h.imap.TokenAttempts()); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("attempts %v", got)
	}
	if o.server.Requests() != before+1 {
		t.Errorf("%d renewals", o.server.Requests()-before)
	}
}

// rejectedSendTokenRefreshesOnce
func TestARefusedSMTPTokenIsRenewedOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, true)
	s := h.synced()
	h.smtp.AcceptToken("fresh-access", imapserver.User)
	o.script("fresh-access")
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 {
		t.Fatalf("%d received", len(h.smtp.Received()))
	}
	if got := acceptedOf(h.smtp.TokenAttempts()); !slices.Equal(got, []bool{false, true}) {
		t.Errorf("attempts %v", got)
	}
}

// A send refused twice is the server's refusal, not a sign-in gone; the message stays queued.
func TestASecondSMTPRefusalIsTheServersRefusalAndKeepsTheSend(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, true)
	s := h.synced()
	h.smtp.AcceptToken("a token never issued", imapserver.User)
	o.script("fresh-access")
	id := h.draft(0)
	h.enqueue(model.Send(id))
	err := s.RunActions(ctx())
	if !smtpRefused(err) || errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	if got := acceptedOf(h.smtp.TokenAttempts()); !slices.Equal(got, []bool{false, false}) {
		t.Errorf("attempts %v", got)
	}
	if len(h.smtp.Received()) != 0 || len(h.pending()) != 1 {
		t.Errorf("%d received, %d pending", len(h.smtp.Received()), len(h.pending()))
	}
}

// A server refusing every token is not redeemed again within a minute of a renewal; a minute
// later a refusal renews again (aServerRejectingEveryTokenIsNotRedeemedAgainWithinAMinute).
func TestAServerRefusingEveryTokenIsNotRedeemedAgainWithinAMinute(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, true)
	h.imap.AcceptToken("a token never issued", "")
	o.script("fresh-access")
	before := o.server.Requests()
	for range 3 {
		if err := h.syncer().SyncFolders(ctx()); !imapRefused(err) || errors.Is(err, ErrNeedsSignIn) {
			t.Fatalf("err = %v", err)
		}
	}
	if o.server.Requests() > before+1 {
		t.Errorf("%d renewals within the minute", o.server.Requests()-before)
	}
	o.clock.offset.Store(int64(61 * time.Second))
	o.script("later-access")
	if err := h.syncer().SyncFolders(ctx()); !imapRefused(err) || errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	if o.server.Requests() != before+2 {
		t.Errorf("%d renewals", o.server.Requests()-before)
	}
}

// A revoked sign-in stops the sync as needing sign-in, asks the token endpoint no more, and the
// mail server never sees a token (revokedSignInStopsSyncAsNeedingSignIn).
func TestARevokedSignInStopsSyncAsNeedingSignIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, false)
	h.imap.AcceptToken("whatever", "")
	o.server.Revoke(o.signIn.Refresh.Reveal())
	s := h.syncer()
	if err := s.SyncFolders(ctx()); !errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	asked := o.server.Requests()
	if err := s.SyncFolders(ctx()); !errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("again: %v", err)
	}
	if o.server.Requests() != asked || len(h.imap.TokenAttempts()) != 0 {
		t.Errorf("%d more requests, %d token attempts", o.server.Requests()-asked, len(h.imap.TokenAttempts()))
	}
}

// A server that offers no XOAUTH2 is said as such, and no renewal follows: the token was never
// refused (serverWithoutXOAUTH2IsAClearError, smtpWithoutXOAUTH2NeedsNoTokenSignInAndNoRefresh).
func TestAServerWithoutXOAUTH2IsAClearErrorWithoutARenewal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, false)
	o.script("fresh-access")
	before := o.server.Requests()
	err := h.syncer().SyncFolders(ctx())
	if !errors.Is(err, imap.ErrExtensionMissing) || asSync(err).Retryable() {
		t.Fatalf("imap: %v", err)
	}
	asked := o.server.Requests()
	if asked != before+1 {
		t.Errorf("%d token requests", asked-before)
	}

	// The send: the IMAP side takes the token, SMTP offers no XOAUTH2.
	h.imap.AcceptToken("fresh-access", "")
	s := h.synced()
	h.enqueue(model.Send(h.draft(0)))
	err = s.RunActions(ctx())
	var se *smtp.Error
	if !errors.As(err, &se) || se.Kind != smtp.KindXOAuth2NotOffered {
		t.Fatalf("smtp: %v", err)
	}
	if o.server.Requests() != asked || len(h.smtp.TokenAttempts()) != 0 {
		t.Errorf("%d more requests, %d attempts", o.server.Requests()-asked, len(h.smtp.TokenAttempts()))
	}
}

// Two syncers of one account needing a token at once share one renewal
// (syncsOfOneAccountShareOneRefresh).
func TestSyncersOfOneAccountShareOneRenewal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	o := withOAuth(t, h, false)
	h.imap.AcceptToken("shared-access", "")
	o.script("shared-access")
	before := o.server.Requests()
	first, second := h.syncer(), NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts,
		Now: func() time.Time { return fixedNow }})
	t.Cleanup(second.Retire)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, s := range []*Syncer{first, second} {
		wg.Go(func() { errs[i] = s.SyncFolders(context.Background()) })
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
	if o.server.Requests() != before+1 {
		t.Errorf("%d renewals", o.server.Requests()-before)
	}
}

// A password account signs in with its password, never a token (passwordAccountsUnchanged).
func TestAPasswordAccountNeverSendsAToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("by password"), "INBOX")
	h.synced()
	if rows := h.rows(model.FolderInbox); len(rows) != 1 || len(h.imap.TokenAttempts()) != 0 {
		t.Errorf("%d rows, %d token attempts", len(rows), len(h.imap.TokenAttempts()))
	}
}
