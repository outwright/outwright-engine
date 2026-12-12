// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"bytes"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
)

// onlyCard is the one card the fake holds in book, and its uid.
func (h *harness) onlyCard(book *url.URL) (string, vcard.Card) {
	h.t.Helper()
	cards := h.server.Cards(book)
	if len(cards) != 1 {
		h.t.Fatalf("%d cards", len(cards))
	}
	for uid := range cards {
		return uid, h.serverCard(book, uid)
	}
	return "", vcard.Card{}
}

func TestACreatedContactReachesTheServerWithFN(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person"}, nil, h.book().ID)
	h.must(err)

	h.must(s.RunChanges(h.ctx))

	if _, c := h.onlyCard(book); c.Fields().FormattedName != "Ny Person" {
		t.Fatalf("FN %q", c.Fields().FormattedName)
	}
}

func TestACreatedContactCarriesItsTitleAndPhoto(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	photo := []byte{0xFF, 0xD8, 0xFF, 0xE0, 1, 2, 3}
	_, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person", Title: "Chef"}, photo, h.book().ID)
	h.must(err)

	h.must(s.RunChanges(h.ctx))

	_, c := h.onlyCard(book)
	if f := c.Fields(); f.Title != "Chef" || !bytes.Equal(f.Photo, photo) {
		t.Fatalf("title %q photo %v", f.Title, f.Photo)
	}
	waiting, err := h.store.PhotosToSend(h.ctx, h.account.ID)
	h.must(err)
	if len(waiting) != 0 {
		t.Fatal("a card carries its photo: none waits apart")
	}
}

func TestARenamedContactKeepsFNOnTheServer(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	renamed := bo.Details
	// The editor blanks the display name when the name changes.
	renamed.GivenName, renamed.DisplayName = "Bosse", ""
	h.must(h.store.UpdateContact(h.ctx, bo.ID, renamed))

	h.must(s.RunChanges(h.ctx))

	if f := h.serverCard(book, "b").Fields(); f.FormattedName != "Bosse Berg" || f.GivenName != "Bosse" {
		t.Fatalf("FN %q given %q", f.FormattedName, f.GivenName)
	}
}

func TestASecondEditAfterASendReachesTheEntryItWasMeantFor(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", "",
		"item1.EMAIL;TYPE=work:a@example.org", "item1.X-ABLabel:Jobb",
		"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
		"item3.EMAIL;TYPE=other:c@example.org", "item3.X-ABLabel:Klubb"), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	details := h.contactNamed("Bo Berg").Details
	details.Emails = details.Emails[1:]
	h.must(h.store.UpdateContact(h.ctx, h.contactNamed("Bo Berg").ID, details))
	h.must(s.RunChanges(h.ctx))
	// The second edit starts from what is held now, after the first was sent.
	bo := h.contactNamed("Bo Berg")
	second := bo.Details
	second.Emails[1].Value = "c2@example.org"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, second))
	h.must(s.RunChanges(h.ctx))

	var groups, values []string
	var types [][]string
	for _, p := range h.serverCard(book, "b").Properties {
		if p.Name != "EMAIL" {
			continue
		}
		groups, values = append(groups, p.Group), append(values, p.Value)
		var v []string
		for _, param := range p.Params {
			v = append(v, param.Values...)
		}
		types = append(types, v)
	}
	if !slices.Equal(groups, []string{"item2", "item3"}) || !slices.Equal(values, []string{"b@example.org", "c2@example.org"}) ||
		!slices.EqualFunc(types, [][]string{{"home"}, {"other"}}, slices.Equal[[]string]) {
		t.Fatalf("groups %v values %v types %v", groups, values, types)
	}
}

// queuedEdit is Bo Berg on the server and synced, with the owner's new phone number queued.
func queuedEdit(h *harness) (*url.URL, *Syncer, model.Contact) {
	h.t.Helper()
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	edited := bo.Details
	edited.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
	h.must(h.store.UpdateContact(h.ctx, bo.ID, edited))
	return book, s, bo
}

