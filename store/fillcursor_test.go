// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"testing"
)

// An Inbox is marked filled only with every thread it holds right: two messages of a thread the
// fill has not reached, re-dated past where it is, are still counted once the Inbox reads its rows.
func TestAThreadRedatedPastTheInboxFillIsCounted(t *testing.T) {
	f := newFixture(t)
	var rows []msg
	for i := range 10 {
		rows = append(rows, msg{uid: uint32(i + 1), thread: fmt.Sprintf("t%d", i), minutes: float64(100 - i)})
	}
	rows = append(rows, msg{uid: 50, thread: "late", minutes: 1}, msg{uid: 51, thread: "late", minutes: 2})
	f.upsert(f.inbox.ID, rows...)
	refill(t, f.s)
	smallFillGroups(f.s, 1)
	for range 3 {
		if _, err := f.s.fillStep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if filled, _ := inboxesFilled(t, f.s); filled {
		t.Fatal("the Inbox was filled before the test could re-date: the test proves nothing")
	}
	f.must(f.exec(`UPDATE message SET date = ? WHERE thread = 'late' AND uid = 50`, minutes(200).UnixNano()))
	f.must(f.exec(`UPDATE message SET date = ? WHERE thread = 'late' AND uid = 51`, minutes(201).UnixNano()))
	for step := 0; ; step++ {
		if filled, _ := inboxesFilled(t, f.s); filled {
			break
		}
		if step > 100 {
			t.Fatal("the Inbox was never filled")
		}
		if _, err := f.s.fillStep(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var count, newest int64
	err := f.s.db.QueryRow(`SELECT count, newest_date FROM conversation WHERE folder = ? AND thread = 'late' AND view = 'all'`,
		int64(f.inbox.ID)).Scan(&count, &newest)
	if err != nil {
		t.Fatalf("the thread has no row in the filled Inbox: %v", err)
	}
	if count != 2 || newest != minutes(201).UnixNano() {
		t.Errorf("the filled Inbox counts the thread %d messages, newest %d; want 2, %d", count, newest, minutes(201).UnixNano())
	}
}

// exec runs a statement on the store's database as is, for a test.
func (f *fixture) exec(query string, args ...any) error {
	_, err := f.s.db.ExecContext(ctx, query, args...)
	return err
}
