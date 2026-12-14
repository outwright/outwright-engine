// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// switchedOn is the rig's account with its Notifications switch on and push included as given,
// push itself not on, this launch's token handed over.
func switchedOn(t *testing.T, included bool) (*rig, *mailServer) {
	t.Helper()
	g, server := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.must(g.service.SetIncluded(ctx, included))
	g.service.SetDeviceToken(ctx, token)
	return g, server
}

// An account whose Notifications switch is on, where push is included and offered, gets push set up
// by renewal without the owner doing anything.
func TestRenewRestoresASwitchedOnAccountWithoutPush(t *testing.T) {
	g, server := switchedOn(t, true)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// Where push is not included (or the app never said), nothing is set up.
func TestRenewRestoresNothingWherePushIsNotIncluded(t *testing.T) {
	g, server := switchedOn(t, false)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, nil)
	g2, server2 := jmapRig(t)
	g2.must(g2.store.SetNotifies(ctx, g2.account.ID, true))
	g2.service.SetDeviceToken(ctx, token)
	g2.service.RenewAll(ctx)
	expectActive(t, g2, server2, nil)
}

// An account whose switch is off is left alone.
func TestRenewRestoresNothingForASwitchedOffAccount(t *testing.T) {
	g, server := switchedOn(t, true)
	g.must(g.store.SetNotifies(ctx, g.account.ID, false))
	g.service.RenewAll(ctx)
	expectActive(t, g, server, nil)
}

// Without this launch's token nothing can be set up: renewal asks to be called again once it came.
func TestRenewRestoresNothingWithoutThisLaunchsToken(t *testing.T) {
	g, server := switchedOn(t, true)
	fresh := g.relaunched()
	if !fresh.RenewAll(ctx).Deferred {
		t.Fatal("not deferred")
	}
	expectActive(t, g, server, nil)
}

// A mail server that refuses push leaves the account off, and renewal does not ask it again until
// the owner switches push on; after that a loss is made again as ever.
func TestRestoreRefusedStaysOffUntilTheOwnerSwitchesItOn(t *testing.T) {
	g, server := switchedOn(t, true)
	server.refuse(g.account.ID)
	g.service.RenewAll(ctx)
	if g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("on")
	}
	server.mu.Lock()
	server.refusedFor = map[model.AccountID]bool{}
	server.mu.Unlock()
	g.clock.advance(LongestWait)
	before := g.attester.Asserted()
	g.service.RenewAll(ctx)
	if g.attester.Asserted() != before || g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("asked again")
	}
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// Push included later (Plus bought) brings push to the switched-on accounts at the next renewal.
func TestRestoreOnceIncluded(t *testing.T) {
	g, server := switchedOn(t, false)
	g.service.RenewAll(ctx)
	g.must(g.service.SetIncluded(ctx, true))
	g.clock.advance(time.Minute)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// Before the app has told whether push is included (the update's first launch), a switched-on
// account may still be one push is set up for: renewal asks to be called again. Told it is not,
// nothing waits.
func TestRestoreWaitsUntilPushIncludedIsTold(t *testing.T) {
	g, _ := jmapRig(t)
	g.must(g.store.SetNotifies(ctx, g.account.ID, true))
	g.service.SetDeviceToken(ctx, token)
	if !g.service.RenewAll(ctx).Deferred {
		t.Fatal("not deferred before push.included was told")
	}
	g.must(g.service.SetIncluded(ctx, false))
	if g.service.RenewAll(ctx).Deferred {
		t.Fatal("deferred after told not included")
	}
}
