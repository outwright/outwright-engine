// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Push is switched on for an account (registered with the relay, subscribed at the mail server,
// verified) and off again, with the methods that can carry it and the addresses some of them use.
func TestPushEnableAndDisable(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.service.cfg.Behind.Wait()

	if !t.Run("enable verifies and activates, sets the push mark, and disable destroys both subscriptions and forgets it", func(t *testing.T) {
		g.clean(t)
		g.must(g.service.Enable(ctx, g.account))
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("not enabled")
		}
		r := g.registration(g.account.ID)
		if got, ok, _ := g.service.Registration(ctx, r.Subscription); !ok || got.Account.ID != g.account.ID {
			t.Fatalf("by subscription: %+v %v", got, ok)
		}
		if _, ok, err := g.service.Secret(ctx, r.Subscription); !ok || err != nil {
			t.Fatalf("no secret kept: %v", err)
		}
		if sub, ok := server.subscriptions()[r.Handle]; !ok || !sub.verified || sub.url != r.PushURL {
			t.Fatalf("server subscription %+v", sub)
		}
		if subs := g.relay.subscriptions(); len(subs) != 1 || !subs[r.Subscription] {
			t.Fatalf("relay %v", subs)
		}
		g.must(g.relay.post(r.PushURL, []byte("mail")))
		if g.relay.heldFor(r.Subscription) || g.relay.delivered(r.Subscription) != 1 {
			t.Fatal("a body was held after activation")
		}
		if on, err := g.store.HasMark(ctx, g.account.ID, store.MarkPushes); !on || err != nil {
			t.Fatalf("no push mark: %v", err)
		}
		g.must(g.service.Disable(ctx, g.account.ID))
		if len(g.relay.subscriptions()) != 0 || len(server.subscriptions()) != 0 || g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("left behind")
		}
		if _, ok, _ := g.service.Secret(ctx, r.Subscription); ok {
			t.Fatal("the secret outlived the registration")
		}
		if on, _ := g.store.HasMark(ctx, g.account.ID, store.MarkPushes); on {
			t.Fatal("the push mark outlived push")
		}
	}) {
		return
	}

	if !t.Run("enable needs this launch's token; a rate limit backs off and retries; no verification or a cancel cleans up", func(t *testing.T) {
		g.clean(t)
		if err := g.relaunched().Enable(ctx, g.account); !errors.Is(err, ErrNoDeviceToken) || len(g.relay.subscriptions()) != 0 {
			t.Fatalf("without a token: %v", err)
		}
		g.relay.refuseNext(2, 429, `{"error":"rate_limited"}`)
		g.must(g.service.Enable(ctx, g.account))
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("a rate-limited enable did not retry")
		}
		g.must(g.service.Disable(ctx, g.account.ID))
		g.forgetWindows()

		server.setVerify(false)
		done := make(chan error, 1)
		go func() { done <- g.service.Enable(ctx, g.account) }()
		g.expire(t)
		if err := wait.Recv(t, "the enable to end at the window's end", done); !errors.Is(err, relay.ErrTimeout) {
			t.Fatalf("got %v", err)
		}
		if len(g.relay.subscriptions()) != 0 || len(server.subscriptions()) != 0 || g.service.IsEnabled(ctx, g.account.ID) || len(g.registrations()) != 0 {
			t.Fatal("a timed-out enable left something behind")
		}

		cancelled, cancel := context.WithCancel(ctx)
		errs := make(chan error, 1)
		go func() { errs <- g.service.Enable(cancelled, g.account) }()
		wait.Until(t, "subscribed", func() bool { return len(server.subscriptions()) > 0 })
		wait.Until(t, "the relay asked for the verification", g.relay.pollWaiting)
		cancel()
		if err := wait.Recv(t, "the cancelled enable's end", errs); err == nil {
			t.Fatal("a cancelled enable succeeded")
		}
		if len(g.relay.subscriptions()) != 0 || len(server.subscriptions()) != 0 || g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("a cancelled enable left something behind")
		}

		// a rate limit while the verification is polled does not abort it
		go func() { errs <- g.service.Enable(ctx, g.account) }()
		wait.Until(t, "subscribed again", func() bool { return len(server.subscriptions()) > 0 })
		g.relay.refuseNext(6, 429, `{"error":"rate_limited"}`)
		wait.Until(t, "refusals used", func() bool { return g.relay.refusalsLeft() == 0 })
		for h := range server.subscriptions() {
			g.must(server.sendVerification(h))
		}
		g.must(wait.Recv(t, "the enable", errs))
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("not enabled")
		}
	}) {
		return
	}

	if !t.Run("the registration follows the account's last change; another mailbox makes push again; the eleventh account is the limit", func(t *testing.T) {
		g.clean(t)
		g.must(g.service.Enable(ctx, g.account))
		before := g.registration(g.account.ID)
		var renamed model.Account
		g.must(g.store.ChangeAccount(ctx, g.account.ID, func(a model.Account) (model.Account, error) {
			a.DisplayName = "Anna Lind"
			a.IMAP = model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}
			renamed = a
			return a, nil
		}))
		g.service.AccountChanged(ctx, renamed)
		g.service.cfg.Behind.Wait()
		after, ok, _ := g.service.Registration(ctx, before.Subscription)
		if !ok || after.Account.DisplayName != "Anna Lind" || after.Account.IMAP.Host != "imap.example.org" || after.Handle != before.Handle {
			t.Fatalf("after %+v", after)
		}
		other := renamed
		other.ID, other.DisplayName = model.NewAccountID(), "Someone else"
		g.service.AccountChanged(ctx, other)
		g.service.cfg.Behind.Wait()
		if regs := g.registrations(); len(regs) != 1 || regs[0].Account.DisplayName != "Anna Lind" {
			t.Fatalf("regs %+v", regs)
		}

		var moved model.Account
		g.must(g.store.ChangeAccount(ctx, g.account.ID, func(a model.Account) (model.Account, error) {
			a.User = "someone-else"
			moved = a
			return a, nil
		}))
		g.service.MailboxChanged(ctx, moved)
		g.service.cfg.Behind.Wait()
		if again := g.registration(g.account.ID); again.Handle == before.Handle || again.Account.User != "someone-else" {
			t.Fatalf("before %+v, after %+v", before, again)
		}
		expectActive(t, g, server, []model.AccountID{g.account.ID})

		g.clean(t)
		for range 10 {
			g.must(g.service.Enable(ctx, g.another()))
		}
		eleventh := g.another()
		if err := g.service.Enable(ctx, eleventh); !errors.Is(err, relay.ErrLimit) {
			t.Fatalf("got %v", err)
		}
		if g.service.IsEnabled(ctx, eleventh.ID) || len(g.relay.subscriptions()) != 10 || len(server.subscriptions()) != 10 {
			t.Fatal("the eleventh got through")
		}
	}) {
		return
	}

	if !t.Run("a token change tells the relay; push is offered where a method offers it; an off account is left alone", func(t *testing.T) {
		g.clean(t)
		g.must(g.service.Enable(ctx, g.account))
		g.service.SetDeviceToken(ctx, []byte{1, 2})
		g.service.cfg.Behind.Wait()
		if got := g.relay.tokens(); !slices.Equal(got, []string{"0102"}) {
			t.Fatalf("tokens %v", got)
		}
		g.service.SetDeviceToken(ctx, token)
		g.service.cfg.Behind.Wait()

		g.clean(t)
		if !g.service.OffersPush(ctx, g.account) {
			t.Fatal("not offered")
		}
		server.mu.Lock()
		server.offers = false
		server.mu.Unlock()
		if g.service.OffersPush(ctx, g.account) {
			t.Fatal("offered where no method offers it")
		}
		server.mu.Lock()
		server.offers = true
		server.mu.Unlock()

		g.must(g.store.SetNotifies(ctx, g.account.ID, true))
		g.include(true)
		g.must(g.store.SetAccountOff(ctx, g.account.ID, true))
		g.service.RenewAll(ctx)
		g.must(g.service.Enable(ctx, g.account))
		expectActive(t, g, server, nil)
		if g.relay.registered() == 0 {
			t.Log("the device was registered earlier")
		}
		if retry, ok, err := g.store.PushRetry(ctx, g.account.ID); err != nil || ok {
			t.Fatalf("an account turned off was tried: %+v", retry)
		}
	}) {
		return
	}

	if !t.Run("a method is the first that offers; it is given relay access; no method offers means no push; a missing method's registration is kept", func(t *testing.T) {
		refusing, offering := &standIn{kind: "first"}, &standIn{kind: "second", offering: true}
		m := methodsRig(t, refusing, offering)
		if !m.service.OffersPush(ctx, m.account) {
			t.Fatal("not offered")
		}
		m.must(m.service.Enable(ctx, m.account))
		r := m.registration(m.account.ID)
		if r.Method != "second" || r.Handle != "handle-second" || len(refusing.subscribed) != 0 || len(offering.subscribed) != 1 || offering.subscribed[0] != r.Subscription {
			t.Fatalf("registration %+v", r)
		}
		m.service.RenewAll(ctx)
		m.must(m.service.Disable(ctx, m.account.ID))
		if offering.count("remove") != 1 || len(m.registrations()) != 0 {
			t.Fatal("not removed through the method")
		}
		for step, status := range offering.relayAnswers {
			if status != 204 {
				t.Errorf("%s: the method's relay access was answered %d", step, status)
			}
		}

		none := methodsRig(t, &standIn{kind: "first"})
		if none.service.OffersPush(ctx, none.account) {
			t.Fatal("offered")
		}
		if err := none.service.Enable(ctx, none.account); !errors.Is(err, ErrUnsupported) || len(none.registrations()) != 0 {
			t.Fatalf("got %v", err)
		}
		if err := newRig(t, func(*fakeRelay) []Method { return []Method{&standIn{kind: "first"}} }).service.Enable(ctx, none.account); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("no method offers, no token: %v", err)
		}

		guide, _ := url.Parse("https://example.org/guide")
		guided := &standIn{kind: "guided", offering: true, failing: ErrNotSetUp, guide: guide}
		gr := methodsRig(t, guided)
		if err := gr.service.Enable(ctx, gr.account); !errors.Is(err, ErrNotSetUp) {
			t.Fatalf("got %v", err)
		}
		asked := guided.offerAsks
		if got := gr.service.SetupGuide(ctx, gr.account); got == nil || got.String() != guide.String() || guided.offerAsks != asked {
			t.Fatalf("guide %v, asked the servers again %v", got, guided.offerAsks != asked)
		}

		only := &standIn{kind: "only", offering: true}
		o := methodsRig(t, only)
		o.must(o.service.Enable(ctx, o.account))
		without := New(Config{Relay: o.relay.client(), Store: o.store, Secrets: o.secrets, Timing: o.timing, Now: o.clock.Now})
		without.SetDeviceToken(ctx, []byte{1})
		without.cfg.Behind.Wait()
		without.RenewAll(ctx)
		if !without.IsEnabled(ctx, o.account.ID) {
			t.Fatal("a registration of a missing method was dropped")
		}
		if err := without.Disable(ctx, o.account.ID); !errors.Is(err, ErrUnsupported) || without.IsEnabled(ctx, o.account.ID) || len(o.relay.subscriptions()) != 0 {
			t.Fatalf("got %v", err)
		}
	}) {
		return
	}

	if !t.Run("the JMAP method subscribes with the mail server, renews its expiry, and is no refusal where the server is busy", func(t *testing.T) {
		j, js, method := jmapMethodRig(t, fastTiming())
		j.service.SetDeviceToken(ctx, token)
		j.service.cfg.Behind.Wait()
		j.must(j.service.Enable(ctx, j.account))
		reg := j.registration(j.account.ID)
		sub, ok := js.PushSubscriptions()[reg.Handle]
		if reg.Method != KindJMAP || !ok || !sub.Verified || sub.URL != reg.PushURL || sub.Expires != j.clock.Now().Add(Lifetime).UTC().Format(time.RFC3339) {
			t.Fatalf("server subscription %+v of %+v", sub, reg)
		}
		if raw, ok, err := j.service.Secret(ctx, reg.Subscription); err != nil || !ok || len(raw) != 48 || !j.relay.subscriptions()[reg.Subscription] {
			t.Fatalf("keys kept %d %v %v", len(raw), ok, err)
		}
		until := j.clock.Now().Add(3 * Lifetime)
		if got, _ := method.Renew(ctx, reg.Handle, j.account, until, nil); got != Kept || js.PushSubscriptions()[reg.Handle].Expires != until.UTC().Format(time.RFC3339) {
			t.Fatalf("renew %v", got)
		}
		js.Refuse(503)
		if got, cause := method.Renew(ctx, reg.Handle, j.account, until, nil); got != Unknown || !errors.Is(cause, ErrMailServer) {
			t.Fatalf("a busy server: %v, cause %v", got, cause)
		}
		js.Refuse(0)
		j.must(j.service.Disable(ctx, j.account.ID))
		j.forgetWindows()
		if len(js.PushSubscriptions()) != 0 {
			t.Fatalf("left on the mail server: %v", js.PushSubscriptions())
		}
		j.must(j.service.Enable(ctx, j.account))
		lost := j.registration(j.account.ID)
		js.DropPushSubscription(lost.Handle)
		if got, _ := method.Renew(ctx, lost.Handle, j.account, until, nil); got != Gone {
			t.Fatalf("a lost subscription: %v", got)
		}
		j.service.RenewAll(ctx)
		j.must(j.service.Disable(ctx, j.account.ID))
		j.forgetWindows()

		for _, c := range []struct {
			status  int
			refusal bool
		}{{503, false}, {500, false}, {429, false}, {408, false}, {400, true}, {404, true}, {401, false}} {
			js.Refuse(c.status)
			_, err := method.Subscribe(ctx, Setup{Account: j.account, KeepSecret: func([]byte) error { return nil }})
			if err == nil || IsRefusal(err) != c.refusal {
				t.Errorf("HTTP %d: %v (refusal %v)", c.status, err, IsRefusal(err))
			}
		}
		js.Refuse(0)
		if !method.Offers(ctx, j.account) || method.Offers(ctx, j.another()) {
			t.Error("offered only where a session answers")
		}
		host := method.Host
		method.Host = func(model.Account) string { return "127.0.0.1:1" }
		if _, err := method.Subscribe(ctx, Setup{Account: j.account, KeepSecret: func([]byte) error { return nil }}); err == nil || IsRefusal(err) || !errors.Is(err, ErrMailServer) || method.Offers(ctx, j.account) {
			t.Errorf("unreachable: %v", err)
		}
		method.Host = host
		if got := (&JMAPMethod{}).host(model.NewAccount(model.NewAccountID(), "anna@example.org", model.Endpoint{Host: "mail.example.org", Port: 993}, model.Endpoint{Host: "mail.example.org", Port: 993})); got != "mail.example.org" {
			t.Errorf("host %q", got)
		}

		js.WithholdVerification(true)
		done := make(chan error, 1)
		go func() { done <- j.service.Enable(ctx, j.account) }()
		j.expire(t)
		if err := wait.Recv(t, "the enable to end at the window's end", done); err == nil || IsRefusal(err) || len(js.PushSubscriptions()) != 0 || len(j.relay.subscriptions()) != 0 || j.service.IsEnabled(ctx, j.account.ID) {
			t.Fatalf("a timed-out subscribe: %v, left %v", err, js.PushSubscriptions())
		}

		answer := &heldCreate{next: http.DefaultTransport, held: make(chan struct{}), release: make(chan struct{})}
		t.Cleanup(sync.OnceFunc(func() { close(answer.release) }))
		method.HTTP = &http.Client{Transport: answer}
		cancelled, cancel := context.WithCancel(ctx)
		go func() { done <- j.service.Enable(cancelled, j.account) }()
		wait.Recv(t, "the mail server's answer held", answer.held)
		if len(js.PushSubscriptions()) == 0 {
			t.Fatal("the mail server made no subscription")
		}
		cancel()
		answer.release <- struct{}{}
		if err := wait.Recv(t, "the cancelled enable", done); err == nil {
			t.Fatal("a cancelled enable succeeded")
		}
		wait.Until(t, "the mail server cleaned up", func() bool { return len(js.PushSubscriptions()) == 0 })
		if len(j.relay.subscriptions()) != 0 || j.service.IsEnabled(ctx, j.account.ID) {
			t.Fatal("left behind")
		}
		method.HTTP = nil

		js.WithholdVerification(false)
		j.must(j.store.SetNotifies(ctx, j.account.ID, true))
		j.include(true)
		j.must(j.service.Enable(ctx, j.account))
		js.AcceptPassword("anna@example.org", "changed")
		j.relay.forgetDevices()
		j.service.RenewAll(ctx)
		if r, _, err := j.store.PushRetry(ctx, j.account.ID); err != nil || r.Refused != "" {
			t.Fatalf("a refused password kept a lasting refusal %q (%v)", r.Refused, err)
		}
		js.AcceptPassword("anna@example.org", jmapPassword)
		j.must(j.store.ForgetPushRetry(ctx, j.account.ID))
		j.service.RenewAll(ctx)
		if !j.service.IsEnabled(ctx, j.account.ID) {
			t.Fatal("push not made again once the password was right")
		}
	}) {
		return
	}

	if !t.Run("an addressed method: an address is issued or joined, kept across a relaunch, checked at enable, ended by remove and disable", func(t *testing.T) {
		m := newAddressed()
		a := addressRig(t, m)
		u, err := a.service.IssueAddress(ctx, a.account, nil)
		if err != nil || u.String() != m.address.URL.String() {
			t.Fatalf("%v %v", u, err)
		}
		again := a.relaunched()
		again.SetDeviceToken(ctx, []byte{1})
		again.cfg.Behind.Wait()
		if u2, err := again.IssueAddress(ctx, a.account, nil); a.address(again) != u.String() || err != nil || u2.String() != u.String() || m.issued != 1 || len(a.relay.subscriptions()) != 1 {
			t.Fatalf("issued again: %v %v (issued %d)", u2, err, m.issued)
		}
		if !a.service.OffersPush(ctx, a.account) {
			t.Fatal("not offered")
		}
		a.must(a.service.Enable(ctx, a.account))
		r := a.registration(a.account.ID)
		if r.Address != u.String() || r.Handle != m.address.Handle || len(m.subscribed) != 1 || m.subscribed[0] != r.Subscription {
			t.Fatalf("registration %+v", r)
		}
		a.must(a.service.RemoveAddress(ctx, a.account.ID))
		if a.service.IsEnabled(ctx, a.account.ID) || len(a.relay.subscriptions()) != 0 || a.address(a.service) != "" || len(m.removed) != 1 {
			t.Fatal("remove did not end a registered address")
		}
		if _, err := a.service.IssueAddress(ctx, a.account, nil); err != nil {
			t.Fatal(err)
		}
		a.must(a.service.Enable(ctx, a.account))
		a.must(a.service.Disable(ctx, a.account.ID))
		if a.address(a.service) != "" || len(a.relay.subscriptions()) != 0 {
			t.Fatal("disable did not end the address")
		}

		other, _ := url.Parse("https://push.example.org/v1/channels/other/plain")
		if _, err := a.service.IssueAddress(ctx, a.account, other); !errors.Is(err, ErrUnknownAddress) || a.address(a.service) != "" {
			t.Fatalf("joining an unknown address: %v", err)
		}
		before := a.relay.requestCount()
		garbage, _ := url.Parse("https://elsewhere.example.org/v1/graph/x")
		if _, err := a.service.IssueAddress(ctx, a.account, garbage); !errors.Is(err, ErrUnknownAddress) || a.relay.requestCount() != before {
			t.Fatalf("pasting what is not ours: %v", err)
		}
		joined := m.joined
		if u, err := a.service.IssueAddress(ctx, a.account, m.address.URL); err != nil || u.String() != m.address.URL.String() || m.joined != joined+1 {
			t.Fatalf("joining the given address: %v %v", u, err)
		}
		a.must(a.service.Enable(ctx, a.account))
		if _, err := a.service.IssueAddress(ctx, a.account, garbage); !errors.Is(err, ErrUnknownAddress) || !a.service.IsEnabled(ctx, a.account.ID) || a.address(a.service) == "" {
			t.Fatalf("pasting garbage while on lost the address: %v", err)
		}
		a.must(a.service.Disable(ctx, a.account.ID))

		bad := newAddressed()
		bad.checkFails = ErrNotSetUp
		failing := addressRig(t, bad)
		fu, _ := failing.service.IssueAddress(ctx, failing.account, nil)
		if err := failing.service.Enable(ctx, failing.account); !errors.Is(err, ErrNotSetUp) || failing.service.IsEnabled(ctx, failing.account.ID) || failing.address(failing.service) != fu.String() || len(failing.relay.subscriptions()) != 1 {
			t.Fatalf("a failed check: %v", err)
		}
		bad.set(func(m *addressedStandIn) { m.checkFails = nil })
		failing.must(failing.service.Enable(ctx, failing.account))
		if !failing.service.IsEnabled(ctx, failing.account.ID) || len(failing.relay.subscriptions()) != 1 {
			t.Fatal("not on after the address was set up")
		}

		auto := &automaticStandIn{}
		sw := addressRig(t, newAddressed(), auto)
		sw.must(sw.service.Enable(ctx, sw.account))
		if !sw.service.AddressOffered(ctx, sw.account) || sw.registration(sw.account.ID).Method != "automatic" {
			t.Fatal("the automatic choice skips an addressed method")
		}
		su, _ := sw.service.IssueAddress(ctx, sw.account, nil)
		if sw.service.IsAddressActive(ctx, sw.account.ID) {
			t.Fatal("active before its check")
		}
		sw.must(sw.service.Enable(ctx, sw.account))
		if r := sw.registration(sw.account.ID); r.Method != "addressed" || r.Address != su.String() || !sw.service.IsAddressActive(ctx, sw.account.ID) || auto.removed != 1 || len(sw.registrations()) != 1 {
			t.Fatalf("a check did not switch over: %+v", r)
		}

		keep := newAddressed()
		keep.checkFails = ErrNotSetUp
		auto2 := &automaticStandIn{}
		kr := addressRig(t, keep, auto2)
		kr.must(kr.service.Enable(ctx, kr.account))
		_, _ = kr.service.IssueAddress(ctx, kr.account, nil)
		if err := kr.service.Enable(ctx, kr.account); !errors.Is(err, ErrNotSetUp) || kr.registration(kr.account.ID).Method != "automatic" || auto2.removed != 0 {
			t.Fatalf("a failed check lost the other method: %v", err)
		}
		only := addressRig(t, newAddressed())
		if only.service.OffersPush(ctx, only.account) || !only.service.AddressOffered(ctx, only.account) {
			t.Fatal("an addressed method is offered automatically")
		}
		if err := only.service.Enable(ctx, only.account); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("got %v", err)
		}
	}) {
		return
	}

	if !t.Run("a registration, its address and a dropped address survive a lost subscription, a gone address and a refusal as push says", func(t *testing.T) {
		m := newAddressed()
		a := addressRig(t, m)
		on := func() {
			t.Helper()
			a.clean(t)
			m.set(func(m *addressedStandIn) { m.renewal, m.joinable = Kept, true })
			if _, err := a.service.IssueAddress(ctx, a.account, nil); err != nil {
				t.Fatal(err)
			}
			a.must(a.service.Enable(ctx, a.account))
		}
		on()
		m.set(func(m *addressedStandIn) { m.renewal = Gone })
		issued := m.issued
		a.service.RenewAll(ctx)
		if a.service.IsEnabled(ctx, a.account.ID) || a.address(a.service) != "" || m.issued != issued || !a.service.AddressDropped(ctx, a.account.ID) {
			t.Fatal("a gone address did not switch push off and note it")
		}
		m.set(func(m *addressedStandIn) { m.renewal = Kept })
		if _, err := a.service.IssueAddress(ctx, a.account, nil); err != nil || a.service.AddressDropped(ctx, a.account.ID) {
			t.Fatalf("a new address is still noted dropped: %v", err)
		}

		on()
		old := a.registration(a.account.ID).Subscription
		a.relay.forgetSubscription(old)
		a.service.RenewAll(ctx)
		now := a.registration(a.account.ID)
		if now.Subscription == old || now.Address != m.address.URL.String() || !a.relay.subscriptions()[now.Subscription] {
			t.Fatalf("a lost relay subscription was not joined again: %+v", now)
		}

		on()
		a.relay.forgetSubscription(a.registration(a.account.ID).Subscription)
		a.relay.refuse("POST", "subscriptions", 503, "")
		if !a.service.RenewAll(ctx).Deferred || !a.service.IsEnabled(ctx, a.account.ID) || a.service.AddressDropped(ctx, a.account.ID) {
			t.Fatal("a relay that cannot subscribe while rejoining dropped the address")
		}
		before := a.relay.subscriptionsAsked()
		a.service.RenewAll(ctx)
		if a.relay.subscriptionsAsked() != before {
			t.Fatal("rejoin tried again at once")
		}
		a.relay.refuse("POST", "subscriptions", 0, "")
		a.clock.advance(FirstWait)
		joined := m.joined
		a.service.RenewAll(ctx)
		if m.joined != joined+1 {
			t.Fatalf("joined %d times", m.joined-joined)
		}

		on()
		a.relay.forgetSubscription(a.registration(a.account.ID).Subscription)
		m.set(func(m *addressedStandIn) { m.joinable = false })
		a.service.RenewAll(ctx)
		if a.service.IsEnabled(ctx, a.account.ID) || len(a.relay.subscriptions()) != 0 {
			t.Fatal("a gone address kept push on")
		}

		on()
		a.relay.forgetSubscription(a.registration(a.account.ID).Subscription)
		a.relay.refuse("POST", "subscriptions", 400, "")
		if a.service.RenewAll(ctx).Deferred || a.service.IsEnabled(ctx, a.account.ID) || a.service.AddressDropped(ctx, a.account.ID) {
			t.Fatal("a refusal for good must switch off and keep the address")
		}
		a.relay.refuse("POST", "subscriptions", 0, "")

		fresh := newAddressed()
		fresh.checkFails = &relay.HTTPError{Status: 404}
		d := addressRig(t, fresh)
		_, _ = d.service.IssueAddress(ctx, d.account, nil)
		if err := d.service.Enable(ctx, d.account); !errors.Is(err, ErrUnknownAddress) || d.address(d.service) != "" || !d.service.AddressDropped(ctx, d.account.ID) {
			t.Fatalf("an issued address whose subscription is gone: %v", err)
		}
		gone := newAddressed()
		e := addressRig(t, gone)
		_, _ = e.service.IssueAddress(ctx, e.account, nil)
		for id := range e.relay.subscriptions() {
			e.relay.forgetSubscription(id)
		}
		if err := e.service.Enable(ctx, e.account); !errors.Is(err, ErrUnknownAddress) || e.service.IsEnabled(ctx, e.account.ID) || len(e.registrations()) != 0 || !e.service.AddressDropped(ctx, e.account.ID) {
			t.Fatalf("a subscription gone before activation: %v", err)
		}
		if _, err := e.service.IssueAddress(ctx, e.account, nil); err != nil {
			t.Fatal(err)
		}
		e.must(e.service.Enable(ctx, e.account))
	}) {
		return
	}

	if !t.Run("push keys are never written to the store's file", func(t *testing.T) {
		g.clean(t)
		g.must(g.service.Enable(ctx, g.account))
		r := g.registration(g.account.ID)
		raw, ok, err := g.service.Secret(ctx, r.Subscription)
		if !ok || err != nil {
			t.Fatal("no keys")
		}
		device, ok, _ := g.secrets.Get(deviceKey)
		if !ok {
			t.Fatal("no device secret")
		}
		g.must(g.store.Close())
		var file []byte
		for _, suffix := range []string{"", "-wal"} {
			b, _ := os.ReadFile(g.storeAt + suffix)
			file = append(file, b...)
		}
		for _, secret := range [][]byte{raw, raw[:32], []byte(base64.StdEncoding.EncodeToString(raw)), []byte(base64.StdEncoding.EncodeToString(raw[:32])), []byte(device.Reveal())} {
			if bytes.Contains(file, secret) {
				t.Fatal("a secret is in the store's file")
			}
		}
	}) {
		return
	}
}
