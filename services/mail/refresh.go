// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
)

// RefreshAccounts brings in step what of the accounts named the owner asked for, all at once: with
// mail, each one's folders and then every folder's messages, as RefreshAll does; then beside (nil
// for nothing), what syncs beside its mail that the caller asks for (its calendars, its contacts).
// An account not synced is passed over. A refresh with mail records how it went, as RefreshAll
// does; one of what is beside alone records only a failure, as the mail's state is not its.
func (c *Coordinator) RefreshAccounts(ctx context.Context, ids []model.AccountID, mail bool,
	beside func(context.Context, model.Account) error) {
	ctx = model.BackgroundOf(ctx)
	current := c.current(ctx)
	off := c.offHere(ctx)
	var wg sync.WaitGroup
	for _, id := range ids {
		s, ok := current[id]
		if !ok {
			// One turned off here syncs no mail, but what its hooks carry (the setup) still goes.
			if mail && off[id] {
				c.afterRefresh(ctx, id)
			}
			continue
		}
		wg.Go(func() {
			var err error
			var t turn
			if mail {
				t = c.begin(ctx, id)
				err = c.refresh(ctx, id, s)
				c.journalSync(ctx, id, err)
			}
			if beside != nil && ctx.Err() == nil {
				// Only the first failure is recorded; a later one is logged.
				if derr := beside(ctx, s.Account()); err == nil {
					err = derr
				} else if derr != nil {
					c.logFailure(id, asSync(derr), 0)
				}
			}
			if mail {
				c.end(ctx, t, err)
			} else if err != nil {
				c.recordFailure(ctx, id, err)
			}
			accountDone(ctx, id, err)
			if mail {
				c.afterRefresh(ctx, id)
			}
		})
	}
	wg.Wait()
}

// Extend adds reserved folder names and after-refresh hooks to the coordinator's
// (CoordinatorConfig's Reserved and AfterRefresh), for a composition whose hooks are made on the
// coordinator itself. It is called before any account is synced: a syncer already made keeps the
// names it was made with.
func (c *Coordinator) Extend(reserved []string, after []func(context.Context, model.AccountID)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg.Reserved = append(slices.Clone(c.cfg.Reserved), reserved...)
	c.cfg.AfterRefresh = append(slices.Clone(c.cfg.AfterRefresh), after...)
}

// afterRefresh runs the after-refresh hooks for the account a refresh brought in step, each in
// turn, behind the refresh as the coordinator's own work (Wait, Pause and Stop wait for it): a
// hook may sign in to a server and write there, which no refresh waits for. They run within
// hookWithin of their start, whatever becomes of the refresh's ctx.
func (c *Coordinator) afterRefresh(ctx context.Context, id model.AccountID) {
	c.mu.Lock()
	hooks := c.cfg.AfterRefresh
	c.mu.Unlock()
	if len(hooks) == 0 || ctx.Err() != nil {
		return
	}
	c.goOwn(func() {
		run, cancel := context.WithTimeout(context.WithoutCancel(ctx), hookWithin)
		defer cancel()
		for _, hook := range hooks {
			if run.Err() != nil {
				return
			}
			if hook != nil {
				hook(run, id)
			}
		}
	})
}

// hookWithin bounds the after-refresh hooks of one refresh.
const hookWithin = 2 * time.Minute

// NetworkChanged is the system's word that the device is on another network: the connections held
// may be dead without a word (the old network's address is gone, or its NAT forgot them), so every
// account's watch starts again on new ones, its Inbox synced first, and beside it the account's
// calendars and contacts are synced once, as the app's return to the front did. What failed to
// reach a server before says nothing about the network now. During a run's start, before its
// watch, it is kept and acted on once the watch begins; with no run (before Start, or paused) it
// does nothing, as the next run opens new connections anyway.
func (c *Coordinator) NetworkChanged() {
	c.mu.Lock()
	run := c.run
	if c.paused || run == nil || run.Err() != nil {
		c.mu.Unlock()
		return
	}
	if !c.watching {
		c.netChanged = true
		c.mu.Unlock()
		return
	}
	syncers := make([]mailSyncer, 0, len(c.entries))
	for _, e := range c.entries {
		if e.stopWatch != nil {
			e.stopWatch()
			e.stopWatch = nil
		}
		syncers = append(syncers, e.syncer)
	}
	clear(c.unreachable)
	c.mu.Unlock()
	for _, s := range syncers {
		s.Disconnect()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.watchNew()
	comp := c.cfg.Companion
	if comp == nil || run.Err() != nil {
		return
	}
	// Under c.mu, as Changed adds its goroutine: never to a WaitGroup already waited out.
	c.wg.Go(func() {
		var wg sync.WaitGroup
		for _, s := range syncers {
			wg.Go(func() {
				if err := comp.Refresh(retry.Paced(run), s.Account()); err != nil && run.Err() == nil {
					c.recordFailure(run, s.Account().ID, err)
				}
			})
		}
		wg.Wait()
		comp.Replan(run)
	})
}
