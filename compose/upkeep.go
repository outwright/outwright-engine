// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"log/slog"
	"time"

	"github.com/outwright/outwright-engine/store"
)

// upkeepRetryFirst and upkeepRetryMost bound the waits before an upkeep that failed is tried again.
const (
	upkeepRetryFirst = 5 * time.Second
	upkeepRetryMost  = 10 * time.Minute
)

// upkeepBackoff is how long keepUpkeep waits after a failure: first, doubling up to most. after
// starts a wait and answers its end; nil is a timer. A test sets it to end the wait by hand.
type upkeepBackoff struct {
	first, most time.Duration
	after       func(time.Duration) <-chan time.Time
}

// keepUpkeep runs run until ctx ends: at once, again whenever wanted says the store wants it, and
// after a failure (logged) again after a wait that doubles from the backoff's first to its most,
// until one succeeds.
func keepUpkeep(ctx context.Context, log *slog.Logger, wanted <-chan struct{}, b upkeepBackoff, run func(context.Context) error) {
	wait := time.Duration(0)
	for {
		var retry <-chan time.Time
		var t *time.Timer
		if err := run(ctx); err != nil && ctx.Err() == nil {
			wait = min(max(wait*2, b.first), b.most)
			log.Warn("upkeep", "cause", store.Cause(err), "retry_s", int(wait.Seconds()))
			if b.after != nil {
				retry = b.after(wait)
			} else {
				t = time.NewTimer(wait)
				retry = t.C
			}
		} else {
			wait = 0
		}
		select {
		case <-ctx.Done():
		case <-wanted:
		case <-retry:
		}
		if t != nil {
			t.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// haltUpkeep stops the store's upkeep and waits for it: the group under way ends (maxHold at most)
// and no other starts.
func (e *Engine) haltUpkeep() {
	e.upkeepMu.Lock()
	defer e.upkeepMu.Unlock()
	if e.stopUpkeep != nil {
		e.stopUpkeep()
		e.stopUpkeep = nil
	}
}
