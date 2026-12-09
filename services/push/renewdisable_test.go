// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// rewriting is a method whose renewal writes its server side again, as Dovecot's METADATA entry
// is written again and a channel joined again: a renewal after a removal puts the server side back.
type rewriting struct {
	mu      sync.Mutex
	entries map[string]bool
	// duringRenew and afterRemove run once, inside the next renewal before it writes and right
	// after the next removal: another process's step falling in between.
	duringRenew, afterRemove func()
}

func (m *rewriting) Kind() string                                       { return "rewriting" }
func (m *rewriting) SetupGuide(context.Context, model.Account) *url.URL { return nil }
func (m *rewriting) Offers(context.Context, model.Account) bool         { return true }

func (m *rewriting) Subscribe(context.Context, Setup) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries["entry"] = true
	return "entry", nil
}

func (m *rewriting) Renew(_ context.Context, handle string, _ model.Account, _ time.Time, _ *RelayAccess) Renewal {
	m.mu.Lock()
	during := m.duringRenew
	m.duringRenew = nil
	m.mu.Unlock()
	if during != nil {
		during()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[handle] = true
	return Kept
}

func (m *rewriting) Remove(_ context.Context, handle string, _ model.Account, _ *RelayAccess) error {
	m.mu.Lock()
	delete(m.entries, handle)
	after := m.afterRemove
	m.afterRemove = nil
	m.mu.Unlock()
	if after != nil {
		after()
	}
	return nil
}

func (m *rewriting) left() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

func rewritingRig(t *testing.T) (*rig, *rewriting) {
	t.Helper()
	m := &rewriting{entries: map[string]bool{}}
	g := newRig(t, func(*fakeRelay) []Method { return []Method{m} })
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	return g, m
}

// Push switched off while a push's renewal runs in another process (the extension) stays off:
// the renewal leaves no server side behind.
func TestARenewalDuringASwitchOffLeavesNothingBehind(t *testing.T) {
	g, m := rewritingRig(t)
	sub := g.registration(g.account.ID).Subscription
	m.duringRenew = func() { g.must(g.relaunched().Disable(ctx, g.account.ID)) }
	g.service.RenewIfDue(ctx, sub)
	if n := m.left(); n != 0 || len(g.registrations()) != 0 {
		t.Fatalf("after the switch off: %d server entries, %d registrations", n, len(g.registrations()))
	}
}

// A renewal that starts while a switch off is removing the server side finds push off and
// renews nothing.
func TestARenewalStartedWhileSwitchingOffRenewsNothing(t *testing.T) {
	g, m := rewritingRig(t)
	sub := g.registration(g.account.ID).Subscription
	m.afterRemove = func() { g.relaunched().RenewIfDue(ctx, sub) }
	g.must(g.service.Disable(ctx, g.account.ID))
	if n := m.left(); n != 0 || len(g.registrations()) != 0 {
		t.Fatalf("after the switch off: %d server entries, %d registrations", n, len(g.registrations()))
	}
}
