// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// ErrRunning is RefreshOnce on a coordinator that isn't paused: it syncs on its own then.
var ErrRunning = errors.New("mail: the coordinator is running; pause it first")

// Refresh is what one background pass (RefreshOnce) did, by account.
type Refresh struct {
	Accounts map[model.AccountID]AccountRefresh
}

// AccountRefresh is one account's part of a pass: the messages its Inbox gained, whether it
// failed, with the failure's code (SyncError.Code), and whether the deadline cut it short (no
// failure: the next pass goes on from there).
type AccountRefresh struct {
	NewMail    int
	Failed     bool
	Code       string
	Incomplete bool
	// Synced are the folders a push's refresh (RefreshAlerting) brought fully in step, the Inbox
	// first; a refresh that failed or ran out of time brought in these and no others.
	Synced []model.FolderID
}

// Pause ends the run, as iOS suspending the app needs: no turn begins from now on, every server
// connection closes, and it waits for the run's goroutines until ctx ends (what is cut short
// stays queued; a submission the server took is recorded all the same). A coordinator not
// running pauses at once.
func (c *Coordinator) Pause(ctx context.Context) error {
	c.mu.Lock()
	if c.run == nil {
		if !c.resuming {
			c.mu.Unlock()
			return nil
		}
		// A Resume still waiting for the drain: no run begins after it, and the drain is waited
		// for as a running one's would be.
		c.resuming = false
		drained := c.drained
		c.mu.Unlock()
		return untilClosed(ctx, drained)
	}
	stop := c.stop
	c.run, c.stop, c.paused, c.watching, c.netChanged = nil, nil, true, false, false
	for _, e := range c.entries {
		// The watch ends with the run; Resume starts a new one.
		e.stopWatch = nil
	}
	drained := make(chan struct{})
	c.drained = drained
	c.mu.Unlock()
	stop()
	go func() {
		c.wg.Wait()
		close(drained)
	}()
	return untilClosed(ctx, drained)
}

