// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"errors"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// A repair that waited for the operation while the owner switched push off makes nothing: the
// owner's off stands.
func TestEvidenceDoesNotRemakePushTheOwnerSwitchedOff(t *testing.T) {
	g, server, _ := missedRig(t)
	stale := g.service.registrationsOf(ctx, g.account.ID)[0]
	// The relay forgot the device, so it refuses the unsubscribe; push is off here all the same.
	_ = g.service.Disable(ctx, g.account.ID)
	g.must(g.store.SetNotifies(ctx, g.account.ID, false))
	g.service.acquire(ctx)
	g.service.repairFromEvidence(ctx, stale)
	g.service.release()
	expectActive(t, g, server, nil)
}

// Closing the service ends a check mail started at once, however long its servers take: an
// engine closing in the background never waits on push.
func TestCloseEndsAnEvidenceCheckAtOnce(t *testing.T) {
	g, refresh, server, _ := pushedRig(t)
	inbox := refresh.inbox[g.account.ID]
	g.clock.advance(time.Minute)
	if _, err := g.store.UpsertMessages(ctx, inbox, []model.MessageRow{g.mailAt(100, "no push came")}); err != nil {
		t.Fatal(err)
	}
	g.clock.advance(10 * time.Minute)
	server.mu.Lock()
	server.renewHold = make(chan struct{})
	server.mu.Unlock()
	before := server.renewals()
	g.service.MailAdded(g.account.ID, inbox, 1)
	wait.Until(t, "the check renewing", func() bool { return server.renewals() > before })
	wait.Returns(t, "close", g.service.Close)
}

// The owner switching notifications off while push is being set up again for the account ends
// with push off.
func TestRestoreUndoneWhenTheSwitchWentOffMeanwhile(t *testing.T) {
	g, server := switchedOn(t, true)
	server.onSubscribe = func() { g.must(g.store.SetNotifies(ctx, g.account.ID, false)) }
	g.service.RenewAll(ctx)
	expectActive(t, g, server, nil)
}

// An App Attest assertion that fails on this device keeps the relay device: the accounts whose
// push works are left as they are.
func TestALocalAttestFailureKeepsTheDevice(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	second := g.another()
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, second))
	working := g.registration(g.account.ID).Subscription
	g.relay.forgetSubscription(g.registration(second.ID).Subscription)
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.server_unavailable]"))
	g.service.RenewAll(ctx)
	g.clock.advance(time.Minute)
	g.service.RenewAll(ctx)
	if got := g.registration(g.account.ID).Subscription; got != working || !g.relay.subscriptions()[working] {
		t.Fatalf("the working account's push was made again: %s, was %s", got, working)
	}
	g.attester.FailAsserts(nil)
	g.clock.advance(FirstWait)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID, second.ID})
}

// An addressed account whose relay subscription cannot be joined again for a passing reason waits
// like any other before the next try.
func TestRejoinBacksOffAfterAPassingFailure(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetSubscription(g.registration(g.account.ID).Subscription)
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.server_unavailable]"))
	g.service.RenewAll(ctx)
	before := g.attester.Asserted()
	g.service.RenewAll(ctx)
	if g.attester.Asserted() != before {
		t.Fatal("tried again at once")
	}
}

// Before this launch's token an account that wants push is waiting: renewal asks to be called
// again.
func TestRenewBeforeTheTokenIsDeferredWhenAnAccountWantsPush(t *testing.T) {
	g, _ := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.include(true)
	if !g.service.RenewAll(ctx).Deferred {
		t.Fatal("not deferred")
	}
}

// Renewal says when the first account waiting after a passing failure may be tried again.
func TestRenewSaysWhenTheNextTryIsDue(t *testing.T) {
	g, _ := lostWithAttestFailing(t)
	g.service.RenewAll(ctx)
	got := g.service.RenewAll(ctx).RetryAt
	if want := g.clock.Now().Add(FirstWait); !got.Equal(want) {
		t.Fatalf("retry at %v, want %v", got, want)
	}
}

// Mail looked at by an earlier check is no evidence again: after a check, only newer mail is.
func TestMailAlreadyCheckedIsNoEvidenceAgain(t *testing.T) {
	g, _, inbox := missedRig(t)
	g.clock.advance(10 * time.Minute)
	if !g.service.evidence(ctx, g.account.ID, inbox) {
		t.Fatal("not checked")
	}
	g.clock.advance(EvidenceEvery)
	if g.service.evidence(ctx, g.account.ID, inbox) {
		t.Fatal("the same mail checked again")
	}
}

// A check that finds push working takes nothing the owner's actions wait for.
func TestEvidenceOnWorkingPushTakesNoLock(t *testing.T) {
	g, refresh, _, _ := pushedRig(t)
	inbox := refresh.inbox[g.account.ID]
	g.clock.advance(time.Minute)
	if _, err := g.store.UpsertMessages(ctx, inbox, []model.MessageRow{g.mailAt(100, "no push came")}); err != nil {
		t.Fatal(err)
	}
	g.clock.advance(10 * time.Minute)
	g.service.acquire(ctx)
	defer g.service.release()
	wait.Returns(t, "a check of working push", func() { g.service.evidence(ctx, g.account.ID, inbox) })
}

// An account whose push address was dropped is not set up again another way.
func TestRestoreLeavesADroppedAddressAlone(t *testing.T) {
	g, server := switchedOn(t, true)
	g.must(g.store.SetPushDropped(ctx, g.account.ID, true))
	g.service.RenewAll(ctx)
	expectActive(t, g, server, nil)
}
