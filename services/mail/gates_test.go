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

// searchLimits stands for a search's time limit (Coordinator.searchWithin): every account's part
// is bounded by a context that ends, as the limit running out ends it, when the test calls runOut.
type searchLimits struct {
	mu   sync.Mutex
	out  bool
	ends []func()
}

func (l *searchLimits) within(parent context.Context) (context.Context, context.CancelFunc) {
	c := &limitContext{Context: parent, done: make(chan struct{})}
	stop := context.AfterFunc(parent, func() { c.end(parent.Err()) })
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.out {
		c.end(context.DeadlineExceeded)
	} else {
		l.ends = append(l.ends, func() { c.end(context.DeadlineExceeded) })
	}
	return c, func() {
		stop()
		c.end(context.Canceled)
	}
}

// runOut ends every part's limit, and those asked after at once.
func (l *searchLimits) runOut() {
	l.mu.Lock()
	l.out = true
	ends := l.ends
	l.ends = nil
	l.mu.Unlock()
	for _, end := range ends {
		end()
	}
}

// limitContext is parent until it ends with its own error: a deadline a test runs out by hand.
type limitContext struct {
	context.Context
	once sync.Once
	mu   sync.Mutex
	err  error
	done chan struct{}
}

func (c *limitContext) end(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *limitContext) Done() <-chan struct{} { return c.done }

func (c *limitContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}
