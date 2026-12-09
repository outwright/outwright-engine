// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// submittingProvider is the tests' OAuth provider with SMTP submission beside its Graph mail, as
// Microsoft's is.
type submittingProvider struct{ tokenProvider }

func (submittingProvider) OAuth() oauth.Client       { return oauth.Client{} }
func (submittingProvider) Servers() accounts.Servers { return accounts.Servers{} }
func (submittingProvider) Scopes(r accounts.Resource) []string {
	if r == accounts.ResourceSubmission {
		return []string{"offline_access", "https://mail.example.org/smtp.send"}
	}
	return []string{"offline_access", "https://graph.example.org/all"}
}

// submissionToken is the account's submission access token the fake SMTP server takes.
const submissionToken = "submission-access"

// graphSubmitting is a Graph mail account whose provider has SMTP submission, its submission
// token held and taken by the harness's SMTP server (o its options).
func graphSubmitting(t *testing.T, o smtpserver.Options) *graphMail {
	t.Helper()
	g := graphOnWith(t, newHarness(t, harnessOptions{smtp: o}), mailConsent, func(tokens *accounts.Tokens) accounts.Provider {
		return submittingProvider{tokenProvider{tokens: tokens}}
	})
	g.tokens.Hold(g.account.ID, accounts.ResourceSubmission, oauth.Tokens{Access: model.NewSecret(submissionToken),
		Expires: time.Now().Add(time.Hour)})
	g.smtp.AcceptToken(submissionToken, g.account.User)
	return g
}

// largeProtected is a protection sealing one submission too large for Graph's one MIME request,
// with no inline form (as S/MIME), its body base64 lines.
func largeProtected() ([]byte, *Protections) {
	large := append(bytes.Clone(protectedWire), bytes.Repeat([]byte(strings.Repeat("A", 76)+"\r\n"), 46_000)...)
	return large, protections(sealed(Submission{Wire: large, Recipients: []string{"bo@example.org", "cy@example.org"}}))
}

// A protected message too large for Graph, with no inline form, goes over SMTP submission with the
// submission token, byte for byte as sealed, and is sent.
func TestALargeProtectedMessageGoesOverSMTPSubmission(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	large, ps := largeProtected()
	s := g.queueOn(ps)
	id := g.queued(encrypted)
	must(t, s.RunActions(ctx()))
	if n := len(g.graph.Sent()); n != 0 {
		t.Fatalf("sent over Graph %d", n)
	}
	got := g.smtp.Received()
	if len(got) != 1 || !bytes.Equal(got[0].Data, large) ||
		!slices.Equal(slices.Sorted(slices.Values(got[0].To)), []string{"bo@example.org", "cy@example.org"}) {
		t.Fatalf("submitted %d", len(got))
	}
	if a := g.smtp.TokenAttempts(); len(a) != 1 || !a[0].Accepted {
		t.Fatalf("sign-ins %+v", a)
	}
	if r, _ := g.harness.message(id); r.NotSent != "" || !g.inSent(id) {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}

// A mailbox with SMTP sign-in turned off refuses the message as such, kept in Drafts, and the
// account stays signed in.
func TestALargeProtectedMessageFromAMailboxWithSMTPOffStaysInDrafts(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{
		AuthRefusal: "535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox."})
	_, ps := largeProtected()
	s := g.queueOn(ps)
	id := g.queued(encrypted)
	_ = s.RunActions(ctx())
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.SubmissionOff || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	if n := g.smtp.AuthAttempts(); n != 1 {
		t.Errorf("signed in %d times: SMTP off is no token to renew", n)
	}
	g.noneQueued()
	if _, err := g.tokens.AccessToken(ctx(), g.account, accounts.ResourceGraph); err != nil {
		t.Fatalf("the account is signed out: %v", err)
	}
}

// refusesSubmission renews every resource but submission, which the sign-in never consented to.
type refusesSubmission struct{ renewsWith }

func (r refusesSubmission) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	if res == accounts.ResourceSubmission {
		return oauth.Tokens{}, oauth.ErrInvalidGrant
	}
	return r.renewsWith.Refresh(ctx, refresh, res)
}

// An account whose sign-in never consented to SMTP submission refuses the message as such, kept in
// Drafts, and stays signed in.
func TestALargeProtectedMessageWithoutSubmissionConsentStaysInDrafts(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	g.tokens.Invalidate(g.account.ID, accounts.ResourceSubmission, model.NewSecret(submissionToken))
	g.tokens.Refresher = refusesSubmission{renewsWith{scopes: mailConsent}}
	_, ps := largeProtected()
	s := g.queueOn(ps)
	id := g.queued(encrypted)
	_ = s.RunActions(ctx())
	r, ok := g.harness.message(id)
	if !ok || r.NotSent != model.SubmissionNotGranted || r.Folder != g.folder(model.FolderDrafts).ID {
		t.Fatalf("the draft is %+v", r)
	}
	if len(g.smtp.Received()) != 0 {
		t.Fatal("submitted")
	}
	g.noneQueued()
	if _, err := g.tokens.AccessToken(ctx(), g.account, accounts.ResourceGraph); err != nil {
		t.Fatalf("the account is signed out: %v", err)
	}
}

