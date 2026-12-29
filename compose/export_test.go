// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/outwright/outwright-engine/store"
)

// SettleReminders waits until the reminders asked for are handed over, for the tests.
func (e *Engine) SettleReminders(ctx context.Context) error { return e.beside.SettleReminders(ctx) }

// RemindersSettling is how many wait now for the reminders asked for to be handed over (a
// suspension among them), for a test that holds the system mid-reminder.
func (e *Engine) RemindersSettling() int { return e.beside.RemindersSettling() }

// Store is the engine's store, for the tests.
func (e *Engine) Store() *store.Store { return e.db }

// HaltingUpkeep is whether the store's upkeep is being halted or started now (a suspension or a
// resume at work on it), for a test that orders upkeep against a suspension.
func (e *Engine) HaltingUpkeep() bool {
	if e.upkeepMu.TryLock() {
		e.upkeepMu.Unlock()
		return false
	}
	return true
}

// WaitingRelease is how many commands wait for the engine's resume, for a test that shows one
// parked there.
func (e *Engine) WaitingRelease() int { return e.server.WaitingRelease() }

// HoldClosing makes a suspension call hold as it begins to close the files, for a test that comes
// back meanwhile. Set before the suspension begins.
func (e *Engine) HoldClosing(hold func()) { e.closing = hold }

// SuspendTimes is how this engine splits a suspension begun at begun with ctx's deadline: where
// the work is cancelled and where the files' close must be done.
func (e *Engine) SuspendTimes(ctx context.Context, begun time.Time) (work, final time.Time) {
	w, f, done := suspendTimes(ctx, begun, e.closeFloor)
	defer done()
	work, _ = w.Deadline()
	final, _ = f.Deadline()
	return work, final
}

// Log is the engine's logger, for a test that writes to the daemon's log.
func (e *Engine) Log() *slog.Logger { return e.log }

// Backoff is keepUpkeep's retry waits: first, doubling to most, each started through after.
type Backoff struct {
	First, Most time.Duration
	After       func(time.Duration) <-chan time.Time
}

// KeepUpkeep runs keepUpkeep until ctx ends.
func KeepUpkeep(ctx context.Context, wanted <-chan struct{}, b Backoff, run func(context.Context) error) {
	keepUpkeep(ctx, slog.New(slog.DiscardHandler), wanted, upkeepBackoff{first: b.First, most: b.Most, after: b.After}, run)
}

// TurnedOverLog opens a log at path with limit and keep, whose next turn-over's new file fails to
// open when fail is true, and writes each line to it; the log is closed after.
func TurnedOverLog(path string, limit, keep int, lines [][]byte, failOpen func(i int) bool) error {
	w, err := openLog(path, limit, keep)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	i := 0
	w.openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if failOpen != nil && failOpen(i) {
			return nil, os.ErrPermission
		}
		return os.OpenFile(name, flag, perm)
	}
	for ; i < len(lines); i++ {
		if _, err := w.Write(lines[i]); err != nil {
			return err
		}
	}
	return nil
}
