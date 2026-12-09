// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
)

// jmapHarness is the harness's account kept with its password, its server's JMAP the fake.
func jmapHarness(t *testing.T) (harness, *jmapserver.Server) {
	t.Helper()
	h := newHarness(t)
	srv := jmapserver.New(t)
	srv.AcceptPassword(imapserver.User, imapserver.Password)
	h.service.JMAPHost = func(model.Account) string { return srv.URL() }
	if err := h.service.Store.SaveAccount(context.Background(), h.account); err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	return h, srv
}

func TestProbeJMAPOfferedOnlyOnceAnEmailGetIsAnswered(t *testing.T) {
	h, srv := jmapHarness(t)
	ctx := context.Background()
	offered, err := h.service.ProbeJMAP(ctx, h.account)
	if err != nil || !offered {
		t.Fatalf("ProbeJMAP = %v, %v; want offered", offered, err)
	}
	if asked := srv.Requests(); !slices.Contains(asked, "session") || !slices.Contains(asked, "Email/get") {
		t.Fatalf("asked %v, want a session and an Email/get", asked)
	}
	if kept, err := h.service.JMAPOffered(ctx, h.account.ID); err != nil || !kept {
		t.Fatalf("the offer is not kept (%v, %v)", kept, err)
	}
}

func TestProbeJMAPRefusedIsNotOffered(t *testing.T) {
	h, srv := jmapHarness(t)
	ctx := context.Background()
	if _, err := h.service.ProbeJMAP(ctx, h.account); err != nil {
		t.Fatal(err)
	}
	h.service.ForgetJMAP(h.account.ID)
	srv.Refuse(404)
	offered, err := h.service.ProbeJMAP(ctx, h.account)
	if err != nil || offered {
		t.Fatalf("ProbeJMAP of a server answering 404 = %v, %v; want not offered", offered, err)
	}
	if kept, err := h.service.JMAPOffered(ctx, h.account.ID); err != nil || kept {
		t.Fatalf("the refusal is not kept (%v, %v)", kept, err)
	}
}

func TestProbeJMAPUnreachableTellsNothing(t *testing.T) {
	h, _ := jmapHarness(t)
	ctx := context.Background()
	if _, err := h.service.ProbeJMAP(ctx, h.account); err != nil {
		t.Fatal(err)
	}
	h.service.ForgetJMAP(h.account.ID)
	h.service.JMAPHost = func(model.Account) string { return "127.0.0.1:1" }
	if _, err := h.service.ProbeJMAP(ctx, h.account); err == nil {
		t.Fatal("a server out of reach answered whether it offers JMAP")
	}
	if kept, err := h.service.JMAPOffered(ctx, h.account.ID); err != nil || !kept {
		t.Fatalf("a server out of reach changed what is known of its offer (%v, %v)", kept, err)
	}
}

func TestOnlyAProviderThatSaysSoMayTryJMAP(t *testing.T) {
	h := newHarness(t)
	h.service.Providers.Register(gmail.Provider{})
	// The fakes' servers are on loopback: a JMAP server named, so the provider alone decides.
	h.service.JMAPHost = func(model.Account) string { return "https://jmap.example.org" }
	own := h.account
	if !h.service.MayTryJMAP(own) {
		t.Fatal("the owner's own server may not try JMAP")
	}
	g := own
	g.Provider = gmail.ID
	if h.service.MayTryJMAP(g) {
		t.Fatal("a Gmail account may try JMAP")
	}
	unknown := own
	unknown.Provider = "not-in-this-build"
	if h.service.MayTryJMAP(unknown) {
		t.Fatal("an account of a provider not in the build may try JMAP")
	}
}

func TestUseJMAPIsOnUntilTurnedOff(t *testing.T) {
	h, _ := jmapHarness(t)
	ctx := context.Background()
	if on, err := h.service.UseJMAP(ctx, h.account.ID); err != nil || !on {
		t.Fatalf("Use JMAP is %v (%v) before it is set", on, err)
	}
	if err := h.service.SetUseJMAP(ctx, h.account.ID, false); err != nil {
		t.Fatal(err)
	}
	if on, err := h.service.UseJMAP(ctx, h.account.ID); err != nil || on {
		t.Fatalf("Use JMAP is %v (%v) once turned off", on, err)
	}
}

// An account whose IMAP server is on loopback has no JMAP server asked unless one was named: the
// probe would send its password to whatever answers there.
func TestALoopbackIMAPHostIsNeverProbedWithoutAJMAPHost(t *testing.T) {
	h := newHarness(t)
	var asked atomic.Int32
	at := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(at.Close)
	u, _ := url.Parse(at.URL)
	port, _ := strconv.ParseUint(u.Port(), 10, 16)
	h.account.IMAP.Host, h.account.IMAP.Port = u.Hostname(), uint16(port)
	if err := h.service.Store.SaveAccount(context.Background(), h.account); err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	if h.service.MayTryJMAP(h.account) {
		t.Error("a loopback IMAP host may try JMAP with no JMAP host named")
	}
	_, _ = h.service.ProbeJMAP(context.Background(), h.account)
	if n := asked.Load(); n != 0 {
		t.Fatalf("the loopback server was asked %d times", n)
	}
}

// A session whose state the server's answers say changed (RFC 8620 §3.4's sessionState) is read
// again by the next use, not kept until a sign-in is refused.
func TestASessionWhoseStateChangedIsReadAgain(t *testing.T) {
	h, srv := jmapHarness(t)
	ctx := context.Background()
	c, err := h.service.JMAP(ctx, h.account)
	if err != nil {
		t.Fatal(err)
	}
	was := c.Session().State
	srv.SetLimits(jmapserver.Limits{MaxObjectsInGet: 7})
	if _, err := c.EmailState(ctx); err != nil {
		t.Fatal(err)
	}
	again, err := h.service.JMAP(ctx, h.account)
	if err != nil {
		t.Fatal(err)
	}
	if again.Session().State == was || again.Session().Limits.MaxObjectsInGet != 7 {
		t.Fatalf("the session kept is still state %q with %+v", again.Session().State, again.Session().Limits)
	}
}

// A new password is what the next JMAP call signs in with: the session kept with the old one goes
// with the change, and a removed account's session goes with it.
func TestTheJMAPSessionFollowsThePasswordAndTheAccount(t *testing.T) {
	h, srv := jmapHarness(t)
	ctx := context.Background()
	if _, err := h.service.JMAP(ctx, h.account); err != nil {
		t.Fatal(err)
	}
	const changed = "changed"
	srv.AcceptPassword(imapserver.User, changed)
	h.imap.AcceptPassword(changed)
	h.smtp.AcceptPassword(changed)
	secret := model.NewSecret(changed)
	if _, err := h.service.Change(ctx, h.account.ID, accounts.Edit{Password: &secret}); err != nil {
		t.Fatal(err)
	}
	c, err := h.service.JMAP(ctx, h.account)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.EmailState(ctx); err != nil {
		t.Fatalf("the session after the new password: %v", err)
	}
	if err := h.service.Remove(ctx, h.account.ID); err != nil {
		t.Fatal(err)
	}
	if h.service.KeptSession(h.account.ID) {
		t.Fatal("a removed account's session is still kept")
	}
}
