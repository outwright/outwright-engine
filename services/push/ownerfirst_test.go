// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"slices"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// holdRenewals has the mail server hold every renewal from now on until the returned channel is
// closed.
func holdRenewals(server *mailServer) chan struct{} {
	hold := make(chan struct{})
	server.mu.Lock()
	server.renewHold = hold
	server.mu.Unlock()
	return hold
}

// The owner's push action is served while a background renewal of every account runs: the
// renewal hands the turn over after the account it is on, and finishes after the owner's action.
func TestTheOwnersPushActionGoesBeforeARenewalOfEveryAccount(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	g.must(g.service.Enable(ctx, g.another()))

	first := holdRenewals(server)
	renewed := make(chan Renewed, 1)
	go func() { renewed <- g.service.RenewAll(ctx) }()
	wait.Until(t, "the renewal of the first account", func() bool { return server.renewals() == 1 })

	newToken := []byte{0xEF, 0x02}
	owner := make(chan struct{})
	go func() {
		g.service.SetDeviceToken(ctx, newToken)
		close(owner)
	}()
	wait.Until(t, "the owner's action waiting", func() bool { return g.service.op.waiting() == 1 })

	second := holdRenewals(server)
	releaseSecond := sync.OnceFunc(func() { close(second) })
	t.Cleanup(releaseSecond)
	close(first)
	wait.Recv(t, "the owner's action while the renewal still runs", owner)
	if !slices.Contains(g.relay.tokens(), "ef02") {
		t.Fatalf("the relay's tokens after the owner's action: %v", g.relay.tokens())
	}
	select {
	case <-renewed:
		t.Fatal("the renewal ended before the owner's action")
	default:
	}

	releaseSecond()
	wait.Recv(t, "the renewal", renewed)
	if n := server.renewals(); n != 2 {
		t.Fatalf("renewals: %d, want both accounts", n)
	}
}
