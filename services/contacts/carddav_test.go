// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"errors"
	"github.com/outwright/outwright-engine/adapters/retry"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// TestCardDAVSyncAndQueue is one account's address books on a CardDAV server: cards come in by
// sync, the owner's changes go out through the queue, and the trouble either side can make is met.
// Every step has an address book and names of its own on the one server; Google's CardDAV, which
// lists and names differently, has a server of its own.
func TestCardDAVSyncAndQueue(t *testing.T) {
	h := withContacts(t, true, true)
	s := h.syncer()
	// bookNamed is the stored address book of the name.
	bookNamed := func(name string) model.AddressBookID {
		t.Helper()
		books, err := h.store.AddressBooks(h.ctx, h.account.ID)
		h.must(err)
		for _, b := range books {
			if b.Name == name {
				return b.ID
			}
		}
		t.Fatalf("no address book %q", name)
		return 0
	}
	// editPhone is the owner giving the contact a phone number.
	editPhone := func(name string) model.Contact {
		t.Helper()
		c := h.contactNamed(name)
		d := c.Details
		d.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
		h.must(h.store.UpdateContact(h.ctx, c.ID, d))
		return c
	}
	// own is a syncer on a clock of its own, so the time a step takes does not move the rest.
	own := func(c *testClock) *Syncer {
		return NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, Now: c.Now})
	}

	if !t.Run("the first sync brings every book and card and leaves groups alone; later syncs apply changes and removals, a token the server forgot lists again, an unchanged book is not read", func(t *testing.T) {
		work := h.server.AddBook("Work", false)
		home := h.server.AddBook("Home", false)
		h.server.PutCard(card("a", "Ann", "Ek", ""), "a", work)
		h.server.PutCard(card("b", "Bo", "Berg", ""), "b", work)
		h.server.PutCard(card("c", "Cia", "Ceder", ""), "c", work)
		h.server.PutCard(groupCard, "group-1", work)
		h.server.PutCard(card("d", "Dan", "Dahl", ""), "d", home)
		h.must(s.Sync(h.ctx))
		books, err := h.store.AddressBooks(h.ctx, h.account.ID)
		h.must(err)
		var bookNames []string
		for _, b := range books {
			bookNames = append(bookNames, b.Name)
		}
		slices.Sort(bookNames)
		if !slices.Equal(bookNames, []string{"Home", "Work"}) || !slices.Equal(h.names(), []string{"Ann Ek", "Bo Berg", "Cia Ceder", "Dan Dahl"}) || len(h.server.Cards(work)) != 4 {
			t.Fatalf("books %v, names %v", bookNames, h.names())
		}
		h.server.PutCard(card("a", "Anna", "Ek", ""), "a", work)
		h.server.RemoveCard("b", work)
		h.server.PutCard(card("e", "Eva", "Ek", ""), "e", work)
		h.must(s.Sync(h.ctx))
		if !slices.Equal(h.names(), []string{"Anna Ek", "Cia Ceder", "Dan Dahl", "Eva Ek"}) {
			t.Fatalf("names %v", h.names())
		}
		h.server.ForgetSyncTokens()
		h.server.RemoveCard("c", work)
		h.server.PutCard(card("e", "Evelyn", "Ek", ""), "e", work)
		h.must(s.Sync(h.ctx))
		if !slices.Equal(h.names(), []string{"Anna Ek", "Dan Dahl", "Evelyn Ek"}) {
			t.Fatalf("after the forgotten token: names %v", h.names())
		}
		before := len(h.server.Requests())
		h.must(s.Sync(h.ctx))
		for _, r := range h.server.Requests()[before:] {
			if r.Method == "REPORT" || (r.Method == "PROPFIND" && strings.HasPrefix(r.Path, work.Path)) {
				t.Fatalf("an unchanged book was read again: %s %s", r.Method, r.Path)
			}
		}
	}) {
		return
	}

	if !t.Run("Google's CardDAV is listed on the first sync and goes on from its token; an expired token lists once; a lost create there is found, not duplicated, and never adopts another contact", func(t *testing.T) {
		g := withContacts(t, true, true)
		g.server.BeGoogle()
		g.server.RenameNew()
		book := g.server.AddBook("Address Book", false)
		g.server.PutCard(card("a", "Ann", "Ek", ""), "a", book)
		g.server.PutCard(card("o", "Anna", "Ek", ""), "o", book)
		gs := g.syncer()
		gs.googleCardDAVHost = g.server.URL("/").Hostname()
		g.must(gs.Sync(g.ctx))
		if !slices.Equal(g.names(), []string{"Ann Ek", "Anna Ek"}) {
			t.Fatalf("first sync: names %v", g.names())
		}
		g.server.ForgetSyncTokens()
		g.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
		g.must(gs.Sync(g.ctx))
		before := len(g.server.Requests())
		g.server.PutCard(card("c", "Cia", "Ek", ""), "c", book)
		g.must(gs.Sync(g.ctx))
		if !slices.Equal(g.names(), []string{"Ann Ek", "Anna Ek", "Bo Berg", "Cia Ek"}) {
			t.Fatalf("names %v", g.names())
		}
		for _, r := range g.server.Requests()[before:] {
			if r.Method == "PROPFIND" && r.Path == book.Path {
				t.Fatal("the sync after the expired token listed the book again")
			}
		}
		// A create whose answer was lost: found by its name on a server that renames, not made twice.
		cards := len(g.server.Cards(book))
		id := g.lostCreate(gs)
		if len(g.server.Cards(book)) != cards+1 {
			t.Fatalf("%d cards after the lost answer", len(g.server.Cards(book))-cards)
		}
		g.must(gs.RunChanges(g.ctx))
		if len(g.server.Cards(book)) != cards+1 || len(g.pending()) != 0 {
			t.Fatalf("%d cards after the retry, %d pending", len(g.server.Cards(book))-cards, len(g.pending()))
		}
		// Two look-alikes are not guessed between.
		id2, err := g.store.CreateContact(g.ctx, model.ContactDetails{GivenName: "Two", FamilyName: "Alike"}, nil, g.book().ID)
		g.must(err)
		g.server.DropNextPutAnswer()
		g.mustFail(gs.RunChanges(g.ctx))
		g.server.PutCard(card("twin", "Two", "Alike", ""), "twin", book)
		g.must(gs.RunChanges(g.ctx))
		if c, ok := g.contact(id2); !ok || !c.ChangeFailed {
			t.Error("two look-alikes were guessed between")
		}
		_ = id
		// A create whose first PUT never left has nothing to adopt, though a card has the same name.
		failing := g.failingFirstPut(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
		failing.googleCardDAVHost = g.server.URL("/").Hostname()
		_, err = g.store.CreateContact(g.ctx, model.ContactDetails{GivenName: "Anna", FamilyName: "Ek"}, nil, g.book().ID)
		g.must(err)
		g.mustFail(failing.RunChanges(g.ctx))
		g.must(failing.RunChanges(g.ctx))
		if n := strings.Count(strings.Join(g.names(), ","), "Anna Ek"); n != 2 {
			t.Errorf("names %v", g.names())
		}
	}) {
		return
	}

	if !t.Run("mapping: an edit reaches the entry it was read from, a new card is 4.0 with a UUID and an FN, merging keeps the server's fields, a group is no contact", func(t *testing.T) {
		card := sampleCard(t)
		details := Details(card.Fields())
		details.Emails = details.Emails[1:]
		details.Emails[0].Value = "b2@example.org"
		details.Phones = details.Phones[1:]
		details.Addresses = details.Addresses[1:]
		details.Addresses[0].Street = "Lillgatan 3"
		edited := card.Applying(Written(details, nil))
		var groups []string
		for _, p := range edited.Properties {
			if p.Name == "EMAIL" {
				groups = append(groups, p.Group)
			}
		}
		if !slices.Equal(groups, []string{"item2"}) ||
			!slices.ContainsFunc(edited.Properties, func(p vcard.Property) bool { return p.Group == "item2" && p.Name == "X-ABLABEL" }) ||
			slices.ContainsFunc(edited.Properties, func(p vcard.Property) bool { return p.Group == "item1" }) {
			t.Errorf("email groups %v", groups)
		}
		for _, name := range []string{"TEL", "ADR"} {
			if got := typeValues(edited, name); len(got) != 1 || !slices.Equal(got[0], []string{"home"}) {
				t.Errorf("%s: %v", name, got)
			}
		}
		base := sampleCard(t)
		ours := Written(Details(base.Fields()), nil)
		ours.Emails = ours.Emails[1:]
		server := base.Fields()
		slices.Reverse(server.Emails)
		if merged := Merged(base.Fields(), ours, server); len(merged.Emails) != 1 || merged.Emails[0].Origin != nil {
			t.Errorf("our list over a changed server card: %+v", merged.Emails)
		}
		fields := vcard.Fields{GivenName: "Bo", Note: "old", Title: "Engineer"}
		mine, theirs := fields, fields
		mine.Note, theirs.Title, theirs.Note = "ours", "Manager", "theirs"
		if got := Merged(fields, mine, theirs); got.Note != "ours" || got.Title != "Manager" {
			t.Errorf("merged %+v", got)
		}
		fresh := NewCard(model.ContactDetails{GivenName: "Bo", Emails: []model.Labeled{{Label: "work", Value: "bo@example.org"}}})
		back, err := vcard.Read(vcard.Write(fresh))
		if fresh.Version != "4.0" || !strings.HasPrefix(fresh.UID(), "urn:uuid:") || len(fresh.UID()) != len("urn:uuid:")+36 || err != nil || len(back) != 1 ||
			Details(back[0].Fields()).Emails[0].Value != "bo@example.org" || Written(model.ContactDetails{DisplayName: "Boss"}, nil).FormattedName != "Boss" ||
			Written(model.ContactDetails{GivenName: "Bo", FamilyName: "Lind"}, nil).FormattedName != "Bo Lind" {
			t.Errorf("new card %+v, %v", fresh, err)
		}
		revised := Revised(vcard.Card{Version: "4.0", Properties: []vcard.Property{{Name: "UID", Value: "u"}, {Name: "REV", Value: "x"}, {Name: "FN", Value: "Bo"}, {Name: "REV", Value: "y"}}},
			time.Date(2026, 11, 19, 10, 11, 12, 0, time.UTC))
		var seen []string
		for _, p := range revised.Properties {
			seen = append(seen, p.Name+"="+p.Value)
		}
		if !slices.Equal(seen, []string{"UID=u", "REV=20261119T101112Z", "FN=Bo"}) {
			t.Errorf("properties %v", seen)
		}
		other := sampleCard(t)
		other.Properties = append(other.Properties, vcard.Property{Name: "X-OTHER", Value: "kept"})
		parsed, photo := ContactFrom(other)
		parsed.Note = "Met at the fair"
		written, err := vcard.Read(Write(model.Contact{Details: parsed}, &other, time.Now()))
		if photo != nil || err != nil || len(written) != 1 || Details(written[0].Fields()).Note != "Met at the fair" ||
			!slices.ContainsFunc(written[0].Properties, func(p vcard.Property) bool { return p.Name == "X-OTHER" && p.Value == "kept" }) {
			t.Errorf("write %v", err)
		}
		group, err := vcard.Read([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nKIND:group\r\nFN:Team\r\nEND:VCARD\r\n"))
		h.must(err)
		if _, _, ok := ServerVersion(vcard.Write(group[0])); ok {
			t.Error("a group read as a contact")
		}
		if d, _, ok := ServerVersion(vcard.Write(sampleCard(t))); !ok || d.DisplayName != "Bo Lind" {
			t.Errorf("server version %+v", d)
		}
	}) {
		return
	}

	if !t.Run("the owner's create, rename, edits and delete reach the server, a 3.0 card stays 3.0 with what it held", func(t *testing.T) {
		book := h.server.AddBook("Own", false)
		h.server.PutCard(card("ob", "Olle", "Berg", "", "X-SOCIALPROFILE;TYPE=x:https://social.example.org/bo"), "ob", book)
		old := strings.Join([]string{"BEGIN:VCARD", "VERSION:3.0", "UID:old", "FN:Gunnar Old", "N:Old;Gunnar;;;",
			"X-ABUID:5C0F1A2B-1111-2222-3333-444455556666:ABPerson", "item1.X-ABDATE:2010-05-01", "item1.X-ABLabel:_$!<Anniversary>!$_", "END:VCARD"}, "\r\n") + "\r\n"
		h.server.PutCard(old, "old", book)
		h.must(s.Sync(h.ctx))
		created, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person", Title: "Chief",
			Emails: []model.Labeled{{Label: "home", Value: "ny@example.org"}}}, nil, bookNamed("Own"))
		h.must(err)
		h.must(s.RunChanges(h.ctx))
		var newCard vcard.Card
		for uid := range h.server.Cards(book) {
			if uid != "ob" && uid != "old" {
				newCard = h.serverCard(book, uid)
			}
		}
		if f := newCard.Fields(); !strings.HasPrefix(newCard.UID(), "urn:uuid:") || len(f.Emails) != 1 || f.Emails[0].Value != "ny@example.org" || f.Title != "Chief" || f.FormattedName != "Ny Person" {
			t.Fatalf("new card %+v", newCard)
		}
		// A rename keeps the FN written, and a second edit after the send reaches the entry it was meant for.
		bo := editPhone("Olle Berg")
		h.must(s.RunChanges(h.ctx))
		boCard := h.serverCard(book, "ob")
		has := func(card vcard.Card, name string) bool {
			return slices.ContainsFunc(card.Properties, func(p vcard.Property) bool { return strings.EqualFold(p.Name, name) })
		}
		if got := phones(boCard); !slices.Equal(got, []string{"+46 70 000 00 00"}) || !has(boCard, "X-SOCIALPROFILE") || !has(boCard, "REV") {
			t.Fatalf("card %s", h.server.Cards(book)["ob"])
		}
		renamed := h.contactNamed("Olle Berg").Details
		renamed.GivenName = "Ola"
		h.must(h.store.UpdateContact(h.ctx, bo.ID, renamed))
		h.must(s.RunChanges(h.ctx))
		if f := h.serverCard(book, "ob").Fields(); f.GivenName != "Ola" || f.FormattedName != "Olle Berg" || len(f.Phones) != 1 {
			t.Errorf("renamed card %+v", f)
		}
		// 3.0 stays 3.0 and keeps its unknown properties.
		gun := h.contactNamed("Gunnar Old")
		edited := gun.Details
		edited.Organization = "Exempel AB"
		h.must(h.store.UpdateContact(h.ctx, gun.ID, edited))
		h.must(s.RunChanges(h.ctx))
		back := h.serverCard(book, "old")
		if back.Version != "3.0" || back.Fields().Organization != "Exempel AB" || !has(back, "X-ABUID") || !has(back, "X-ABDATE") || !has(back, "X-ABLABEL") {
			t.Fatalf("3.0 card %s", h.server.Cards(book)["old"])
		}
		h.must(h.store.DeleteContact(h.ctx, bo.ID))
		h.must(h.store.DeleteContact(h.ctx, created))
		h.must(h.store.DeleteContact(h.ctx, gun.ID))
		h.must(s.RunChanges(h.ctx))
		if n := len(h.server.Cards(book)); n != 0 || len(h.pending()) != 0 {
			t.Fatalf("%d cards left, %d pending", n, len(h.pending()))
		}
	}) {
		return
	}

	if !t.Run("a create whose answer was lost is not duplicated, keeps another client's edits and another card of the same name; a delete after it removes the card", func(t *testing.T) {
		book := h.server.AddBook("Lost", false)
		h.server.PutCard(card("anna", "Anna", "Lost", ""), "anna", book)
		h.must(s.Sync(h.ctx))
		lost := func(given string) model.ContactID {
			t.Helper()
			id, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: given, FamilyName: "Lost"}, nil, bookNamed("Lost"))
			h.must(err)
			h.server.DropNextPutAnswer()
			h.mustFail(s.RunChanges(h.ctx))
			return id
		}
		cards := len(h.server.Cards(book))
		id := lost("Ny")
		if len(h.server.Cards(book)) != cards+1 {
			t.Fatalf("%d cards", len(h.server.Cards(book)))
		}
		// Another client edits the card that landed; the owner edits too: both stay, once.
		var name, text string
		for n, c := range h.server.Cards(book) {
			if strings.Contains(c, "Ny") {
				name, text = n, c
			}
		}
		h.server.PutCard(strings.Replace(text, "END:VCARD", "NOTE:From the other client\r\nX-SOCIALPROFILE:https://social.example.org/ny\r\nEND:VCARD", 1), name, book)
		c, _ := h.contact(id)
		edited := c.Details
		edited.Organization = "Exempel AB"
		h.must(h.store.UpdateContact(h.ctx, id, edited))
		h.must(s.RunChanges(h.ctx))
		final := h.serverCard(book, name)
		if f := final.Fields(); len(h.server.Cards(book)) != cards+1 || f.Organization != "Exempel AB" || f.Note != "From the other client" ||
			!slices.ContainsFunc(final.Properties, func(p vcard.Property) bool { return p.Name == "X-SOCIALPROFILE" }) || len(h.pending()) != 0 {
			t.Fatalf("%d cards, card %+v", len(h.server.Cards(book)), f)
		}
		h.must(s.Sync(h.ctx))
		if !slices.Contains(h.names(), "Ny Lost") {
			t.Errorf("names %v", h.names())
		}
		// A delete after a lost create answer removes the card; a delete before any send makes no request.
		gone := lost("Gone")
		h.must(h.store.DeleteContact(h.ctx, gone))
		h.must(s.RunChanges(h.ctx))
		if _, ok := h.contact(gone); ok || len(h.server.Cards(book)) != cards+1 {
			t.Errorf("the contact stayed or %d cards", len(h.server.Cards(book)))
		}
		never, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Never", FamilyName: "Sent"}, nil, bookNamed("Lost"))
		h.must(err)
		h.must(h.store.DeleteContact(h.ctx, never))
		requests := len(h.server.Requests())
		h.must(s.RunChanges(h.ctx))
		if n := len(h.server.Requests()) - requests; n != 0 {
			t.Errorf("%d requests", n)
		}
		// A retried create looks for its own UID and never adopts a card that only has its name.
		retry := h.failingFirstPut(io.ErrUnexpectedEOF)
		_, err = h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Anna", FamilyName: "Lost"}, nil, bookNamed("Lost"))
		h.must(err)
		h.mustFail(retry.RunChanges(h.ctx))
		h.must(retry.RunChanges(h.ctx))
		if n := 0; slices.Contains(h.names(), "Anna Lost") {
			for _, got := range h.names() {
				if got == "Anna Lost" {
					n++
				}
			}
			if etags, err := h.store.RemoteContactETags(h.ctx, bookNamed("Lost")); err != nil || n != 2 || len(etags) != 3 {
				t.Errorf("%d Annas, held under %d places, %v", n, len(etags), err)
			}
		} else {
			t.Errorf("names %v", h.names())
		}
	}) {
		return
	}

	if !t.Run("a conflict keeps the owner's edit and the server's version, an edit during a send that meets one is held, a delete that meets one is a failed change, a gone book fails the change", func(t *testing.T) {
		book := h.server.AddBook("Conflicts", false)
		for _, c := range [][2]string{{"c1", "Uno"}, {"c2", "Dos"}, {"c3", "Tres"}, {"c4", "Cuatro"}} {
			h.server.PutCard(card(c[0], c[1], "Berg", ""), c[0], book)
		}
		h.must(s.Sync(h.ctx))
		one := h.contactNamed("Uno Berg")
		mine := one.Details
		mine.DisplayName = "Uno Own"
		h.must(h.store.UpdateContact(h.ctx, one.ID, mine))
		serverText := card("c1", "Uno", "Server", "")
		h.server.PutCard(serverText, "c1", book)
		h.must(s.Sync(h.ctx))
		after, _ := h.contact(one.ID)
		if after.Details.Name() != "Uno Server" || after.Conflict == nil || after.Conflict.Name() != "Uno Own" || h.server.Cards(book)["c1"] != serverText || len(h.pending()) != 0 {
			t.Fatalf("after %+v", after)
		}
		two := h.contactNamed("Dos Berg")
		first := two.Details
		first.Organization = "First AB"
		h.must(h.store.UpdateContact(h.ctx, two.ID, first))
		h.server.PutCard(card("c2", "Dos", "Server", ""), "c2", book)
		second := first
		second.Organization = "Second AB"
		edited := false
		h.server.BeforeNextPut(func() { edited = h.store.UpdateContact(h.ctx, two.ID, second) == nil })
		h.must(s.RunChanges(h.ctx))
		h.must(s.Sync(h.ctx))
		held, _ := h.contact(two.ID)
		if !edited || held.Details.FamilyName != "Server" || held.Conflict == nil || held.Conflict.Organization != "Second AB" || held.Conflict.FamilyName != "Berg" || len(h.pending()) != 0 {
			t.Fatalf("edited %v, held %+v", edited, held.Conflict)
		}
		three := h.contactNamed("Tres Berg")
		h.must(h.store.DeleteContact(h.ctx, three.ID))
		h.server.PutCard(card("c3", "Tres", "Server", ""), "c3", book)
		h.must(s.Sync(h.ctx))
		if failed := h.contactNamed("Tres Server"); failed.ID != three.ID || !failed.ChangeFailed || failed.Conflict != nil || len(h.pending()) != 0 {
			t.Fatalf("failed %+v", failed)
		}
		// Discarding a failed change brings the server's version back, and the contact is no longer frozen.
		h.must(DiscardFailedChange(h.ctx, h.store, three.ID))
		h.server.PutCard(card("c3", "Tres", "Lind", ""), "c3", book)
		h.must(s.Sync(h.ctx))
		if c, _ := h.contact(three.ID); c.ChangeFailed || c.Details.Name() != "Tres Lind" {
			t.Errorf("after discard %+v", c.Details)
		}
		four := h.contactNamed("Cuatro Berg")
		mine = four.Details
		mine.DisplayName = "Cuatro Own"
		h.must(h.store.UpdateContact(h.ctx, four.ID, mine))
		h.server.RemoveBook(book)
		_ = s.Sync(h.ctx)
		if gone, ok := h.contact(four.ID); !ok || !gone.ChangeFailed || gone.Details.Name() != "Cuatro Own" {
			t.Errorf("gone %+v", gone)
		}
	}) {
		return
	}

	if !t.Run("a refusal for good fails the change at once, a locked card is tried later, connection and configuration trouble never count, a busy server never fails a change and a lasting one does after hourly tries", func(t *testing.T) {
		book := h.server.AddBook("Trouble", false)
		for _, c := range [][2]string{{"t1", "Eins"}, {"t2", "Zwei"}, {"t3", "Drei"}, {"t4", "Vier"}, {"t5", "Funf"}, {"t6", "Sechs"}} {
			h.server.PutCard(card(c[0], c[1], "Trouble", ""), c[0], book)
		}
		h.must(s.Sync(h.ctx))
		// Refused for good: failed at once.
		refused := editPhone("Eins Trouble")
		h.server.FailWrites(403, 1)
		h.must(s.RunChanges(h.ctx))
		if c, _ := h.contact(refused.ID); !c.ChangeFailed || len(h.pending()) != 0 {
			t.Fatalf("a refusal did not fail the change: %v, %d pending", c.ChangeFailed, len(h.pending()))
		}
		// Locked: tried again later; a stuck server never stops the incoming sync.
		locked := editPhone("Zwei Trouble")
		h.server.FailWrites(423, 1)
		h.mustFail(s.RunChanges(h.ctx))
		if c, _ := h.contact(locked.ID); c.ChangeFailed || len(h.pending()) != 1 {
			t.Fatalf("failed %v, %d pending", c.ChangeFailed, len(h.pending()))
		}
		h.server.FailWrites(503, 1_000)
		h.server.PutCard(card("t7", "Sieben", "Trouble", ""), "t7", book)
		h.mustFail(s.Sync(h.ctx))
		if !slices.Contains(h.names(), "Sieben Trouble") || len(h.pending()) != 1 {
			t.Fatalf("names %v, %d pending", h.names(), len(h.pending()))
		}
		h.server.FailWrites(0, 0)
		h.must(s.RunChanges(h.ctx))
		if got := phones(h.serverCard(book, "t2")); !slices.Equal(got, []string{"+46 70 000 00 00"}) || len(h.pending()) != 0 {
			t.Fatalf("phones %v", got)
		}
		// Connection and configuration trouble never count towards failing (a server of its own: the redirect stays).
		t2 := withContacts(t, true, true)
		book2 := t2.server.AddBook("Work", false)
		t2.server.PutCard(card("b", "Bo", "Berg", ""), "b", book2)
		s2 := t2.syncer()
		t2.must(s2.Sync(t2.ctx))
		bo := t2.contactNamed("Bo Berg")
		edited := bo.Details
		edited.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
		t2.must(t2.store.UpdateContact(t2.ctx, bo.ID, edited))
		down := t2.downSyncer()
		for range 12 {
			if se := t2.mustFail(down.RunChanges(t2.ctx)); se.Code() != "dav.net" {
				t.Fatalf("code %s", se.Code())
			}
		}
		t2.server.Redirect(book2.Path+"b.vcf", "https://elsewhere.example.net/b.vcf")
		for range 12 {
			se := t2.mustFail(s2.RunChanges(t2.ctx))
			var de *dav.Error
			if !errors.As(se, &de) || de.Kind != dav.KindOffDomainRedirect {
				t.Fatalf("err %v", se)
			}
		}
		if c, _ := t2.contact(bo.ID); c.ChangeFailed || len(t2.pending()) != 1 {
			t.Fatalf("failed %v, %d pending", c.ChangeFailed, len(t2.pending()))
		}
		base := len(h.pending())
		// A server that is busy (503, 429, 408) never fails a change, however long it lasts.
		clk := &testClock{now: time.Unix(1_793_966_400, 0)}
		timed := own(clk)
		busy := editPhone("Vier Trouble")
		for _, status := range []int{503, 429, 408} {
			h.server.FailWrites(status, 3*serverAttempts*lasting(status))
			for range 3 * serverAttempts {
				_ = timed.RunChanges(h.ctx)
				clk.pass(time.Hour)
			}
			if c, _ := h.contact(busy.ID); c.ChangeFailed || len(h.pending()) != base+1 {
				t.Fatalf("%d failed the change (%d pending)", status, len(h.pending()))
			}
			h.server.FailWrites(0, 0)
		}
		h.must(timed.RunChanges(h.ctx))
		if c, _ := h.contact(busy.ID); c.ChangeFailed || len(h.pending()) != base {
			t.Fatalf("not sent: %d pending", len(h.pending()))
		}
		// Other trouble (423) counts once in ten minutes, however many runs; ten tries fail it.
		locked = editPhone("Funf Trouble")
		h.server.FailWrites(423, 1_000)
		for range 3 * serverAttempts {
			_ = timed.RunChanges(h.ctx)
			clk.pass(time.Second)
		}
		for try := 2; try < serverAttempts; try++ {
			clk.pass(10 * time.Minute)
			_ = timed.RunChanges(h.ctx)
			if c, _ := h.contact(locked.ID); c.ChangeFailed {
				t.Fatalf("failed at try %d", try)
			}
		}
		clk.pass(10 * time.Minute)
		_ = timed.RunChanges(h.ctx)
		if c, _ := h.contact(locked.ID); !c.ChangeFailed || len(h.pending()) != base {
			t.Fatalf("not failed after its tries: %d pending", len(h.pending()))
		}
		h.server.FailWrites(0, 0)
		// A lasting 500 is counted once an hour, fails the change, and the one behind it goes; its code is kept.
		ahead, behind := "Sechs Trouble", "Sieben Trouble"
		if h.contactNamed(behind).ID < h.contactNamed(ahead).ID {
			ahead, behind = behind, ahead
		}
		first := editPhone(ahead)
		editPhone(behind)
		for i := range 6 * (serverAttempts - 1) {
			h.server.FailWrites(500, 1)
			_ = timed.RunChanges(h.ctx)
			clk.pass(10 * time.Minute)
			if c, _ := h.contact(first.ID); c.ChangeFailed || len(h.pending()) != base+2 {
				t.Fatalf("failed early at %d: %d pending", i, len(h.pending()))
			}
			if i == 0 {
				standings, err := h.store.QueueStandings(h.ctx)
				h.must(err)
				found := false
				for _, q := range standings {
					if q.Account == h.account.ID && q.Area == "contacts" && q.Attempts == 1 && q.Code == "dav.status.500" && !q.Oldest.IsZero() {
						found = true
					}
				}
				if !found {
					t.Fatalf("standings %+v", standings)
				}
			}
		}
		h.server.FailWrites(500, 1)
		_ = timed.RunChanges(h.ctx)
		if c, _ := h.contact(first.ID); !c.ChangeFailed || len(h.pending()) != base || h.contactNamed(behind).ChangeFailed {
			t.Fatalf("a lasting 500 did not fail the change and send the next: %d pending", len(h.pending()))
		}
		h.server.FailWrites(0, 0)
	}) {
		return
	}

	if !t.Run("a card held without an ETag, and an unreadable one, are fetched again before anything is sent; discarding brings the server's card back", func(t *testing.T) {
		book := h.server.AddBook("Discards", false)
		h.server.PutCard(card("d1", "Uni", "Disc", "uni@example.org"), "d1", book)
		h.server.PutCard(card("d2", "Duo", "Disc", ""), "d2", book)
		h.must(s.Sync(h.ctx))
		uni := h.contactNamed("Uni Disc")
		own1 := uni.Details
		own1.FamilyName = "Own"
		h.must(h.store.UpdateContact(h.ctx, uni.ID, own1))
		h.server.FailWrites(403, 1)
		h.must(s.RunChanges(h.ctx))
		if c, _ := h.contact(uni.ID); !c.ChangeFailed {
			t.Fatal("not failed")
		}
		h.must(DiscardFailedChange(h.ctx, h.store, uni.ID))
		after, _ := h.contact(uni.ID)
		if after.ChangeFailed || after.Details.Name() != "Uni Disc" || len(after.Details.Emails) != 1 || after.Details.Emails[0].Value != "uni@example.org" || len(h.pending()) != 0 {
			t.Fatalf("after %+v", after)
		}
		// The server changes it again while the failure waits: the discard fetches the latest version.
		duo := h.contactNamed("Duo Disc")
		h.must(h.store.DeleteContact(h.ctx, duo.ID))
		h.server.PutCard(card("d2", "Duo", "Theirs", ""), "d2", book)
		h.must(s.Sync(h.ctx))
		h.server.PutCard(card("d2", "Duo", "Latest", ""), "d2", book)
		h.must(DiscardFailedChange(h.ctx, h.store, duo.ID))
		h.must(s.Sync(h.ctx))
		if c, _ := h.contact(duo.ID); c.Details.Name() != "Duo Latest" || c.ChangeFailed {
			t.Errorf("after the discard %+v", c.Details)
		}
		// A restored store brings the card back from what it kept.
		st, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
		h.must(err)
		defer st.Close()
		e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
		account := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
		account.CardDAV = "https://dav.example.org/"
		h.must(st.SaveAccount(h.ctx, account))
		h.must(st.ReplaceAddressBooks(h.ctx, account.ID, []store.BookListing{{Href: "/book/", Name: "Contacts"}}))
		books, err := st.AddressBooks(h.ctx, account.ID)
		h.must(err)
		sample := sampleCard(t)
		details, _ := ContactFrom(sample)
		_, err = st.UpsertRemoteContact(h.ctx, store.RemoteContact{Book: books[0].ID, Href: "/book/bo.vcf", ETag: "e1", VCard: vcard.Write(sample), Details: details})
		h.must(err)
		all, err := storedContacts(h.ctx, st)
		h.must(err)
		changed := details
		changed.Note = "the owner's"
		h.must(st.UpdateContact(h.ctx, all[0].ID, changed))
		h.must(DiscardFailedChange(h.ctx, st, all[0].ID))
		if got, ok, err := st.Contact(h.ctx, all[0].ID); err != nil || !ok || got.Details.Note != details.Note {
			t.Errorf("restored %+v, %v", got.Details, err)
		}
	}) {
		return
	}

	if !t.Run("the owner's change sent by a sync nobody waits for is not spaced", func(t *testing.T) {
		h.server.AddBook("Unspaced", false)
		h.must(s.Sync(h.ctx))
		_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Unspaced", FamilyName: "Own"}, nil, bookNamed("Unspaced"))
		h.must(err)
		sent := &writes{}
		behind := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service, HTTP: &http.Client{Transport: sent}})
		h.must(behind.Sync(retry.Paced(h.ctx)))
		if sent, spaced := sent.counted(); sent == 0 || spaced != 0 {
			t.Errorf("the owner's change: %d writes, %d of them spaced", sent, spaced)
		}
	}) {
		return
	}

	t.Run("an account without CardDAV syncs nothing, a retired syncer does nothing, and a contact moves its mail to Focused, also with the server down", func(t *testing.T) {
		for _, off := range []string{"no address", "turned off", "graph"} {
			account := h.account
			switch off {
			case "no address":
				account.CardDAV = ""
			case "turned off":
				account.CardDAVOff = true
			case "graph":
				account.ContactsVia = model.ContactsViaGraph
			}
			before, names := len(h.server.Requests()), len(h.names())
			quiet := NewSyncer(Config{Account: account, Store: h.store, Accounts: h.service})
			h.must(quiet.Sync(h.ctx))
			h.must(quiet.RunChanges(h.ctx))
			if n := len(h.server.Requests()) - before; n != 0 || len(h.names()) != names {
				t.Fatalf("%s: %d requests", off, n)
			}
		}
		retired := h.syncer()
		retired.Retire()
		if err := retired.Sync(h.ctx); !errors.Is(err, &SyncError{Kind: KindCancelled}) {
			t.Errorf("retired: %v", err)
		}
		inbox := h.mail("bo@example.org", "shop@example.org", "own@example.org")
		h.must(h.store.SetOverride(h.ctx, "shop@example.org", model.InboxOther))
		book := h.server.AddBook("Mail", false)
		h.server.PutCard(card("m1", "Mailed", "Bo", "bo@example.org"), "m1", book)
		h.server.PutCard(card("m2", "Mailed", "Shop", "shop@example.org"), "m2", book)
		h.must(s.Sync(h.ctx))
		got := h.classes(inbox)
		if got["bo@example.org"] != model.InboxFocused || got["shop@example.org"] != model.InboxOther || got["own@example.org"] != model.InboxOther {
			t.Fatalf("classes %v", got)
		}
		_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Own", Emails: []model.Labeled{{Value: "own@example.org"}}}, nil, bookNamed("Mail"))
		h.must(err)
		h.mustFail(h.downSyncer().Sync(h.ctx))
		if got := h.classes(inbox); got["own@example.org"] != model.InboxFocused {
			t.Errorf("classes %v", got)
		}
	})

}
