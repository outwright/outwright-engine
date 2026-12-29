// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// dump is every row of the store's tables (FTS's own aside), each value quoted with its type, and
// the schema: what a compaction must leave as it was.
func dump(t *testing.T, s *Store) string {
	t.Helper()
	var b strings.Builder
	tables, err := s.db.Query(`SELECT name, sql FROM sqlite_schema WHERE name NOT LIKE 'message_fts_%'
		AND name NOT LIKE 'sqlite_stat%' ORDER BY type, name`)
	mustOK(t, err)
	var names []string
	for tables.Next() {
		var name string
		var sql *string
		mustOK(t, tables.Scan(&name, &sql))
		if sql != nil {
			fmt.Fprintln(&b, *sql)
			if strings.HasPrefix(*sql, "CREATE TABLE") {
				names = append(names, name)
			}
		}
	}
	mustOK(t, tables.Close())
	for _, name := range append(names, "sqlite_sequence") {
		if name == "store_fill" {
			continue // the upkeep's own progress
		}
		cols, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, name)
		mustOK(t, err)
		var quoted []string
		for cols.Next() {
			var c string
			mustOK(t, cols.Scan(&c))
			quoted = append(quoted, "quote("+quoteName(c)+")")
		}
		mustOK(t, cols.Close())
		rows, err := s.db.Query(`SELECT ` + strings.Join(quoted, ` || ',' || `) + ` FROM ` + quoteName(name) + ` ORDER BY 1`)
		mustOK(t, err)
		for rows.Next() {
			var line string
			mustOK(t, rows.Scan(&line))
			fmt.Fprintln(&b, name, line)
		}
		mustOK(t, rows.Close())
	}
	var search string
	mustOK(t, s.db.QueryRow(`SELECT group_concat(rowid || subject || body, ';') FROM (SELECT rowid, subject, body
		FROM message_fts ORDER BY rowid)`).Scan(&search))
	fmt.Fprintln(&b, search)
	return b.String()
}

// compactToTheEnd runs the compaction a group at a time until it is done: the groups it took.
func compactToTheEnd(t *testing.T, s *Store) int {
	t.Helper()
	for groups := 1; groups < 10_000; groups++ {
		done, err := s.compactStep(ctx)
		mustOK(t, err)
		if done {
			return groups
		}
	}
	t.Fatal("the compaction never ended")
	return 0
}

// compactFixture is bodiesFixture with its bodies back in the rows and moved out again, the
// compaction to do, every kind of child row a message has, and a sealer.
func compactFixture(t *testing.T) (*fixture, []model.MessageID) {
	t.Helper()
	f, ids := bodiesFixture(t)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	opened := f.upsert(f.inbox.ID, msg{uid: 40, subject: "Encrypted message"})[0]
	f.setBody(opened, []byte("-----BEGIN PGP MESSAGE-----"), BodyFacts{Read: true, Protected: true, Decrypted: true,
		Subject: "Inner budget", Preview: "Secret", IndexText: "zebrafinch"})
	f.must(f.s.SetParts(ctx, ids[2], []Part{{Section: "1", Data: []byte("part")}}))
	_, err := f.s.UpsertMessages(ctx, f.archive.ID, []model.MessageRow{{UID: 7, Thread: "t1", Subject: "Re: Hej",
		From: model.Address{Email: "bo@example.org"}, Date: minutes(300), InboxClass: model.InboxFocused,
		MessageIDHeader: "<b@example.org>", References: []string{"<a@example.org>"}}})
	f.must(err)
	asBeforeTheMove(t, f.s)
	moveGroups(t, f.s, -1)
	_, err = f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`,
		fillCompact)
	f.must(err)
	return f, ids
}
