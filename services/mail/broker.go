// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/services/activity"
)

// Role is what a connection is borrowed for: it decides who is served first when every
// connection is in use.
type Role int

// The roles, highest first. The owner's own actions and the queue of their changes come first
// and equal; then a search on the server; then watching for new mail; then a sync; fetching ahead
// last, which gives way at each batch.
const (
	RoleOwner Role = iota
	RoleQueue
	RoleSearch
	RoleWatch
	RoleSync
	RoleAhead
)

// rank is the role's place in the order: lower is served first.
func (r Role) rank() int {
	if r == RoleQueue {
		return int(RoleOwner)
	}
	return int(r)
}

// owners is whether the role is the owner's (their action, or their queued changes).
func (r Role) owners() bool { return r == RoleOwner || r == RoleQueue }

// Budget is how many connections an account's broker opens at most.
type Budget struct {
	Total int
}

// The budgets the engine keeps to. Servers bound the connections of one user from one address:
// Dovecot's mail_max_userip_connections defaults to 10 for IMAP, and a daemon and a phone on the
// same network (one address behind the router) share them, with a webmail or another client
// besides. The daemon keeps to 4 and the phone, which also runs in the background and on a
// metered connection, to 3: 7 together at most while only background work runs. Past its budget an
// account goes only for the owner's own work, at most 2 (ceiling) and only while that work runs,
// and the owner works on one device at a time: the daemon at its ceiling beside the phone at its
// budget is 6 + 3, the phone at its ceiling beside the daemon at its budget 5 + 4, so 9 at the
// most, leaving one of Dovecot's 10 even then. (Gmail allows 15 per account.)
var (
	DaemonBudget = Budget{Total: 4}
	PhoneBudget  = Budget{Total: 3}
)

// ownerAllowance is how many connections past the budget the owner's actions may open while
// background work holds the rest: the owner never waits behind the engine's background work, and
// two of their actions never wait behind each other (the spec). It lasts only while the owner's
// action runs: a connection returned while more than the budget are open is closed, not kept.
//
// Besides it, the owner and a search take fetching ahead's connection at once: a connection lent
// to fetching ahead counts as theirs from the moment they ask, and is closed when fetching ahead
// gives it back at its set's end (about aheadBatchTime later). Fetching ahead's place counts once,
// however many of its leases are out (aheadPlace), so an account is never more than ceiling past
// its budget.
const ownerAllowance = 1

// aheadPlace is how many of fetching ahead's leases the owner and a search may take the place of.
const aheadPlace = 1

// ceiling is the most connections an account opens past its budget: the owner's allowance and
// fetching ahead's place.
const ceiling = ownerAllowance + aheadPlace

// turnPlace is where a borrow stands to the account's turn (Syncer.exclusive).
type turnPlace int

const (
	// apart: the work does not take the turn while it holds the lease.
	apart turnPlace = iota
	// awaitsTurn: the work takes the turn once it has the lease (Syncer.leased): it holds the
	// lease while it waits for the turn.
	awaitsTurn
	// holdsTurn: the work holds the turn already (the queue's run): it is served before any other,
	// and work holding a lease while it waits for the turn never takes the room it needs.
	holdsTurn
)

// ErrThrottled is a borrow for sync or fetching ahead while the server asked the account to wait
// (Throttle).
var ErrThrottled = &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}

// Broker lends an account's IMAP connections to the work that needs them, the owner first: it
// keeps those returned (with the folder each has selected), opens new ones within its budget, and
// leaves one always for the owner. Every connection to the account's server is the broker's.
type Broker struct {
	dial   func(context.Context) (*imap.Client, error)
	budget Budget
	now    func() time.Time

	mu sync.Mutex
	// giveUp starts the wait after which an unanswered LOGOUT is given up on, calling cut then;
	// its stop ends the wait (time.AfterFunc over logoutWait; a test's hand-held wait, set under
	// mu). It is read under mu.
	giveUp func(cut func()) (stop func() bool)
	// idle are the connections returned and kept, the most recently returned last.
	idle []*brokered
	// open counts every connection open or being opened; background those lent to work other
	// than the owner's.
	open, background int
	// ownerOut counts the owner's leases out, searchOut a search's: fetching ahead gives way to
	// both. aheadOut counts fetching ahead's, which the owner and a search may take the place of.
	ownerOut, searchOut, aheadOut int
	waiters                       []*waiter
	// yield is closed while fetching ahead should give way (an owner's lease out, or a higher
	// role waiting); a new one is made when that ends.
	yield chan struct{}
	// calm is closed while fetching ahead need not give way: yield's other side.
	calm      chan struct{}
	throttled time.Time
	closed    bool
	// heir is the broker that took this one's place (Syncer.Disconnect): this one's leases still
	// out count in its budget until they are returned.
	heir *Broker
}

