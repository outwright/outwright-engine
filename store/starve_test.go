// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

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
