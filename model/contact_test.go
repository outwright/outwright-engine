// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The tests of Tests/OutwrightModelTests/ContactDetailsTests.swift.

func contactBase() ContactDetails {
	return ContactDetails{Emails: []Labeled{
		{Label: "work", Value: "a@example.org", Origin: ptr(0)}, {Label: "home", Value: "b@example.org", Origin: ptr(1)},
	}}
}

func origins(list []Labeled) []*int {
	var out []*int
	for _, l := range list {
		out = append(out, l.Origin)
	}
	return out
}

func TestWhereAnEntryCameFromIsKeptWhenSavedAndOldDataReadsWithoutIt(t *testing.T) {
	data, err := json.Marshal(contactBase())
	if err != nil {
		t.Fatal(err)
	}
	var back ContactDetails
	if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(origins(back.Emails), []*int{ptr(0), ptr(1)}) {
		t.Errorf("%v %+v", err, back)
	}
	var old ContactDetails
	if err := json.Unmarshal([]byte(`{"emails":[{"label":"work","value":"a@example.org"}]}`), &old); err != nil ||
		len(old.Emails) != 1 || old.Emails[0].Origin != nil {
		t.Errorf("%v %+v", err, old)
	}
}

func TestWhereAnEntryCameFromIsNotPartOfItsValue(t *testing.T) {
	if !(Labeled{Label: "work", Value: "a@example.org", Origin: ptr(3)}).Equal(Labeled{Label: "work", Value: "a@example.org"}) {
		t.Error("labeled")
	}
	if !(PostalAddress{Street: "Storgatan 1", Origin: ptr(2)}).Equal(PostalAddress{Street: "Storgatan 1"}) {
		t.Error("address")
	}
}

func TestOriginsAreAdoptedFromTheHeldCardAndCleared(t *testing.T) {
	ours := ContactDetails{Emails: []Labeled{{Label: "home", Value: "b@example.org"}, {Value: "new@example.org"}}}
	adopted := ours.OriginsAdopted(contactBase())
	if !reflect.DeepEqual(origins(adopted.Emails), []*int{ptr(1), nil}) {
		t.Errorf("adopted %+v", adopted.Emails)
	}
	if cleared := contactBase().WithoutOrigins(); !reflect.DeepEqual(origins(cleared.Emails), []*int{nil, nil}) {
		t.Errorf("cleared %+v", cleared.Emails)
	}
}

func TestAContactsNameAndSortKey(t *testing.T) {
	cases := []struct {
		details    ContactDetails
		name, sort string
	}{
		{ContactDetails{DisplayName: " Anna Ö ", FamilyName: "Örn"}, "Anna Ö", "}rn"},
		{ContactDetails{GivenName: "Åsa", FamilyName: " "}, "Åsa", "{sa"},
		{ContactDetails{Organization: "Café Ünter"}, "Café Ünter", "cafe unter"},
		{ContactDetails{Emails: []Labeled{{Value: " x@example.org "}}}, "x@example.org", "x@example.org"},
	}
	for _, c := range cases {
		if got := c.details.Name(); got != c.name {
			t.Errorf("name %q", got)
		}
		if got := c.details.SortKey(); got != c.sort {
			t.Errorf("sort key %q", got)
		}
	}
	if got := (ContactDetails{FamilyName: strings.Repeat("z", 400)}).SortKey(); len(got) != 256 {
		t.Errorf("sort key of %d", len(got))
	}
}
