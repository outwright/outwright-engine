// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql/driver"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// writeClass is where a write stands in the line for the write gate: lower goes first.
type writeClass int

const (
	// classFirst is the owner's own work: what they did, the folder on screen they asked for.
	classFirst writeClass = iota
	// classRest is the rest of a change of the owner's to many messages, written after it
	// answered: after the owner's next change, before the background's writes.
	classRest
	// classOrdinary is every other write: syncs, the queue's run, the engine's own bookkeeping.
	classOrdinary
	// classGroup is a group of bodies fetched ahead: the background's lowest work.
	classGroup
	// classUpkeep is the store's own upkeep (the log's checkpoint): only when nothing else waits.
	classUpkeep
	classes
)

// writeGate lets one write at a time into the database. SQLite takes one writer at a time too,
// but a writer that finds the lock taken polls for it and gives up after busy_timeout, however
// many writers took it in between: with many accounts writing side by side, a write could lose
// every try and fail. Here the writes wait in line instead, as long as their ctx lets them, the
// most urgent class first and, within a class, in the order they came. Reads never pass the gate:
// in WAL they go on beside the writer.
type writeGate struct {
	mu      sync.Mutex
	held    bool
	waiting [classes][]chan struct{}
}

// enter waits for the gate, behind every write waiting of the same class or a more urgent one.
// When ctx ends first it gives up the wait, without the gate, and is ctx's error.
func (g *writeGate) enter(ctx context.Context, c writeClass) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c = min(max(c, 0), classes-1)
	g.mu.Lock()
	if !g.held {
		g.held = true
		g.mu.Unlock()
		return nil
	}
	turn := make(chan struct{})
	g.waiting[c] = append(g.waiting[c], turn)
	g.mu.Unlock()
	select {
	case <-turn:
		return nil
	case <-ctx.Done():
	}
	g.mu.Lock()
	if i := slices.Index(g.waiting[c], turn); i >= 0 {
		g.waiting[c] = slices.Delete(g.waiting[c], i, i+1)
		g.mu.Unlock()
		return ctx.Err()
	}
	g.mu.Unlock()
	// The gate came as the wait ended: it goes on to the next in line.
	g.leave()
	return ctx.Err()
}

// tryEnter takes the gate only when it is free and no write waits for it; it answers whether it did.
func (g *writeGate) tryEnter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return false
	}
	g.held = true
	return true
}

// leave hands the gate to the next in line, or frees it. Only the holder leaves.
func (g *writeGate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for c := range g.waiting {
		if len(g.waiting[c]) > 0 {
			next := g.waiting[c][0]
			g.waiting[c] = g.waiting[c][1:]
			close(next)
			return
		}
	}
	g.held = false
}

// waiters is how many writes wait for the gate, of every class at least as urgent as c.
func (g *writeGate) waiters(c writeClass) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for i := range min(max(c, 0), classes-1) + 1 {
		n += len(g.waiting[i])
	}
	return n
}

// OwnerFirst is ctx for the owner's own work (an action of theirs, the folder they asked to have
// synced): its writes go before every other write waiting (model.OwnerFirst).
func OwnerFirst(ctx context.Context) context.Context { return model.OwnerFirst(ctx) }

// IsOwnerFirst is whether ctx is for the owner's own work (OwnerFirst).
func IsOwnerFirst(ctx context.Context) bool { return model.IsOwnerFirst(ctx) }

// ownersRestKey marks a ctx as for the rest of an owner's change (OwnersRest).
type ownersRestKey struct{}

// OwnersRest is ctx for the rest of a change of the owner's, written after it answered: its writes
// go after the owner's next change and before every other write waiting.
func OwnersRest(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownersRestKey{}, true)
}

// IsOwnersRest is whether ctx is for the rest of an owner's change (OwnersRest).
func IsOwnersRest(ctx context.Context) bool {
	rest, _ := ctx.Value(ownersRestKey{}).(bool)
	return rest
}

// classOf is the class of a write made under ctx.
func classOf(ctx context.Context) writeClass {
	if IsOwnersRest(ctx) {
		return classRest
	}
	if IsOwnerFirst(ctx) {
		return classFirst
	}
	return classOrdinary
}

// checkpointEvery is how many writes go by between the store's own checkpoints.
const checkpointEvery int64 = 1000

// walLimit is the log's size past which the store's own checkpoint runs sooner than
// checkpointEvery writes: SQLite's own, which runs inside the commit that passes 1,000 pages (and
// so inside the write gate), is off.
const walLimit = 4 << 20

// checkpointWait is how long the store's own checkpoint waits for the reads under way to move on
// before it leaves the log for the next one.
const checkpointWait = 100

// checkpointTime is the longest a write's checkpoints may take, whatever the connections' waits.
const checkpointTime = 30 * time.Second

// leave gives up the store's write gate after a write of class c. Every checkpointEvery writes, or
// once the log has passed walLimit, a write of the background's copies the write-ahead log into
// the database once it has let the gate go (wal_checkpoint(PASSIVE), beside the writes), then
// empties the log (emptyLog) only when no write waits for the gate: SQLite's own checkpoints copy
// it into the database but never shrink it, and while reads go on beside the writes without a
// pause it is never started over, so it grows without end.
//
// A log a read keeps from being emptied stays past walLimit: the next checkpoint for its size waits
// until it has grown by walLimit again from where the last one left it (walLeft), so the writes
// that follow do not each run one.
func (s *Store) leave(c writeClass) {
	n := s.sinceCheckpoint.Add(1)
	s.gate.leave()
	if c == classFirst || n < s.checkpointEvery && s.walGrown() < s.walLimit {
		return
	}
	s.sinceCheckpoint.Store(0)
	s.checkpoints.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), checkpointTime)
	defer cancel()
	_ = s.checkpoint(ctx, `PASSIVE`)
	if s.gate.tryEnter() {
		_ = s.checkpoint(ctx, `TRUNCATE`)
		s.gate.leave()
	}
	s.walLeft.Store(s.walBytes())
}

