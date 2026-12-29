// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/services/fault"
)

// What push makes of a failure: the journal's code of one a renewal met, the fault of ours told
// when our relay refuses the app's token or fails, and the refusals and codes of push's errors.
func TestPushFaults(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.service.cfg.Behind.Wait()
	wanted := func(t *testing.T) {
		t.Helper()
		g.clean(t)
		g.must(g.store.SetNotifies(ctx, g.account.ID, true))
		g.include(true)
	}
	// offThenRenew is an account switched on and off again, whose next renewal restores it.
	offThenRenew := func(t *testing.T) {
		t.Helper()
		wanted(t)
		g.must(g.service.Enable(ctx, g.account))
		g.must(g.service.Disable(ctx, g.account.ID))
	}

	if !t.Run("a renewal's failure is journaled by its cause and logged once, and waiting for the token is no failure", func(t *testing.T) {
		o, osrv, j, w := observedRig(t)
		o.service.SetDeviceToken(ctx, token)
		o.service.cfg.Behind.Wait()
		o.must(o.service.Enable(ctx, o.account))
		o.relay.forgetDevices()
		o.relay.refuse("POST", "subscriptions", 503, "")
		o.service.RenewAll(ctx)
		if codes := pushCodes(t, j, o.account.ID); len(codes) != 1 || codes[0] != "renew.relay.503" || w.named(o.account.ID) != 1 {
			t.Fatalf("journaled %v, logged %d", codes, w.named(o.account.ID))
		}
		o.relay.refuse("POST", "subscriptions", 0, "")
		o.clock.advance(FirstWait)
		osrv.setDown(ErrNotSetUp)
		o.relay.forgetDevices()
		o.service.RenewAll(ctx)
		if codes := pushCodes(t, j, o.account.ID); len(codes) != 2 || codes[1] != "renew.not_set_up" {
			t.Fatalf("journaled %v", codes)
		}

		w2, _, j2, wl := observedRig(t)
		w2.must(w2.store.SetNotifies(ctx, w2.account.ID, true))
		w2.include(true)
		w2.service.RenewAll(ctx)
		if codes := pushCodes(t, j2, w2.account.ID); len(codes) != 0 || wl.named(w2.account.ID) != 0 {
			t.Fatalf("waiting for the token journaled %v", codes)
		}
	}) {
		return
	}

	if !t.Run("a fault of our relay is a code and a fault of its own, told once an hour, and the user's side tells none", func(t *testing.T) {
		enable := func() error { return g.service.Enable(ctx, g.account) }
		// Our relay refusing the app's token: not the mail server's refusal.
		wanted(t)
		g.relay.forgetDevices()
		g.relay.refuse("POST", "devices", 403, "")
		err := enable()
		if got := Code(err); got != CodeRelayRefused {
			t.Fatalf("a relay refusing the token: code %q (%v)", got, err)
		}
		if got := g.faultsTold(); !slices.Equal(got, []string{"push.relay.refused"}) {
			t.Fatalf("told %v", got)
		}
		_ = enable()
		if got := g.faultsTold(); len(got) != 0 {
			t.Fatalf("a second within the hour told %v", got)
		}
		g.clock.advance(fault.Every)
		_ = enable()
		if got := g.faultsTold(); !slices.Equal(got, []string{"push.relay.refused"}) {
			t.Fatalf("after the hour told %v", got)
		}
		// The renewal's own try, in the background.
		g.relay.refuse("POST", "devices", 0, "")
		offThenRenew(t)
		g.relay.forgetDevices()
		g.relay.refuse("POST", "devices", 403, "")
		g.clock.advance(fault.Every)
		g.service.RenewAll(ctx)
		if got := g.faultsTold(); !slices.Equal(got, []string{"push.relay.refused"}) {
			t.Fatalf("a renewal told %v", got)
		}
		// Our relay failing: 5xx, or an answer that is not its protocol.
		for name, answer := range map[string]struct {
			status int
			body   string
		}{"503": {503, ""}, "malformed": {201, "not json"}} {
			wanted(t)
			g.relay.forgetDevices()
			g.relay.refuse("POST", "devices", answer.status, answer.body)
			g.clock.advance(fault.Every)
			err := enable()
			if got := Code(err); got != CodeRelayFailed {
				t.Errorf("%s: code %q (%v)", name, got, err)
			}
			if got := g.faultsTold(); !slices.Equal(got, []string{"push.relay.server"}) {
				t.Errorf("%s: told %v", name, got)
			}
		}
		// The renewal keeps its backoff: not refused for good.
		g.relay.refuse("POST", "devices", 0, "")
		offThenRenew(t)
		g.relay.forgetDevices()
		g.relay.refuse("POST", "devices", 503, "")
		g.clock.advance(fault.Every)
		g.service.RenewAll(ctx)
		if got := g.faultsTold(); !slices.Equal(got, []string{"push.relay.server"}) {
			t.Errorf("a renewal against a failing relay told %v", got)
		}
		if g.service.due(ctx, g.account.ID) {
			t.Error("renewal tried again at once")
		}
		g.clock.advance(FirstWait * 4)
		if !g.service.due(ctx, g.account.ID) {
			t.Error("renewal is refused for good")
		}
		// A method that found a fault of ours (Graph's 400, a 403) has it told, its code its own.
		wanted(t)
		g.clock.advance(fault.Every)
		server.setDown(Faulted(ErrServerRefused, "graph.forbidden", "graph push: forbidden", ""))
		if err := enable(); !errors.Is(err, ErrServerRefused) || Code(err) != CodeRefused {
			t.Errorf("a faulted refusal keeps its class: %v", err)
		}
		if got := g.faultsTold(); !slices.Equal(got, []string{"graph.forbidden"}) {
			t.Errorf("a method's fault told %v", got)
		}
		wanted(t)
		g.clock.advance(fault.Every)
		server.setDown(Faulted(ErrMailServer, "graph.request", "graph push: status 400", CodeProviderRefused))
		if err := enable(); Code(err) != CodeProviderRefused {
			t.Errorf("a faulted 400's code: %v", err)
		}
		if got := g.faultsTold(); !slices.Equal(got, []string{"graph.request"}) {
			t.Errorf("a method's fault told %v", got)
		}
		server.setDown(nil)
		// The user's side: no fault.
		for name, fail := range map[string]func(){
			"the subscription limit": func() { g.relay.refuse("POST", "devices", 409, "") },
			"a rate limit":           func() { g.relay.refuse("POST", "devices", 429, "") },
			"a timeout":              func() { g.relay.refuse("POST", "devices", 408, "") },
		} {
			g.relay.refuse("POST", "devices", 0, "")
			wanted(t)
			g.relay.forgetDevices()
			g.clock.advance(fault.Every)
			fail()
			_ = enable()
			if got := g.faultsTold(); len(got) != 0 {
				t.Errorf("%s told %v", name, got)
			}
		}
	}) {
		return
	}

	if !t.Run("push's errors are refusals or passing, and name their code", func(t *testing.T) {
		refused := []error{relay.ErrLimit, relay.ErrRefused, ErrJMAP, ErrNoDeviceToken, ErrUnsupported, ErrServerRefused, ErrNotSetUp, ErrUnknownAddress,
			&relay.HTTPError{Status: 400}, &relay.HTTPError{Status: 404}}
		passing := []error{relay.ErrTransport, relay.ErrTimeout, relay.ErrRateLimited, relay.ErrMalformed, relay.ErrNotSent, ErrStorage, ErrMailServer,
			&relay.HTTPError{Status: 408}, &relay.HTTPError{Status: 503}, context.Canceled, nil}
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
		for err, code := range map[error]string{ErrNoDeviceToken: CodeNoDeviceToken, ErrUnsupported: CodeUnsupported, relay.ErrLimit: CodeLimit,
			ErrNotSetUp: CodeNotSetUp, ErrUnknownAddress: CodeUnknownAddress, ErrJMAP: CodeRefused, &relay.HTTPError{Status: 403}: CodeRefused,
			relay.ErrTransport: "", ErrStorage: "", relay.ErrTimeout: "", relay.ErrNotSent: ""} {
			if got := Code(err); got != code {
				t.Errorf("%v: %q, want %q", err, got, code)
			}
		}
		// A request refused before it was sent is no answer of our relay's: no fault.
		if kind, _, ok := relayFault(relay.ErrNotSent); ok {
			t.Errorf("a request not sent is a fault of the relay's: %s", kind)
		}
	}) {
		return
	}
}
