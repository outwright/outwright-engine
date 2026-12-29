// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/adapters/sieve"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/sieveserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/services/syncerr"
)

// TestSignInAndOAuth is an account signed in with tokens: it reads and sends over XOAUTH2, a token
// the server refuses is renewed once, a sign-in revoked is the owner's to redo.
func TestSignInAndOAuth(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("from the tenant"), "INBOX")
	o := withOAuth(t, h, true)
	// later moves the token cache's clock past the minute a renewal is not asked again within.
	later := func() { o.clock.offset.Add(int64(2 * time.Minute)) }
	renewals := func(since int) int { return o.server.Requests() - since }

	// 1. Reads and sends with its token, never a password.
	s := h.synced()
	if rows := h.rows(model.FolderInbox); len(rows) != 1 || rows[0].Subject != "from the tenant" {
		t.Fatalf("inbox = %+v", rows)
	}
	h.enqueue(model.Send(h.draft(0)))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != 1 || len(h.pending()) != 0 {
		t.Fatalf("%d received, %d pending", len(h.smtp.Received()), len(h.pending()))
	}
	for name, got := range map[string][]bool{"imap": acceptedOf(h.imap.TokenAttempts()), "smtp": acceptedOf(h.smtp.TokenAttempts())} {
		if len(got) == 0 || slices.Contains(got, false) {
			t.Errorf("%s: token attempts %v", name, got)
		}
	}
	if h.imap.LoginAttempts() != 0 {
		t.Error("a password was tried")
	}

	// 2. A token the IMAP server now refuses is renewed once, and the sync goes on.
	later()
	h.imap.AcceptToken("fresh-access", "")
	o.script("fresh-access")
	before, tried := o.server.Requests(), len(h.imap.TokenAttempts())
	must(t, h.syncer().SyncFolders(ctx()))
	if got := acceptedOf(h.imap.TokenAttempts()[tried:]); !slices.Equal(got, []bool{false, true}) || renewals(before) != 1 {
		t.Errorf("attempts %v, %d renewals", got, renewals(before))
	}

	// 3. Refused again after the renewal: the server's refusal, no third try, and the sign-in
	// itself still holds. A server refusing every token is not asked again within a minute.
	later()
	h.imap.AcceptToken("a token never issued", "")
	o.script("second-access")
	before, tried = o.server.Requests(), len(h.imap.TokenAttempts())
	for range 3 {
		if err := h.syncer().SyncFolders(ctx()); !errors.Is(err, imap.ErrAuthenticationFailed) || errors.Is(err, ErrNeedsSignIn) {
			t.Fatalf("err = %v", err)
		}
	}
	if renewals(before) != 1 {
		t.Errorf("%d renewals within the minute", renewals(before))
	}
	if got := acceptedOf(h.imap.TokenAttempts()[tried:]); slices.Contains(got, true) || len(got) != 4 {
		t.Errorf("attempts %v", got)
	}
	later()
	o.script("third-access")
	if err := h.syncer().SyncFolders(ctx()); !errors.Is(err, imap.ErrAuthenticationFailed) {
		t.Fatalf("err = %v", err)
	}
	if renewals(before) != 2 {
		t.Errorf("%d renewals a minute later", renewals(before))
	}

	// 4. The SMTP server's refused token is renewed once and the send goes with the new one; refused
	// again, it is the server's refusal and the send stays queued.
	later()
	h.imap.AcceptToken("smtp-access", "")
	h.smtp.AcceptToken("smtp-access", imapserver.User)
	o.script("smtp-access")
	sent := len(h.smtp.Received())
	s = h.synced()
	h.enqueue(model.Send(h.draft(0)))
	must(t, s.RunActions(ctx()))
	if len(h.smtp.Received()) != sent+1 {
		t.Fatalf("%d received", len(h.smtp.Received()))
	}
	later()
	h.smtp.AcceptToken("a token never issued", imapserver.User)
	o.script("rejected-access")
	h.enqueue(model.Send(h.draft(0)))
	err := s.RunActions(ctx())
	if !smtpRefused(err) || errors.Is(err, ErrNeedsSignIn) || len(h.smtp.Received()) != sent+1 || len(h.pending()) != 1 {
		t.Fatalf("err = %v, %d received, %d pending", err, len(h.smtp.Received()), len(h.pending()))
	}

	// 5. Two syncers needing a token at once share one renewal.
	later()
	h.imap.AcceptToken("shared-access", "")
	o.script("shared-access")
	before = o.server.Requests()
	second := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Now: func() time.Time { return fixedNow }})
	t.Cleanup(second.Retire)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, sy := range []*Syncer{h.syncer(), second} {
		wg.Go(func() { errs[i] = sy.SyncFolders(context.Background()) })
	}
	wg.Wait()
	must(t, errs[0])
	must(t, errs[1])
	if renewals(before) != 1 {
		t.Errorf("%d renewals for two syncers", renewals(before))
	}

	// 6. A revoked sign-in stops the sync as needing a sign-in, asks the token endpoint no more, and
	// the mail server never sees a token.
	later()
	o.tokens.Forget(h.account.ID)
	h.imap.AcceptToken("whatever", "")
	o.server.Revoke(o.signIn.Refresh.Reveal())
	o.server.Revoke("scripted-refresh")
	tried = len(h.imap.TokenAttempts())
	rs := h.syncer()
	if err := rs.SyncFolders(ctx()); !errors.Is(err, ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	asked := o.server.Requests()
	if err := rs.SyncFolders(ctx()); !errors.Is(err, ErrNeedsSignIn) || o.server.Requests() != asked || len(h.imap.TokenAttempts()) != tried {
		t.Fatalf("again: %v, %d more requests, %d token attempts", err, o.server.Requests()-asked, len(h.imap.TokenAttempts())-tried)
	}
}

