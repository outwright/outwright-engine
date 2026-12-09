// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"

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
