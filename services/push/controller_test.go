// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

var token = []byte{0xAB, 0xCD, 0x01}

// jmapRig is a rig whose one method is a mail server pushing like JMAP.
func jmapRig(t *testing.T, timing ...Timing) (*rig, *mailServer) {
	var server *mailServer
	g := newRig(t, func(r *fakeRelay) []Method {
		server = newMailServer(r)
		return []Method{server}
	}, timing...)
	return g, server
}

// expectActive is push on for exactly these accounts, each one's subscriptions live: active at
// the relay and verified at the mail server, nothing else left on either (but the unreachable
// mail server subscriptions of an account whose server refuses it).
func expectActive(t *testing.T, g *rig, server *mailServer, accounts []model.AccountID, unreachable ...string) {
	t.Helper()
	regs := g.registrations()
	var got, handles, subs []string
	for _, r := range regs {
		got = append(got, string(r.Account.ID))
		handles = append(handles, r.Handle)
		subs = append(subs, r.Subscription)
	}
	var want []string
	for _, a := range accounts {
		want = append(want, string(a))
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("push on for %v, want %v", got, want)
	}
	relaySubs := g.relay.subscriptions()
	if len(relaySubs) != len(subs) {
		t.Fatalf("relay has %v, registrations %v", relaySubs, subs)
	}
	for _, s := range subs {
		if !relaySubs[s] {
			t.Fatalf("relay subscription %s not active: %v", s, relaySubs)
		}
	}
	serverSubs := server.subscriptions()
	for _, u := range unreachable {
		delete(serverSubs, u)
	}
	if len(serverSubs) != len(handles) {
		t.Fatalf("mail server has %v, registrations %v", serverSubs, handles)
	}
	for _, h := range handles {
		if s, ok := serverSubs[h]; !ok || !s.verified {
			t.Fatalf("server subscription %s: %+v", h, s)
		}
	}
}

func TestEnableVerifiesAndActivates(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("not enabled")
	}
	r := g.registration(g.account.ID)
	if got, ok := g.service.Registration(ctx, r.Subscription); !ok || got.Account.ID != g.account.ID {
		t.Fatalf("by subscription: %+v %v", got, ok)
	}
	if _, ok, err := g.service.Secret(ctx, r.Subscription); !ok || err != nil {
		t.Fatalf("no secret kept: %v", err)
	}
	sub, ok := server.subscriptions()[r.Handle]
	if !ok || !sub.verified || sub.url != r.PushURL {
		t.Fatalf("server subscription %+v", sub)
	}
	if subs := g.relay.subscriptions(); len(subs) != 1 || !subs[r.Subscription] {
		t.Fatalf("relay %v", subs)
	}
	// Active: a body the mail server sends now is no longer held as pending.
	g.must(g.relay.post(r.PushURL, []byte("mail")))
	if g.relay.heldFor(r.Subscription) || g.relay.delivered(r.Subscription) != 1 {
		t.Fatal("held after activation")
	}
}

// Switching push on puts the account's push mark at its newest Inbox mail; switching it off
// forgets it.
func TestEnableSetsThePushMarkAndDisableForgetsIt(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	if on, err := g.store.HasMark(ctx, g.account.ID, store.MarkPushes); !on || err != nil {
		t.Fatalf("no push mark: %v", err)
	}
	g.must(g.service.Disable(ctx, g.account.ID))
	if on, _ := g.store.HasMark(ctx, g.account.ID, store.MarkPushes); on {
		t.Fatal("the push mark outlived push")
	}
}

func TestTheRegistrationTakesTheAccountAsItWasLastChanged(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	before := g.registration(g.account.ID)
	renamed := g.account
	renamed.DisplayName = "Anna Lind"
	renamed.IMAP = model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}
	g.service.AccountChanged(ctx, renamed)
	after, ok := g.service.Registration(ctx, before.Subscription)
	if !ok || after.Account.DisplayName != "Anna Lind" || after.Account.IMAP.Host != "imap.example.org" || after.Handle != before.Handle {
		t.Fatalf("after %+v", after)
	}
	other := renamed
	other.ID = model.NewAccountID()
	other.DisplayName = "Someone else"
	g.service.AccountChanged(ctx, other)
	if regs := g.registrations(); len(regs) != 1 || regs[0].Account.DisplayName != "Anna Lind" {
		t.Fatalf("regs %+v", regs)
	}
}

