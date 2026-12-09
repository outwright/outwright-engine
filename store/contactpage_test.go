// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// The Contacts tab's list is read a page at a time, each from where the one before ended: the
// pages together are every contact the text and books keep, in the order of the names shown.
func TestTheContactListIsReadAPageAtATime(t *testing.T) {
	f := newContactFixture(t)
	for i := range 40 {
		family := fmt.Sprintf("Berg%02d", (i*7)%40)
		if i%3 == 0 {
			family = fmt.Sprintf("Lind%02d", i)
		}
		f.remote(fmt.Sprintf("/book/%d.vcf", i), personAt("P", family, fmt.Sprintf("p%d@example.org", i)), "")
	}
	for _, text := range []string{"", "lind", "berg1", "nobody"} {
		want := f.contacts(text)
		var got []model.Contact
		var at ContactAt
		for range 100 {
			page, next, more, err := f.s.ContactsAfter(ctx, nil, text, at, 3)
			f.must(err)
			if len(page) > 3 {
				t.Fatalf("%q: a page of %d", text, len(page))
			}
			got = append(got, page...)
			if !more {
				break
			}
			at = next
		}
		if !slices.EqualFunc(got, want, func(a, b model.Contact) bool { return a.ID == b.ID }) {
			t.Fatalf("%q: pages %d contacts, want %d", text, len(got), len(want))
		}
	}
}
