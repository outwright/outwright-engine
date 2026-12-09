// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"sync"
	"sync/atomic"
)

// replans plans the reminders on a goroutine of the service's own, never on the caller's: the
// system may take seconds to take each reminder (the phone's notification centre), and a command
// that asked (a zone change at the app's start) answers at once. One plan runs at a time; what is
// asked while one runs is planned once more after it, from the store as it is then.
type replans struct {
	mu sync.Mutex
	// asked is a plan wanted and not begun; again that it hands every reminder over again.
	asked, again bool
	// done is closed when the running goroutine ends; nil while none runs.
	done chan struct{}
	// paused: nothing begins until resume (the engine suspended, or closed).
	paused bool
	// ctx is what the plans run under, cancelled at pause and made again at resume.
	ctx    context.Context
	cancel context.CancelFunc
	// settling is how many wait for the running plan to end now, for the tests to see.
	settling atomic.Int32
}

func newReplans() replans {
	ctx, cancel := context.WithCancel(context.Background())
	return replans{ctx: ctx, cancel: cancel}
}

// ask wants a plan (again: every reminder handed over again) and starts the goroutine that makes
// it unless one runs or the plans are paused.
func (s *Service) ask(again bool) {
	r := &s.replans
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = true
	r.again = r.again || again
	s.startLocked()
}

// startLocked starts the plans' goroutine when one is asked for, none runs and they are not
// paused; r.mu is held.
func (s *Service) startLocked() {
	r := &s.replans
	if !r.asked || r.paused || r.done != nil {
		return
	}
	done := make(chan struct{})
	r.done = done
	go s.plan(done)
}

// plan makes the plans asked for, one after another, until none is.
func (s *Service) plan(done chan struct{}) {
	r := &s.replans
	for {
		r.mu.Lock()
		if !r.asked || r.paused {
			r.done = nil
			close(done)
			r.mu.Unlock()
			return
		}
		ctx, again := r.ctx, r.again
		r.asked, r.again = false, false
		r.mu.Unlock()

		var err error
		if again {
			err = s.reminders.Again(ctx)
		} else {
			err = s.reminders.Replan(ctx)
		}
		if ctx.Err() != nil {
			// Cut short by a pause: planned again at resume.
			r.mu.Lock()
			r.asked = true
			r.again = r.again || again
			r.mu.Unlock()
			continue
		}
		if err != nil {
			s.log.Warn("reminders", "err", err.Error())
		}
	}
}

// PauseReminders stops the reminders' planning (the engine suspends, or closes, and its store with
// it): the plan running is cancelled after the system's answer to the reminder it hands over now,
// and nothing begins until ResumeReminders; what is asked meanwhile is planned then. It returns
// once no plan runs, or with ctx's error when ctx ends first.
func (s *Service) PauseReminders(ctx context.Context) error {
	r := &s.replans
	r.mu.Lock()
	r.paused = true
	r.cancel()
	r.mu.Unlock()
	return s.SettleReminders(ctx)
}

// ResumeReminders undoes PauseReminders: what was asked meanwhile, or cut short, is planned now.
func (s *Service) ResumeReminders() {
	r := &s.replans
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paused {
		// Read afresh by a plan still running, cut short by the pause.
		r.cancel()
		r.ctx, r.cancel = context.WithCancel(context.Background())
	}
	r.paused = false
	s.startLocked()
}

// RemindersSettling is how many wait now for the reminders asked for to be planned
// (SettleReminders, PauseReminders): a suspension waiting on them shows here.
func (s *Service) RemindersSettling() int { return int(s.replans.settling.Load()) }

// SettleReminders waits until the reminders asked for are planned (paused: until none runs), or
// ctx ends.
func (s *Service) SettleReminders(ctx context.Context) error {
	r := &s.replans
	for {
		r.mu.Lock()
		done := r.done
		r.mu.Unlock()
		if done == nil {
			return nil
		}
		r.settling.Add(1)
		select {
		case <-done:
			r.settling.Add(-1)
		case <-ctx.Done():
			r.settling.Add(-1)
			return ctx.Err()
		}
	}
}
