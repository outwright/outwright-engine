// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"errors"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// lostWithAttestFailing is push on for the rig's account, the relay having lost the device, and
// every App Attest assertion failing: push cannot be made again until the test lets it.
func lostWithAttestFailing(t *testing.T) (*rig, *mailServer) {
	t.Helper()
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.server_unavailable]"))
	return g, server
}

// tried is whether a RenewAll tried to make push again (asked App Attest for an assertion).
func tried(g *rig) bool {
	before := g.attester.Asserted()
	g.service.RenewAll(ctx)
	return g.attester.Asserted() > before
}

// After a passing failure the account is not tried again before 15 minutes, then 30, and a
// renewal waiting out the wait does not ask to be called again sooner.
func TestRestoreBacksOffAfterAPassingFailure(t *testing.T) {
	g, _ := lostWithAttestFailing(t)
	if !tried(g) {
		t.Fatal("not tried at first")
	}
	before := g.attester.Asserted()
	if g.service.RenewAll(ctx).Deferred || g.attester.Asserted() != before {
		t.Fatal("tried again at once, or asked to be called again")
	}
	g.clock.advance(15 * time.Minute)
	if !tried(g) {
		t.Fatal("not tried after 15 minutes")
	}
	g.clock.advance(15 * time.Minute)
	if tried(g) {
		t.Fatal("tried 15 minutes after the second failure")
	}
	g.clock.advance(15 * time.Minute)
	if !tried(g) {
		t.Fatal("not tried 30 minutes after the second failure")
	}
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("switched off")
	}
}

// The wait never grows past 12 hours, however long the failures go on.
func TestRestoreBackoffIsCappedAtTwelveHours(t *testing.T) {
	g, _ := lostWithAttestFailing(t)
	for range 10 {
		if !tried(g) {
			t.Fatal("not tried")
		}
		g.clock.advance(12 * time.Hour)
	}
	g.clock.advance(-time.Second)
	if tried(g) {
		t.Fatal("tried before 12 hours")
	}
	g.clock.advance(time.Second)
	if !tried(g) {
		t.Fatal("not tried after 12 hours")
	}
}

// A mail server that takes the setup and never proves itself is passing twice and a lasting no the
// third time in a row: push goes off and is not tried again.
func TestThirdNotSetUpInARowSwitchesOff(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	server.setDown(ErrNotSetUp)
	g.service.RenewAll(ctx)
	g.clock.advance(15 * time.Minute)
	g.service.RenewAll(ctx)
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("off after two")
	}
	g.clock.advance(30 * time.Minute)
	if g.service.RenewAll(ctx).Deferred {
		t.Fatal("deferred after the third")
	}
	if g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("still on after three")
	}
}

// A success forgets the failures before it: the next loss is made again at once.
func TestSuccessClearsTheBackoff(t *testing.T) {
	g, server := lostWithAttestFailing(t)
	g.service.RenewAll(ctx)
	g.clock.advance(15 * time.Minute)
	g.attester.FailAsserts(nil)
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
	g.relay.forgetDevices()
	g.service.RenewAll(ctx)
	expectActive(t, g, server, []model.AccountID{g.account.ID})
}

// Push switched off by the owner forgets what renewal kept of its failures.
func TestDisableForgetsTheBackoff(t *testing.T) {
	g, _ := lostWithAttestFailing(t)
	g.service.RenewAll(ctx)
	g.must(g.service.Disable(ctx, g.account.ID))
	if _, ok, _ := g.store.PushRetry(ctx, g.account.ID); ok {
		t.Fatal("kept")
	}
}

// lostWith is push on for the rig's account, the relay having lost the device, and fail set up to
// make every new try fail its way.
func lostWith(t *testing.T, fail func(g *rig)) *rig {
	t.Helper()
	g, _ := switchedOn(t, true)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetDevices()
	fail(g)
	return g
}

// triedAtRelay is whether a RenewAll asked the relay anything (a try to make push again).
func triedAtRelay(g *rig) bool {
	before := g.relay.requestCount()
	g.service.RenewAll(ctx)
	return g.relay.requestCount() > before
}

// A failure no wait can mend (App Attest not offered here, the relay refusing the attestation of
// a fresh key or the request itself, a failure nobody knows) is not tried again on a schedule: it
// is kept as refused, and push is off for the account.
func TestAFailureWaitingCannotMendIsNotTriedAgain(t *testing.T) {
	cases := map[string]func(g *rig){
		"App Attest not offered": func(g *rig) {
			g.attester.FailAttests(errors.New("the attestation failed [attest.attest.feature_unsupported]"))
		},
		"the relay refuses the attestation": func(g *rig) { g.relay.refuse("POST", "devices", 403, "") },
		"the relay refuses the request":     func(g *rig) { g.relay.refuse("POST", "devices", 400, "") },
		"a failure with no code": func(g *rig) {
			g.attester.FailAttests(errors.New("the attestation failed"))
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			g := lostWith(t, fail)
			if !triedAtRelay(g) {
				t.Fatal("not tried at first")
			}
			g.clock.advance(12 * time.Hour)
			if triedAtRelay(g) {
				t.Fatal("tried again")
			}
			if g.service.IsEnabled(ctx, g.account.ID) {
				t.Fatal("push still on")
			}
		})
	}
}

// A failure a wait can mend (the relay down, busy or not answering, Apple's App Attest server
// unavailable or not answering) is tried again after the wait, and push stays on meanwhile.
func TestAFailureWaitingCanMendIsTriedAgain(t *testing.T) {
	cases := map[string]func(g *rig){
		"the relay is down": func(g *rig) { g.relay.refuse("POST", "devices", 503, "") },
		"the relay times a request out": func(g *rig) {
			g.relay.refuse("POST", "devices", 408, "")
		},
		"Apple's server is unavailable": func(g *rig) {
			g.attester.FailAttests(errors.New("the attestation failed [attest.attest.server_unavailable]"))
		},
		"App Attest does not answer": func(g *rig) {
			g.attester.FailAttests(errors.New("no answer [attest.attest.timeout]"))
		},
		"the relay has lost what it was asked about": func(g *rig) {
			g.relay.refuse("POST", "subscriptions", 404, "")
		},
	}
	for name, fail := range cases {
		t.Run(name, func(t *testing.T) {
			g := lostWith(t, fail)
			if !triedAtRelay(g) {
				t.Fatal("not tried at first")
			}
			g.clock.advance(15 * time.Minute)
			if !triedAtRelay(g) {
				t.Fatal("not tried after the wait")
			}
			if !g.service.IsEnabled(ctx, g.account.ID) {
				t.Fatal("push switched off")
			}
		})
	}
}
