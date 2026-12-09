// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"sync"
	"time"
)

// GrantWhile is how long the owner's "allow for a while" lets agents act without asking.
const GrantWhile = 10 * time.Minute

// Grants is the owner's leave for agents to act without asking, per account and class (send or
// delete), until a moment. It is kept in memory only, so a restart ends every grant. A nil Grants
// holds none.
type Grants struct {
	mu    sync.Mutex
	now   func() time.Time
	until map[grantKey]time.Time
}

type grantKey struct{ account, class string }

// NewGrants is an empty Grants on the clock now; nil now is the system's clock.
func NewGrants(now func() time.Time) *Grants {
	if now == nil {
		now = time.Now
	}
	return &Grants{now: now, until: map[grantKey]time.Time{}}
}

// Grant lets agents act in class in account without asking for d from now.
func (g *Grants) Grant(account, class string, d time.Duration) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.until[grantKey{account, class}] = g.now().Add(d)
}

// Until is when the grant of class in account ends, and whether one runs now.
func (g *Grants) Until(account, class string) (time.Time, bool) {
	if g == nil {
		return time.Time{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	k := grantKey{account, class}
	until, ok := g.until[k]
	if ok && !g.now().Before(until) {
		delete(g.until, k)
		return time.Time{}, false
	}
	return until, ok
}

// End ends the grant of class in account, if one runs.
func (g *Grants) End(account, class string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.until, grantKey{account, class})
}
