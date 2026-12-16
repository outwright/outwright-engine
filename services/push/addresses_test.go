// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
)

// addressedStandIn is an addressed method that hands out one address and checks as told.
type addressedStandIn struct {
	address Address

	mu         sync.Mutex
	checkFails error
	renewal    Renewal
	joinable   bool
	subscribed []string
	issued     int
	joined     int
	removed    []string
}

func newAddressed() *addressedStandIn {
	u, _ := url.Parse("https://push.example.org/v1/channels/channel-1/plain")
	return &addressedStandIn{address: Address{Handle: "channel-1", URL: u}, joinable: true}
}

func (m *addressedStandIn) set(f func(*addressedStandIn)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f(m)
}

func (m *addressedStandIn) Kind() string                                       { return "addressed" }
func (m *addressedStandIn) SetupGuide(context.Context, model.Account) *url.URL { return nil }
func (m *addressedStandIn) Offers(context.Context, model.Account) bool         { return true }

func (m *addressedStandIn) Recognizes(u *url.URL, _ *url.URL) bool {
	return u.Host == "push.example.org" && len(u.Path) > 6 && u.Path[len(u.Path)-6:] == "/plain"
}

func (m *addressedStandIn) Issue(context.Context, *RelayAccess) (Address, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.issued++
	return m.address, nil
}

func (m *addressedStandIn) Join(_ context.Context, u *url.URL, _ *RelayAccess) (*Address, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.joined++
	if u.String() == m.address.URL.String() && m.joinable {
		a := m.address
		return &a, nil
	}
	return nil, nil
}

func (m *addressedStandIn) Subscribe(_ context.Context, s Setup) (string, error) {
	if s.Address == nil {
		return "", ErrUnsupported
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.checkFails != nil {
		return "", m.checkFails
	}
	m.subscribed = append(m.subscribed, s.Subscription.ID)
	return s.Address.Handle, nil
}

func (m *addressedStandIn) Renew(context.Context, string, model.Account, time.Time, *RelayAccess) Renewal {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.renewal
}

func (m *addressedStandIn) Remove(_ context.Context, handle string, _ model.Account, _ *RelayAccess) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed = append(m.removed, handle)
	return nil
}

// automaticStandIn is an automatic method that offers push, as Dovecot's or JMAP's does.
type automaticStandIn struct {
	mu      sync.Mutex
	removed int
}

func (m *automaticStandIn) Kind() string                                       { return "automatic" }
func (m *automaticStandIn) SetupGuide(context.Context, model.Account) *url.URL { return nil }
func (m *automaticStandIn) Offers(context.Context, model.Account) bool         { return true }
func (m *automaticStandIn) Subscribe(context.Context, Setup) (string, error)   { return "auto", nil }
func (m *automaticStandIn) Renew(context.Context, string, model.Account, time.Time, *RelayAccess) Renewal {
	return Kept
}

func (m *automaticStandIn) Remove(context.Context, string, model.Account, *RelayAccess) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removed++
	return nil
}

func addressRig(t *testing.T, m *addressedStandIn, also ...Method) *rig {
	return methodsRig(t, append(also, m)...)
}

func (g *rig) address(s *Service) string {
	if u := s.Address(ctx, g.account.ID); u != nil {
		return u.String()
	}
	return ""
}

func TestIssueKeepsAddressAcrossRelaunch(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	u, err := g.service.IssueAddress(ctx, g.account, nil)
	if err != nil || u.String() != m.address.URL.String() {
		t.Fatalf("%v %v", u, err)
	}
	again := g.relaunched()
	again.SetDeviceToken(ctx, []byte{1})
	if g.address(again) != u.String() {
		t.Fatal("lost across a relaunch")
	}
	if u2, err := again.IssueAddress(ctx, g.account, nil); err != nil || u2.String() != u.String() {
		t.Fatalf("%v %v", u2, err)
	}
	if len(g.relay.subscriptions()) != 1 || m.issued != 1 {
		t.Fatal("issued twice")
	}
}

func TestEnableWithIssuedAddressRunsCheck(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	u, _ := g.service.IssueAddress(ctx, g.account, nil)
	if !g.service.OffersPush(ctx, g.account) {
		t.Fatal("not offered")
	}
	g.must(g.service.Enable(ctx, g.account))
	r := g.registration(g.account.ID)
	if r.Address != u.String() || r.Handle != m.address.Handle || len(m.subscribed) != 1 || m.subscribed[0] != r.Subscription {
		t.Fatalf("registration %+v", r)
	}
	if subs := g.relay.subscriptions(); len(subs) != 1 || !subs[r.Subscription] {
		t.Fatalf("relay %v", subs)
	}
	if g.address(g.service) != u.String() {
		t.Fatal("address lost")
	}
}

