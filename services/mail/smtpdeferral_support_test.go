// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
)

// movingClock is a test's clock, moved by hand.
type movingClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *movingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *movingClock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// pausedSyncer is a syncer of the account on clock, its SMTP servers' pauses its own on that clock.
func (h *harness) pausedSyncer(clock *movingClock) *Syncer {
	h.t.Helper()
	waits := &retry.Waits{Now: clock.now, Jitter: func(n int64) int64 { return n - 1 }}
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock, Now: clock.now,
		Journal: h.journal, smtpWaits: waits})
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	return s
}
