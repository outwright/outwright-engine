// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

const jmapPassword = "synthetic"

// jmapMethodRig is a rig whose one method is JMAPMethod on a fake JMAP server, the account's
// password kept.
func jmapMethodRig(t *testing.T, timing ...Timing) (*rig, *jmapserver.Server, *JMAPMethod) {
	t.Helper()
	var server *jmapserver.Server
	method := &JMAPMethod{}
	g := newRig(t, func(*fakeRelay) []Method {
		server = jmapserver.New(t)
		server.AcceptPassword("anna@example.org", jmapPassword)
		method.Host = func(model.Account) string { return server.URL() }
		return []Method{method}
	}, timing...)
	method.Secrets = g.secrets
	g.must(g.secrets.Set(accounts.PasswordKey(g.account.ID), model.NewSecret(jmapPassword)))
	return g, server, method
}

func TestJMAPEnableVerifiesAndActivates(t *testing.T) {
	g, server, _ := jmapMethodRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	reg := g.registration(g.account.ID)
	if reg.Method != KindJMAP {
		t.Fatalf("method %q", reg.Method)
	}
	sub, ok := server.PushSubscriptions()[reg.Handle]
	if !ok || !sub.Verified || sub.URL != reg.PushURL {
		t.Fatalf("server subscription %+v of %+v", sub, reg)
	}
	if want := g.clock.Now().Add(Lifetime).UTC().Format(time.RFC3339); sub.Expires != want {
		t.Fatalf("expires %q, want %q", sub.Expires, want)
	}
	if raw, ok, err := g.service.Secret(ctx, reg.Subscription); err != nil || !ok || len(raw) != 48 {
		t.Fatalf("keys kept %d %v %v", len(raw), ok, err)
	}
	if !g.relay.subscriptions()[reg.Subscription] {
		t.Fatal("relay subscription not active")
	}
}

// A JMAP server whose verification never comes leaves no PushSubscription behind, nor anything
// at the relay.
func TestSubscribeUndoesOnTimeout(t *testing.T) {
	timing := fastTiming()
	timing.VerifyWithin = 200 * time.Millisecond
	g, server, _ := jmapMethodRig(t, timing)
	server.WithholdVerification(true)
	g.service.SetDeviceToken(ctx, token)
	err := g.service.Enable(ctx, g.account)
	if err == nil || IsRefusal(err) {
		t.Fatalf("enable: %v", err)
	}
	if subs := server.PushSubscriptions(); len(subs) != 0 {
		t.Fatalf("left on the mail server: %v", subs)
	}
	if subs := g.relay.subscriptions(); len(subs) != 0 {
		t.Fatalf("left at the relay: %v", subs)
	}
	if g.service.IsEnabled(ctx, g.account.ID) || len(g.secrets.Keys()) != 2 {
		t.Fatalf("push kept: %v", g.secrets.Keys())
	}
}

// An enable cancelled after the mail server made the subscription, but before its answer came,
// still removes it there.
func TestJMAPEnableCancelledBeforeTheMailServerAnswersLeavesNothingThere(t *testing.T) {
	timing := fastTiming()
	timing.VerifyWithin = 30 * time.Second
	g, server, method := jmapMethodRig(t, timing)
	server.WithholdVerification(true)
	// The mail server's answer to the subscription is held on its way back until the enable is
	// cancelled.
	answer := &heldCreate{next: http.DefaultTransport, held: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(sync.OnceFunc(func() { close(answer.release) }))
	method.HTTP = &http.Client{Transport: answer}
	g.service.SetDeviceToken(ctx, token)
	cancelled, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- g.service.Enable(cancelled, g.account) }()
	wait.Recv(t, "the mail server's answer to the subscription held", answer.held)
	if len(server.PushSubscriptions()) == 0 {
		t.Fatal("the mail server made no subscription")
	}
	cancel()
	answer.release <- struct{}{}
	if err := wait.Recv(t, "the cancelled enable's end", done); err == nil {
		t.Fatal("a cancelled enable succeeded")
	}
	wait.Until(t, "left on the mail server", func() bool { return len(server.PushSubscriptions()) == 0 })
	if subs := g.relay.subscriptions(); len(subs) != 0 {
		t.Fatalf("left at the relay: %v", subs)
	}
	if g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("push on")
	}
}