// untilClosed waits until done closes, or answers ctx's error when it ends first.
func untilClosed(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitDrained waits until the run Pause ended is done, for a pause that ran out of time, or with
// ctx's error when it ends first. Not paused, there is nothing to wait for.
func (c *Coordinator) WaitDrained(ctx context.Context) error {
	c.mu.Lock()
	drained := c.drained
	c.mu.Unlock()
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Resume begins a run again after Pause, under the context Start was given, and answers at once:
// the run begins once the paused one has drained (work that outlived the pause's time is never
// waited for here, #307), and behind it the queues are replayed, then each Inbox is watched and
// every folder polled. Without a Pause it does nothing.
func (c *Coordinator) Resume(context.Context) error {
	c.mu.Lock()
	if !c.paused || c.resuming {
		c.mu.Unlock()
		return nil
	}
	drained, parent := c.drained, c.parent
	select {
	case <-drained:
		c.paused = false
		c.mu.Unlock()
		return c.startRun(parent)
	default:
	}
	c.resuming = true
	c.mu.Unlock()
	// Not one of the coordinator's own goroutines: the drain waits for those.
	go c.resumeOnceDrained(drained, parent)
	return nil
}

// resumeOnceDrained begins the run a Resume asked for once the paused run has drained, unless a
// Pause took the Resume back or Stop came meanwhile.
func (c *Coordinator) resumeOnceDrained(drained <-chan struct{}, parent context.Context) {
	select {
	case <-drained:
	case <-c.stopped.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.resuming || c.stopped.Err() != nil {
		c.resuming = false
		return
	}
	c.resuming, c.paused = false, false
	c.runUnder(parent)
}

// RefreshOnce is one background pass while paused, as iOS gives an app woken to refresh: each
// account's queue is sent, then the account is brought in step (RefreshAll's turn), all at once;
// nothing begins after deadline and the servers' work is cut short at it. The connections close
// when it returns. While running it is ErrRunning.
func (c *Coordinator) RefreshOnce(ctx context.Context, deadline time.Time) (Refresh, error) {
	return c.refreshPass(ctx, deadline, nil, false)
}

// RefreshAlerting is RefreshAccount for a push, as the notification extension refreshes the account
// a push is for: the account's queue is sent, then only its Inbox and the folders whose new mail
// alerts are brought in step, the Inbox first, no other folder and no calendars or contacts (the
// app's sync brings those), so a push keeps to the extension's time and memory.
func (c *Coordinator) RefreshAlerting(ctx context.Context, id model.AccountID, deadline time.Time) (AccountRefresh, error) {
	r, err := c.refreshPass(ctx, deadline, &id, true)
	if err != nil {
		return AccountRefresh{}, err
	}
	return r.Accounts[id], nil
}

// RefreshAccount is RefreshOnce for one account, as the phone's notification extension and its
// background work refresh the account a push or a task is for: the others are left alone.
func (c *Coordinator) RefreshAccount(ctx context.Context, id model.AccountID, deadline time.Time) (AccountRefresh, error) {
	ctx = model.BackgroundOf(ctx)
	r, err := c.refreshPass(ctx, deadline, &id, false)
	if err != nil {
		return AccountRefresh{}, err
	}
	return r.Accounts[id], nil
}

// StartPaused starts c as Start would and pauses it at once, before any run: nothing is replayed
// or watched until a refresh or Resume. It is how the one-shot mode opens an engine.
func (c *Coordinator) StartPaused(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run != nil || c.paused {
		return ErrStarted
	}
	drained := make(chan struct{})
	close(drained)
	c.parent, c.paused, c.drained = ctx, true, drained
	return nil
}

func (c *Coordinator) refreshPass(ctx context.Context, deadline time.Time, only *model.AccountID, alertingOnly bool) (Refresh, error) {
	c.mu.Lock()
	if !c.paused || c.resuming {
		c.mu.Unlock()
		return Refresh{}, ErrRunning
	}
	drained := c.drained
	c.counting = map[model.AccountID]int{}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.counting = nil
		c.mu.Unlock()
	}()
	select {
	case <-drained:
	case <-ctx.Done():
		return Refresh{}, ctx.Err()
	}
	pass, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	syncers := c.current(pass)
	if only != nil {
		s, ok := syncers[*only]
		syncers = map[model.AccountID]mailSyncer{}
		if ok {
			syncers[*only] = s
		}
	}
	failures := map[model.AccountID]error{}
	synced := map[model.AccountID][]model.FolderID{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for id, s := range syncers {
		if _, held := c.heldFor(id); held {
			// Held for the owner: a background pass does not ask its server again (holds).
			c.mu.Lock()
			failures[id] = ErrNeedsSignIn
			if e := c.lastErrors[id]; e != nil {
				failures[id] = e
			}
			c.mu.Unlock()
			continue
		}
		wg.Go(func() {
			err := c.runQueue(pass, id, s)
			if err == nil && pass.Err() == nil {
				t := c.begin(pass, id)
				if alertingOnly {
					var in []model.FolderID
					in, err = c.refreshAlerting(pass, id, s)
					mu.Lock()
					synced[id] = in
					mu.Unlock()
				} else {
					err = c.refreshInboxFirst(pass, id, s)
				}
				if comp := c.cfg.Companion; comp != nil && !alertingOnly && err == nil && pass.Err() == nil {
					err = comp.Refresh(pass, s.Account())
				}
				c.end(pass, t, err)
			}
			mu.Lock()
			failures[id] = err
			mu.Unlock()
		})
	}
	wg.Wait()
	for _, s := range syncers {
		s.Disconnect()
	}
	out := Refresh{Accounts: map[model.AccountID]AccountRefresh{}}
	c.mu.Lock()
	for id := range syncers {
		r := AccountRefresh{NewMail: c.counting[id], Synced: synced[id]}
		switch err := failures[id]; {
		case err != nil && (errors.Is(err, ErrCancelled) || asSync(err).Kind == KindCancelled):
			r.Incomplete = true
		case err != nil:
			r.Failed, r.Code = true, asSync(err).Code()
		case pass.Err() != nil:
			r.Incomplete = true
		}
		out.Accounts[id] = r
	}
	c.mu.Unlock()
	return out, nil
}

// countNew adds the messages an Inbox gained to the pass's counts, while RefreshOnce counts.
func (c *Coordinator) countNew(id model.AccountID, ch Change) {
	c.mu.Lock()
	counting := c.counting != nil
	c.mu.Unlock()
	if !counting || len(ch.Added) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeTime)
	defer cancel()
	f, err := c.cfg.Store.Folder(ctx, ch.Folder)
	if err != nil || f.Kind != model.FolderInbox {
		return
	}
	c.mu.Lock()
	if c.counting != nil {
		c.counting[id] += len(ch.Added)
	}
	c.mu.Unlock()
}
