// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// transactions is what the gate saw of the writes: each one's op and rows, in the order they left.
type transactions struct {
	mu   sync.Mutex
	seen []GateEvent
	// size is the most rows a group takes (fixGroups): 100 unless a test says.
	size int
}

func watch(s *Store) *transactions {
	w := &transactions{size: 100}
	s.WatchGate(func(e GateEvent) {
		if e.Leave {
			w.mu.Lock()
			w.seen = append(w.seen, e)
			w.mu.Unlock()
		}
	})
	return w
}

// check fails unless op wrote each part of its rows in ceil(rows/100) transactions, and no
// transaction of the call held more than 100 rows.
func (w *transactions) check(t *testing.T, op string, parts ...int) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	groups := 0
	for _, e := range w.seen {
		if e.Rows > w.size {
			t.Errorf("%s: a transaction held %d rows", e.Op, e.Rows)
		}
		if e.Op == op && e.Rows > 0 {
			groups++
		}
	}
	want := 0
	for _, rows := range parts {
		want += (rows + w.size - 1) / w.size
	}
	if groups != want {
		t.Errorf("%s: %v rows in %d transactions, want %d", op, parts, groups, want)
	}
}

func count(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// heldPlace is an account of the store and its folders by path.
type heldPlace struct {
	account model.AccountID
	folders map[string]model.Folder
}

func places(t *testing.T, s *Store) []heldPlace {
	t.Helper()
	accounts, err := s.Accounts(context.Background())
	mustOK(t, err)
	out := make([]heldPlace, 0, len(accounts))
	for _, a := range accounts {
		list, err := s.Folders(context.Background(), a.ID)
		mustOK(t, err)
		p := heldPlace{account: a.ID, folders: map[string]model.Folder{}}
		for _, f := range list {
			p.folders[f.Path] = f
		}
		out = append(out, p)
	}
	return out
}

// addMail adds n messages to folder from sender, numbered from uid on, in thread, each answering
// the Message-ID refs when given.
func addMail(t *testing.T, s *Store, folder model.FolderID, n int, uid uint32, sender, thread string,
	class model.InboxClass, refs ...string) []model.MessageID {
	t.Helper()
	rows := make([]model.MessageRow, n)
	for i := range rows {
		rows[i] = model.MessageRow{UID: uid + uint32(i), Thread: model.ThreadID(thread),
			From: model.Address{Name: "Bulk", Email: sender}, To: []model.Address{{Email: "owner1@example.org"}},
			Subject: "Bulk", Date: time.Date(2026, 11, 1, 0, 0, i, 0, time.UTC), InboxClass: class,
			MessageIDHeader: fmt.Sprintf("<%s-%d-%d@example.org>", thread, uid, i), References: refs}
	}
	ids, err := s.UpsertMessages(context.Background(), folder, rows)
	mustOK(t, err)
	return ids
}

// fixGroups has every bulk write of the store take groups of n rows.
func fixGroups(s *Store, n int) {
	s.sizersMu.Lock()
	defer s.sizersMu.Unlock()
	s.sizers = nil
	s.newSizer = func() *groupSizer { return &groupSizer{rows: n, lo: n, hi: n, now: time.Now} }
}