func TestFailedCheckKeepsAddress(t *testing.T) {
	m := newAddressed()
	m.checkFails = ErrNotSetUp
	g := addressRig(t, m)
	u, _ := g.service.IssueAddress(ctx, g.account, nil)
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("got %v", err)
	}
	if g.service.IsEnabled(ctx, g.account.ID) || g.address(g.service) != u.String() || len(g.relay.subscriptions()) != 1 {
		t.Fatal("the address went with the failed check")
	}
	m.set(func(m *addressedStandIn) { m.checkFails = nil })
	g.must(g.service.Enable(ctx, g.account))
	if !g.service.IsEnabled(ctx, g.account.ID) || len(g.relay.subscriptions()) != 1 {
		t.Fatal("not on")
	}
}

func TestJoinUnknownAddressFails(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	other, _ := url.Parse("https://push.example.org/v1/channels/other/plain")
	if _, err := g.service.IssueAddress(ctx, g.account, other); !errors.Is(err, ErrUnknownAddress) {
		t.Fatalf("got %v", err)
	}
	if g.address(g.service) != "" || len(g.relay.subscriptions()) != 0 {
		t.Fatal("left behind")
	}
}

func TestJoiningUsesTheGivenAddress(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	u, err := g.service.IssueAddress(ctx, g.account, m.address.URL)
	if err != nil || u.String() != m.address.URL.String() || m.joined != 1 || m.issued != 0 {
		t.Fatalf("%v %v joined %d issued %d", u, err, m.joined, m.issued)
	}
}

func TestRemoveAddressEndsIssued(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.RemoveAddress(ctx, g.account.ID))
	if len(m.removed) != 1 || m.removed[0] != m.address.Handle || len(g.relay.subscriptions()) != 0 ||
		g.address(g.service) != "" || g.service.OffersPush(ctx, g.account) {
		t.Fatal("not ended")
	}
}

func TestRemoveAddressEndsRegistered(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.RemoveAddress(ctx, g.account.ID))
	if g.service.IsEnabled(ctx, g.account.ID) || len(g.relay.subscriptions()) != 0 || g.address(g.service) != "" {
		t.Fatal("not ended")
	}
}

func TestDisableEndsAddress(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Disable(ctx, g.account.ID))
	if g.address(g.service) != "" || len(g.relay.subscriptions()) != 0 {
		t.Fatal("not ended")
	}
}

func TestRenewGoneSwitchesOff(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	m.set(func(m *addressedStandIn) { m.renewal = Gone })
	g.service.RenewAll(ctx)
	if g.service.IsEnabled(ctx, g.account.ID) || g.address(g.service) != "" || len(m.subscribed) != 1 || m.issued != 1 {
		t.Fatal("not switched off, or made again")
	}
}

func TestRelayLostRejoins(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	old := g.registration(g.account.ID).Subscription
	g.relay.forgetSubscription(old)
	g.service.RenewAll(ctx)
	now := g.registration(g.account.ID)
	if now.Subscription == old || now.Address != m.address.URL.String() || m.joined != 1 || !g.relay.subscriptions()[now.Subscription] {
		t.Fatalf("now %+v", now)
	}
}

// An App Attest failure while an addressed registration joins its address again is passing: the
// address and push stay, and a later renewal joins it.
func TestAttestFailureWhileRejoiningKeepsTheAddress(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetSubscription(g.registration(g.account.ID).Subscription)
	g.attester.FailAsserts(errors.New("the assertion failed [attest.assert.server_unavailable]"))
	if !g.service.RenewAll(ctx).Deferred {
		t.Fatal("not deferred")
	}
	if !g.service.IsEnabled(ctx, g.account.ID) || g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatal("address dropped")
	}
	g.attester.FailAsserts(nil)
	g.clock.advance(FirstWait)
	g.service.RenewAll(ctx)
	if m.joined != 1 {
		t.Fatalf("joined %d", m.joined)
	}
}

func TestRelayLostAndAddressGoneSwitchesOff(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetSubscription(g.registration(g.account.ID).Subscription)
	m.set(func(m *addressedStandIn) { m.joinable = false })
	g.service.RenewAll(ctx)
	if g.service.IsEnabled(ctx, g.account.ID) || len(g.relay.subscriptions()) != 0 {
		t.Fatal("still on")
	}
}

func TestAutomaticChoiceSkipsAddressed(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	if g.service.OffersPush(ctx, g.account) || !g.service.AddressOffered(ctx, g.account) {
		t.Fatal("offers")
	}
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("got %v", err)
	}
}

func TestPasteNotOursMakesNoRelayCall(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	before := g.relay.requestCount()
	garbage, _ := url.Parse("https://elsewhere.example.org/v1/graph/x")
	if _, err := g.service.IssueAddress(ctx, g.account, garbage); !errors.Is(err, ErrUnknownAddress) {
		t.Fatalf("got %v", err)
	}
	if g.relay.requestCount() != before || m.joined != 0 {
		t.Fatal("asked")
	}
}

func TestPasteNotOursKeepsTheAddressInUse(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	u, _ := g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	garbage, _ := url.Parse("https://elsewhere.example.org/x")
	if _, err := g.service.IssueAddress(ctx, g.account, garbage); !errors.Is(err, ErrUnknownAddress) {
		t.Fatalf("got %v", err)
	}
	if !g.service.IsEnabled(ctx, g.account.ID) || g.address(g.service) != u.String() {
		t.Fatal("lost")
	}
}