// brokered is one connection the broker holds, and the folder it has selected ("" for none).
type brokered struct {
	client   *imap.Client
	selected string
}

type waiter struct {
	role   Role
	at     turnPlace
	folder string
	ready  chan *brokered
	// dial: the waiter is to open a connection of its own (room was made for it).
	dial bool
	// refused: the broker closed while it waited; it is lent nothing.
	refused bool
}

// NewBroker is a broker opening connections with dial, within b.
func NewBroker(dial func(context.Context) (*imap.Client, error), b Budget, now func() time.Time) *Broker {
	if b.Total < 2 {
		b.Total = 2
	}
	if now == nil {
		now = time.Now
	}
	calm := make(chan struct{})
	close(calm)
	return &Broker{dial: dial, budget: b, now: now, giveUp: afterLogoutWait, yield: make(chan struct{}), calm: calm}
}

// Lease is a connection lent to one piece of work until it is returned.
type Lease struct {
	b      *Broker
	c      *brokered
	role   Role
	folder string
	done   bool
	// fresh: the connection was opened for this lease, not kept from another.
	fresh bool
}

// Client is the lease's connection.
func (l *Lease) Client() *imap.Client { return l.c.client }

// Ensure selects the lease's folder unless the connection has it selected already.
func (l *Lease) Ensure(ctx context.Context) error {
	if l.folder == "" || l.c.selected == l.folder {
		return nil
	}
	if _, err := l.c.client.Select(ctx, l.folder); err != nil {
		l.c.selected = ""
		return imapErr(err)
	}
	l.c.selected = l.folder
	return nil
}

// Selected notes that the work selected folder on the connection itself (its own SELECT, for the
// status it answers), so the next lease of that folder selects nothing.
func (l *Lease) Selected(folder string) { l.c.selected = folder }

