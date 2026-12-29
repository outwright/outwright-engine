// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// asBeforeTheMove puts every message's body, header block and sealed body back in its row, as a
// store held them before the bodies left the rows, with the move still to do.
func asBeforeTheMove(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range []string{
		`UPDATE message SET body = b.body, header = b.header, sealed_body = b.sealed_body FROM message_body b
			WHERE b.id = message.id`,
		`UPDATE message SET body_bytes = NULL, sealed_state = 0`,
		`DELETE FROM message_body`,
		`UPDATE store_fill SET at = (SELECT COALESCE(MAX(id), 0) + 1 FROM message),
			until = (SELECT COALESCE(MAX(id), 0) FROM message), done = 0 WHERE step = 'bodies'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if n := rowsHoldingBodies(t, s); n == 0 {
		t.Fatal("no row holds a body before the move")
	}
}

// rowsHoldingBodies is how many message rows hold a body, a header block or a sealed body.
func rowsHoldingBodies(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	mustOK(t, s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE length(body) > 0 OR header IS NOT NULL
		OR sealed_body IS NOT NULL`).Scan(&n))
	return n
}

// moveGroups runs n groups of the body move (all of it when n < 0), each one row; done is
// whether the move is.
func moveGroups(t *testing.T, s *Store, n int) bool {
	t.Helper()
	s.moveSlice = 0
	for i := 0; n < 0 || i < n; i++ {
		done, err := s.moveStep(ctx)
		mustOK(t, err)
		if done {
			return true
		}
	}
	return false
}

// bodiesFixture is a store with mail held with and without bodies, header blocks, opened and
// not, twins and an invitation; its messages, oldest first.
func bodiesFixture(t *testing.T) (*fixture, []model.MessageID) {
	t.Helper()
	f := newFixture(t)
	var rows []model.MessageRow
	for i := range 12 {
		r := msg{uid: uint32(i + 1), minutes: float64(10 * (i + 1)), read: i%3 == 0}.row()
		if i%2 == 0 {
			r.Header = []byte(fmt.Sprintf("Subject: Hej %d\r\nX-Test: %d\r\n", i, i))
		}
		if i == 7 || i == 8 {
			r.EmailID = "gm:twin"
		}
		rows = append(rows, r)
	}
	ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, rows)
	f.must(err)
	for i, id := range ids {
		if i%3 == 2 || i == 7 {
			continue
		}
		raw := []byte(fmt.Sprintf("From: bo@example.org\r\n\r\nbody %d %s\r\n", i, strings.Repeat("x", 100*i)))
		facts := BodyFacts{Read: true, IndexText: fmt.Sprintf("kangaroo%d", i), IsInvitation: i == 4}
		f.must(f.s.SetBody(ctx, id, raw, facts))
	}
	f.must(f.s.MarkOpened(ctx, ids[9:11], minutes(500)))
	return f, ids
}