// TestOAuthServersAndProtocols: what an OAuth account does when its servers differ: a server that
// offers no XOAUTH2, an own server with OAUTHBEARER (IMAP, SMTP and ManageSieve), a password
// account that never sends a token, and JMAP's bearer token.
func TestOAuthServersAndProtocols(t *testing.T) {
	t.Parallel()

	// A server that offers no XOAUTH2 is said so, no renewal follows (the token was never
	// refused), and the sending is held for the owner's setup.
	h := newHarness(t)
	o := withOAuth(t, h, false)
	o.script("fresh-access")
	before := o.server.Requests()
	err := h.syncer().SyncFolders(ctx())
	if !errors.Is(err, imap.ErrExtensionMissing) || failure.Of(err).Retryable() {
		t.Fatalf("imap: %v", err)
	}
	asked := o.server.Requests()
	if asked != before+1 {
		t.Errorf("%d token requests", asked-before)
	}
	h.imap.AcceptToken("fresh-access", "")
	s := h.synced()
	h.enqueue(model.Send(h.draft(0)))
	must(t, s.RunActions(ctx()))
	if codes, classes := h.journal.sends(), h.journal.sendClasses(); len(codes) == 0 ||
		codes[len(codes)-1] != "smtp.xoauth2_not_offered" || classes[len(classes)-1] != model.FailureOwner || len(h.pending()) != 1 {
		t.Fatalf("smtp: journal %v %v, %d queued", codes, classes, len(h.pending()))
	}
	if o.server.Requests() != asked || len(h.smtp.TokenAttempts()) != 0 {
		t.Errorf("%d more requests, %d attempts", o.server.Requests()-asked, len(h.smtp.TokenAttempts()))
	}

	// A password account signs in with its password, never a token.
	p := newHarness(t)
	p.imap.Deliver(mail("by password"), "INBOX")
	p.synced()
	if rows := p.rows(model.FolderInbox); len(rows) != 1 || len(p.imap.TokenAttempts()) != 0 {
		t.Errorf("%d rows, %d token attempts", len(rows), len(p.imap.TokenAttempts()))
	}

	// An own-server account signed in by OAuth reads, sends and blocks senders over OAUTHBEARER,
	// naming its servers, never XOAUTH2.
	own := newHarness(t)
	own.imap.Deliver(mail("from my server"), "INBOX")
	own.imap.AddFolder("Junk", `\Junk`)
	oo := withOAuth(t, own, true)
	own.accounts.Providers = accounts.NewRegistry(standardTokens{tokens: oo.tokens})
	own.account.Provider = model.Standard
	own.account.OAuth = &model.OAuthServer{Issuer: oo.server.Issuer(), ClientID: oo.server.ClientID()}
	must(t, own.store.SaveAccount(ctx(), own.account))
	own.imap.OfferOAuthBearer("")
	own.smtp.OfferOAuthBearer("")
	os := own.synced()
	if rows := own.rows(model.FolderInbox); len(rows) != 1 {
		t.Fatalf("inbox = %+v", rows)
	}
	own.enqueue(model.Send(own.draft(0)))
	must(t, os.RunActions(ctx()))
	if len(own.smtp.Received()) != 1 {
		t.Fatalf("%d received", len(own.smtp.Received()))
	}
	for name, attempts := range map[string][]bool{"imap": acceptedOf(own.imap.TokenAttempts()), "smtp": acceptedOf(own.smtp.TokenAttempts())} {
		if len(attempts) == 0 || slices.Contains(attempts, false) {
			t.Errorf("%s: sign-ins %v", name, attempts)
		}
	}
	srv := sieveserver.Start(t, sieveserver.Options{Users: map[string]string{imapserver.User: oo.signIn.Access.Reveal()}})
	own.accounts.TLS.RootCAs = srv.RootCAs()
	c, _ := own.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return srv.Port() } })
	const spammer = "spam@example.org"
	must(t, own.store.BlockSender(ctx(), string(own.account.ID), spammer, fixedNow))
	must(t, c.Blocks().Flush(ctx(), own.account))
	content, _ := srv.Script(imapserver.User, srv.Active(imapserver.User))
	if got := sieve.Blocked(content); !slices.Equal(got, []string{spammer}) {
		t.Fatalf("blocked on the server %q", got)
	}
	port := strconv.Itoa(int(srv.Port()))
	attempts := srv.TokenAttempts()
	if len(attempts) == 0 {
		t.Fatal("no ManageSieve token sign-in")
	}
	for _, a := range attempts {
		if !a.Accepted || a.Host != own.account.IMAP.Host || a.Port != port {
			t.Errorf("sign-in %+v, want OAUTHBEARER to %s:%s", a, own.account.IMAP.Host, port)
		}
	}

	// JMAP: a token the server refuses (401) is renewed once through the provider and the call goes
	// on; the same when the session is opened; refused again after the renewal, the sign-in is
	// needed.
	jh := newHarness(t)
	jo := withOAuth(t, jh, true)
	j := jmapMailOn(t, jh)
	j.srv.AcceptToken(jo.signIn.Access.Reveal())
	js := j.own()
	must(t, js.SyncFolders(ctx()))
	jo.clock.offset.Add(int64(2 * time.Minute))
	j.srv.RefuseToken(jo.signIn.Access.Reveal())
	j.srv.AcceptToken("fresh-access")
	jo.script("fresh-access")
	before = jo.server.Requests()
	must(t, js.SyncFolders(ctx()))
	if n := jo.server.Requests() - before; n != 1 {
		t.Errorf("%d renewals", n)
	}
	jo.clock.offset.Add(int64(2 * time.Minute))
	j.accounts.ForgetJMAP(j.account.ID)
	j.srv.RefuseToken("fresh-access")
	j.srv.AcceptToken("session-access")
	jo.script("session-access")
	before = jo.server.Requests()
	must(t, js.SyncFolders(ctx()))
	if n := jo.server.Requests() - before; n != 1 {
		t.Errorf("%d renewals at the session's open", n)
	}
	jo.clock.offset.Add(int64(2 * time.Minute))
	j.srv.RefuseToken("session-access")
	jo.script("never-accepted")
	before = jo.server.Requests()
	if err := js.SyncFolders(ctx()); failure.Of(err) != model.FailureSignIn || jo.server.Requests()-before != 1 {
		t.Fatalf("err = %v (%s), %d renewals", err, failure.Of(err), jo.server.Requests()-before)
	}
}

