// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// An owner who never stops acting (a client asking every 20 ms) never starves the upkeep: a group
// goes on every upkeepStarve all the same, its reading ahead and its write alike.
func TestTheUpkeepGoesOnWhileTheOwnerIsActive(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	c := handClockOn(s)
	s.NoteOwner()
	for group := range 3 {
		began := c.Now()
		// A group's reading ahead, then its write: both go on in its turn.
		for range 2 {
			c.whileWaiting(t, s, func() {
				if c.Now().Sub(began) > upkeepStarve+time.Second {
					t.Fatalf("group %d waited %v and was never let on", group, c.Now().Sub(began))
				}
				s.NoteOwner()
				c.advance(20 * time.Millisecond)
			})
		}
	}
}

// handClock is a clock the test moves: a wait on it ends once the test has moved it past.
type handClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []handWait
}

type handWait struct {
	at time.Time
	ch chan time.Time
}

// handClockOn gives s's wait on the owner a hand clock, with no upkeep turn taken yet by the
// system's.
func handClockOn(s *Store) *handClock {
	c := &handClock{now: time.Unix(1_800_000_000, 0)}
	s.ownerClock = c
	s.upkeepTurn.Store(0)
	s.upkeepTurning.Store(false)
	return c
}

func (c *handClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *handClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.waits = append(c.waits, handWait{at: c.now.Add(d), ch: ch})
	return ch
}

// waiting is how many wait on the clock now.
func (c *handClock) waiting() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waits)
}

// advance moves the clock on by d, ending every wait it passes.
func (c *handClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	kept := c.waits[:0]
	for _, w := range c.waits {
		if w.at.After(c.now) {
			kept = append(kept, w)
			continue
		}
		w.ch <- c.now
	}
	c.waits = kept
}

// whileWaiting runs s.awaitOwnerIdle, and step each time it waits on the clock, until it returns.
func (c *handClock) whileWaiting(t *testing.T, s *Store, step func()) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.awaitOwnerIdle(context.Background()) }()
	for {
		var err error
		returned := false
		wait.Until(t, "the upkeep let on or waiting on the clock", func() bool {
			select {
			case err = <-done:
				returned = true
				return true
			default:
				return c.waiting() > 0
			}
		})
		if returned {
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		step()
	}
}

// The owner's write never waits on reads holding every connection of a bounded pool (slow reads
// falling back to the messages themselves): writes have connections of their own, so the gate's
// holder is never stuck behind the readers.
func TestAWriteGetsAConnectionWhileReadsHoldThemAll(t *testing.T) {
	s, err := OpenWith(filepath.Join(t.TempDir(), "outwright.db"), OpenOptions{Conns: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for range 2 {
		conn, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	done := make(chan error, 2)
	go func() { done <- s.SetRule("a1", "send", RuleAlways) }()
	go func() {
		done <- s.writeTx(OwnerFirst(ctx), "test write", func(tx execer) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO gate_rules (account, class, rule) VALUES ('a2', 'send', 'always')`)
			return err
		})
	}()
	for range 2 {
		if err := wait.Recv(t, "a write while the reads hold every connection", done); err != nil {
			t.Fatal(err)
		}
	}
}
