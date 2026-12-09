// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/model"
)

// slowPathsStore is the store the slow paths of the review of 2026-12-04 are timed on.
var slowPathsStore = storegen.Options{Seed: 7, Messages: 25_000, Accounts: 3, BodiesShare: 0.3}

// TestSlowPathsOfTheReview times the reads and the change the review of 2026-12-04 found slow, on
// a copy of a generated store of 25,000 messages: mail.files, mail.rows of 500 ids, and mail.delete
// of 500 messages as the owner makes it, with none and with 5,000 changes queued. It judges
// nothing; make test-perf
// RUN=TestSlowPathsOfTheReview prints the figures, for a fix's before and after.
func TestSlowPathsOfTheReview(t *testing.T) {
	ctx := context.Background()
	path := cachedCopy(t, upkept(t, generatedStore(t, slowPathsStore)))
	var report strings.Builder
	median := func(name string, params map[string]string) {
		h := openHarness(t, path, "sqlite")
		defer h.close()
		cold, err := timed(ctx, h, name, params)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runs := make([]time.Duration, 0, warmRuns)
		for range warmRuns {
			d, err := timed(ctx, h, name, params)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			runs = append(runs, d)
		}
		slices.Sort(runs)
		fmt.Fprintf(&report, "\n%-44s cold %10s  warm %10s", describe(name, params), ms(cold), ms(runs[len(runs)/2]))
	}
	median("mail.files", map[string]string{"query": ""})

	h := openHarness(t, path, "sqlite")
	ids := h.ids(t)
	account := ids.account
	var held []model.MessageID
	folders, err := h.db.Folders(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		index, err := h.db.FolderIndexRange(ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range index {
			held = append(held, id)
		}
	}
	slices.Sort(held)
	if len(held) < 5_500 {
		t.Fatalf("only %d messages in the account", len(held))
	}
	rows := make([]string, 0, 500)
	for _, id := range held[:500] {
		rows = append(rows, id.Wire())
	}
	h.close()
	median("mail.rows", map[string]string{"ids": strings.Join(rows, ",")})

	// mail.delete of 500, as the owner deletes them, on a copy of its own with none queued and with
	// 5,000 changes queued.
	for _, n := range []int{0, 5_000} {
		h := openHarness(t, cachedCopy(t, path), "sqlite")
		queued := make([]model.Action, 0, n)
		for _, id := range held[500 : 500+n] {
			m, err := h.db.Message(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			queued = append(queued, model.SetFlagged(id, !m.IsFlagged))
		}
		if _, err := h.db.EnqueueAll(ctx, queued); err != nil {
			t.Fatal(err)
		}
		took, err := timedChange(ctx, h, "mail.delete", map[string]string{"ids": strings.Join(rows, ",")})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&report, "\n%-44s %s", fmt.Sprintf("mail.delete of 500, %d changes queued", n), ms(took))
		h.close()
	}
	t.Log(report.String())
}
