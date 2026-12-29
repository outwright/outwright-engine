// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"sync"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/model"
)

// The calendars, contacts and feeds that sync beside the mail (services/davsync), as the
// coordinator runs them: SyncCoordinator.refreshAll, sendQueue and the Inbox's invitations.

// companion records what the coordinator asks of it, and fails Refresh and Changes as scripted.
type companion struct {
	mu        sync.Mutex
	calls     []string
	fetched   []model.MessageID
	refreshed map[model.AccountID]int
	// paced is whether the last Refresh's requests were ones that can wait (retry.Paced).
	paced   bool
	refresh error
	changes error
	// onChanges runs inside Changes: a calendar change that queues a meeting's mail.
	onChanges func()
	// behind is what Fetched answers: the server's calendars are ahead. hold, when set, keeps
	// RefreshCalendars from returning until it is closed.
	behind bool
	hold   chan struct{}
	// intakeHold, when set, keeps Fetched from returning until it is closed: an intake waiting
	// for the calendar's turn.
	intakeHold chan struct{}
	// failingArea and failingCode are what Failing answers.
	failingArea, failingCode string
}

func (c *companion) note(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *companion) Refresh(run context.Context, a model.Account) error {
	c.note("refresh")
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paced = retry.IsPaced(run)
	if c.refreshed == nil {
		c.refreshed = map[model.AccountID]int{}
	}
	c.refreshed[a.ID]++
	return c.refresh
}

func (c *companion) Changes(context.Context, model.Account) error {
	c.note("changes")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onChanges != nil {
		c.onChanges()
	}
	return c.changes
}

func (c *companion) Queued(context.Context, model.Account) { c.note("queued") }

func (c *companion) Fetched(ctx context.Context, _ model.Account, ids []model.MessageID) bool {
	c.note("fetched")
	if c.intakeHold != nil {
		select {
		case <-c.intakeHold:
		case <-ctx.Done():
			return false
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fetched = append(c.fetched, ids...)
	return c.behind
}

func (c *companion) RefreshCalendars(ctx context.Context, _ model.Account) error {
	c.note("calendars")
	if c.hold != nil {
		select {
		case <-c.hold:
		case <-ctx.Done():
		}
	}
	return nil
}

func (c *companion) RefreshShared(context.Context) { c.note("shared") }

func (c *companion) Release(model.AccountID) {}
func (c *companion) Tick(context.Context)    { c.note("tick") }
func (c *companion) Replan(context.Context)  { c.note("replan") }
func (c *companion) Gone(id model.AccountID) { c.note("gone") }
func (c *companion) Failing(model.AccountID) (area, code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failingArea, c.failingCode
}

func (c *companion) callList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *companion) count(call string) int {
	n := 0
	for _, x := range c.callList() {
		if x == call {
			n++
		}
	}
	return n
}

func (c *companion) fetchedIDs() []model.MessageID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.fetched)
}

func withCompanion(c *companion) func(*CoordinatorConfig) {
	return func(cfg *CoordinatorConfig) { cfg.Companion = c }
}

func (c *companion) spaced() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paced
}