// An account signed in to another mailbox has its push made again there: the subscription on the old
// mail server goes, a new one is made, and the registration names the account as it is now.
func TestPushIsMadeAgainForAnotherMailbox(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	before := g.registration(g.account.ID)
	moved := g.account
	moved.User = "someone-else"
	g.must(g.service.MailboxChanged(ctx, moved))
	after := g.registration(g.account.ID)
	if after.Handle == before.Handle || after.Account.User != "someone-else" {
		t.Fatalf("before %+v, after %+v", before, after)
	}
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

func TestEnableTimesOutWithoutVerificationAndCleansUp(t *testing.T) {
	timing := fastTiming()
	timing.VerifyWithin = 300 * time.Millisecond
	g, server := jmapRig(t, timing)
	server.setVerify(false)
	g.service.SetDeviceToken(ctx, token)
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, relay.ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if len(g.relay.subscriptions()) != 0 || len(server.subscriptions()) != 0 || g.service.IsEnabled(ctx, g.account.ID) ||
		len(g.registrations()) != 0 {
		t.Fatal("left behind")
	}
}

func TestEnableWithoutDeviceTokenFails(t *testing.T) {
	g, _ := jmapRig(t)
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrNoDeviceToken) {
		t.Fatalf("got %v", err)
	}
	if len(g.relay.subscriptions()) != 0 {
		t.Fatal("subscribed")
	}
}

func TestRateLimitedEnableBacksOffAndRetries(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.relay.refuseNext(2, 429, `{"error":"rate_limited"}`)
	g.must(g.service.Enable(ctx, g.account))
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("not enabled")
	}
}

func TestDisableDestroysBoth(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	r := g.registration(g.account.ID)
	g.must(g.service.Disable(ctx, g.account.ID))
	if len(g.relay.subscriptions()) != 0 || len(server.subscriptions()) != 0 || g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("left behind")
	}
	if _, ok, _ := g.service.Secret(ctx, r.Subscription); ok {
		t.Fatal("the secret outlived the registration")
	}
}

func TestTokenChangeUpdatesRelay(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	if got := g.relay.tokens(); !slices.Equal(got, []string{"abcd01"}) {
		t.Fatalf("tokens %v", got)
	}
	g.service.SetDeviceToken(ctx, []byte{1, 2})
	if got := g.relay.tokens(); !slices.Equal(got, []string{"0102"}) {
		t.Fatalf("tokens %v", got)
	}
}

func TestEleventhAccountIsLimit(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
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
}

func TestRenewExtendsExpiry(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	r := g.registration(g.account.ID)
	g.clock.advance(3 * 24 * time.Hour)
	g.service.RenewAll(ctx)
	if got := server.subscriptions()[r.Handle].expires; !got.Equal(g.clock.Now().Add(Lifetime)) {
		t.Fatalf("expires %v", got)
	}
}

// The Web Push keys and the device's secret are in the secret store, never in the store's file.
func TestKeysNeverWrittenToTheStore(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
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
	for _, secret := range [][]byte{raw, raw[:32], []byte(base64.StdEncoding.EncodeToString(raw)),
		[]byte(base64.StdEncoding.EncodeToString(raw[:32])), []byte(device.Reveal())} {
		if bytes.Contains(file, secret) {
			t.Fatalf("a secret is in the store's file")
		}
	}
}

func TestForgottenDeviceIsRegisteredAgain(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	second := g.another()
	g.must(g.service.Enable(ctx, second))
	if !g.service.IsEnabled(ctx, second.ID) || len(g.relay.subscriptions()) != 1 {
		t.Fatal("not registered again")
	}
}

func TestTokenRefusedForUnknownDeviceRegistersOnNextEnable(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.service.SetDeviceToken(ctx, []byte{1, 2})
	g.must(g.service.Enable(ctx, g.another()))
	if got := g.relay.tokens(); !slices.Equal(got, []string{"0102"}) {
		t.Fatalf("tokens %v", got)
	}
}

func TestForgottenDeviceIsRegisteredWithAFreshKey(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.must(g.service.Enable(ctx, g.another()))
	if got := g.relay.registeredKeys(); !slices.Equal(got, []string{"key1", "key2"}) {
		t.Fatalf("keys %v", got)
	}
}

func TestRenewRestoresPushTheRelayForgot(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	second := g.another()
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, second))
	g.relay.forgetDevices()
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID, second.ID})
	if got := g.relay.registeredKeys(); !slices.Equal(got, []string{"key1", "key2"}) {
		t.Fatalf("keys %v", got)
	}
}

