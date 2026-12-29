// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// borrowed is Borrow under the hang guard: whatever the lease may not wait for is held by the
// test, so a borrow that waits for it fails the test when the guard runs out.
func borrowed(t testing.TB, b *Broker, r Role, folder string) (*Lease, error) {
	t.Helper()
	return b.Borrow(wait.Context(t), r, folder)
}

// lentOrWaiting is how a borrow settles: its lease when one is lent, nil once the borrow stands in
// line for a connection instead (one more of b's waiters), the wait then called off. No other
// borrow of b may run meanwhile.
func lentOrWaiting(t testing.TB, b *Broker, r Role, folder string) *Lease {
	t.Helper()
	before := b.waiting()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan *Lease, 1)
	go func() {
		l, err := b.Borrow(ctx, r, folder)
		if err != nil {
			l = nil
		}
		got <- l
	}()
	var lent *Lease
	settled := false
	wait.Until(t, "the borrow to be lent a connection or to stand in line", func() bool {
		select {
		case lent = <-got:
			settled = true
			return true
		default:
			return b.waiting() > before
		}
	})
	if settled {
		return lent
	}
	cancel()
	// Served as the wait was called off: it waited all the same, and what it was lent goes back.
	if l := wait.Recv(t, "the called-off borrow to end", got); l != nil {
		l.Return(nil)
	}
	return nil
}

// gate is where a fake's hook waits for the test (an answer held, a step not yet taken): the test
// sees the hook reach it, and opens it for that hook and every later one. It opens at the test's
// end, so nothing is left waiting.
type gate struct {
	reached chan struct{}
	opened  chan struct{}
	once    sync.Once
}

func newGate(t testing.TB) *gate {
	g := &gate{reached: make(chan struct{}, 1), opened: make(chan struct{})}
	t.Cleanup(g.open)
	return g
}

// pass is the hook's side: it tells the gate reached and waits until it is open.
func (g *gate) pass() {
	select {
	case g.reached <- struct{}{}:
	default:
	}
	<-g.opened
}

// whenReached waits until a hook has reached the gate.
func (g *gate) whenReached(t testing.TB, what string) {
	t.Helper()
	wait.Recv(t, what, g.reached)
}

func (g *gate) open() { g.once.Do(func() { close(g.opened) }) }
