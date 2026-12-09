// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/services/activity"
)

// A refresh of an account's calendars and contacts is on the board while it runs, each part as its
// own sync saying which it is.
func TestARefreshOfCalendarsAndContactsIsOnTheBoard(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	var ended []activity.End
	board := activity.New(time.Now, nil, func(e activity.End) {
		mu.Lock()
		defer mu.Unlock()
		ended = append(ended, e)
	})
	s := New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Notifier: h.notifier, Events: h.events,
		Now: h.clock.Now, Zone: h.clock.Zone, Board: board})
	h.t.Cleanup(func() { _ = s.PauseReminders(h.ctx) })
	h.must(s.Refresh(h.ctx, h.account))
	mu.Lock()
	defer mu.Unlock()
	areas := map[activity.Area]bool{}
	for _, e := range ended {
		if e.Kind != activity.KindSync || e.Account != h.account.ID || e.Reason != "done" {
			t.Errorf("the refresh's work on the board %+v", e)
		}
		areas[e.Area] = true
	}
	if len(ended) != 2 || !areas[activity.AreaCalendar] || !areas[activity.AreaContacts] {
		t.Errorf("the refresh's work on the board %+v, want its calendars and its contacts", ended)
	}
}
