// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
)

// The port of Tests/OutwrightSyncTests/ContactMappingTests.swift. PhotoCheckTests.swift is
// adapters/vcard's photo_test.go, which SafePhoto here hands on to.

func sampleCard(t *testing.T) vcard.Card {
	t.Helper()
	text := strings.Join([]string{
		"BEGIN:VCARD", "VERSION:4.0", "FN:Bo Lind",
		"item1.EMAIL;TYPE=work:a@example.org", "item1.X-ABLabel:Jobb",
		"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
		"TEL;TYPE=cell:+461", "TEL;TYPE=home:+462",
		"ADR;TYPE=work:;;Storgatan 1;Lund;;22222;", "ADR;TYPE=home:;;Lillgatan 2;Malmö;;21111;",
		"END:VCARD", "",
	}, "\r\n")
	cards, err := vcard.Read([]byte(text))
	if err != nil || len(cards) == 0 {
		t.Fatalf("read: %v", err)
	}
	return cards[0]
}

func typeValues(card vcard.Card, name string) [][]string {
	var out [][]string
	for _, p := range card.Properties {
		if p.Name != name {
			continue
		}
		var values []string
		for _, param := range p.Params {
			values = append(values, param.Values...)
		}
		out = append(out, values)
	}
	return out
}

func TestAnEditOfTheDetailsReachesTheEntryItWasReadFrom(t *testing.T) {
	card := sampleCard(t)
	details := Details(card.Fields())
	details.Emails = details.Emails[1:]
	details.Emails[0].Value = "b2@example.org"
	details.Phones = details.Phones[1:]
	details.Phones[0].Value = "+4629"
	details.Addresses = details.Addresses[1:]
	details.Addresses[0].Street = "Lillgatan 3"
	edited := card.Applying(Written(details, nil))
	var groups []string
	for _, p := range edited.Properties {
		if p.Name == "EMAIL" {
			groups = append(groups, p.Group)
		}
	}
	if !slices.Equal(groups, []string{"item2"}) {
		t.Errorf("email groups: %v", groups)
	}
	if !slices.ContainsFunc(edited.Properties, func(p vcard.Property) bool { return p.Group == "item2" && p.Name == "X-ABLABEL" }) {
		t.Error("item2's label lost")
	}
	if slices.ContainsFunc(edited.Properties, func(p vcard.Property) bool { return p.Group == "item1" }) {
		t.Error("item1 left")
	}
	for _, name := range []string{"TEL", "ADR"} {
		if got := typeValues(edited, name); len(got) != 1 || !slices.Equal(got[0], []string{"home"}) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestOurListOverAChangedServerCardIsMatchedByValue(t *testing.T) {
	base := sampleCard(t)
	ours := Written(Details(base.Fields()), nil)
	ours.Emails = ours.Emails[1:]
	// On the server, b moved first meanwhile: our entry's place in the base card means nothing there.
	server := base.Fields()
	slices.Reverse(server.Emails)
	merged := Merged(base.Fields(), ours, server)
	if len(merged.Emails) != 1 || merged.Emails[0].Origin != nil {
		t.Errorf("emails: %+v", merged.Emails)
	}
}

// Beyond Swift's tests: what the syncs lean on.

func TestAWrittenCardHasAFormattedName(t *testing.T) {
	f := Written(model.ContactDetails{GivenName: "Bo", FamilyName: "Lind"}, nil)
	if f.FormattedName != "Bo Lind" {
		t.Errorf("FN: %q", f.FormattedName)
	}
	if f := Written(model.ContactDetails{DisplayName: "Boss"}, nil); f.FormattedName != "Boss" {
		t.Errorf("FN: %q", f.FormattedName)
	}
}

func TestANewCardIsVersion4WithAUUID(t *testing.T) {
	card := NewCard(model.ContactDetails{GivenName: "Bo", Emails: []model.Labeled{{Label: "work", Value: "bo@example.org"}}})
	if card.Version != "4.0" || !strings.HasPrefix(card.UID(), "urn:uuid:") || len(card.UID()) != len("urn:uuid:")+36 {
		t.Errorf("card: %+v", card)
	}
	if other := NewCard(model.ContactDetails{GivenName: "Bo"}); other.UID() == card.UID() {
		t.Error("the same UID twice")
	}
	back, err := vcard.Read(vcard.Write(card))
	if err != nil || len(back) != 1 {
		t.Fatalf("read back: %v", err)
	}
	if d := Details(back[0].Fields()); d.Name() != "Bo" || len(d.Emails) != 1 || d.Emails[0].Value != "bo@example.org" {
		t.Errorf("read back: %+v", d)
	}
}

func TestMergedTakesTheOwnersFieldsAndKeepsTheServers(t *testing.T) {
	base := vcard.Fields{GivenName: "Bo", Note: "old", Title: "Engineer"}
	ours := base
	ours.Note = "ours"
	server := base
	server.Title = "Manager"
	server.Note = "theirs"
	got := Merged(base, ours, server)
	if got.Note != "ours" || got.Title != "Manager" || got.GivenName != "Bo" {
		t.Errorf("merged: %+v", got)
	}
}

func TestRevisedReplacesREVInPlace(t *testing.T) {
	card := vcard.Card{Version: "4.0", Properties: []vcard.Property{
		{Name: "UID", Value: "u"}, {Name: "REV", Value: "20200101T000000Z"}, {Name: "FN", Value: "Bo"}, {Name: "REV", Value: "x"},
	}}
	got := Revised(card, time.Date(2026, 11, 19, 10, 11, 12, 0, time.UTC))
	var names []string
	for _, p := range got.Properties {
		names = append(names, p.Name+"="+p.Value)
	}
	if !slices.Equal(names, []string{"UID=u", "REV=20261119T101112Z", "FN=Bo"}) {
		t.Errorf("properties: %v", names)
	}
	if card.Properties[1].Value != "20200101T000000Z" {
		t.Error("the card given changed")
	}
}

func TestContactFromAndWriteKeepTheCardsOtherProperties(t *testing.T) {
	card := sampleCard(t)
	card.Properties = append(card.Properties, vcard.Property{Name: "X-OTHER", Value: "kept"})
	details, photo := ContactFrom(card)
	if details.DisplayName != "Bo Lind" || photo != nil {
		t.Fatalf("details: %+v", details)
	}
	details.Note = "Met at the fair"
	written, err := vcard.Read(Write(model.Contact{Details: details}, &card, time.Now()))
	if err != nil || len(written) != 1 {
		t.Fatalf("read back: %v", err)
	}
	got := written[0]
	if !slices.ContainsFunc(got.Properties, func(p vcard.Property) bool { return p.Name == "X-OTHER" && p.Value == "kept" }) {
		t.Error("X-OTHER lost")
	}
	if Details(got.Fields()).Note != "Met at the fair" {
		t.Error("the note was not written")
	}
	if fresh, err := vcard.Read(Write(model.Contact{Details: details}, nil, time.Now())); err != nil || fresh[0].Version != "4.0" {
		t.Errorf("a new card: %v", err)
	}
}

func TestAGroupIsNoContact(t *testing.T) {
	cards, err := vcard.Read([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nKIND:group\r\nFN:Team\r\nEND:VCARD\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := ServerVersion(vcard.Write(cards[0])); ok {
		t.Error("a group read as a contact")
	}
	if d, _, ok := ServerVersion(vcard.Write(sampleCard(t))); !ok || d.DisplayName != "Bo Lind" {
		t.Errorf("server version: %+v %v", d, ok)
	}
	if _, _, ok := ServerVersion(nil); ok {
		t.Error("nothing read as a contact")
	}
}