// A relay that no longer knows the device (it answers 404, as after APNs refused the token) has
// it forgotten, and push is registered again with the next token.
func TestDeviceGoneReregisters(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.service.SetDeviceToken(ctx, []byte{1, 2})
	if g.attester.Forgotten() != 1 {
		t.Fatalf("the attestation key was forgotten %d times", g.attester.Forgotten())
	}
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
	if got := g.relay.tokens(); !slices.Equal(got, []string{"0102"}) {
		t.Fatalf("tokens %v", got)
	}
}

func TestRenewReplacesASubscriptionTheRelayLost(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	second := g.another()
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, second))
	lost := g.registration(second.ID)
	g.relay.forgetSubscription(lost.Subscription)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID, second.ID})
	if g.registration(second.ID).Subscription == lost.Subscription {
		t.Fatal("not replaced")
	}
}

func TestRenewSwitchesOffWhatCannotBeRestored(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	second := g.another()
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, second))
	stranded := g.registration(second.ID).Handle
	g.relay.forgetDevices()
	// The mail server refuses the account now (its password is gone): it can neither be switched
	// on again nor reached, and its subscription lapses at its expiry.
	server.refuse(second.ID)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID}, stranded)
	if g.service.IsEnabled(ctx, second.ID) {
		t.Fatal("still on")
	}
	if on, _ := g.store.HasMark(ctx, second.ID, store.MarkPushes); on {
		t.Fatal("the push mark outlived push")
	}
}

func TestTransientFailureWhileRestoringKeepsPushOnUntilTheNextRenew(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.relay.refuse("POST", "devices", 503, `{"error":"unavailable"}`)
	g.service.RenewAll(ctx)
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
	g.relay.refuse("POST", "devices", 0, "")
	g.clock.advance(FirstWait)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

func TestMailServerOutageWhileRestoringKeepsPushOn(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	server.setDown(ErrMailServer)
	g.service.RenewAll(ctx)
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
	server.setDown(nil)
	g.clock.advance(FirstWait)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// A renewal while the mail server cannot be asked keeps the registration (unknown), never drops
// push.
func TestRenewUnknownKeeps(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	before := g.registration(g.account.ID)
	server.setDown(ErrMailServer)
	g.service.RenewAll(ctx)
	if after := g.registration(g.account.ID); !reflect.DeepEqual(after, before) {
		t.Fatalf("registration changed: %+v", after)
	}
	server.setDown(nil)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// What trying again will not mend switches push off; a passing failure (a busy or unreachable
// server, a timeout, a cancel) keeps it on. A method maps a busy mail server (429, 408, 5xx) to a
// passing failure of its own, as the JMAP method does with relay.ErrTransport.
func TestIsRefusal(t *testing.T) {
	refused := []error{relay.ErrLimit, relay.ErrAttest, ErrJMAP, ErrNoDeviceToken, ErrUnsupported, ErrServerRefused,
		ErrNotSetUp, ErrUnknownAddress, &relay.HTTPError{Status: 400}, &relay.HTTPError{Status: 404}}
	passing := []error{relay.ErrTransport, relay.ErrTimeout, relay.ErrRateLimited, relay.ErrMalformed, ErrStorage,
		ErrMailServer, &relay.HTTPError{Status: 408}, &relay.HTTPError{Status: 503}, context.Canceled, nil}
	for _, err := range refused {
		if !IsRefusal(err) {
			t.Errorf("%v is no refusal", err)
		}
	}
	for _, err := range passing {
		if IsRefusal(err) {
			t.Errorf("%v is a refusal", err)
		}
	}
}

func TestCancelledRestoreKeepsPushOn(t *testing.T) {
	g, server := jmapRig(t, Timing{Poll: 20 * time.Millisecond, VerifyWithin: 30 * time.Second, Backoffs: []time.Duration{0}})
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	first := g.registration(g.account.ID).Handle
	server.setVerify(false)
	g.relay.forgetDevices()
	renewCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { g.service.RenewAll(renewCtx); close(done) }()
	wait.Until(t, "no restore began", func() bool { return len(server.subscriptions()) > 1 || server.subscriptions()[first].url == "" })
	cancel()
	<-done
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
}

func TestRefusalWhileRestoringSwitchesPushOff(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.relay.refuse("POST", "subscriptions", 409, `{"error":"limit"}`)
	g.service.RenewAll(ctx)
	if g.service.IsEnabled(ctx, g.account.ID) || len(server.subscriptions()) != 0 {
		t.Fatal("still on")
	}
}

func TestRenewReplacesASubscriptionTheMailServerLost(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	second := g.another()
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, second))
	lost := g.registration(second.ID)
	server.forget(lost.Handle)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID, second.ID})
	if g.registration(second.ID).Handle == lost.Handle {
		t.Fatal("not replaced")
	}
}