func TestCheckSwitchesOverFromAnotherMethod(t *testing.T) {
	m := newAddressed()
	automatic := &automaticStandIn{}
	g := addressRig(t, m, automatic)
	g.must(g.service.Enable(ctx, g.account))
	if g.registration(g.account.ID).Method != "automatic" {
		t.Fatal("not automatic")
	}
	u, _ := g.service.IssueAddress(ctx, g.account, nil)
	if g.service.IsAddressActive(ctx, g.account.ID) {
		t.Fatal("active before its check")
	}
	g.must(g.service.Enable(ctx, g.account))
	r := g.registration(g.account.ID)
	if r.Method != "addressed" || r.Address != u.String() || !g.service.IsAddressActive(ctx, g.account.ID) ||
		automatic.removed != 1 || len(g.registrations()) != 1 || len(g.relay.subscriptions()) != 1 {
		t.Fatalf("registration %+v", r)
	}
}

func TestFailedCheckKeepsTheOtherMethod(t *testing.T) {
	m := newAddressed()
	m.checkFails = ErrNotSetUp
	automatic := &automaticStandIn{}
	g := addressRig(t, m, automatic)
	g.must(g.service.Enable(ctx, g.account))
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrNotSetUp) {
		t.Fatalf("got %v", err)
	}
	if g.registration(g.account.ID).Method != "automatic" || automatic.removed != 0 {
		t.Fatal("the other method went")
	}
}

func TestDisableEndsAnIssuedAddress(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Disable(ctx, g.account.ID))
	if g.address(g.service) != "" || len(g.relay.subscriptions()) != 0 || len(m.removed) != 1 {
		t.Fatal("not ended")
	}
}

func TestDroppedAddressIsNoted(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	if g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatal("dropped before")
	}
	m.set(func(m *addressedStandIn) { m.renewal = Gone })
	g.service.RenewAll(ctx)
	if !g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatal("not noted")
	}
	m.set(func(m *addressedStandIn) { m.renewal = Kept })
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	if g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatal("still noted")
	}
}

func TestIssuedWhoseSubscriptionIsGoneIsDropped(t *testing.T) {
	m := newAddressed()
	m.checkFails = &relay.HTTPError{Status: 404}
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrUnknownAddress) {
		t.Fatalf("got %v", err)
	}
	if g.address(g.service) != "" || !g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatal("not dropped")
	}
}

// An issued address whose pending subscription the relay no longer has when it is activated (a
// 404 on activate) is dropped like one whose check found it gone: never kept to fail every Enable.
func TestIssuedWhoseSubscriptionWentBeforeActivationIsDropped(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	for id := range g.relay.subscriptions() {
		g.relay.forgetSubscription(id)
	}
	if err := g.service.Enable(ctx, g.account); !errors.Is(err, ErrUnknownAddress) {
		t.Fatalf("got %v", err)
	}
	if g.service.IsEnabled(ctx, g.account.ID) || len(g.registrations()) != 0 {
		t.Fatal("on with a subscription the relay does not have")
	}
	if g.address(g.service) != "" || !g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatal("not dropped")
	}
	// A new address works as ever.
	if _, err := g.service.IssueAddress(ctx, g.account, nil); err != nil {
		t.Fatal(err)
	}
	g.must(g.service.Enable(ctx, g.account))
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("not on")
	}
}

// OffersPush is whether push can be switched on for the account: an address was issued for it, or
// a method offers push (what Enable asks).
func (s *Service) OffersPush(ctx context.Context, a model.Account) bool {
	if _, ok := s.issued(ctx, a.ID); ok {
		return true
	}
	return s.offering(ctx, a) != nil
}

// AddressOffered is whether an addressed method offers this account.
func (s *Service) AddressOffered(ctx context.Context, a model.Account) bool {
	return s.addressed(ctx, a) != nil
}

// An addressed account whose relay subscription cannot be joined again for a reason no wait mends
// is switched off, not left on with push that is dead; its address is not taken as gone.
func TestRejoinRefusedForGoodSwitchesOffAndKeepsTheAddress(t *testing.T) {
	m := newAddressed()
	g := addressRig(t, m)
	_, _ = g.service.IssueAddress(ctx, g.account, nil)
	g.must(g.service.Enable(ctx, g.account))
	g.relay.forgetSubscription(g.registration(g.account.ID).Subscription)
	g.relay.refuse("POST", "subscriptions", 400, "")
	if g.service.RenewAll(ctx).Deferred {
		t.Fatal("deferred")
	}
	if g.service.IsEnabled(ctx, g.account.ID) || g.service.AddressDropped(ctx, g.account.ID) {
		t.Fatalf("on %v, address dropped %v", g.service.IsEnabled(ctx, g.account.ID), g.service.AddressDropped(ctx, g.account.ID))
	}
}
