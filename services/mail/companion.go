// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// ClockInterval is how often the clock is looked at once started: a new day, or a new zone, lays
// the events out again.
const ClockInterval = time.Minute

// Companion is what syncs beside each account's mail: its calendars and contacts, the subscribed
// calendars of no account, and the reminders (services/davsync; it imports this package, so this
// one names it only through this interface). The coordinator runs it in the mail's turns, and
// its failures are the account's, as the mail's are: a *SyncError, KindDAV for its servers'.
type Companion interface {
	// Refresh brings the account's calendars and contacts in step, after its mail.
	Refresh(ctx context.Context, a model.Account) error
	// Changes sends the account's queued calendar and contact changes.
	Changes(ctx context.Context, a model.Account) error
	// Queued is told a change was queued for the account, before anything is sent: what the change
	// brings (an invitation moved out of Junk) goes in, and the reminders follow an edit at once.
	Queued(ctx context.Context, a model.Account)
	// Fetched is told the account's messages whose bodies were just fetched (invitations among
	// them). True when one says the server's calendars are ahead of what is held (a guest's answer
	// the server took, an invitation waiting for the server's copy): CalendarsBehind syncs them.
	Fetched(ctx context.Context, a model.Account, ids []model.MessageID) bool
	// RefreshCalendars brings the account's calendars alone in step.
	RefreshCalendars(ctx context.Context, a model.Account) error
	// RefreshShared brings in step what belongs to no account: the subscribed calendars.
	RefreshShared(ctx context.Context)
	// Tick looks at the clock: on a new day, or in a new zone, the events are laid out again.
	Tick(ctx context.Context)
	// Replan has the reminders planned again; it may return before they are.
	Replan(ctx context.Context)
	// Gone is told an account is no longer synced.
	Gone(id model.AccountID)
	// Release is told the owner acted on the account (an edit, a password, a sign-in, their own
	// sync of it): its calendars and contacts held for their own refusal are asked again.
	Release(id model.AccountID)
	// Failing is the account's part (AreaContacts or AreaCalendar) whose last sync failed, and
	// that failure's code; both "" when neither is failing.
	Failing(id model.AccountID) (area, code string)
}

// takeNewInvitations fetches the bodies of the Inbox's invitations that came without one, and
// hands them to the companion's intake with those the sync kept whole as they came (a small
// invitation): an organiser's update reaches the calendar unopened. At best: a body that cannot be
// had holds back neither the others nor the sync it follows.
func (c *Coordinator) takeNewInvitations(ctx context.Context, s mailSyncer, f model.Folder) {
	if f.Kind != model.FolderInbox {
		return
	}
	ids, err := c.cfg.Store.InvitationsWithoutBody(ctx, f.ID, maxNewInvitations)
	if err != nil {
		return
	}
	if len(ids) > 0 {
		if err := s.FetchNewInvitations(ctx, f.ID); err != nil {
			c.log.Info("new invitations", "account", string(s.Account().ID), "code", asSync(err).Code())
		}
	}
	ids = append(ids, c.invitationsKeptAtSync(ctx, s, f.ID)...)
	if len(ids) > 0 && c.cfg.Companion != nil && ctx.Err() == nil && c.cfg.Companion.Fetched(ctx, s.Account(), ids) {
		c.calendarsBehind(ctx, s.Account())
	}
}

// keptAtSyncer is a syncer that keeps small messages whole as they come with their summaries.
type keptAtSyncer interface {
	takeKeptAtSync() []model.MessageID
}

// invitationsKeptAtSync is the invitations in folder among what s kept whole at sync since it was
// last asked.
func (c *Coordinator) invitationsKeptAtSync(ctx context.Context, s mailSyncer, folder model.FolderID) []model.MessageID {
	k, ok := s.(keptAtSyncer)
	if !ok {
		return nil
	}
	var out []model.MessageID
	for _, id := range k.takeKeptAtSync() {
		if row, err := c.cfg.Store.Message(ctx, id); err == nil && row.IsInvitation && row.Folder == folder {
			out = append(out, id)
		}
	}
	return out
}

// calendarsBehind syncs the account's calendars, which the server holds newer than here, on the
// coordinator's own run once started, so neither a read nor the mail's sync waits for it; one at a
// time per account, a later cue while one runs folded into it. Before Start, at once on ctx.
func (c *Coordinator) calendarsBehind(ctx context.Context, a model.Account) {
	refresh := func(ctx context.Context) {
		if err := c.cfg.Companion.RefreshCalendars(ctx, a); err != nil {
			c.log.Info("calendars behind", "account", string(a.ID), "code", asSync(err).Code())
		}
	}
	c.mu.Lock()
	run := c.run
	if run == nil || run.Err() != nil {
		c.mu.Unlock()
		refresh(ctx)
		return
	}
	if c.behind[a.ID] {
		c.mu.Unlock()
		return
	}
	c.behind[a.ID] = true
	// Under c.mu: the goroutine that ends the coordinator takes it last, so this never adds to a
	// WaitGroup already waited out.
	c.wg.Go(func() {
		defer func() {
			c.mu.Lock()
			delete(c.behind, a.ID)
			c.mu.Unlock()
		}()
		refresh(run)
	})
	c.mu.Unlock()
}

// clock looks at the clock every ClockInterval until ctx ends.
func (c *Coordinator) clock(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.after(PaceClock, c.cfg.ClockInterval):
			c.cfg.Companion.Tick(ctx)
		}
	}
}

// sendQueue sends the account's queue as SyncCoordinator.sendQueue does: what the change brings
// goes in and the reminders follow it first, then the mail's queue and the calendars' and
// contacts' changes are sent, then the mail those changes queued, and the reminders planned again.
func (c *Coordinator) sendQueue(ctx context.Context, id model.AccountID, s mailSyncer) {
	comp := c.cfg.Companion
	if comp == nil {
		_ = c.runQueue(ctx, id, s)
		return
	}
	a := s.Account()
	comp.Queued(ctx, a)
	t := c.begin(ctx, id)
	err := c.sendActions(ctx, id, s)
	before, cerr := c.cfg.Store.PendingCount(ctx, id)
	if derr := comp.Changes(ctx, a); err == nil {
		err = derr
	}
	// A meeting's change queues its mails (the invitation, the update, the cancellation): they
	// go now, not at the next IDLE timeout or poll.
	if after, aerr := c.cfg.Store.PendingCount(ctx, id); cerr == nil && aerr == nil && after > before {
		if rerr := c.sendActions(ctx, id, s); err == nil {
			err = rerr
		}
	}
	c.end(ctx, t, err)
	comp.Replan(ctx)
}
