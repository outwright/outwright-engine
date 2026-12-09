// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

func TestDiscardingAFailedChangeBringsTheServersCardBack(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	account := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
	account.CardDAV = "https://dav.example.org/"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SaveAccount(ctx, account))
	must(s.ReplaceAddressBooks(ctx, account.ID, []store.BookListing{{Href: "/book/", Name: "Contacts"}}))
	books, err := s.AddressBooks(ctx, account.ID)
	must(err)
	card := sampleCard(t)
	details, _ := ContactFrom(card)
	_, err = s.UpsertRemoteContact(ctx, store.RemoteContact{Book: books[0].ID, Href: "/book/bo.vcf", ETag: "e1", VCard: vcard.Write(card), Details: details})
	must(err)
	all, err := storedContacts(ctx, s)
	must(err)
	id := all[0].ID
	changed := details
	changed.Note = "the owner's"
	must(s.UpdateContact(ctx, id, changed))

	must(DiscardFailedChange(ctx, s, id))
	got, ok, err := s.Contact(ctx, id)
	must(err)
	if !ok || got.Details.Note != "" || got.Details.DisplayName != "Bo Lind" {
		t.Errorf("contact: %+v", got)
	}
}