// Return gives the connection back: kept for the next work when err does not break it, else
// closed. Returning twice does nothing.
func (l *Lease) Return(err error) {
	if l.done {
		return
	}
	l.done = true
	if asksToWait(err) {
		// The server asked to wait: told here once, for every user of the account.
		l.b.Throttle(l.b.now().Add(throttleWait))
	}
	if breaks(err) && !l.fresh {
		// A kept connection found dead: the server let it go while it was unused (a restart, an
		// idle timeout), and so, most likely, the others kept beside it. They are let go at once,
		// so the work tried again dials anew instead of meeting the next dead one.
		l.b.dropIdle()
	}
	l.b.give(l, breaks(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// dropIdle closes every kept connection.
func (b *Broker) dropIdle() {
	b.mu.Lock()
	idle, giveUp := b.idle, b.giveUp
	b.idle = nil
	b.open -= len(idle)
	b.mu.Unlock()
	for _, c := range idle {
		go logOut(c.client, giveUp)
	}
	if len(idle) > 0 {
		b.mu.Lock()
		if !b.closed {
			b.serveLocked()
		}
		b.mu.Unlock()
	}
}

// allowed is whether r may have one more lease: work other than the owner's leaves one for them,
// and a search counts fetching ahead's leases as its own to take. Held by b.mu.
func (b *Broker) allowed(r Role) bool {
	switch {
	case r.owners():
		return true
	case r == RoleSearch:
		return b.background-b.aheadOut < b.budget.Total-1
	}
	return b.background < b.budget.Total-1
}

// aheadTaken is how many of fetching ahead's connections the owner and a search may stand in for;
// held by b.mu.
func (b *Broker) aheadTaken() int { return min(b.aheadOut, aheadPlace) }

// roomFor is whether a new connection may be opened for r's work standing at at to the turn:
// within the budget; the owner by ownerAllowance past it and in fetching ahead's place, and a
// search in fetching ahead's place. The owner's work that will wait for the turn holding its lease
// keeps within the budget, so what lies past it is held only by work that does not wait for the
// turn (the owner's other actions, a search, the queue's run holding the turn): the queue's run,
// served first, always finds room there once that work is done, and never waits for a connection
// that only work waiting for its turn could give back. Held by b.mu.
func (b *Broker) roomFor(r Role, at turnPlace) bool {
	switch {
	case r.owners() && at == awaitsTurn:
		return b.open < b.budget.Total
	case r.owners():
		return b.open < b.budget.Total+ownerAllowance+b.aheadTaken()
	case r == RoleSearch:
		return b.open < b.budget.Total+b.aheadTaken()
	}
	return b.open < b.budget.Total
}

// Borrow lends a connection for r's work in folder (a path, "" for none): one kept with folder
// selected when there is, else any kept, else a new one within the budget; else it waits for one,
// served before work of a lower role. Sync and fetching ahead are refused with ErrThrottled while
// the server asked to wait.
func (b *Broker) Borrow(ctx context.Context, r Role, folder string) (*Lease, error) {
	return b.borrow(ctx, r, folder, apart)
}

// borrow is Borrow for work standing at at to the account's turn.
func (b *Broker) borrow(ctx context.Context, r Role, folder string, at turnPlace) (*Lease, error) {
	return b.borrowAs(ctx, r, folder, at, false)
}

// borrowAs is borrow; fresh asks for a connection opened for the work, none of those kept (work
// tried again after a kept one turned out dead): the kept ones are let go first.
func (b *Broker) borrowAs(ctx context.Context, r Role, folder string, at turnPlace, fresh bool) (*Lease, error) {
	if fresh {
		b.dropIdle()
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, closedErr()
	}
	if (r == RoleSync || r == RoleAhead) && b.now().Before(b.throttled) {
		b.mu.Unlock()
		return nil, ErrThrottled
	}
	if c, ok := b.takeIdle(r, folder); ok {
		b.mu.Unlock()
		return b.lease(c, r, folder), nil
	}
	if b.roomFor(r, at) && b.allowed(r) && (at == holdsTurn || !b.turnWaits()) {
		b.open++
		b.lend(r)
		b.mu.Unlock()
		return b.dialFor(ctx, r, folder)
	}
	w := &waiter{role: r, at: at, folder: folder, ready: make(chan *brokered, 1)}
	b.waiters = append(b.waiters, w)
	b.yieldLocked()
	b.mu.Unlock()
	// The work waits for a connection: its piece on the board says so until it has one.
	if p := pieceOf(ctx); p != nil {
		p.Wait(activity.WaitConnection)
		defer p.Resume()
	}
	select {
	case c := <-w.ready:
		if w.refused {
			return nil, closedErr()
		}
		if w.dial {
			return b.dialFor(ctx, r, folder)
		}
		return b.lease(c, r, folder), nil
	case <-ctx.Done():
		b.mu.Lock()
		gone := b.dropWaiter(w)
		b.mu.Unlock()
		if !gone {
			// Served meanwhile: what it was handed goes back.
			c := <-w.ready
			if w.refused {
				return nil, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
			}
			if w.dial {
				b.give(&Lease{b: b, c: &brokered{}, role: r}, true)
			} else {
				b.give(&Lease{b: b, c: c, role: r}, false)
			}
		}
		return nil, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
	}
}

// lend counts a lease of r going out; held by b.mu.
func (b *Broker) lend(r Role) {
	if r.owners() {
		b.ownerOut++
	} else {
		b.background++
	}
	switch r {
	case RoleSearch:
		b.searchOut++
	case RoleAhead:
		b.aheadOut++
	}
	b.yieldLocked()
}

// takeIdle takes a kept connection for r, the one with folder selected first; held by b.mu.
func (b *Broker) takeIdle(r Role, folder string) (*brokered, bool) {
	if len(b.idle) == 0 || !b.allowed(r) {
		return nil, false
	}
	i := len(b.idle) - 1
	for j := len(b.idle) - 1; j >= 0; j-- {
		if folder != "" && b.idle[j].selected == folder {
			i = j
			break
		}
	}
	c := b.idle[i]
	b.idle = append(b.idle[:i], b.idle[i+1:]...)
	b.lend(r)
	return c, true
}

func (b *Broker) lease(c *brokered, r Role, folder string) *Lease {
	return &Lease{b: b, c: c, role: r, folder: folder}
}

// dialFor opens the connection a lease was given room for.
func (b *Broker) dialFor(ctx context.Context, r Role, folder string) (*Lease, error) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		b.give(&Lease{b: b, c: &brokered{}, role: r}, true)
		return nil, closedErr()
	}
	c, err := b.dial(ctx)
	if err == nil {
		err = compress(ctx, c)
	}
	if err != nil {
		b.give(&Lease{b: b, c: &brokered{}, role: r}, true)
		return nil, imapErr(err)
	}
	l := b.lease(&brokered{client: c}, r, folder)
	l.fresh = true
	return l, nil
}

// compress turns on COMPRESS=DEFLATE (RFC 4978) on a connection just opened, where the server
// offers it; a server that refuses it leaves the connection as it was. A failure that broke the
// connection is returned, and the connection closed.
func compress(ctx context.Context, c *imap.Client) error {
	if !c.Capabilities()["COMPRESS=DEFLATE"] {
		return nil
	}
	err := c.Compress(ctx)
	var e *imap.Error
	if err == nil || errors.As(err, &e) && (e.Kind == imap.KindNo || e.Kind == imap.KindBad) {
		return nil
	}
	go logOut(c, afterLogoutWait)
	return err
}

// give takes a lease back: its connection kept (or closed when broken), then handed to the
// waiter that comes first.
func (b *Broker) give(l *Lease, broken bool) {
	b.mu.Lock()
	if l.role.owners() {
		b.ownerOut--
	} else {
		b.background--
	}
	switch l.role {
	case RoleSearch:
		b.searchOut--
	case RoleAhead:
		b.aheadOut--
	}
	c := l.c
	// Past the budget (the owner's allowance, or a connection taken from fetching ahead), the
	// connection returned is closed: the account goes back within its budget. One signed in
	// counts until its LOGOUT is answered (or given up on): until then the server still has it.
	var leaving *imap.Client
	letGo := broken || b.closed || c.client == nil || c.client.Broken() || b.open > b.budget.Total
	if letGo {
		leaving = c.client
		c = nil
	}
	if c != nil {
		b.idle = append(b.idle, c)
	}
	if letGo && leaving == nil {
		b.open--
	}
	closed, heir, giveUp := b.closed, b.heir, b.giveUp
	if !closed {
		b.serveLocked()
		b.yieldLocked()
	}
	b.mu.Unlock()
	switch {
	case leaving != nil:
		go func() {
			logOut(leaving, giveUp)
			b.released()
		}()
	case letGo && closed && heir != nil:
		heir.released()
	}
}

// inherit counts the leases prev (the broker this one replaces, closed) still has out as open
// here, until they are returned: the account's connections stay within one budget across a
// disconnect.
func (b *Broker) inherit(prev *Broker) {
	prev.mu.Lock()
	out := prev.open
	prev.heir = b
	prev.mu.Unlock()
	b.mu.Lock()
	b.open += out
	b.mu.Unlock()
}

// released is a connection of this broker, or of the one it replaced, closed: room for one more
// here (passed on to the heir when this one is closed).
func (b *Broker) released() {
	b.mu.Lock()
	b.open--
	closed, heir := b.closed, b.heir
	if !closed {
		b.serveLocked()
		b.yieldLocked()
	}
	b.mu.Unlock()
	if closed && heir != nil {
		heir.released()
	}
}

// serveLocked hands kept connections, or room to open one, to the waiters in order of role (and
// of arrival within a role): every waiter that may have one is served, so one that finds no room
// (the owner's work that waits for the turn keeps within the budget) holds up none behind it that
// has room. Held by b.mu.
func (b *Broker) serveLocked() {
	for {
		order := make([]*waiter, len(b.waiters))
		copy(order, b.waiters)
		slices.SortStableFunc(order, func(x, y *waiter) int { return cmp.Compare(x.rank(), y.rank()) })
		served := false
		for _, w := range order {
			if !b.allowed(w.role) {
				continue
			}
			if c, ok := b.takeIdle(w.role, w.folder); ok {
				b.removeWaiter(w)
				w.ready <- c
				served = true
				break
			}
			if b.roomFor(w.role, w.at) {
				b.removeWaiter(w)
				b.open++
				b.lend(w.role)
				w.dial = true
				w.ready <- nil
				served = true
				break
			}
		}
		if !served {
			return
		}
	}
}

// removeWaiter takes w out of the queue; held by b.mu.
func (b *Broker) removeWaiter(w *waiter) {
	if i := slices.Index(b.waiters, w); i >= 0 {
		b.waiters = slices.Delete(b.waiters, i, i+1)
	}
}

// turnWaits is whether work holding the account's turn waits for a connection: room that opens is
// its first. Held by b.mu.
func (b *Broker) turnWaits() bool {
	for _, w := range b.waiters {
		if w.at == holdsTurn {
			return true
		}
	}
	return false
}

// rank is the waiter's place in the order: work holding the account's turn first, then by role.
func (w *waiter) rank() int {
	if w.at == holdsTurn {
		return -1
	}
	return w.role.rank()
}

// dropWaiter takes w out of the queue; false when it was served already. Held by b.mu.
func (b *Broker) dropWaiter(w *waiter) bool {
	for i, x := range b.waiters {
		if x == w {
			b.waiters = append(b.waiters[:i], b.waiters[i+1:]...)
			b.yieldLocked()
			return true
		}
	}
	return false
}

// yieldLocked closes or renews the yield channel as fetching ahead should give way or not;
// held by b.mu.
func (b *Broker) yieldLocked() {
	give := b.ownerOut > 0 || b.searchOut > 0
	for _, w := range b.waiters {
		if w.role.rank() < RoleAhead.rank() {
			give = true
		}
	}
	select {
	case <-b.yield:
		if !give {
			b.yield = make(chan struct{})
			close(b.calm)
		}
	default:
		if give {
			close(b.yield)
			b.calm = make(chan struct{})
		}
	}
}

// Calm is closed while fetching ahead need not give way: fetching ahead waits for it before each
// batch.
func (b *Broker) Calm() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calm
}