// TestARefusedSignInHoldsTheAccount is an account whose password the server refuses: nothing asks
// the server again with it until the owner acts, and mail that is not the cause is left alone.
func TestARefusedSignInHoldsTheAccount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.refusedSignIn()
	c, _ := h.coordinator()
	id := h.account.ID
	must(t, c.AccountsChanged(ctx()))

	// 1. A refresh signs in once and notes the refusal.
	c.RefreshAll(ctx())
	if !signInRefused(c, id) {
		t.Fatalf("recorded %v", c.LastError(id))
	}
	refusals := len(h.imap.LoginRefusals())
	extra := func(what string) {
		t.Helper()
		if n := len(h.imap.LoginRefusals()); n != refusals {
			t.Fatalf("%s signed in %d more times with the refused password", what, n-refusals)
		}
	}

	// 2. The poll leaves the held account alone.
	c.refreshAll(ctx(), true)
	extra("the poll")

	// 3. A watch started anew for it (a network change or a wake restarts every watch) waits for
	// the owner and signs in no more than the poll does.
	s, ok := c.Syncer(id)
	if !ok {
		t.Fatal("no syncer")
	}
	run, stop := context.WithCancel(ctx())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watch(run, id, s)
	}()
	waits := watchWaits(t, c, id)
	stop()
	wait.Recv(t, "the watch to end", done)
	extra("the new watch")
	if waits != activity.WaitSignIn {
		t.Errorf("the new watch waits on %q", waits)
	}

	// 4. A background pass (a refresh with no owner) leaves it alone and says it failed.
	must(t, c.StartPaused(ctx()))
	r, err := c.RefreshOnce(ctx(), time.Now().Add(time.Minute))
	must(t, err)
	extra("a background pass")
	if got := r.Accounts[id]; !got.Failed || got.Code != "imap.authentication_failed" {
		t.Fatalf("refresh %+v", got)
	}

	// 5. A calendar or contacts server refusing its sign-in leaves the account's mail alone.
	other := newHarness(t)
	oc, _ := other.coordinator()
	must(t, oc.AccountsChanged(ctx()))
	oc.record(ctx(), other.account.ID, &SyncError{Kind: KindDAV, Area: AreaCalendar, Err: dav.ErrUnauthorized})
	logins := other.imap.LoginAttempts()
	oc.refreshAll(ctx(), true)
	if other.imap.LoginAttempts() == logins || oc.LastError(other.account.ID) != nil {
		t.Fatalf("the poll left the mail alone for the calendar server's refusal (%v)", oc.LastError(other.account.ID))
	}

	// 6. A server that cannot take the sign-in now (NO [UNAVAILABLE] past the client's tries,
	// NO [SERVERBUG]) did not refuse the password: nothing is held, the owner is not asked to sign
	// in, and the next poll tries again.
	for _, k := range []struct {
		code  string
		times int
	}{{"UNAVAILABLE", lastingNo}, {"SERVERBUG", 1}} {
		n := newHarness(t)
		nc, _ := n.coordinator()
		must(t, nc.AccountsChanged(ctx()))
		n.imap.AskToWait("LOGIN", k.code, k.times)
		nc.RefreshAll(ctx())
		if _, held := nc.heldFor(n.account.ID); held || n.imap.LoginAttempts() != 0 {
			t.Errorf("%s: held %v, %d sign-ins taken", k.code, held, n.imap.LoginAttempts())
		}
		if st, err := nc.SyncStanding(ctx(), n.account.ID); err != nil || st.State == StateSignInNeeded {
			t.Errorf("%s: the owner is asked to sign in again (%s, %v)", k.code, st.Code, err)
		}
		logins := n.imap.LoginAttempts()
		nc.refreshAll(ctx(), true)
		if n.imap.LoginAttempts() == logins || nc.LastError(n.account.ID) != nil {
			t.Errorf("%s: the poll after it: %d sign-ins, %v", k.code, n.imap.LoginAttempts()-logins, nc.LastError(n.account.ID))
		}
	}
}

