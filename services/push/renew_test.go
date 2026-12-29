// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Push is kept alive by renewals, one scenario in the order a phone's push meets them: a renewal
// extends what is there; one that finds the relay or the mail server has lost something restores it;
// what cannot be restored is switched off and what fails passing stays on; a restore is cancelled,
// undone or withheld cleanly; a failing restore backs off and a lasting failure is not tried again;
// the owner's calls never wait for a renewal's slot; and a renewal and a switch off never leave
// anything behind. Each step builds on the one before it, so a failed step ends the scenario.
func TestPushRenewAndRestore(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.service.cfg.Behind.Wait()
	on := func(t *testing.T) {
		t.Helper()
		g.clean(t)
		g.must(g.service.Enable(ctx, g.account))
	}
	switchedOn := func(t *testing.T, included bool) {
		t.Helper()
		g.clean(t)
		g.must(g.store.SetNotifies(ctx, g.account.ID, true))
		g.include(included)
	}
	active := func(t *testing.T, accounts ...model.AccountID) { t.Helper(); expectActive(t, g, server, accounts) }
	lostDevice := func(t *testing.T) { t.Helper(); on(t); g.relay.forgetDevices() }
	step := func(name string, body func(t *testing.T)) {
		t.Helper()
		if !t.Run(name, body) {
			t.FailNow()
		}
	}
	both := func(t *testing.T) model.Account {
		t.Helper()
		on(t)
		second := g.another()
		g.must(g.service.Enable(ctx, second))
		return second
	}
	asked := func() bool {
		before := g.relay.subscriptionsAsked()
		g.service.RenewAll(ctx)
		return g.relay.subscriptionsAsked() > before
	}
	// cannotSubscribe has the relay fail every new subscription in passing; canSubscribe ends it.
	cannotSubscribe := func() { g.relay.refuse("POST", "subscriptions", 503, "") }
	canSubscribe := func() { g.relay.refuse("POST", "subscriptions", 0, "") }

	step("a renewal extends the expiry, and nothing on is no deferral", func(t *testing.T) {
		on(t)
		r := g.registration(g.account.ID)
		g.clock.advance(3 * 24 * time.Hour)
		if got := g.service.RenewAll(ctx); got.Deferred {
			t.Fatal("deferred")
		}
		if got := server.subscriptions()[r.Handle].expires; !got.Equal(g.clock.Now().Add(Lifetime)) {
			t.Fatalf("expires %v", got)
		}
		g.clean(t)
		if got := g.service.RenewAll(ctx); got.Deferred {
			t.Fatal("nothing on is deferred")
		}
	})

	step("callers at once run one renewal, and the next one waits for the period", func(t *testing.T) {
		counting := &standIn{kind: "only", offering: true}
		c := newRig(t, func(*fakeRelay) []Method { return []Method{counting} })
		c.service.SetDeviceToken(ctx, token)
		c.service.cfg.Behind.Wait()
		c.must(c.service.Enable(ctx, c.account))
		sub := c.registration(c.account.ID).Subscription
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { c.service.RenewIfDue(ctx, sub) })
		}
		wg.Wait()
		if n := counting.count("renew"); n != 1 {
			t.Fatalf("renewed %d times", n)
		}
		c.clock.advance(RenewEvery)
		c.service.RenewIfDue(ctx, sub)
		if n := counting.count("renew"); n != 2 {
			t.Fatalf("renewed %d times after the period", n)
		}
	})

	step("a device the relay forgot is registered again, once", func(t *testing.T) {
		second := both(t)
		registered := g.relay.registered()
		g.relay.forgetDevices()
		g.service.RenewAll(ctx)
		active(t, g.account.ID, second.ID)
		if got := g.relay.registered(); got != registered+1 {
			t.Fatalf("registered %d times", got-registered)
		}
	})

	step("a device kept from before subscribes with the app's proof, and a relay refusing it keeps the device and push, tells of the fault, and is asked again at the next renewal", func(t *testing.T) {
		on(t)
		// The device as the store and the relay keep it from an earlier registration.
		devices := g.relay.deviceIDs()
		g.relay.forgetSubscription(g.registration(g.account.ID).Subscription)
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
		if got := g.relay.deviceIDs(); !slices.Equal(got, devices) {
			t.Fatalf("registered again: %v, was %v", got, devices)
		}

		g.relay.takes("test-2.zyxwvutsrqponmlkjihgfedcba543210")
		g.relay.forgetSubscription(g.registration(g.account.ID).Subscription)
		got := g.service.RenewAll(ctx)
		if ids := g.relay.deviceIDs(); !slices.Equal(ids, devices) {
			t.Fatalf("a refused token lost the device: %v, was %v", ids, devices)
		}
		if _, ok, err := g.store.PushDevice(ctx); !ok || err != nil {
			t.Fatalf("a refused token forgot the device: %v", err)
		}
		if !g.service.IsEnabled(ctx, g.account.ID) || !got.Deferred {
			t.Fatalf("a refused token switched push off, or left nothing to try again: %+v", got)
		}
		if told := g.faultsTold(); !slices.Equal(told, []string{faultRelayRefused}) {
			t.Fatalf("faults told %v", told)
		}
		if err := g.service.Enable(ctx, g.another()); Code(err) != CodeRelayRefused {
			t.Fatalf("a refused token: code %q (%v)", Code(err), err)
		}
		if ids := g.relay.deviceIDs(); !slices.Equal(ids, devices) {
			t.Fatalf("the refused enable lost the device: %v, was %v", ids, devices)
		}

		g.relay.takes(testToken)
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
		if got := g.relay.deviceIDs(); !slices.Equal(got, devices) {
			t.Fatalf("registered again once the token was taken: %v, was %v", got, devices)
		}
	})

	step("a changed token is told to the relay, and the device it was is forgotten once", func(t *testing.T) {
		second := both(t)
		g.relay.forgetDevices()
		registered := g.relay.registered()
		g.service.SetDeviceToken(ctx, []byte{1, 2})
		g.service.cfg.Behind.Wait()
		g.service.RenewAll(ctx)
		active(t, g.account.ID, second.ID)
		if g.relay.registered() != registered+1 || !slices.Equal(g.relay.tokens(), []string{"0102"}) {
			t.Fatalf("registered %d times, tokens %v", g.relay.registered()-registered, g.relay.tokens())
		}
		g.service.SetDeviceToken(ctx, token)
		g.service.cfg.Behind.Wait()
	})

	step("only the subscription the relay lost is made again, and one the mail server lost is replaced", func(t *testing.T) {
		second := both(t)
		lost := g.registration(second.ID)
		g.relay.forgetSubscription(lost.Subscription)
		kept := g.registration(g.account.ID).Subscription
		if got := g.service.RenewAll(ctx); got.Deferred {
			t.Fatal("deferred")
		}
		active(t, g.account.ID, second.ID)
		if g.registration(second.ID).Subscription == lost.Subscription || g.registration(g.account.ID).Subscription != kept {
			t.Fatal("not only the forgotten subscription was made again")
		}
		missing := g.registration(second.ID)
		server.forget(missing.Handle)
		g.service.RenewAll(ctx)
		active(t, g.account.ID, second.ID)
		if g.registration(second.ID).Handle == missing.Handle {
			t.Fatal("a subscription the mail server lost was not replaced")
		}
	})

	step("an account that cannot be restored is switched off, and the others stay on", func(t *testing.T) {
		second := both(t)
		stranded := g.registration(second.ID).Handle
		g.relay.forgetDevices()
		server.refuse(second.ID)
		g.service.RenewAll(ctx)
		expectActive(t, g, server, []model.AccountID{g.account.ID}, stranded)
		if g.service.IsEnabled(ctx, second.ID) {
			t.Fatal("still on")
		}
		if on, _ := g.store.HasMark(ctx, second.ID, store.MarkPushes); on {
			t.Fatal("the push mark outlived push")
		}
	})

	step("a failure passing keeps push on, and it is restored once the failure is mended", func(t *testing.T) {
		passing := func(name string, make, mend func(), deferred bool) {
			t.Helper()
			lostDevice(t)
			make()
			got := g.service.RenewAll(ctx)
			if !g.service.IsEnabled(ctx, g.account.ID) || (deferred && !got.Deferred) {
				t.Fatalf("%s: switched off, or not deferred", name)
			}
			mend()
			g.clock.advance(FirstWait)
			g.service.RenewAll(ctx)
			active(t, g.account.ID)
		}
		passing("the relay is busy", func() { g.relay.refuse("POST", "devices", 503, `{"error":"unavailable"}`) }, func() { g.relay.refuse("POST", "devices", 0, "") }, false)
		passing("the mail server is down", func() { server.setDown(ErrMailServer) }, func() { server.setDown(nil) }, true)
		passing("the mail server is not set up", func() { server.setDown(ErrNotSetUp) }, func() { server.setDown(nil) }, true)
		passing("the relay cannot subscribe now", cannotSubscribe, canSubscribe, true)
	})

	step("an answer nobody knows changes nothing", func(t *testing.T) {
		on(t)
		before := g.registration(g.account.ID)
		server.setDown(ErrMailServer)
		g.service.RenewAll(ctx)
		if after := g.registration(g.account.ID); after.Subscription != before.Subscription || after.Handle != before.Handle {
			t.Fatalf("an unknown answer changed the registration: %+v", after)
		}
		server.setDown(nil)
	})

	step("a refusal while restoring switches push off and is not tried again", func(t *testing.T) {
		lostDevice(t)
		g.relay.refuse("POST", "subscriptions", 409, `{"error":"limit"}`)
		g.service.RenewAll(ctx)
		if g.service.IsEnabled(ctx, g.account.ID) || len(server.subscriptions()) != 0 {
			t.Fatal("a refusal while restoring did not switch push off")
		}
		g.clock.advance(LongestWait)
		before2 := g.relay.requestCount()
		g.service.RenewAll(ctx)
		if g.relay.requestCount() != before2 {
			t.Fatal("tried again after a refusal")
		}
		g.relay.refuse("POST", "subscriptions", 0, "")
	})

	step("a busy relay while checking defers and keeps push on", func(t *testing.T) {
		g.clean(t)
		for _, busy := range []struct{ status, asked int }{{429, len(fastTiming().Backoffs) + 1}, {503, 1}} {
			g.must(g.service.Enable(ctx, g.account))
			g.relay.refuseNext(busy.asked, busy.status, `{"error":"busy"}`)
			if !g.service.RenewAll(ctx).Deferred || g.relay.refusalsLeft() != 0 || !g.service.IsEnabled(ctx, g.account.ID) {
				t.Fatalf("%d: a busy relay while checking", busy.status)
			}
		}
		active(t, g.account.ID)
	})

	step("a cancelled restore keeps push on", func(t *testing.T) {
		on(t)
		first := g.registration(g.account.ID).Handle
		server.setVerify(false)
		g.relay.forgetDevices()
		renewCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { g.service.RenewAll(renewCtx); close(done) }()
		wait.Until(t, "the restore began", func() bool { return len(server.subscriptions()) > 1 || server.subscriptions()[first].url == "" })
		cancel()
		wait.Recv(t, "the cancelled restore", done)
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("a cancelled restore switched push off")
		}
		server.setVerify(true)
	})

	step("a restore waits for this launch's token", func(t *testing.T) {
		lostDevice(t)
		fresh := g.relaunched()
		registered := g.relay.registered()
		if !fresh.RenewAll(ctx).Deferred || g.relay.registered() != registered || !fresh.IsEnabled(ctx, g.account.ID) {
			t.Fatal("restored before this launch had a token, or switched off")
		}
		fresh.SetDeviceToken(ctx, []byte{1, 2})
		fresh.cfg.Behind.Wait()
		if fresh.RenewAll(ctx).Deferred {
			t.Fatal("still deferred with a token")
		}
		active(t, g.account.ID)
	})

	step("a renewal restores only what the owner's switch lets it: included, notifying, not dropped", func(t *testing.T) {
		switchedOn(t, true)
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
		switchedOn(t, false)
		g.service.RenewAll(ctx)
		active(t)
		g.include(true)
		g.clock.advance(time.Minute)
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
		switchedOn(t, true)
		g.must(g.store.SetNotifies(ctx, g.account.ID, false))
		g.service.RenewAll(ctx)
		active(t)
		switchedOn(t, true)
		g.must(g.store.SetPushDropped(ctx, g.account.ID, true))
		g.service.RenewAll(ctx)
		active(t)

		switchedOn(t, true)
		server.onSubscribe = func() { g.must(g.store.SetNotifies(ctx, g.account.ID, false)) }
		g.service.RenewAll(ctx)
		server.onSubscribe = nil
		active(t)
	})

	step("a refused restore is not asked again until push is enabled again", func(t *testing.T) {
		switchedOn(t, true)
		server.refuse(g.account.ID)
		g.service.RenewAll(ctx)
		if g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("a refused restore is on")
		}
		server.mu.Lock()
		server.refusedFor = map[model.AccountID]bool{}
		server.mu.Unlock()
		g.clock.advance(LongestWait)
		before := g.relay.subscriptionsAsked()
		g.service.RenewAll(ctx)
		if g.relay.subscriptionsAsked() != before || g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("asked again after a refusal")
		}
		g.must(g.service.Enable(ctx, g.account))
		g.relay.forgetDevices()
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
	})

	step("nothing is renewed before push.included is told", func(t *testing.T) {
		g.clean(t)
		told := newRig(t, func(r *fakeRelay) []Method { return []Method{newMailServer(r)} })
		told.must(told.store.SetNotifies(ctx, told.account.ID, true))
		told.service.SetDeviceToken(ctx, token)
		told.service.cfg.Behind.Wait()
		if !told.service.RenewAll(ctx).Deferred {
			t.Fatal("not deferred before push.included was told")
		}
		for _, c := range []struct{ included, changed bool }{{false, true}, {false, false}, {true, true}, {true, false}} {
			if changed, err := told.service.SetIncluded(ctx, c.included); err != nil || changed != c.changed {
				t.Fatalf("told %v: changed %v, %v", c.included, changed, err)
			}
		}
		if told.service.RenewAll(ctx).Deferred {
			t.Fatal("deferred after told")
		}
	})

	step("a failing restore backs off 15 minutes, doubling to twelve hours", func(t *testing.T) {
		lostDevice(t)
		cannotSubscribe()
		if !asked() {
			t.Fatal("not tried at first")
		}
		before := g.relay.subscriptionsAsked()
		if got := g.service.RenewAll(ctx); got.Deferred || g.relay.subscriptionsAsked() != before || !got.RetryAt.Equal(g.clock.Now().Add(FirstWait)) {
			t.Fatalf("tried again at once, or asked to be called again, or no retry time: %+v", got)
		}
		g.clock.advance(15 * time.Minute)
		if !asked() {
			t.Fatal("not tried after 15 minutes")
		}
		g.clock.advance(15 * time.Minute)
		if asked() {
			t.Fatal("tried 15 minutes after the second failure")
		}
		g.clock.advance(15 * time.Minute)
		if !asked() {
			t.Fatal("not tried 30 minutes after the second failure")
		}
		for range 10 {
			g.clock.advance(12 * time.Hour)
			if !asked() {
				t.Fatal("not tried")
			}
		}
		g.clock.advance(12*time.Hour - time.Second)
		if asked() {
			t.Fatal("tried before 12 hours")
		}
		g.clock.advance(time.Second)
		if !asked() {
			t.Fatal("not tried after 12 hours")
		}
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("switched off")
		}
	})

	step("a success clears the backoff", func(t *testing.T) {
		lostDevice(t)
		cannotSubscribe()
		asked()
		for range 3 {
			g.clock.advance(12 * time.Hour)
			asked()
		}
		canSubscribe()
		g.service.RenewAll(ctx)
		g.clock.advance(12 * time.Hour)
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
		g.relay.forgetDevices()
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
	})

	step("switching push off forgets its backoff, and three not-set-up answers in a row switch it off", func(t *testing.T) {
		lostDevice(t)
		cannotSubscribe()
		g.service.RenewAll(ctx)
		g.must(g.service.Disable(ctx, g.account.ID))
		if _, ok, _ := g.store.PushRetry(ctx, g.account.ID); ok {
			t.Fatal("a disabled account kept its backoff")
		}
		lostDevice(t)
		server.setDown(ErrNotSetUp)
		g.service.RenewAll(ctx)
		g.clock.advance(15 * time.Minute)
		g.service.RenewAll(ctx)
		if !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("off after two")
		}
		g.clock.advance(30 * time.Minute)
		if g.service.RenewAll(ctx).Deferred || g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatal("still on, or deferred, after three not-set-up in a row")
		}
	})

	triedAtRelay := func() bool {
		before := g.relay.requestCount()
		g.service.RenewAll(ctx)
		return g.relay.requestCount() > before
	}
	failed := func(t *testing.T, name string, fail func()) {
		t.Helper()
		switchedOn(t, true)
		g.must(g.service.Enable(ctx, g.account))
		g.relay.forgetDevices()
		fail()
		if !triedAtRelay() {
			t.Fatalf("%s: not tried at first", name)
		}
	}
	cannotMend := func(t *testing.T, name string, fail func()) {
		t.Helper()
		failed(t, name, fail)
		g.clock.advance(12 * time.Hour)
		if triedAtRelay() || g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatalf("%s: tried again, or still on", name)
		}
	}
	canMend := func(t *testing.T, name string, fail func()) {
		t.Helper()
		failed(t, name, fail)
		g.clock.advance(15 * time.Minute)
		if !triedAtRelay() || !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatalf("%s: not tried after the wait, or switched off", name)
		}
	}

	step("a failure waiting cannot mend is tried once and push is switched off", func(t *testing.T) {
		cannotMend(t, "the relay refuses the request", func() { g.relay.refuse("POST", "devices", 400, "") })
	})

	step("a failure waiting can mend is tried again after the wait and push stays on", func(t *testing.T) {
		canMend(t, "the relay is down", func() { g.relay.refuse("POST", "devices", 503, "") })
		canMend(t, "the relay times a request out", func() { g.relay.refuse("POST", "devices", 408, "") })
		canMend(t, "the relay refuses the app's token", func() { g.relay.refuse("POST", "devices", 403, "") })
		canMend(t, "the relay lost what was asked", func() { g.relay.refuse("POST", "subscriptions", 404, "") })
		g.relay.refuse("POST", "devices", 0, "")
		g.relay.refuse("POST", "subscriptions", 0, "")
	})

	step("a subscription the relay cannot make keeps the device and the working accounts' push", func(t *testing.T) {
		on(t)
		second := g.another()
		g.must(g.service.Enable(ctx, second))
		working := g.registration(g.account.ID).Subscription
		g.relay.forgetSubscription(g.registration(second.ID).Subscription)
		cannotSubscribe()
		g.service.RenewAll(ctx)
		g.clock.advance(time.Minute)
		g.service.RenewAll(ctx)
		if got := g.registration(g.account.ID).Subscription; got != working || !g.relay.subscriptions()[working] {
			t.Fatalf("the working account's push was made again: %s, was %s", got, working)
		}
		canSubscribe()
		g.clock.advance(FirstWait)
		g.service.RenewAll(ctx)
		active(t, g.account.ID, second.ID)

		switchedOn(t, true)
		g.service.RenewAll(ctx)
		active(t, g.account.ID)
	})

	held := func(t *testing.T) (*told, func()) {
		t.Helper()
		g.clean(t)
		heard := listening(g)
		g.must(g.service.Enable(ctx, g.account))
		hold := holdRenewals(server)
		release := sync.OnceFunc(func() { close(hold) })
		renewed := make(chan Renewed, 1)
		began := server.renewals()
		go func() { renewed <- g.service.RenewAll(ctx) }()
		t.Cleanup(release)
		wait.Until(t, "the renewal held", func() bool { return server.renewals() > began })
		return heard, func() { release(); wait.Recv(t, "the renewal", renewed) }
	}

	step("a token taken during a renewal is kept, and told to the relay once it ends", func(t *testing.T) {
		ownersCallsNeverTakeTheSlot(t)
		_, release := held(t)
		newToken := []byte{0xEF, 0x02}
		wait.Returns(t, "the token taken", func() { g.service.SetDeviceToken(ctx, newToken) })
		if got := g.service.currentToken(); !bytes.Equal(got, newToken) {
			t.Fatalf("the token kept: %x", got)
		}
		release()
		wait.Until(t, "the relay told the new token", func() bool { return slices.Contains(g.relay.tokens(), "ef02") })
		g.service.SetDeviceToken(ctx, token)
		g.service.cfg.Behind.Wait()
	})

	step("a wish made during a renewal is answered at once and carried out after it", func(t *testing.T) {
		heard, release := held(t)
		other := g.another()
		wait.Returns(t, "the wish answered", func() { g.service.Want(ctx, other, true) })
		if !heard.has(other.ID, StatePending, "") {
			t.Fatalf("told %+v", heard.changes)
		}
		release()
		wait.Until(t, "push on", func() bool { return heard.last(other.ID).State == StateOn })
	})

	step("an account's change made during a renewal is answered, and the work takes the account as the store has it", func(t *testing.T) {
		_, release := held(t)
		change := func(edit func(*model.Account)) model.Account {
			var after model.Account
			g.must(g.store.ChangeAccount(ctx, g.account.ID, func(a model.Account) (model.Account, error) {
				edit(&a)
				after = a
				return a, nil
			}))
			return after
		}
		moved := change(func(a *model.Account) { a.User = "someone-else" })
		wait.Returns(t, "the mailbox's change answered", func() { g.service.MailboxChanged(ctx, moved) })
		moved = change(func(a *model.Account) { a.DisplayName = "Anna Lind" })
		wait.Returns(t, "the account's change answered", func() { g.service.AccountChanged(ctx, moved) })
		for i := range 30 {
			moved = change(func(a *model.Account) { a.DisplayName = fmt.Sprintf("Anna %d", i) })
			wait.Returns(t, "the account's change answered", func() { g.service.AccountChanged(ctx, moved) })
		}
		// A change by another path, never told to push, is the account the queued work takes.
		change(func(a *model.Account) { a.DisplayName = "Elsewhere" })
		release()
		g.service.cfg.Behind.Wait()
		if r := g.registration(g.account.ID); r.Account.User != "someone-else" || r.Account.DisplayName != "Elsewhere" {
			t.Fatalf("the registration's account, as the store has it when the work runs: %+v", r.Account)
		}
	})

	step("a failed wish and a failed renewal are told, a restoring renewal too", func(t *testing.T) {
		g.clean(t)
		heard := listening(g)
		g.relay.refuse("POST", "subscriptions", 409, `{"error":"limit"}`)
		g.service.Want(ctx, g.account, true)
		wait.Until(t, "the wish ended", func() bool { return heard.last(g.account.ID).State != StatePending })
		if got := heard.last(g.account.ID); got.State != StateFailed || got.Code != CodeLimit {
			t.Fatalf("a failed wish: %+v", heard.changes)
		}
		g.relay.refuse("POST", "subscriptions", 0, "")

		lostDevice(t)
		heard = listening(g)
		g.relay.refuse("POST", "subscriptions", 409, `{"error":"limit"}`)
		g.service.RenewAll(ctx)
		if got := heard.last(g.account.ID); got.State != StateFailed || got.Code != CodeLimit {
			t.Fatalf("a failed renewal: %+v", heard.changes)
		}
		g.relay.refuse("POST", "subscriptions", 0, "")

		switchedOn(t, true)
		heard = listening(g)
		g.service.RenewAll(ctx)
		if got := heard.last(g.account.ID); got.State != StateOn {
			t.Fatalf("a restoring renewal: %+v", heard.changes)
		}
	})

	step("a wish made before the token comes waits for it and is carried out", func(t *testing.T) {
		g.clean(t)
		fresh := g.relaunched()
		var (
			mu    sync.Mutex
			saw   []StateChange
			tellf = func(c StateChange) { mu.Lock(); saw = append(saw, c); mu.Unlock() }
		)
		fresh.cfg.Told = tellf
		fresh.Want(ctx, g.account, true)
		wait.Until(t, "the wish ended", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(saw) > 0 && saw[len(saw)-1].State == StateFailed && saw[len(saw)-1].Code == CodeNoDeviceToken
		})
		fresh.SetDeviceToken(ctx, token)
		fresh.cfg.Behind.Wait()
		if !fresh.IsEnabled(ctx, g.account.ID) {
			t.Fatal("a token did not carry out the wish that waited for it")
		}
	})

	step("a wish cut by a suspension is carried out at the return", func(t *testing.T) {
		heard, release := held(t)
		g.service.Want(ctx, g.account, true)
		wait.Until(t, "the wish taking its turn", func() bool { return waitingForTheTurn(&g.service.op) > 0 })
		wait.Returns(t, "the suspension's halt", func() { _ = g.service.cfg.Behind.Halt(wait.Context(t)) })
		if got := heard.last(g.account.ID); got.State == StateFailed {
			t.Fatalf("a wish cut by a suspension is told as failed: %+v", heard.changes)
		}
		release()
		g.service.cfg.Behind.Open()
		g.service.Resume(ctx)
		g.service.cfg.Behind.Wait()
		if got := heard.last(g.account.ID); got.State != StateOn {
			t.Fatalf("the wish at the return: %+v", heard.changes)
		}
	})

	step("a renewal and a switch off, whichever comes first, leave nothing behind", func(t *testing.T) {
		m := &rewriting{entries: map[string]bool{}}
		r := newRig(t, func(*fakeRelay) []Method { return []Method{m} })
		r.service.SetDeviceToken(ctx, token)
		r.service.cfg.Behind.Wait()
		r.must(r.service.Enable(ctx, r.account))
		sub := r.registration(r.account.ID).Subscription
		m.duringRenew = func() { r.must(r.relaunched().Disable(ctx, r.account.ID)) }
		r.service.RenewIfDue(ctx, sub)
		if m.left() != 0 || len(r.registrations()) != 0 {
			t.Fatalf("after a renewal during a switch off: %d server entries, %d registrations", m.left(), len(r.registrations()))
		}
		r.must(r.service.Enable(ctx, r.account))
		sub = r.registration(r.account.ID).Subscription
		m.afterRemove = func() { r.relaunched().RenewIfDue(ctx, sub) }
		r.must(r.service.Disable(ctx, r.account.ID))
		if m.left() != 0 || len(r.registrations()) != 0 {
			t.Fatalf("after a switch off during a renewal: %d server entries, %d registrations", m.left(), len(r.registrations()))
		}

	})

	step("a failed renewal is logged once and backs off", func(t *testing.T) {
		failing := &standIn{kind: "only", offering: true, renewal: Unknown, renewCause: errRenewCause}
		f, failures, fsub := enabledLogged(t, failing)
		before := failing.count("renew")
		f.service.RenewIfDue(ctx, fsub)
		f.service.RenewIfDue(ctx, fsub)
		f.clock.advance(renewBackOff - time.Minute)
		f.service.RenewIfDue(ctx, fsub)
		if n := failing.count("renew") - before; n != 1 {
			t.Fatalf("renewed %d times within the back-off of a failed renewal", n)
		}
		f.clock.advance(2 * time.Minute)
		f.service.RenewIfDue(ctx, fsub)
		if n := failing.count("renew") - before; n != 2 || failures.Matching(errRenewCause) != 2 {
			t.Errorf("renewed %d times once the back-off had passed, %d failures logged", n, failures.Matching(errRenewCause))
		}
	})

	step("a lasting failure waits a whole period, a renewal cut short backs off and keeps the registration", func(t *testing.T) {
		for name, cause := range map[string]error{
			"sign-in":        fmt.Errorf("%w: refused", ErrSignIn),
			"no relay entry": ErrNoRelayAccess,
		} {
			lasting := &standIn{kind: "only", offering: true, renewal: Unknown, renewCause: cause}
			l, _, lsub := enabledLogged(t, lasting)
			start := lasting.count("renew")
			l.service.RenewIfDue(ctx, lsub)
			l.clock.advance(RenewEvery - time.Minute)
			l.service.RenewIfDue(ctx, lsub)
			if n := lasting.count("renew") - start; n != 1 {
				t.Fatalf("%s: renewed %d times within RenewEvery of a lasting failure", name, n)
			}
			l.clock.advance(time.Minute)
			l.service.RenewIfDue(ctx, lsub)
			if n := lasting.count("renew") - start; n != 2 {
				t.Errorf("%s: renewed %d times once RenewEvery had passed", name, n)
			}
		}
		cut := &standIn{kind: "only", offering: true, renewal: Unknown, renewCause: errRenewCause}
		c, _, csub := enabledLogged(t, cut)
		within, cancel := context.WithCancel(ctx)
		defer cancel()
		cut.mu.Lock()
		cut.renewing = func(context.Context) { cancel() }
		cut.mu.Unlock()
		start := cut.count("renew")
		c.service.RenewIfDue(within, csub)
		cut.mu.Lock()
		cut.renewing = nil
		cut.mu.Unlock()
		c.clock.advance(renewBackOff + time.Minute)
		c.service.RenewIfDue(ctx, csub)
		if _, still, err := c.service.Registration(ctx, csub); cut.count("renew")-start != 2 || err != nil || !still {
			t.Errorf("a renewal cut short did not back off, or removed the registration")
		}
	})
}
