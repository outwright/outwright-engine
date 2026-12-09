// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// listCursorSeeds are FuzzListCursor's seeds, run as unit cases by TestListCursorSeeds.
func listCursorSeeds(_ testing.TB, add func(text string)) {
	add(listCursor{Books: []int64{1, 2}, Query: "anna", Limit: 2, Offset: 2}.String())
	add("v1.")
	add("v1.e30")
	add("nonsense")
}

func TestListCursorSeeds(t *testing.T) {
	listCursorSeeds(t, func(text string) { checkListCursor(t, text) })
}

func checkListCursor(t *testing.T, text string) {
	c, err := readListCursor(text)
	if err != nil {
		return
	}
	if c.Offset <= 0 || len(c.Books) > maxListedPage || len(c.Query) > maxField || len(c.Email) > maxValue {
		t.Errorf("read %+v", c)
	}
}

// savedListsSeeds are FuzzSavedLists's seeds, run as unit cases by TestSavedListsSeeds.
func savedListsSeeds(_ testing.TB, add func(text string)) {
	add(`[{"label": "home", "value": "a@example.org", "origin": "0"}]`)
	add(`[{"street": "Storgatan 1", "origin": "-1"}, {"value": ""}]`)
	add(`[{"value": 7}]`)
	add(`{}`)
}

func TestSavedListsSeeds(t *testing.T) {
	savedListsSeeds(t, func(text string) { checkSavedLists(t, text) })
}

func checkSavedLists(t *testing.T, text string) {
	var d model.ContactDetails
	if err := applySaved(&d, map[string]string{"emails": text, "phones": text, "addresses": text}, true); err != nil {
		return
	}
	if len(d.Emails) > maxListed || len(d.Phones) > maxListed || len(d.Addresses) > maxListed {
		t.Errorf("read %+v", d)
	}
	for _, l := range append(d.Emails, d.Phones...) {
		if l.Value == "" || len(l.Value) > maxValue || (l.Origin != nil && (*l.Origin < 0 || *l.Origin >= maxListed)) {
			t.Errorf("entry %+v", l)
		}
	}
}
