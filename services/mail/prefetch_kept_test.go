// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Whatever order the bodies arrive in, before gives exactly those kept with an earlier date.
func TestKeptBodiesBeforeMatchesAPlainScan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var k keptBodies
	dates := map[model.MessageID]time.Time{}
	for range 2000 {
		id := model.MessageID(r.IntN(1500) + 1)
		d := base.Add(time.Duration(r.IntN(500)) * time.Hour)
		k.add(id, d)
		if _, ok := dates[id]; !ok {
			dates[id] = d
		}
	}
	for range 50 {
		at := base.Add(time.Duration(r.IntN(520)-10) * time.Hour)
		var want []model.MessageID
		for id, d := range dates {
			if d.Before(at) {
				want = append(want, id)
			}
		}
		got := k.before(at)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("before(%v): %d kept, want %d", at, len(got), len(want))
		}
	}
}

// A pass keeps bodies newest first, as fetching ahead downloads them.
func BenchmarkKeptBodiesAddNewestFirst(b *testing.B) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for b.Loop() {
		var k keptBodies
		for i := range 50000 {
			k.add(model.MessageID(i+1), base.Add(-time.Duration(i)*time.Second))
		}
	}
}

// Messages sharing one date (a mailbox imported in one go) are added in linear time too.
func BenchmarkKeptBodiesAddSameDate(b *testing.B) {
	date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for b.Loop() {
		var k keptBodies
		for i := range 50000 {
			k.add(model.MessageID(i+1), date)
		}
	}
}
