// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

var journalStart = time.Unix(1_800_000_000, 0).UTC()

func journalRows(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM diagnostics_journal`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The journal keeps its entries newest first, pages back from an entry, and on disk keeps only
// the newest it is told to and none but those after the time it is told.
func TestTheJournalKeepsItsBoundsOnDisk(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	id := model.NewAccountID()
	for i := range 12 {
		e := JournalEntry{Time: journalStart.Add(time.Duration(i) * time.Minute), Account: id, Area: "mail", Code: "imap.net.timeout", Retryable: i%2 == 0}
		if err := s.AddJournalEntry(ctx, e, 8, journalStart.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if n := journalRows(t, s); n != 8 {
		t.Fatalf("%d rows kept, want 8", n)
	}
	all, err := s.JournalEntries(ctx, journalStart.Add(time.Minute), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 8 || !all[0].Time.Equal(journalStart.Add(11*time.Minute)) || !all[7].Time.Equal(journalStart.Add(4*time.Minute)) {
		t.Fatalf("entries %+v", all)
	}
	if all[0].Account != id || all[0].Area != "mail" || all[0].Code != "imap.net.timeout" || all[0].Retryable != false || all[1].Retryable != true {
		t.Fatalf("first entries %+v %+v", all[0], all[1])
	}
	page, err := s.JournalEntries(ctx, journalStart.Add(time.Minute), all[3].ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page[0].ID != all[4].ID || page[1].ID != all[5].ID {
		t.Fatalf("page %+v", page)
	}
	recent, err := s.JournalEntries(ctx, journalStart.Add(9*time.Minute), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 {
		t.Fatalf("since a time: %d entries", len(recent))
	}
	// An entry older than the age kept goes at the next write.
	if err := s.AddJournalEntry(ctx, JournalEntry{Time: journalStart.Add(time.Hour), Account: id, Area: "send"}, 10, journalStart.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := journalRows(t, s); n != 1 {
		t.Fatalf("%d rows kept past the age, want 1", n)
	}
}

// DiagnosticsJournalTests.arbitraryBytesNeverCrash and randomBytesNeverCrash: rows of any bytes
// in any column read without failing, and every entry given back is of the shape written.
func TestAJournalOfArbitraryRowsReads(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	rng := rand.New(rand.NewPCG(69, 0))
	value := func() any {
		switch rng.IntN(5) {
		case 0:
			b := make([]byte, rng.IntN(64))
			for i := range b {
				b[i] = byte(rng.IntN(256))
			}
			return b
		case 1:
			return rng.Int64()
		case 2:
			return rng.Float64()
		case 3:
			return "mail"
		}
		return string(rune(rng.IntN(0x10FFFF)))
	}
	for range 300 {
		if _, err := s.db.Exec(`INSERT INTO diagnostics_journal (time, account, area, code, retryable) VALUES (?, ?, ?, ?, ?)`,
			value(), value(), value(), value(), value()); err != nil {
			t.Fatal(err)
		}
	}
	good := JournalEntry{Time: journalStart, Account: model.NewAccountID(), Area: "mail", Code: "imap.bad"}
	if err := s.AddJournalEntry(ctx, good, 5_000, time.Time{}); err != nil {
		t.Fatal(err)
	}
	got, err := s.JournalEntries(ctx, time.Time{}, 0, 1_000)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || got[0].Account != good.Account || got[0].Code != good.Code {
		t.Fatalf("the good entry is not first: %+v", got)
	}
	for _, e := range got {
		if e.ID <= 0 || e.Time.IsZero() {
			t.Fatalf("an entry of the wrong shape: %+v", e)
		}
	}
}
