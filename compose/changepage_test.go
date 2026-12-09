// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"database/sql"
	"testing"

	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/store"
)

// The owner's changes to many messages answer once the page the owner sees is written: no
// statement the call runs before it answers reads more than a page, however much mail the change
// reaches (the rest is read and written after the answer).
func TestManyMessageChangesReadAPageBeforeTheyAnswer(t *testing.T) {
	recordedDriverRegistered(t)
	path := copyStore(t, generatedStore(t, storegen.Options{Seed: 7, Messages: 2500, Accounts: 3, BodiesShare: 0.3}))
	// Every message unread, so the Inboxes hold more unread mail than a page.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`UPDATE message SET is_read = 0`); err != nil {
		t.Fatal(err)
	}
	var sender string
	if err := raw.QueryRow(`SELECT from_key FROM message GROUP BY from_key ORDER BY COUNT(*) DESC LIMIT 1`).Scan(&sender); err != nil {
		t.Fatal(err)
	}
	var most int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM message WHERE from_key = ?`, sender).Scan(&most); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if most <= store.FirstPage {
		t.Fatalf("the busiest sender has %d messages, not more than a page", most)
	}
	h := openHarness(t, path, recordedDriver)
	ids := h.ids(t)

	for _, c := range []struct {
		name   string
		params map[string]string
	}{
		{"mail.focus", map[string]string{"sender": sender, "to": "other"}},
		{"mail.focus", map[string]string{"sender": sender, "to": "focused"}},
		{"mail.mark_all_read", map[string]string{"folder": ids.inbox.Wire()}},
		{"mail.mark_all_read", map[string]string{}},
	} {
		counting.start()
		_, err := h.run(wait.Context(t), c.name, c.params, "")
		rows, query := counting.stop()
		if err != nil {
			t.Fatalf("%s %v: %v", c.name, c.params, err)
		}
		if rows > store.FirstPage+1 {
			t.Errorf("%s %v read %d rows in one statement before it answered: %s", c.name, c.params, rows, oneLine(query))
		}
	}
}