// walGrown is how far the log has grown since the store's own last checkpoint left it (walLeft),
// all of it when it was emptied since.
func (s *Store) walGrown() int64 {
	wal, left := s.walBytes(), s.walLeft.Load()
	if wal < left {
		return wal
	}
	return wal - left
}

// walBytes is the size of the store's write-ahead log, 0 for none or not known.
func (s *Store) walBytes() int64 {
	fi, err := os.Stat(s.path + "-wal")
	if err != nil {
		return 0
	}
	return fi.Size()
}

// checkpoint runs wal_checkpoint(mode) on a connection of its own that waits checkpointWait at
// most for what holds the log: a read still on what the log holds then leaves it as it is, for the
// next.
func (s *Store) checkpoint(ctx context.Context, mode string) error {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = `+strconv.Itoa(checkpointWait)); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`)
	if _, rerr := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout = `+strconv.Itoa(busyTimeoutMS)); rerr != nil {
		// A connection left waiting less than the others is not given back to the pool.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	return err
}

// maxHold is the longest the background holds the write gate in one transaction: a bulk write
// runs in groups that each stay under it (inGroups), so the owner's write waits for one at most.
const maxHold = 20 * time.Millisecond

// The rows a group of a bulk write takes: the first, and the least and most it adapts between. The
// first is small, as what a row of a new operation costs is not known yet: a message deleted
// costs its search entry's secure delete, milliseconds on a large store, so a few rows may
// already take the whole bound.
const (
	firstGroup = 16
	minGroup   = 1
	maxGroup   = 4096
)

// groupAim is how long a group of a bulk write is sized to take: a quarter of maxHold, so one
// that costs twice what the last did still ends within half of it.
const groupAim = maxHold / 4

// groupGrowth is the most a group grows over the last: a quick group may have been quick by luck.
const groupGrowth = 4

// groupSizer is how many rows the next group of a bulk write takes, from what a row of the last
// group cost: as many as groupAim takes at that cost, at most groupGrowth times the last, between
// lo and hi.
type groupSizer struct {
	mu     sync.Mutex
	rows   int
	lo, hi int
	now    func() time.Time
}

func newGroupSizer(now func() time.Time) *groupSizer {
	return &groupSizer{rows: firstGroup, lo: minGroup, hi: maxGroup, now: now}
}

// size is how many rows the next group takes.
func (g *groupSizer) size() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rows
}

// sizerKey names a bulk write's sizer: its class and its operation.
type sizerKey struct {
	class writeClass
	op    string
}

// sizer is the group sizer of op's bulk writes in class c, made the first time it is asked for.
func (s *Store) sizer(c writeClass, op string) *groupSizer {
	s.sizersMu.Lock()
	defer s.sizersMu.Unlock()
	k := sizerKey{class: c, op: op}
	g, ok := s.sizers[k]
	if !ok {
		if s.sizers == nil {
			s.sizers = map[sizerKey]*groupSizer{}
		}
		g = s.newSizer()
		s.sizers[k] = g
	}
	return g
}

// group runs one group of rows rows, timed, and sizes the next from what a row of it cost.
func (g *groupSizer) group(rows int, run func() error) error {
	start := g.now()
	err := run()
	took := g.now().Sub(start)
	rows = max(rows, 1)
	most := rows * groupGrowth
	next := most
	if took > 0 {
		// In floating point: rows × groupAim overflows nothing there, and the clamp below bounds it.
		next = int(min(float64(most), float64(rows)*float64(groupAim)/float64(took)))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rows = min(max(next, g.lo), g.hi)
	return err
}

// GateEvent is a write entering the store's write gate or leaving it, as WatchGate tells it: the
// write's op, whether it was the owner's (OwnerFirst), and how many rows of a bulk write it held
// (0 for a write of its own).
type GateEvent struct {
	Op    string
	First bool
	Leave bool
	Rows  int
}

// WatchGate has watch told of every write entering and leaving the write gate, while it holds it,
// for a test that orders writes; nil stops it.
func (s *Store) WatchGate(watch func(GateEvent)) {
	if watch == nil {
		s.watch.Store(nil)
		return
	}
	s.watch.Store(&watch)
}

// WatchReads has watch told of every read beside the write gate (by its op) as it begins, before it
// reads, for a test that holds a read; nil stops it.
func (s *Store) WatchReads(watch func(op string)) {
	if watch == nil {
		s.reads.Store(nil)
		return
	}
	s.reads.Store(&watch)
}

// GateWaiters is how many writes wait for the write gate now, for a test that orders writes.
func (s *Store) GateWaiters() int { return s.gate.waiters(classUpkeep) }

// OwnerWaiting is whether a write of the owner's (OwnerFirst) waits for the write gate now, for a
// test that orders writes: another write may wait there too.
func (s *Store) OwnerWaiting() bool { return s.gate.waiters(classFirst) > 0 }

// tell tells the gate's watch of e, when one is set.
func (s *Store) tell(e GateEvent) {
	if w := s.watch.Load(); w != nil {
		(*w)(e)
	}
}