func TestNoRestoreBeforeThisLaunchHasAToken(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	relaunched := g.relaunched()
	relaunched.RenewAll(ctx)
	// The stored token may be the one APNs just refused: nothing is made with it.
	if got := g.relay.registeredKeys(); !slices.Equal(got, []string{"key1"}) {
		t.Fatalf("keys %v", got)
	}
	if !relaunched.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
	relaunched.SetDeviceToken(ctx, []byte{1, 2})
	relaunched.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
	if got := g.relay.tokens(); !slices.Equal(got, []string{"0102"}) {
		t.Fatalf("tokens %v", got)
	}
}

func TestCancelledEnableStillCleansUp(t *testing.T) {
	g, server := jmapRig(t, Timing{Poll: 20 * time.Millisecond, VerifyWithin: 30 * time.Second, Backoffs: []time.Duration{0}})
	server.setVerify(false)
	g.service.SetDeviceToken(ctx, token)
	enableCtx, cancel := context.WithCancel(ctx)
	errs := make(chan error, 1)
	go func() { errs <- g.service.Enable(enableCtx, g.account) }()
	wait.Until(t, "never subscribed", func() bool { return len(server.subscriptions()) > 0 })
	// The enable asks the relay for the verification: it is waiting for it when cancelled.
	asked := g.relay.requestCount()
	wait.Until(t, "the relay asked for the verification", func() bool { return g.relay.requestCount() > asked })
	cancel()
	if err := wait.Recv(t, "the cancelled enable's end", errs); err == nil {
		t.Fatal("a cancelled enable succeeded")
	}
	if len(g.relay.subscriptions()) != 0 || len(server.subscriptions()) != 0 || g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("left behind")
	}
}

func TestRateLimitWhilePollingDoesNotAbort(t *testing.T) {
	g, server := jmapRig(t)
	server.setVerify(false)
	g.service.SetDeviceToken(ctx, token)
	errs := make(chan error, 1)
	go func() { errs <- g.service.Enable(ctx, g.account) }()
	wait.Until(t, "never subscribed", func() bool { return len(server.subscriptions()) > 0 })
	// More refusals in a row than a relay call's backoff allows.
	g.relay.refuseNext(6, 429, `{"error":"rate_limited"}`)
	wait.Until(t, "refusals not used", func() bool { return g.relay.refusalsLeft() == 0 })
	for h := range server.subscriptions() {
		g.must(server.sendVerification(h))
	}
	g.must(<-errs)
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("not enabled")
	}
}

func TestSupportsPushWhenAMethodOffers(t *testing.T) {
	g, _ := jmapRig(t)
	if !g.service.OffersPush(ctx, g.account) {
		t.Fatal("not offered")
	}
}

func TestNoPushWhereNoMethodOffers(t *testing.T) {
	g, server := jmapRig(t)
	server.offers = false
	if g.service.OffersPush(ctx, g.account) {
		t.Fatal("offered")
	}
}

// Two renewals at once for one subscription (the extension and the app, say): one renews.
func TestRenewIfDueRunsOnceForTwoAtOnce(t *testing.T) {
	counting := &standIn{kind: "only", offering: true}
	g := newRig(t, func(*fakeRelay) []Method { return []Method{counting} })
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	sub := g.registration(g.account.ID).Subscription
	done := make(chan struct{})
	for range 4 {
		go func() { g.service.RenewIfDue(ctx, sub); done <- struct{}{} }()
	}
	for range 4 {
		<-done
	}
	if n := counting.count("renew"); n != 1 {
		t.Fatalf("renewed %d times", n)
	}
	g.clock.advance(RenewEvery)
	g.service.RenewIfDue(ctx, sub)
	if n := counting.count("renew"); n != 2 {
		t.Fatalf("renewed %d times after the period", n)
	}
}

// Each failure the app tells apart has its code; a passing one has none.
func TestCodes(t *testing.T) {
	for err, code := range map[error]string{ErrNoDeviceToken: CodeNoDeviceToken, ErrUnsupported: CodeUnsupported,
		relay.ErrLimit: CodeLimit, ErrNotSetUp: CodeNotSetUp, ErrUnknownAddress: CodeUnknownAddress, ErrJMAP: CodeRefused,
		&relay.HTTPError{Status: 403}: CodeRefused, relay.ErrTransport: "", ErrStorage: "", relay.ErrTimeout: ""} {
		if got := Code(err); got != code {
			t.Errorf("%v: %q, want %q", err, got, code)
		}
	}
}

