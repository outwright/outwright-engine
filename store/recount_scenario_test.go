// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"slices"
	"testing"
)

// Conversations, unread counts, people and extra copies are kept as mail changes, and are each
// what a recount of the messages gives; a list is what its plain query gives.
func TestTheListStaysAsARecount(t *testing.T) {
	p := newPeopleStore(t, 31, 40)
	// A folder's kind changed starts the fills again; one Inbox to an account keeps the lists' query.
	p.keepKinds = true
	smallFillGroups(p.s, 3)

	if !t.Run("the fill of conversations, people and copies goes to the end and equals a recount", func(t *testing.T) {
		refill(t, p.s)
		for step := 0; ; step++ {
			done, err := p.s.fillStep(ctx)
			mustOK(t, err)
			if done {
				break
			}
			if step > 5000 {
				t.Fatal("the fill never ended")
			}
		}
		filled(t, p.s)
		sameAsRecount(t, p.s, "the fill")
		peopleAsRecount(t, p.s, "the fill")
		copiesAsRecount(t, p.s, "the fill")
		sameAsToday(t, p.s, "the fill")
	}) {
		return
	}

	if !t.Run("every change leaves lists, counts, conversations, people and copies as a recount", func(t *testing.T) {
		for i := range 25 {
			what := p.change()
			filled(t, p.s)
			after := fmt.Sprintf("change %d, %s", i, what)
			sameAsTodaySome(t, p.s, after, p.rnd, 12)
			sameAsRecount(t, p.s, after)
			sameCounts(t, p.mailStore)
			peopleAsRecount(t, p.s, after)
			copiesAsRecount(t, p.s, after)
		}
	}) {
		return
	}

	if !t.Run("a change in the middle of a fill leaves the lists right, and the fill finishes", func(t *testing.T) {
		refill(t, p.s)
		for step := 0; ; step++ {
			if step > 5000 {
				t.Fatal("the fill never ended")
			}
			done, err := p.s.fillStep(ctx)
			mustOK(t, err)
			people, err := p.s.peopleStep(ctx)
			mustOK(t, err)
			copies, err := p.s.copiesStep(ctx)
			mustOK(t, err)
			if done && people && copies {
				break
			}
			for range 2 {
				p.change()
			}
			sameAsTodaySome(t, p.s, fmt.Sprintf("fill step %d", step), p.rnd, 10)
			sameCounts(t, p.mailStore)
		}
		sameAsRecount(t, p.s, "the second fill")
		peopleAsRecount(t, p.s, "the second fill")
		copiesAsRecount(t, p.s, "the second fill")
	}) {
		return
	}

	t.Run("two Inboxes to an account list as today, a thread once, whatever the page", func(t *testing.T) {
		p.secondInboxes()
		for range 20 {
			p.insert()
		}
		for range 6 {
			p.change()
		}
		sameAsToday(t, p.s, "the second Inboxes")
		for _, q := range listQueries(t, p.s) {
			if q.Folder != 0 {
				continue
			}
			if want, got := listedToday(t, p.s, q), listed(listAllBy(t, p.s, q, 1)); !slices.Equal(want, got) {
				t.Fatalf("%+v a row at a time: want %v, got %v", q, want, got)
			}
		}
	})
}
