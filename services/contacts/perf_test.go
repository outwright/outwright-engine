// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package contacts

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"
)

// make test-perf's rule (engine/compose/perf_test.go): the large case at most mostRatio times the
// small one, each counted as at least floor.
const (
	mostRatio = 3
	floor     = 5 * time.Millisecond
	warmRuns  = 5
)

// TestAContactsRunDoesNotGrowWithTheAddressBook times one run of the change queue, nothing queued,
// for an account of 500 contacts and one of 50,000: cold (every row still to check, as a fresh or
// migrated store has them) and warm (the median of five).
func TestAContactsRunDoesNotGrowWithTheAddressBook(t *testing.T) {
	smallCold, smallWarm := timeQueueRuns(t, 500)
	largeCold, largeWarm := timeQueueRuns(t, 50_000)
	t.Logf("contacts run: cold %v -> %v, warm %v -> %v", smallCold, largeCold, smallWarm, largeWarm)
	if max(largeWarm, floor) > mostRatio*max(smallWarm, floor) {
		t.Errorf("a warm contacts run takes %v with 50,000 contacts against %v with 500", largeWarm, smallWarm)
	}
}

func timeQueueRuns(t *testing.T, contacts int) (cold, warm time.Duration) {
	t.Helper()
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", "bo@example.org", "TEL:+461"), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO contact (account, address_book, href, etag, vcard, details_json, sort_key, name_key)
		SELECT c.account, c.address_book, c.href || '-' || n.i, c.etag, c.vcard, c.details_json, c.sort_key, c.name_key
		FROM contact c, n`, contacts-1))
	runs := make([]time.Duration, 0, warmRuns+1)
	for range warmRuns + 1 {
		started := time.Now()
		h.must(s.exclusive(h.ctx, func(ctx context.Context) error { return s.runQueue(ctx, nil) }))
		runs = append(runs, time.Since(started))
	}
	warmTimes := slices.Clone(runs[1:])
	slices.Sort(warmTimes)
	return runs[0], warmTimes[len(warmTimes)/2]
}

// exec runs query on the harness's store file, beside the store's own connections.
func (h *harness) exec(query string) {
	h.t.Helper()
	db, err := sql.Open("sqlite", h.path)
	h.must(err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(h.ctx, query)
	h.must(err)
}