// A renewal before this launch has a token checks and restores nothing: it says so, so the app
// asks again instead of waiting out its renewal interval; once the token is there it finishes.
func TestRenewBeforeTheTokenReportsDeferred(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	relaunched := g.relaunched()
	if got := relaunched.RenewAll(ctx); !got.Deferred {
		t.Fatal("not deferred")
	}
	relaunched.SetDeviceToken(ctx, []byte{1, 2})
	if got := relaunched.RenewAll(ctx); got.Deferred {
		t.Fatal("still deferred")
	}
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

func TestRenewIsNotDeferredWhenAllIsWell(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	if got := g.service.RenewAll(ctx); got.Deferred {
		t.Fatal("deferred")
	}
}

func TestRenewWithNothingOnIsNotDeferred(t *testing.T) {
	g, _ := jmapRig(t)
	if got := g.service.RenewAll(ctx); got.Deferred {
		t.Fatal("deferred")
	}
}

// A relay that is busy or down while asked keeps push on and asks for another try soon.
func TestRelayBusyWhileCheckingIsDeferredAndKeepsPushOn(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	for _, busy := range []struct{ status, asked int }{{429, len(fastTiming().Backoffs) + 1}, {503, 1}} {
		g.relay.refuseNext(busy.asked, busy.status, `{"error":"busy"}`)
		if got := g.service.RenewAll(ctx); !got.Deferred {
			t.Fatalf("%d: not deferred", busy.status)
		}
		if g.relay.refusalsLeft() != 0 {
			t.Fatalf("%d: refusals left", busy.status)
		}
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatalf("%d: switched off", busy.status)
		}
	}
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// The relay forgetting one subscription but not the device makes that account's again, only.
func TestOnlyTheForgottenSubscriptionIsReestablished(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	second := g.another()
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, second))
	kept := g.registration(g.account.ID).Subscription
	lost := g.registration(second.ID).Subscription
	g.relay.forgetSubscription(lost)
	if got := g.service.RenewAll(ctx); got.Deferred {
		t.Fatal("deferred")
	}
	expectActive(t, g, server, []model.AccountID{g.account.ID, second.ID})
	if g.registration(g.account.ID).Subscription != kept || g.registration(second.ID).Subscription == lost {
		t.Fatal("wrong subscription replaced")
	}
}

// An App Attest assertion that fails while push is made again (Apple's server busy, the phone in
// the background) is passing: the account stays on and is made again by a later renewal.
func TestAttestFailureWhileRestoringKeepsPushOn(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.server_unavailable]"))
	if !g.service.RenewAll(ctx).Deferred {
		t.Fatal("not deferred")
	}
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
	g.attester.FailAsserts(nil)
	g.clock.advance(FirstWait)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// A relay that refuses the assertion (403) while push is made again, even after a fresh key and a
// fresh challenge, refuses it for good: push for the account is off, and not tried again.
func TestRelay403WhileRestoringIsKeptAsRefused(t *testing.T) {
	g, _ := switchedOn(t, true)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.relay.refuse("POST", "subscriptions", 403, `{"error":"attest"}`)
	if g.service.RenewAll(ctx).Deferred {
		t.Fatal("deferred")
	}
	if g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("still on")
	}
	g.clock.advance(LongestWait)
	before := g.relay.requestCount()
	g.service.RenewAll(ctx)
	if g.relay.requestCount() != before {
		t.Fatal("tried again")
	}
}

// A relay that refuses one attestation (a challenge it lost, a restart between the challenge and
// the registration) is asked again with a fresh one in the same try: push is made.
func TestARelayRefusingOneAttestationIsAskedAgainAtOnce(t *testing.T) {
	g, server := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	g.service.SetDeviceToken(ctx, token)
	g.relay.refuseOnce("POST", "devices", 403)
	g.must(g.service.Enable(ctx, g.account))
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// A mail server that took the setup and did not prove itself once, while push is made again, keeps
// the account on.
func TestNotSetUpWhileRestoringKeepsPushOn(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	server.setDown(ErrNotSetUp)
	if !g.service.RenewAll(ctx).Deferred {
		t.Fatal("not deferred")
	}
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
	server.setDown(nil)
	g.clock.advance(FirstWait)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}