func TestALockedCardIsTriedAgainLater(t *testing.T) {
	h := withContacts(t, true, true)
	book, s, bo := queuedEdit(h)
	h.server.FailWrites(423, 1)
	h.mustFail(s.RunChanges(h.ctx))
	if c, _ := h.contact(bo.ID); c.ChangeFailed || len(h.pending()) != 1 {
		t.Fatalf("failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}

	h.must(s.RunChanges(h.ctx))

	if got := phones(h.serverCard(book, "b")); !slices.Equal(got, []string{"+46 70 000 00 00"}) {
		t.Fatalf("phones %v", got)
	}
}

func TestAStuckChangeDoesNotStopIncomingSync(t *testing.T) {
	h := withContacts(t, true, true)
	book, s, _ := queuedEdit(h)
	h.server.FailWrites(503, 1_000)
	h.server.PutCard(card("c", "Cia", "Ceder", ""), "c", book)

	h.mustFail(s.Sync(h.ctx))

	if got := h.names(); !slices.Equal(got, []string{"Bo Berg", "Cia Ceder"}) || len(h.pending()) != 1 {
		t.Fatalf("names %v pending %d", got, len(h.pending()))
	}
}

func TestAChangeRefusedByTheServerTenTimesIsMarkedFailed(t *testing.T) {
	h, s, c := queuedEditOnAClock(t)
	bo := h.contactNamed("Bo Berg")
	h.server.FailWrites(423, 1_000)
	for range 9 {
		h.mustFail(s.Sync(h.ctx))
		c.pass(10 * time.Minute)
	}
	if c, _ := h.contact(bo.ID); c.ChangeFailed || len(h.pending()) != 1 {
		t.Fatalf("given up early: failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}

	_ = s.Sync(h.ctx)

	after, _ := h.contact(bo.ID)
	if len(h.pending()) != 0 || !after.ChangeFailed || len(after.Details.Phones) != 1 || after.Details.Phones[0].Value != "+46 70 000 00 00" {
		t.Fatalf("after %+v pending %d", after, len(h.pending()))
	}
}

func TestARefusalForGoodFailsTheChangeAtOnce(t *testing.T) {
	h := withContacts(t, true, true)
	_, s, bo := queuedEdit(h)
	h.server.FailWrites(403, 1)

	h.must(s.RunChanges(h.ctx))

	if c, _ := h.contact(bo.ID); !c.ChangeFailed || len(h.pending()) != 0 {
		t.Fatalf("failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}
}

func TestConnectionFailuresDoNotCountTowardsFailing(t *testing.T) {
	h := withContacts(t, true, true)
	_, _, bo := queuedEdit(h)
	s := h.downSyncer()
	for range 12 {
		if se := h.mustFail(s.RunChanges(h.ctx)); se.Code() != "dav.net" {
			t.Fatalf("code %s", se.Code())
		}
	}
	if c, _ := h.contact(bo.ID); c.ChangeFailed || len(h.pending()) != 1 {
		t.Fatalf("failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}
}

func TestConfigurationErrorsDoNotCountTowardsFailing(t *testing.T) {
	h := withContacts(t, true, true)
	book, s, bo := queuedEdit(h)
	h.server.Redirect(book.Path+"b.vcf", "https://elsewhere.example.net/b.vcf")
	for range 12 {
		se := h.mustFail(s.RunChanges(h.ctx))
		var de *dav.Error
		if !errors.As(se, &de) || de.Kind != dav.KindOffDomainRedirect {
			t.Fatalf("err %v", se)
		}
	}
	if c, _ := h.contact(bo.ID); c.ChangeFailed || len(h.pending()) != 1 {
		t.Fatalf("failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}
}

func TestDiscardingAFailedChangeBringsBackTheServersVersion(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", "bo@example.org"), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	own := bo.Details
	own.FamilyName = "Own"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, own))
	h.server.FailWrites(403, 1)
	h.must(s.RunChanges(h.ctx))
	if c, _ := h.contact(bo.ID); !c.ChangeFailed {
		t.Fatal("not failed")
	}

	h.must(DiscardFailedChange(h.ctx, h.store, bo.ID))

	after, _ := h.contact(bo.ID)
	if after.ChangeFailed || after.Details.Name() != "Bo Berg" || len(after.Details.Emails) != 1 ||
		after.Details.Emails[0].Value != "bo@example.org" || len(h.pending()) != 0 {
		t.Fatalf("after %+v", after)
	}
	// No longer frozen: the server's next version comes in.
	h.server.PutCard(card("b", "Bo", "Lind", ""), "b", book)
	h.must(s.Sync(h.ctx))
	if c, _ := h.contact(bo.ID); c.Details.Name() != "Bo Lind" {
		t.Fatalf("name %q", c.Details.Name())
	}
}

func TestDiscardingAFailedChangeFetchesTheServersLatestVersion(t *testing.T) {
	for _, syncCollection := range []bool{true, false} {
		h := withContacts(t, syncCollection, true)
		book := h.server.AddBook("Work", false)
		h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
		s := h.syncer()
		h.must(s.Sync(h.ctx))
		bo := h.contactNamed("Bo Berg")
		h.must(h.store.DeleteContact(h.ctx, bo.ID))
		h.server.PutCard(card("b", "Bo", "Server", ""), "b", book)
		h.must(s.Sync(h.ctx))
		if c, _ := h.contact(bo.ID); !c.ChangeFailed {
			t.Fatalf("sync-collection %v: not failed", syncCollection)
		}
		// The server changes it again while the failure waits for the owner.
		h.server.PutCard(card("b", "Bo", "Latest", ""), "b", book)
		h.must(s.Sync(h.ctx))
		if c, _ := h.contact(bo.ID); c.Details.Name() != "Bo Server" {
			t.Fatalf("sync-collection %v: a failed change was written over: %q", syncCollection, c.Details.Name())
		}

		h.must(DiscardFailedChange(h.ctx, h.store, bo.ID))
		h.must(s.Sync(h.ctx))

		if c, _ := h.contact(bo.ID); c.Details.Name() != "Bo Latest" {
			t.Fatalf("sync-collection %v: name %q", syncCollection, c.Details.Name())
		}
		// Its ETag is the current one: a delete is taken rather than refused.
		h.must(h.store.DeleteContact(h.ctx, bo.ID))
		h.must(s.RunChanges(h.ctx))
		if _, ok := h.server.Cards(book)["b"]; ok {
			t.Fatalf("sync-collection %v: the card stayed", syncCollection)
		}
		if _, ok := h.contact(bo.ID); ok {
			t.Fatalf("sync-collection %v: the contact stayed", syncCollection)
		}
	}
}

func TestDiscardingWithAnUnreadableServerCardFetchesTheServersVersionAgain(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", ""), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	own := bo.Details
	own.FamilyName = "Own"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, own))
	h.server.FailWrites(403, 1)
	h.must(s.RunChanges(h.ctx))
	h.exec("UPDATE contact SET vcard = X'00'")

	h.must(DiscardFailedChange(h.ctx, h.store, bo.ID))
	h.must(s.Sync(h.ctx))

	// The server's card is unchanged, yet it replaces the owner's given-up details.
	if c, _ := h.contact(bo.ID); c.Details.FamilyName != "Berg" {
		t.Fatalf("family %q", c.Details.FamilyName)
	}
}

func TestUnreadableDetailsAreReadAgainFromTheServersCardBeforeAnythingIsSent(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	text := card("b", "Bo", "Berg", "bo@example.org", "TEL:+461")
	h.server.PutCard(text, "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	h.exec(`UPDATE contact SET details_json = '{"emails": 5}'`)
	if c, _ := h.contact(bo.ID); c.Details.Name() != "" {
		t.Fatalf("details still read: %q", c.Details.Name())
	}

	h.must(s.Sync(h.ctx))

	after, _ := h.contact(bo.ID)
	if after.Details.Name() != "Bo Berg" || len(after.Details.Phones) != 1 || after.Details.Phones[0].Value != "+461" {
		t.Fatalf("after %+v", after.Details)
	}
	if h.server.Cards(book)["b"] != text {
		t.Fatal("the server's card was written")
	}
}

func TestAnEditAfterAnotherEditReachesTheEntriesByTheirPlaces(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	h.server.PutCard(card("b", "Bo", "Berg", "",
		"item1.EMAIL;TYPE=home:b@example.org", "item1.X-ABLabel:Privat",
		"item2.EMAIL;TYPE=other:c@example.org", "item2.X-ABLabel:Klubb"), "b", book)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	bo := h.contactNamed("Bo Berg")
	first := bo.Details
	first.Organization = "Exempel AB"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, first))
	h.must(s.RunChanges(h.ctx))
	// The owner swaps the two addresses: each entry keeps its place and type, its value changes.
	bo = h.contactNamed("Bo Berg")
	second := bo.Details
	second.Emails[0].Value, second.Emails[1].Value = "c@example.org", "b@example.org"
	h.must(h.store.UpdateContact(h.ctx, bo.ID, second))
	h.must(s.RunChanges(h.ctx))

	got := map[string]string{}
	for _, p := range h.serverCard(book, "b").Properties {
		if p.Name == "EMAIL" {
			got[p.Group] = p.Value
		}
	}
	if got["item1"] != "c@example.org" || got["item2"] != "b@example.org" {
		t.Fatalf("emails by group %v", got)
	}
}

func TestAnEditOfACardHeldWithoutAnETagGoesOverTheServersCardIfItIsStillOurs(t *testing.T) {
	h := withContacts(t, true, true)
	book, s, bo := queuedEdit(h)
	// The server gave no ETag for the card: the one held is what it has.
	h.exec("UPDATE contact SET etag = NULL")

	h.must(s.RunChanges(h.ctx))

	if got := phones(h.serverCard(book, "b")); !slices.Equal(got, []string{"+46 70 000 00 00"}) {
		t.Fatalf("phones %v", got)
	}
	if c, _ := h.contact(bo.ID); c.Conflict != nil || c.ChangeFailed {
		t.Fatalf("after %+v", c)
	}
}

func TestAnEditOfACardHeldWithoutAnETagThatChangedOnTheServerIsAConflict(t *testing.T) {
	h := withContacts(t, true, true)
	book, s, bo := queuedEdit(h)
	h.exec("UPDATE contact SET etag = NULL")
	serverText := card("b", "Bo", "Server", "")
	h.server.PutCard(serverText, "b", book)

	h.must(s.RunChanges(h.ctx))

	if h.server.Cards(book)["b"] != serverText {
		t.Fatal("the server's card was written over")
	}
	if c, _ := h.contact(bo.ID); c.Details.FamilyName != "Server" || c.Conflict == nil {
		t.Fatalf("after %+v", c)
	}
}

func TestARetriedCreateMeetingAnotherCardAtItsPlaceIsAFailedChange(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id := h.lostCreate(s)
	name, _ := h.onlyCard(book)
	foreign := card("someone-else", "Eva", "Ek", "")
	h.server.PutCard(foreign, name, book)

	h.must(s.RunChanges(h.ctx))

	if h.server.Cards(book)[name] != foreign {
		t.Fatal("another card was written over")
	}
	if c, _ := h.contact(id); !c.ChangeFailed || len(h.pending()) != 0 {
		t.Fatalf("failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}
}

func TestARetriedCreateThatMeetsYetAnotherEditIsAFailedChange(t *testing.T) {
	h := withContacts(t, true, true)
	book := h.server.AddBook("Work", false)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id := h.lostCreate(s)
	name, landed := h.onlyCard(book)
	other := strings.Replace(string(vcard.Write(landed)), "END:VCARD", "NOTE:Edited meanwhile\r\nEND:VCARD", 1)
	// The retry's If-None-Match is refused; between its read of the card and its write, another
	// client edits the card again.
	h.server.BeforeNextPut(func() { h.server.BeforeNextPut(func() { h.server.PutCard(other, name, book) }) })

	h.must(s.RunChanges(h.ctx))

	if h.server.Cards(book)[name] != other {
		t.Fatal("the other client's edit was written over")
	}
	if c, _ := h.contact(id); !c.ChangeFailed || len(h.pending()) != 0 {
		t.Fatalf("failed %v pending %d", c.ChangeFailed, len(h.pending()))
	}
}

// A server that keeps a new card under a name and UID of its own (Google's CardDAV) leaves one
// contact here, at the server's place, and a later edit goes there.
func TestAContactCreateFollowsTheServersName(t *testing.T) {
	h := withContacts(t, false, true)
	book := h.server.AddBook("Work", false)
	h.server.RenameNew()
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	id, err := h.store.CreateContact(h.ctx, model.ContactDetails{GivenName: "Ny", FamilyName: "Person"}, nil, h.book().ID)
	h.must(err)
	h.must(s.RunChanges(h.ctx))
	h.must(s.Sync(h.ctx))
	if uid, _ := h.onlyCard(book); uid != "srv-1" {
		t.Fatalf("on the server as %q", uid)
	}
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	if len(all) != 1 {
		t.Fatalf("%d contacts here", len(all))
	}
	h.must(h.store.UpdateContact(h.ctx, id, model.ContactDetails{GivenName: "Ny", FamilyName: "Namn"}))
	h.must(s.RunChanges(h.ctx))
	if uid, c := h.onlyCard(book); uid != "srv-1" || c.Fields().FormattedName != "Ny Namn" {
		t.Fatalf("edit went to %q: %q", uid, c.Fields().FormattedName)
	}
}
