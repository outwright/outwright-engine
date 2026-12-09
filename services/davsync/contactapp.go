// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/contacts"
	"github.com/outwright/outwright-engine/store"
)

// What the app's contact screens ask beside the commands every client has: the list as the
// Contacts tab shows it, the contacts holding an address (a person card), a photo, the editor's
// save with its photo, and the ways on from a change the server did not take.

// ContactPlace is a contact's place in the Contacts tab's list (store.ContactAt): its sort key and
// id; the zero place is before the first.
type ContactPlace struct {
	Key string
	ID  model.ContactID
}

// ListContactsAfter is the Contacts tab's list of the books given (nil for all) whose name,
// organisation or address holds text ("" for all), a page at a time (store.Store.ContactsAfter): up to limit
// contacts after the place at, the place to go on from, and whether more may follow.
func (s *Service) ListContactsAfter(ctx context.Context, books []model.AddressBookID, text string, at ContactPlace, limit int) (
	[]model.Contact, ContactPlace, bool, error) {
	found, next, more, err := s.cfg.Store.ContactsAfter(ctx, books, text, store.ContactAt(at), limit)
	return found, ContactPlace(next), more, requestErr(err)
}

// ContactsWithEmail is the contacts holding the address, in any case.
func (s *Service) ContactsWithEmail(ctx context.Context, email string) ([]model.Contact, error) {
	found, err := s.cfg.Store.ContactsWithEmail(ctx, email)
	return found, requestErr(err)
}

// ContactPhoto is the contact's photo, nil for none. fetch: the owner opened its card, so a server
// keeping photos apart (Graph) is asked for it first.
func (s *Service) ContactPhoto(ctx context.Context, id model.ContactID, fetch bool) ([]byte, error) {
	if _, err := s.Contact(ctx, id); err != nil {
		return nil, err
	}
	if fetch {
		s.FetchContactPhoto(ctx, id)
	}
	c, err := s.Contact(ctx, id)
	if err != nil {
		return nil, err
	}
	return contacts.SafePhoto(c.Photo), nil
}

// CreateContactWithPhoto makes a contact in the book with its photo (nil for none), queued as a
// create.
func (s *Service) CreateContactWithPhoto(ctx context.Context, d model.ContactDetails, photo []byte, book model.AddressBookID) (model.ContactID, error) {
	ctx = ownersOwn(ctx)
	id, err := s.cfg.Store.CreateContact(ctx, d, photo, book)
	return id, requestErr(err)
}

// UpdateContactAndPhoto is the owner's edit with the photo given (nil: none) in place of the one
// held.
func (s *Service) UpdateContactAndPhoto(ctx context.Context, id model.ContactID, d model.ContactDetails, photo []byte) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.cfg.Store.UpdateContactAndPhoto(ctx, id, d, photo))
}

// DiscardFailedContactChange gives up the owner's change the server did not take: the server's
// version comes back, and with it the photo a server keeping photos apart (Graph) holds. A
// contact with no such change is left alone.
func (s *Service) DiscardFailedContactChange(ctx context.Context, id model.ContactID) error {
	ctx = ownersOwn(ctx)
	c, err := s.Contact(ctx, id)
	if err != nil {
		return err
	}
	if !c.ChangeFailed {
		return nil
	}
	if err := contacts.DiscardFailedChange(ctx, s.cfg.Store, id); err != nil {
		return requestErr(err)
	}
	s.FetchContactPhoto(ctx, id)
	return nil
}

// RetryFailedContactPhoto sends the photo the server did not take once more.
func (s *Service) RetryFailedContactPhoto(ctx context.Context, id model.ContactID) error {
	ctx = ownersOwn(ctx)
	if _, err := s.Contact(ctx, id); err != nil {
		return err
	}
	return requestErr(s.cfg.Store.RetryFailedPhoto(ctx, id))
}

// ContactsVia is the protocol the account's contacts come over; ErrNotFound for no such account.
func (s *Service) ContactsVia(ctx context.Context, id model.AccountID) (model.ContactsVia, error) {
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return "", requestErr(err)
	}
	for _, a := range accounts {
		if a.ID == id {
			return a.ContactsVia, nil
		}
	}
	return "", ErrNotFound
}
