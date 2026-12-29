// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// serverAttempts is how often the server's own trouble is tolerated for one change before it is
// marked failed, its tries counted apart by syncerr.TryGap (a 5xx once an hour, other trouble once
// per ten minutes). A throttle, maintenance or a timeout never counts (syncerr.IsPassing): the
// change waits, as for the connection.
const serverAttempts = 10

// runQueue sends the owner's queued changes in order. A change the server refuses for good is
// marked failed; a 412 keeps both versions; a failure of the connection, the sign-in or the
// account's setup stops the queue (the rest stays queued) and is returned. A change the server
// itself failed serverAttempts times is marked failed (kept, shown) and the queue goes on.
func (s *Syncer) runQueue(ctx context.Context, client *dav.CardDAV) error {
	// The queue is the owner's own: never spaced, whatever sync sends it.
	ctx = retry.Unpaced(ctx)
	if err := s.repairUnreadable(ctx); err != nil {
		return err
	}
	pending, err := s.store.PendingContactChanges(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	if len(pending) == 0 {
		return nil
	}
	books, err := s.store.AddressBooks(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, change := range pending {
		err := s.send(ctx, change, books, client)
		if err == nil {
			continue
		}
		if !isServerTrouble(err) || isPassing(err) {
			return err
		}
		attempts, aerr := s.store.ContactChangeAttempted(ctx, change.Contact, change.Revision, failureCode(err), s.now(), tryGap(err))
		if aerr != nil {
			return storeErr(aerr)
		}
		if attempts < serverAttempts {
			return err
		}
		if err := s.refusedFor(ctx, change, err); err != nil {
			return err
		}
	}
	return nil
}

// repairUnreadable reads details that cannot be read again from the server's card before
// anything is sent, so no edit goes out over what only looks empty.
func (s *Syncer) repairUnreadable(ctx context.Context) error {
	found, err := s.store.UnreadableContacts(ctx, s.account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, u := range found {
		details, photo, _ := ServerVersion(u.VCard)
		if err := s.store.RepairContactDetails(ctx, u.Contact, details, photo); err != nil {
			return storeErr(err)
		}
	}
	return nil
}

func (s *Syncer) send(ctx context.Context, change store.PendingContactChange, books []model.AddressBook, client *dav.CardDAV) error {
	switch change.Change {
	case model.ContactDelete:
		return s.sendDelete(ctx, change, client)
	case model.ContactCreate:
		return s.sendCreate(ctx, change, books, client)
	}
	contact, ok, err := s.store.Contact(ctx, change.Contact)
	if err != nil {
		return storeErr(err)
	}
	href, hrefOK := parseHref(change.Href)
	held, heldOK := parse(change.VCard)
	if !ok || !hrefOK || !heldOK {
		// Without the server's card an edit would strip what the app does not show.
		return s.failed(ctx, change)
	}
	etag, ok, err := s.knownETag(ctx, change, href, client)
	if err != nil || !ok {
		return err
	}
	card := Revised(held.Applying(Written(contact.Details, contact.Photo)), s.now())
	return s.put(ctx, card, href, etag, change, client)
}

// sendCreate sends a create to the place and with the UID chosen at its first send. If-None-Match
// refused there means it is already on the server: when the card there is ours (an earlier send
// whose answer was lost) it is brought up to date over its ETag; another card there fails the
// change.
func (s *Syncer) sendCreate(ctx context.Context, change store.PendingContactChange, books []model.AddressBook, client *dav.CardDAV) error {
	contact, ok, err := s.store.Contact(ctx, change.Contact)
	if err != nil {
		return storeErr(err)
	}
	if !ok {
		return s.failed(ctx, change)
	}
	kept, _, chosen, err := s.store.ContactCreateTarget(ctx, change.Contact)
	if err != nil {
		return storeErr(err)
	}
	// An earlier send may have reached the server only if its place was kept (one that surely
	// never left keeps none).
	_, sentBefore := parseHref(kept)
	retry := chosen && sentBefore
	href, base, ok, err := s.createTarget(ctx, change, contact, books)
	if err != nil {
		return err
	}
	if !ok {
		return s.failed(ctx, change)
	}
	ours := Written(contact.Details, contact.Photo)
	if retry {
		// An earlier send may have landed with its answer lost, and a server that names new cards
		// itself (Google) never tells where: a card of ours already there is adopted, not sent again.
		done, err := s.adoptCreated(ctx, change, contact.Details, base, ours, href, client)
		if err != nil || done {
			return err
		}
	}
	data := vcard.Write(Revised(base.Applying(ours), s.now()))
	answer, err := client.Put(ctx, href, data, "")
	switch {
	case errors.Is(err, dav.ErrPreconditionFailed):
		server, found, err := s.fetch(ctx, href, client)
		if err != nil {
			return err
		}
		held, readable := parse(server.Data)
		if !found || !readable || held.UID() != base.UID() {
			return s.failed(ctx, change)
		}
		// Ours landed earlier and may have been edited since by another client: our changes go
		// over the server's card, never our first copy.
		merged := Merged(base.Fields(), ours, held.Fields())
		return s.put(ctx, Revised(held.Applying(merged), s.now()), href, server.ETag, change, client)
	case err != nil:
		if !retry && neverSent(err) {
			// Nothing reached the server: the next send has no earlier one to look for.
			if err := s.store.SetContactCreateTarget(ctx, change.Contact, "", nil); err != nil {
				return storeErr(err)
			}
		}
		return s.refused(ctx, err, change, href, client)
	}
	if answer.Location != nil && answer.Location.String() != href.String() {
		// Kept elsewhere, perhaps under a UID of the server's own (Google's CardDAV): what is held
		// is the server's card there.
		return s.sent(ctx, change, answer.Location, "", data, client)
	}
	return s.sent(ctx, change, href, answer.ETag, data, client)
}

// createTarget is the create's href and starting card: kept from an earlier send, else chosen
// and kept now. False when the contact's book is not held.
func (s *Syncer) createTarget(ctx context.Context, change store.PendingContactChange, contact model.Contact, books []model.AddressBook) (*url.URL, vcard.Card, bool, error) {
	kept, keptCard, ok, err := s.store.ContactCreateTarget(ctx, change.Contact)
	if err != nil {
		return nil, vcard.Card{}, false, storeErr(err)
	}
	if ok {
		href, hrefOK := parseHref(kept)
		card, cardOK := parse(keptCard)
		if hrefOK && cardOK {
			return href, card, true, nil
		}
	}
	var folder *url.URL
	for _, b := range books {
		if b.ID == change.Book {
			folder, ok = bookFolder(b.Href)
			break
		}
	}
	if folder == nil || !ok {
		return nil, vcard.Card{}, false, nil
	}
	card := NewCard(contact.Details)
	name := strings.TrimPrefix(card.UID(), "urn:uuid:")
	href := folder.ResolveReference(&url.URL{Path: name + ".vcf"})
	if err := s.store.SetContactCreateTarget(ctx, change.Contact, href.String(), vcard.Write(card)); err != nil {
		return nil, vcard.Card{}, false, storeErr(err)
	}
	return href, card, true, nil
}

// adoptCreated looks for an earlier send of a create that a server kept under a name of its own.
// When the create's own href is in the book, the PUT's If-None-Match finds it and nothing is done
// here (false). Otherwise a card with the UID the create sent is the earlier send. Google's CardDAV
// gives a new card a UID of its own as well, so there the book's cards with the contact's name and
// email addresses are the candidates. One is the earlier send, brought up to date over its ETag
// (true); two or more fail the change (true); none leaves the create to be sent (false).
func (s *Syncer) adoptCreated(ctx context.Context, change store.PendingContactChange, want model.ContactDetails, base vcard.Card, ours vcard.Fields, href *url.URL, client *dav.CardDAV) (bool, error) {
	book := href.ResolveReference(&url.URL{Path: "."})
	etags, err := client.ETags(ctx, book)
	if err != nil {
		return false, davErr(err)
	}
	var hrefs []*url.URL
	for text := range etags {
		u, err := url.Parse(text)
		if err != nil {
			continue
		}
		u = book.ResolveReference(u)
		if u.String() == href.String() {
			return false, nil
		}
		hrefs = append(hrefs, u)
	}
	if len(hrefs) == 0 {
		return false, nil
	}
	cards, err := client.Cards(ctx, book, hrefs)
	if err != nil {
		return false, davErr(err)
	}
	found, heldCard := candidates(cards, func(held vcard.Card) bool { return held.UID() == base.UID() })
	if len(found) == 0 && s.onGoogle() {
		found, heldCard = candidates(cards, func(held vcard.Card) bool {
			return sameNameAndAddresses(Details(held.Fields()), want)
		})
	}
	switch len(found) {
	case 0:
		return false, nil
	case 1:
		// Ours may have been edited since by another client: our changes go over the server's card.
		merged := Merged(base.Fields(), ours, heldCard.Fields())
		return true, s.put(ctx, Revised(heldCard.Applying(merged), s.now()), found[0].Href, found[0].ETag, change, client)
	default:
		return true, s.failed(ctx, change)
	}
}

// candidates are the cards that match, with the last of them parsed.
func candidates(cards []dav.Resource, match func(vcard.Card) bool) ([]dav.Resource, vcard.Card) {
	var found []dav.Resource
	var last vcard.Card
	for _, c := range cards {
		held, ok := parse(c.Data)
		if !ok || !match(held) {
			continue
		}
		found = append(found, c)
		last = held
	}
	return found, last
}

// neverSent is whether a failed request surely never reached the server: no connection was made.
func neverSent(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var dns *net.DNSError
	return errors.As(err, &dns)
}

// sameNameAndAddresses is whether a server's card carries the contact's given and family name and
// its email addresses (in any order and case).
func sameNameAndAddresses(held, want model.ContactDetails) bool {
	if held.GivenName != want.GivenName || held.FamilyName != want.FamilyName {
		return false
	}
	addresses := func(d model.ContactDetails) []string {
		out := make([]string, 0, len(d.Emails))
		for _, e := range d.Emails {
			out = append(out, strings.ToLower(strings.TrimSpace(e.Value)))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(addresses(held), addresses(want))
}

func (s *Syncer) put(ctx context.Context, card vcard.Card, href *url.URL, etag string, change store.PendingContactChange, client *dav.CardDAV) error {
	data := vcard.Write(card)
	answer, err := client.Put(ctx, href, data, etag)
	tag := answer.ETag
	if err != nil {
		return s.refused(ctx, err, change, href, client)
	}
	return s.sent(ctx, change, href, tag, data, client)
}

// sent records a write the server took. Without an ETag in the answer (the server may have
// changed the card as it stored it) the card is read back.
func (s *Syncer) sent(ctx context.Context, change store.PendingContactChange, href *url.URL, tag string, data []byte, client *dav.CardDAV) error {
	held := data
	if tag == "" {
		if fresh, found, err := s.fetch(ctx, href, client); err == nil && found {
			tag, held = fresh.ETag, fresh.Data
		}
	}
	done := store.ContactDone{Href: href.String(), ETag: tag, VCard: held, Revision: change.Revision}
	if c, ok := parse(held); ok {
		details := Details(c.Fields())
		done.Card = &details
	}
	return storeErr(s.store.ContactChangeDone(ctx, change.Contact, done))
}

func (s *Syncer) sendDelete(ctx context.Context, change store.PendingContactChange, client *dav.CardDAV) error {
	href, ok := parseHref(change.Href)
	if !ok {
		return s.deleteUnanswered(ctx, change, client)
	}
	etag, ok, err := s.knownETag(ctx, change, href, client)
	if err != nil || !ok {
		return err
	}
	if err := client.Delete(ctx, href, etag); err != nil {
		return s.refused(ctx, err, change, href, client)
	}
	return s.done(ctx, change, change.Href)
}

// deleteUnanswered is the delete of a contact the server never confirmed. Never sent: dropped
// here without a request. Sent but unanswered: the card at the create's place is deleted if it is
// ours.
func (s *Syncer) deleteUnanswered(ctx context.Context, change store.PendingContactChange, client *dav.CardDAV) error {
	kept, keptCard, ok, err := s.store.ContactCreateTarget(ctx, change.Contact)
	if err != nil {
		return storeErr(err)
	}
	href, hrefOK := parseHref(kept)
	if !ok || !hrefOK {
		return s.done(ctx, change, "")
	}
	server, found, err := s.fetch(ctx, href, client)
	if err != nil {
		return err
	}
	if !found {
		return s.done(ctx, change, "")
	}
	theirs, ok1 := parse(server.Data)
	ours, ok2 := parse(keptCard)
	if !ok1 || !ok2 || theirs.UID() != ours.UID() {
		return s.done(ctx, change, "")
	}
	if err := client.Delete(ctx, href, server.ETag); err != nil {
		return s.refused(ctx, err, change, href, client)
	}
	return s.done(ctx, change, kept)
}

func (s *Syncer) done(ctx context.Context, change store.PendingContactChange, href string) error {
	return storeErr(s.store.ContactChangeDone(ctx, change.Contact, store.ContactDone{Href: href, VCard: []byte{}, Revision: change.Revision}))
}

// knownETag is the ETag to send with an update or delete. When none is held (the server gave
// none for a card made here), the server's card stands in only if it is still what was sent;
// otherwise it is a conflict, or, if the card is gone, a failed update or a finished delete.
// False: handled.
func (s *Syncer) knownETag(ctx context.Context, change store.PendingContactChange, href *url.URL, client *dav.CardDAV) (string, bool, error) {
	if change.ETag != "" {
		return change.ETag, true, nil
	}
	server, found, err := s.fetch(ctx, href, client)
	if err != nil {
		return "", false, err
	}
	if !found {
		if change.Change == model.ContactDelete {
			return "", false, s.done(ctx, change, href.String())
		}
		return "", false, s.failed(ctx, change)
	}
	if bytes.Equal(server.Data, change.VCard) {
		return server.ETag, true, nil
	}
	return "", false, s.conflicted(ctx, change, server)
}

// refused handles a refused write: a 412 keeps both versions, a refusal for good marks the change
// failed, anything else (the connection, the server's trouble, the sign-in) stops the queue.
func (s *Syncer) refused(ctx context.Context, err error, change store.PendingContactChange, href *url.URL, client *dav.CardDAV) error {
	var de *dav.Error
	if !errors.As(err, &de) {
		return davErr(err)
	}
	switch {
	case de.Kind == dav.KindPreconditionFailed && change.Change != model.ContactCreate:
		server, found, err := s.fetch(ctx, href, client)
		if err != nil {
			return err
		}
		if !found {
			if change.Change == model.ContactDelete {
				return s.done(ctx, change, href.String())
			}
			return s.failed(ctx, change)
		}
		return s.conflicted(ctx, change, server)
	case de.Kind == dav.KindPreconditionFailed, de.Kind == dav.KindNotFound:
		return s.refusedFor(ctx, change, davErr(err))
	case de.Kind == dav.KindStatus && de.Status >= 400 && de.Status < 500 &&
		de.Status != 408 && de.Status != 423 && de.Status != 429:
		return s.refusedFor(ctx, change, davErr(err))
	}
	return davErr(err)
}

func (s *Syncer) failed(ctx context.Context, change store.PendingContactChange) error {
	return storeErr(s.store.ContactChangeFailed(ctx, change.Contact, change.Revision))
}

// refusedFor gives up a change the server refused for good (or kept refusing) with err, and tells
// Refused of it.
func (s *Syncer) refusedFor(ctx context.Context, change store.PendingContactChange, err error) error {
	if s.onRefused != nil {
		s.onRefused(err)
	}
	return s.failed(ctx, change)
}

// conflicted keeps the server's newer card and the owner's version both. A server card that
// cannot be read leaves the owner's, the change marked failed.
func (s *Syncer) conflicted(ctx context.Context, change store.PendingContactChange, server dav.Resource) error {
	parsed, ok := parse(server.Data)
	if !ok {
		return s.failed(ctx, change)
	}
	return storeErr(s.store.ContactChangeConflicted(ctx, change.Contact,
		store.ServerContact{ETag: server.ETag, VCard: server.Data, Details: Details(parsed.Fields())}))
}

// fetch is the server's card at href; false when it has none.
func (s *Syncer) fetch(ctx context.Context, href *url.URL, client *dav.CardDAV) (dav.Resource, bool, error) {
	book := href.ResolveReference(&url.URL{Path: "."})
	cards, err := client.Cards(ctx, book, []*url.URL{href})
	if err != nil {
		return dav.Resource{}, false, davErr(err)
	}
	if len(cards) == 0 {
		return dav.Resource{}, false, nil
	}
	return cards[0], true, nil
}

// parseHref is a stored href as a URL; false for none.
func parseHref(text string) (*url.URL, bool) {
	if text == "" {
		return nil, false
	}
	u, err := url.Parse(text)
	if err != nil || u.Host == "" {
		return nil, false
	}
	return u, true
}

// bookFolder is a book's address as a folder (ending in a slash), so a card name resolves inside
// it.
func bookFolder(href string) (*url.URL, bool) {
	if !strings.HasSuffix(href, "/") {
		href += "/"
	}
	return parseHref(href)
}
