// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// standIn is a method that offers push or not, and when asked makes a handle of its own name.
type standIn struct {
	kind     string
	offering bool
	failing  error
	guide    *url.URL

	mu         sync.Mutex
	subscribed []string
	offerAsks  int
	calls      map[string]int
	// relayAnswers is the status of a relay call with the access each step was given, by step.
	relayAnswers map[string]int
}

func (m *standIn) Kind() string                                       { return m.kind }
func (m *standIn) SetupGuide(context.Context, model.Account) *url.URL { return m.guide }

func (m *standIn) Offers(context.Context, model.Account) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.offerAsks++
	return m.offering
}

func (m *standIn) Subscribe(ctx context.Context, s Setup) (string, error) {
	if m.failing != nil {
		return "", m.failing
	}
	m.mu.Lock()
	m.subscribed = append(m.subscribed, s.Subscription.ID)
	m.mu.Unlock()
	m.ask(ctx, s.Relay, "subscribe")
	return "handle-" + m.kind, nil
}

func (m *standIn) Renew(ctx context.Context, _ string, _ model.Account, _ time.Time, r *RelayAccess) Renewal {
	m.ask(ctx, r, "renew")
	return Kept
}

func (m *standIn) Remove(ctx context.Context, _ string, _ model.Account, r *RelayAccess) error {
	m.ask(ctx, r, "remove")
	return nil
}

func (m *standIn) count(step string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[step]
}

// ask asks the relay for the subscription's pending body, as its own device.
func (m *standIn) ask(ctx context.Context, r *RelayAccess, step string) {
	status := -1
	if r != nil {
		if s, _, err := r.Call(ctx, "GET", "subscriptions/"+r.Subscription.ID+"/pending", nil); err == nil {
			status = s
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.calls == nil {
		m.calls, m.relayAnswers = map[string]int{}, map[string]int{}
	}
	m.calls[step]++
	m.relayAnswers[step] = status
}

func methodsRig(t *testing.T, methods ...Method) *rig {
	g := newRig(t, func(*fakeRelay) []Method { return methods })
	g.service.SetDeviceToken(ctx, []byte{1})
	return g
}

func TestFirstOfferingMethodIsUsed(t *testing.T) {
	refusing := &standIn{kind: "first"}
	offering := &standIn{kind: "second", offering: true}
	g := methodsRig(t, refusing, offering)
	if !g.service.OffersPush(ctx, g.account) {
		t.Fatal("not offered")
	}
	g.must(g.service.Enable(ctx, g.account))
	r := g.registration(g.account.ID)
	if r.Method != "second" || r.Handle != "handle-second" || len(refusing.subscribed) != 0 ||
		len(offering.subscribed) != 1 || offering.subscribed[0] != r.Subscription {
		t.Fatalf("registration %+v", r)
	}
}

func TestAMethodGetsRelayAccessForItsOwnSubscription(t *testing.T) {
	only := &standIn{kind: "only", offering: true}
	g := methodsRig(t, only)
	g.must(g.service.Enable(ctx, g.account))
	g.service.RenewAll(ctx)
	g.must(g.service.Disable(ctx, g.account.ID))
	// The relay subscription is still there for every step, removal included.
	if want := map[string]int{"subscribe": 204, "renew": 204, "remove": 204}; !maps.Equal(only.relayAnswers, want) {
		t.Fatalf("answers %v", only.relayAnswers)
	}
}

// A server none of the methods offers push for is answered so before any device token is wanted:
// the app turns local notices on at once, with no wait for APNs.
func TestNoMethodOffersIsSaidWithoutADeviceToken(t *testing.T) {
	g := newRig(t, func(*fakeRelay) []Method { return []Method{&standIn{kind: "first"}} })
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("enable without a token where no method offers push: %v, want ErrUnsupported", err)
	}
}

func TestNoMethodOffersMeansNoPush(t *testing.T) {
	g := methodsRig(t, &standIn{kind: "first"})
	if g.service.OffersPush(ctx, g.account) {
		t.Fatal("offered")
	}
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	if len(g.registrations()) != 0 {
		t.Fatal("registered")
	}
}

func TestDisableRemovesThroughTheRegistrationsMethod(t *testing.T) {
	only := &standIn{kind: "only", offering: true}
	g := methodsRig(t, only)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	if len(g.registrations()) != 0 || only.count("remove") != 1 {
		t.Fatal("not removed through the method")
	}
}

func TestGuideComesFromTheMethodTriedWithoutAskingAgain(t *testing.T) {
	guide, _ := url.Parse("https://example.org/guide")
	failing := &standIn{kind: "guided", offering: true, failing: ErrNotSetUp, guide: guide}
	g := methodsRig(t, failing)
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("got %v", err)
	}
	asked := failing.offerAsks
	if got := g.service.SetupGuide(ctx, g.account); got == nil || got.String() != guide.String() {
		t.Fatalf("guide %v", got)
	}
	if failing.offerAsks != asked {
		t.Fatal("asked the servers again")
	}
}

// A registration of a method this build lacks is kept by renewals (nothing can renew it) and
// removed by a disable, which says so.
func TestARegistrationOfAMissingMethodIsKept(t *testing.T) {
	only := &standIn{kind: "only", offering: true}
	g := methodsRig(t, only)
	g.must(g.service.Enable(ctx, g.account))
	without := New(Config{Relay: g.relay.client(), Attest: g.attester, Store: g.store, Secrets: g.secrets, Timing: g.timing, Now: g.clock.Now})
	without.SetDeviceToken(ctx, []byte{1})
	without.RenewAll(ctx)
	if !without.IsEnabled(ctx, g.account.ID) {
		t.Fatal("dropped")
	}
	if err := without.Disable(ctx, g.account.ID); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
	if without.IsEnabled(ctx, g.account.ID) || len(g.relay.subscriptions()) != 0 {
		t.Fatal("left behind")
	}
}