// A submission whose reply to the data was lost is never submitted again: it waits for Exchange's
// copy in Sent Items, and is done once it is there.
func TestALargeProtectedMessageWhoseReplyWasLostIsSubmittedOnce(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	g.smtp.DropAfterData()
	_, ps := largeProtected()
	now := fixedNow
	s := NewGraphSyncer(Config{Account: g.account, Store: g.store, Accounts: g.accounts, Lock: g.lock,
		Now: func() time.Time { return now }, Journal: g.journal, Protections: ps}, g.graph.URL)
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	id := g.queued(encrypted)
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the lost reply went unnoticed")
	}
	now = now.Add(answerLostWait)
	_ = s.RunActions(ctx())
	if n := len(g.smtp.TokenAttempts()); n != 1 {
		t.Fatalf("submitted %d times", n)
	}
	row, _ := g.harness.message(id)
	g.graph.PutMail(g.folders["sentitems"], graphserver.MailMessage{Subject: "...", To: []string{"bo@example.org"},
		InternetMessageID: "<" + row.MessageIDHeader + ">", Received: fixedNow})
	now = now.Add(answerLostWait)
	must(t, s.RunActions(ctx()))
	if n := len(g.smtp.TokenAttempts()); n != 1 {
		t.Fatalf("submitted %d times", n)
	}
	g.noneQueued()
}

// A submission token the server refuses is renewed once and the message goes with the new one.
func TestARefusedSubmissionTokenIsRenewedOnce(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	g.tokens.Invalidate(g.account.ID, accounts.ResourceSubmission, model.NewSecret(submissionToken))
	g.tokens.Hold(g.account.ID, accounts.ResourceSubmission, oauth.Tokens{Access: model.NewSecret("submission-stale"),
		Expires: time.Now().Add(time.Hour)})
	g.smtp.AcceptToken("graph-access-renewed", g.account.User)
	_, ps := largeProtected()
	s := g.queueOn(ps)
	id := g.queued(encrypted)
	must(t, s.RunActions(ctx()))
	if a := g.smtp.TokenAttempts(); len(a) != 2 || a[0].Accepted || !a[1].Accepted {
		t.Fatalf("sign-ins %+v", a)
	}
	if !g.inSent(id) {
		t.Fatal("not sent")
	}
}

// A send refused for good is the message's, not the account's: its server answered. So is a
// submission Graph cannot carry and SMTP could not take.
func TestARefusedGraphSendLeavesTheAccountSynced(t *testing.T) {
	t.Parallel()
	for _, e := range []*SyncError{errSubmissionOff, errSubmissionNotGranted, errProtectedTooLarge,
		errSeveralSubmissions, errProtectionKeyMissing, errMaybeSent} {
		if got := stateOf(e); got != StateSynced {
			t.Errorf("%s: %s", e.Code(), got)
		}
	}
}

// SMTP submission out of reach from an account whose mail is Graph's is no sign Graph is: the
// account is not offline for it.
func TestAnUnreachableSubmissionIsNoUnreachableAccount(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	g.smtp.DropAfterData()
	_, ps := largeProtected()
	s := g.queueOn(ps)
	g.queued(encrypted)
	err := s.RunActions(ctx())
	se := asSync(err)
	if err == nil || unreachable(se) || stateOf(se) == StateSignInNeeded {
		t.Fatalf("%v read as %s", err, stateOf(se))
	}
}

// A submission token refused again after its one renewal is not one the server takes: the message
// is refused for the owner to sign in again, after two sign-ins.
func TestASubmissionTokenRefusedAfterItsRenewalAsksToSignInAgain(t *testing.T) {
	t.Parallel()
	g := graphSubmitting(t, smtpserver.Options{})
	g.tokens.Invalidate(g.account.ID, accounts.ResourceSubmission, model.NewSecret(submissionToken))
	g.tokens.Hold(g.account.ID, accounts.ResourceSubmission, oauth.Tokens{Access: model.NewSecret("submission-stale"),
		Expires: time.Now().Add(time.Hour)})
	_, ps := largeProtected()
	s := g.queueOn(ps)
	id := g.queued(encrypted)
	_ = s.RunActions(ctx())
	if a := g.smtp.TokenAttempts(); len(a) != 2 || a[0].Accepted || a[1].Accepted {
		t.Fatalf("sign-ins %+v", a)
	}
	if r, _ := g.harness.message(id); r.NotSent != model.SubmissionNotGranted {
		t.Fatalf("the draft is %+v", r)
	}
	g.noneQueued()
}