// TestTheOwnerPutsASignInRightWhileTheAccountIsWatched is a started account whose password is
// refused: its watch waits for the owner instead of backing off, and the owner's password put
// right, or the owner's own sync of it, signs in once and has it watched again.
func TestTheOwnerPutsASignInRightWhileTheAccountIsWatched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.refusedSignIn()
	c, _ := h.coordinator()
	asked := noBackoff(c)
	id := h.account.ID
	h.start(c)

	// 1. Refused: the watch waits, never backs off to try the refused password again.
	wait.Until(t, "the sign-in refused", func() bool { return signInRefused(c, id) })
	if got := watchWaits(t, c, id); got != activity.WaitSignIn {
		t.Errorf("the watch waits on %q", got)
	}

	// 2. The owner puts the password right: signed in once, watched again.
	must(t, h.secrets.Set(accounts.PasswordKey(id), model.NewSecret(imapserver.Password)))
	must(t, c.AccountsChanged(ctx()))
	h.idling()
	wait.Until(t, "the account synced", func() bool { return c.LastError(id) == nil })

	// 3. The password stops working: the owner's own refresh of its Inbox signs in again, and once
	// it goes through the watch is back.
	if sy, ok := c.Syncer(id); ok {
		sy.Disconnect()
	}
	h.imap.AcceptPassword("changed")
	wait.Until(t, "the sign-in refused again", func() bool { return signInRefused(c, id) })
	// The drop itself was backed off; the refused sign-in after it is waited out for the owner. The
	// account may be refused by its other work first, so the watch's own wait is waited for.
	wait.Until(t, "the watch waiting for the owner", func() bool {
		return slices.ContainsFunc(c.Board().Work(id), func(w activity.Work) bool {
			return w.Kind == activity.KindWatch && w.Waiting == activity.WaitSignIn
		})
	})
	dropped := len(asked)
	h.imap.AcceptPassword(imapserver.Password)
	c.RefreshShown(ctx(), InFolder(h.folderOf(id, model.FolderInbox).ID))
	wait.Until(t, "the account synced again", func() bool { return c.LastError(id) == nil })
	h.idling()
	if n := len(asked) - dropped; n > 0 {
		t.Fatalf("the watch backed off %d times to sign in again with the refused password", n)
	}

	// 4. A sign-in begun before the owner acted and refused only after it (the attempt still
	// carried the old password) is forgotten: it holds nothing, says nothing, and the account stays
	// watched. One begun after the owner acted is held as ever.
	refused := &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed}}
	late := c.begin(ctx(), id)
	must(t, c.AccountsChanged(ctx()))
	// A turn begun after the owner acted, still open as the late refusal comes in, makes it no less
	// late.
	since := c.begin(ctx(), id)
	if held := c.end(ctx(), late, refused); held != nil {
		t.Error("a refusal begun before the owner acted holds the account")
	}
	if _, held := c.heldFor(id); held || c.LastError(id) != nil {
		t.Errorf("after the late refusal: held %v, last error %v", held, c.LastError(id))
	}
	c.end(ctx(), since, nil)
	wait.Until(t, "the account settled, not asked to sign in, after the late refusal", func() bool {
		st, err := c.SyncStanding(ctx(), id)
		return err == nil && st.State != StateSyncing && st.State != StateSignInNeeded
	})
	h.idling()
	if held := c.end(ctx(), c.begin(ctx(), id), refused); held == nil {
		t.Error("a refusal begun after the owner acted holds nothing")
	}
}