// throttleWait is how long sync and fetching ahead borrow nothing after the server asked to wait
// (IMAP's NO [UNAVAILABLE], RFC 5530): a server that is busy is mostly back within a minute, and
// the owner's own work keeps trying meanwhile.
const throttleWait = time.Minute

// Throttle stops sync and fetching ahead from borrowing until until (the server asked to wait);
// the owner, the queue and search go on. Every lease returned with the server's ask to wait comes
// here (Lease.Return): the one place the account waits for it.
func (b *Broker) Throttle(until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.After(b.throttled) {
		b.throttled = until
	}
}

// Wake opens the owner's connection first, with shown (the folder on screen, a path) selected,
// so the owner's first action finds it ready; a failure is left to that action.
func (b *Broker) Wake(ctx context.Context, shown string) {
	l, err := b.Borrow(ctx, RoleOwner, shown)
	if err != nil {
		return
	}
	l.Return(l.Ensure(ctx))
}

// Close closes every kept connection and lends no more; those out are closed when returned.
func (b *Broker) Close() {
	b.mu.Lock()
	b.closed = true
	idle := b.idle
	b.idle = nil
	b.open -= len(idle)
	waiters := b.waiters
	b.waiters = nil
	b.mu.Unlock()
	for _, c := range idle {
		_ = c.client.Close()
	}
	for _, w := range waiters {
		// Nothing was lent it: it is refused, and no count changes.
		w.refused = true
		w.ready <- nil
	}
}