// heldCreate sends every request on, but holds the answer to the first PushSubscription/set that
// creates one until it is released: the server made it, its answer is on its way.
type heldCreate struct {
	next          http.RoundTripper
	held, release chan struct{}
	once          sync.Once
}

func (h *heldCreate) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		body = b
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	resp, err := h.next.RoundTrip(r)
	if err != nil || !bytes.Contains(body, []byte(`"PushSubscription/set"`)) || !bytes.Contains(body, []byte(`"create"`)) {
		return resp, err
	}
	first := false
	h.once.Do(func() { first = true })
	if !first {
		return resp, nil
	}
	close(h.held)
	select {
	case <-h.release:
		return resp, nil
	case <-r.Context().Done():
		_ = resp.Body.Close()
		return nil, r.Context().Err()
	}
}

// A busy or unreachable mail server is a passing failure, tried again; one that says no is a
// refusal.
func TestJMAPBusyServerIsNoRefusal(t *testing.T) {
	for _, c := range []struct {
		status  int
		refusal bool
	}{{503, false}, {500, false}, {429, false}, {408, false}, {400, true}, {404, true}, {401, true}} {
		t.Run(fmt.Sprint(c.status), func(t *testing.T) {
			g, server, method := jmapMethodRig(t)
			server.Refuse(c.status)
			_, err := method.Subscribe(ctx, Setup{Account: g.account, KeepSecret: func([]byte) error { return nil }})
			if err == nil || IsRefusal(err) != c.refusal {
				t.Fatalf("HTTP %d: %v (refusal %v)", c.status, err, IsRefusal(err))
			}
		})
	}
	g, _, method := jmapMethodRig(t)
	method.Host = func(model.Account) string { return "127.0.0.1:1" }
	if _, err := method.Subscribe(ctx, Setup{Account: g.account, KeepSecret: func([]byte) error { return nil }}); err == nil ||
		IsRefusal(err) || !errors.Is(err, ErrMailServer) {
		t.Fatalf("unreachable: %v", err)
	}
}

func TestJMAPRenewMovesTheExpiry(t *testing.T) {
	g, server, method := jmapMethodRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	reg := g.registration(g.account.ID)
	until := g.clock.Now().Add(3 * Lifetime)
	if got := method.Renew(ctx, reg.Handle, g.account, until, nil); got != Kept {
		t.Fatalf("renew %v", got)
	}
	if got := server.PushSubscriptions()[reg.Handle].Expires; got != until.UTC().Format(time.RFC3339) {
		t.Fatalf("expires %q", got)
	}
	server.Refuse(503)
	if got := method.Renew(ctx, reg.Handle, g.account, until, nil); got != Unknown {
		t.Fatalf("a busy server: %v", got)
	}
	server.Refuse(0)
	server.DropPushSubscription(reg.Handle)
	if got := method.Renew(ctx, reg.Handle, g.account, until, nil); got != Gone {
		t.Fatalf("a lost subscription: %v", got)
	}
}

func TestJMAPDisableDestroysTheSubscription(t *testing.T) {
	g, server, _ := jmapMethodRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	if subs := server.PushSubscriptions(); len(subs) != 0 {
		t.Fatalf("left on the mail server: %v", subs)
	}
}

// JMAP is offered where the account's JMAP host answers a session for its password.
func TestJMAPOffersOnlyWhereASessionAnswers(t *testing.T) {
	g, _, method := jmapMethodRig(t)
	if !method.Offers(ctx, g.account) {
		t.Fatal("not offered")
	}
	other := g.another()
	if method.Offers(ctx, other) {
		t.Fatal("offered without a password")
	}
	method.Host = func(model.Account) string { return "127.0.0.1:1" }
	if method.Offers(ctx, g.account) {
		t.Fatal("offered by an unreachable server")
	}
}

// The JMAP host is the account's IMAP host unless told otherwise.
func TestJMAPHostIsTheIMAPHost(t *testing.T) {
	m := &JMAPMethod{}
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	if got := m.host(model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)); got != "mail.example.org" {
		t.Fatalf("host %q", got)
	}
}