// TestSetupFaultsAreHeldForTheOwner: a fault only the owner can put right (a certificate that does
// not verify, a sign-in refused, mail a tenant blocks, a submission setup) holds just what it
// breaks, and a fault that is the network's is offline and tried again on its own.
func TestSetupFaultsAreHeldForTheOwner(t *testing.T) {
	t.Parallel()

	// 1. How each error reads: held for the owner or offline, and its code.
	renewal := func(err error) error { return fmt.Errorf("accounts: renewing the sign-in: %w", err) }
	for _, c := range []struct {
		name string
		err  error
		held bool
		code string
	}{
		{"jmap certificate", jmapErr(jmap.ErrCertificate), true, "jmap.certificate"},
		{"jmap unknown host", jmapErr(jmap.ErrUnknownHost), false, "jmap.unknown_host"},
		{"jmap network", jmapErr(jmap.ErrTransport), false, "jmap.net"},
		{"graph certificate", graphErr(graph.ErrCertificate), true, "graph.certificate"},
		{"graph unknown host", graphErr(graph.ErrUnknownHost), false, "graph.unknown_host"},
		{"graph network", graphErr(graph.ErrNet), false, "graph.net"},
		{"sign-in server's certificate", credentialErr(renewal(oauth.ErrCertificate)), true, "oauth.certificate"},
		{"sign-in server unknown", credentialErr(renewal(oauth.ErrUnknownHost)), false, "oauth.unknown_host"},
		{"imap unknown host", imapErr(&imap.Error{Kind: imap.KindUnknownHost}), false, "imap.unknown_host"},
		{"smtp unknown host", smtpErr(&smtp.Error{Kind: smtp.KindUnknownHost}), false, "smtp.unknown_host"},
		{"graph's token at a sign-in server not verified", graphErr(&graph.Error{Kind: graph.KindToken, Err: renewal(oauth.ErrCertificate)}),
			true, "oauth.certificate"},
		{"a BAD to LOGIN", imapErr(&imap.Error{Kind: imap.KindBad, Command: "LOGIN"}), true, "imap.bad"},
		{"a BAD to AUTHENTICATE", imapErr(&imap.Error{Kind: imap.KindBad, Command: "AUTHENTICATE"}), true, "imap.bad"},
		{"a BAD to another command", imapErr(&imap.Error{Kind: imap.KindBad, Command: "UID STORE"}), false, "imap.bad"},
	} {
		se := asSync(c.err)
		waits, held := holdOf(se)
		if held != c.held || held && waits != activity.WaitOwner {
			t.Errorf("%s: held %v (%q), want %v", c.name, held, waits, c.held)
		}
		if got := se.Code(); got != c.code {
			t.Errorf("%s: code %q, want %q", c.name, got, c.code)
		}
		if c.held {
			continue
		}
		if offline := !strings.HasSuffix(se.Code(), ".bad"); unreachable(se) != offline {
			t.Errorf("%s: offline %v, want %v", c.name, unreachable(se), offline)
		}
	}

	// 2. An IMAP server whose certificate does not verify is the account's error, never offline,
	// and the watch waits for the owner and sends the password nowhere.
	ca := fakes.NewCA(t)
	tls := newHarness(t, harnessOptions{imap: imapserver.Options{TLS: ca.ServerConfig(t)}})
	tls.account.IMAP.Security = string(lineconn.TLS)
	must(t, tls.store.SaveAccount(ctx(), tls.account))
	tc, _ := tls.coordinator()
	asked := noBackoff(tc)
	tls.start(tc)
	if got := watchWaits(t, tc, tls.account.ID); got != activity.WaitOwner {
		t.Fatalf("the watch waits on %q", got)
	}
	wait.Until(t, "the certificate's error on the account", func() bool {
		s, err := tc.SyncStanding(ctx(), tls.account.ID)
		return err == nil && s.State == StateError && s.Code == "imap.certificate"
	})
	if len(asked) > 0 || tls.imap.LoginAttempts() != 0 {
		t.Errorf("the watch backed off %d times, %d passwords went to a server not verified", len(asked), tls.imap.LoginAttempts())
	}

	// 3. A server name that does not exist is what a device with no network is told: offline with
	// the name's own code, never held, and the watch backs off to ask again on its own.
	nohost := newHarness(t)
	nohost.accounts.TLS.Dial = fakes.Dial
	nohost.account.IMAP.Host, nohost.account.IMAP.Security = fakes.UnknownHost, string(lineconn.TLS)
	must(t, nohost.store.SaveAccount(ctx(), nohost.account))
	nc, _ := nohost.coordinator()
	var backoffs atomic.Int32
	nc.backoff = func(time.Duration) <-chan time.Time {
		// The first is over at once and the watch tries again; the second holds it, so the standing
		// is read after two failures in a row (the first alone is passed over).
		if backoffs.Add(1) == 1 {
			done := make(chan time.Time, 1)
			done <- time.Time{}
			return done
		}
		return make(chan time.Time)
	}
	nohost.start(nc)
	wait.Until(t, "the watch backing off a second time", func() bool { return backoffs.Load() >= 2 })
	if got := watchWaits(t, nc, nohost.account.ID); got == activity.WaitOwner {
		t.Error("the watch waits for the owner")
	}
	wait.Until(t, "the account offline with the unknown host", func() bool {
		s, err := nc.SyncStanding(ctx(), nohost.account.ID)
		return err == nil && s.State == StateOffline && s.Code == "imap.unknown_host"
	})
	if _, held := nc.heldFor(nohost.account.ID); held {
		t.Error("the account is held for the owner")
	}

	// 4. A submission server's setup fault holds the sending alone: the send stays queued, the
	// server is not asked again until the owner acts, and receiving goes on.
	for name, setup := range map[string]func(*harness){
		"538": func(h *harness) {
			h.smtp.AnswerAuth("538 5.7.11 Encryption required for requested authentication mechanism")
		},
		"504": func(h *harness) { h.smtp.AnswerAuth("504 5.5.4 Mechanism not supported") },
		"no STARTTLS": func(h *harness) {
			h.account.SMTP.Security = string(lineconn.StartTLS)
			must(t, h.store.SaveAccount(ctx(), h.account))
		},
	} {
		h := newHarness(t, harnessOptions{smtp: smtpserver.Options{}})
		setup(h)
		c, _ := h.coordinator()
		must(t, c.AccountsChanged(ctx()))
		c.RefreshAll(ctx())
		id := h.draft(0)
		h.enqueue(model.Send(id))
		_ = c.Queue().Run(ctx(), h.account.ID)
		_ = c.Queue().Run(ctx(), h.account.ID)
		if n := h.smtp.Sessions(); n != 1 {
			t.Errorf("%s: the submission server was asked %d times before the owner acted", name, n)
		}
		if draft, _ := h.message(id); draft.NotSent != "" || len(h.pending()) != 1 {
			t.Fatalf("%s: draft %+v, %d queued", name, draft, len(h.pending()))
		}
		if _, held := c.heldFor(h.account.ID); held {
			t.Errorf("%s: the account's mail is held", name)
		}
		c.refreshAll(ctx(), true)
		if err := c.LastError(h.account.ID); err != nil {
			t.Errorf("%s: receiving failed: %v", name, err)
		}
		must(t, c.AccountsChanged(ctx()))
		_ = c.Queue().Run(ctx(), h.account.ID)
		if n := h.smtp.Sessions(); n != 2 {
			t.Errorf("%s: the submission server was asked %d times in all, once more after the owner acted", name, n)
		}
	}

	// 5. Graph mail its organization blocks (a lasting 403) is held for the owner: the watch never
	// backs off, the poll asks nothing, the owner is not asked to sign in, and the owner acting has
	// it synced again. A 401 asks to sign in again; a 403 without the mail consent too.
	g := newGraphMail(t)
	g.graph.RefuseMail(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	gasked := noBackoff(g.c)
	g.start(g.c)
	if got := watchWaits(t, g.c, g.account.ID); got != activity.WaitOwner {
		t.Fatalf("the watch waits on %q", got)
	}
	wait.Until(t, "the account's mail blocked", func() bool {
		s, err := g.c.SyncStanding(ctx(), g.account.ID)
		return err == nil && s.State != StateSignInNeeded && s.Code == "graph.mail_blocked"
	})
	requests := g.graph.MailRequests()
	g.c.refreshAll(ctx(), true)
	if n := g.graph.MailRequests() - requests; n != 0 {
		t.Errorf("the poll asked for blocked mail %d times", n)
	}
	g.graph.ServeMail()
	must(t, g.c.AccountsChanged(ctx()))
	wait.Until(t, "the account synced", func() bool { return g.c.LastError(g.account.ID) == nil })
	if len(gasked) > 0 {
		t.Errorf("the watch backed off %d times to ask for blocked mail again", len(gasked))
	}
	hc := newHarness(t)
	hc.account.MailVia = model.MailViaGraph
	must(t, hc.store.SaveAccount(ctx(), hc.account))
	gc, hr := hc.coordinator()
	must(t, gc.AccountsChanged(ctx()))
	for _, step := range []struct {
		err  error
		want string
	}{
		{graphErr(graph.ErrUnauthorized), "sign_in_needed"},
		{graphErr(ErrMailBlocked), "error"},
		// The first unreachable in a row is passed over, the second is offline.
		{graphErr(graph.ErrNet), "error"},
		{graphErr(graph.ErrNet), "offline"},
	} {
		gc.begin(ctx(), hc.account.ID)
		gc.record(ctx(), hc.account.ID, step.err)
		got := hr.stateList()
		if last := got[len(got)-1]; last != step.want+":0" {
			t.Errorf("%v: told %s, want %s", step.err, last, step.want)
		}
	}
	for _, c := range []struct {
		err   error
		code  string
		class model.FailureClass
	}{
		{&graph.Error{Kind: graph.KindToken, Err: errors.New("renewal failed")}, "graph.net", model.FailurePassing},
		{graph.ErrThrottled, "graph.throttled", model.FailurePassing},
		{&graph.Error{Kind: graph.KindStatus, Status: 503}, "graph.status.503", model.FailurePassing},
		{graph.ErrUnauthorized, "graph.unauthorized", model.FailureSignIn},
		{graph.ErrForbidden, "graph.forbidden", model.FailureOwner},
		{graph.ErrNotFound, "graph.not_found", model.FailureRefused},
		{&graph.Error{Kind: graph.KindStatus, Status: 400, Code: "ErrorInvalidRequest"}, "graph.status.400", model.FailureRefused},
		{graph.ErrDeltaExpired, "graph.delta_expired", model.FailurePassing},
		{context.Canceled, "cancelled", model.FailurePassing},
		{accounts.ErrNeedsSignIn, "needs_sign_in", model.FailureSignIn},
	} {
		se := asSync(graphErr(c.err))
		if se.Code() != c.code || failure.Of(se) != c.class || strings.Contains(se.Error(), "ErrorInvalidRequest") {
			t.Errorf("%v: code %q class %q (%q)", c.err, se.Code(), failure.Of(se), se.Error())
		}
	}
	// A sign-in or password never had here keeps its own code, so a client can say what is needed.
	for _, c := range []struct {
		err  error
		code string
	}{
		{credentialErr(accounts.ErrNeverSignedIn), "never_signed_in"},
		{graphErr(accounts.ErrNeverSignedIn), "never_signed_in"},
		{credentialErr(accounts.ErrNoPasswordYet), "no_password_yet"},
		{credentialErr(accounts.ErrNeedsSignIn), "needs_sign_in"},
		{credentialErr(accounts.ErrNoPassword), "no_password"},
	} {
		se := asSync(c.err)
		if se.Code() != c.code || failure.Of(se) != model.FailureSignIn || stateOf(se) != StateSignInNeeded {
			t.Errorf("%v: code %q class %q", c.err, se.Code(), failure.Of(se))
		}
	}
	// A calendar's or the contacts' credential keeps the same codes.
	for want, err := range map[string]error{"never_signed_in": accounts.ErrNeverSignedIn, "no_password_yet": accounts.ErrNoPasswordYet} {
		if got := syncerr.CodeOf[testSync](syncerr.Credential[testSync](err)); got != want {
			t.Errorf("%v: code %q", err, got)
		}
	}
	// A Graph account gets a Graph syncer, an IMAP one its own.
	if s, ok := g.c.Syncer(g.account.ID); !ok || s.Account().MailVia != model.MailViaGraph {
		t.Errorf("a Graph account's syncer is %T", s)
	} else if _, isGraph := s.(*GraphSyncer); !isGraph {
		t.Errorf("a Graph account's syncer is %T", s)
	}
	if s, ok := tc.Syncer(tls.account.ID); !ok {
		t.Error("an IMAP account has no syncer")
	} else if _, isIMAP := s.(*Syncer); !isIMAP {
		t.Errorf("an IMAP account's syncer is %T", s)
	}

	// 6. A JMAP server refusing the password asks the owner to sign in again and is not asked more
	// until the owner acts; one out of reach is the account offline, not an error.
	j := newJMAPMail(t)
	j.srv.AcceptPassword(imapserver.User, "changed")
	jc, _ := j.coordinator()
	must(t, jc.AccountsChanged(ctx()))
	jc.RefreshAll(ctx())
	if s, err := jc.SyncStanding(ctx(), j.account.ID); err != nil || s.State != StateSignInNeeded {
		t.Fatalf("state %+v, %v, want sign-in needed", s, err)
	}
	j.srv.ForgetRequests()
	jc.refreshAll(ctx(), true)
	if got := j.srv.Requests(); len(got) != 0 {
		t.Fatalf("the poll asked the server %v with the refused password", got)
	}
	j.srv.AcceptPassword(imapserver.User, imapserver.Password)
	must(t, jc.AccountsChanged(ctx()))
	jc.refreshAll(ctx(), true)
	if err := jc.LastError(j.account.ID); err != nil {
		t.Fatalf("after the owner acted: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	dead := "http://" + l.Addr().String()
	must(t, l.Close())
	j.accounts.JMAPHost = func(model.Account) string { return dead }
	must(t, jc.AccountsChanged(ctx()))
	jc.RefreshAll(ctx())
	jc.RefreshAll(ctx())
	if s, err := jc.SyncStanding(ctx(), j.account.ID); err != nil || s.State != StateOffline {
		t.Fatalf("state %+v, %v, want offline", s, err)
	}
}

type testSync struct{}

func (testSync) SyncOf() string { return "test" }
