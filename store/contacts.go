// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// Bounds on the contacts.
const (
	// maxBooks is the most address books of one account kept from a listing.
	maxBooks = 100
	// maxContactEmails is the most addresses of one contact it is found by.
	maxContactEmails = 100
	// maxContactPhones is the most phone numbers of one contact searched, each by its first
	// maxPhoneText bytes.
	maxContactPhones, maxPhoneText = 100, 100
	// maxContactResults is the most contacts a search gives.
	maxContactResults = 200
	// maxContactWords is the most bytes of a contact's words kept for search.
	maxContactWords = 4_096
)

const contactColumns = `id, account, address_book, details_json, photo, conflict_json, change_failed, photo_failed`

// shownContact leaves out a contact whose delete is queued.
const shownContact = `(pending_change IS NULL OR pending_change != 'delete')`

// listedContact is a shown contact of an account not hidden (hiddenAccounts), for the lists.
const listedContact = shownContact + ` AND account NOT IN ` + hiddenAccounts

// protectedContact is a contact whose owner's change, held conflict or failed edit is not settled:
// the server must not overwrite or remove it.
const protectedContact = `(pending_change IS NOT NULL OR conflict_json IS NOT NULL OR change_failed = 1)`

// scanContact reads a row of contactColumns. Details that cannot be read are empty; a held
// conflict that cannot be read is none.
func scanContact(r scanner) (model.Contact, error) {
	var c model.Contact
	var details, conflict sql.NullString
	err := r.Scan(&c.ID, &c.AccountID, &c.AddressBookID, &details, &c.Photo, &conflict, &c.ChangeFailed, &c.PhotoFailed)
	c.Details, _ = decoded[model.ContactDetails](details)
	if held, ok := decoded[model.ContactDetails](conflict); ok {
		c.Conflict = &held
	}
	return c, err
}

func (s *Store) contactsWhere(ctx context.Context, op, query string, args ...any) ([]model.Contact, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, wrap(op, err)
	}
	defer rows.Close()
	var out []model.Contact
	for rows.Next() {
		c, err := scanContact(rows)
		if err != nil {
			return nil, wrap(op, err)
		}
		out = append(out, c)
	}
	return out, wrap(op, rows.Err())
}

// contactRow is a contact with what an edit needs to know of it.
type contactRow struct {
	id                int64
	account, href     string
	change            model.ContactChange
	revision          int
	details, conflict sql.NullString
}

func fetchContact(ctx context.Context, tx execer, id model.ContactID) (contactRow, error) {
	var r contactRow
	var href, change sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id, account, href, pending_change, revision, details_json, conflict_json FROM contact
		WHERE id = ?`, int64(id)).Scan(&r.id, &r.account, &href, &change, &r.revision, &r.details, &r.conflict)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNoSuchContact
	}
	r.href, r.change = href.String, model.ContactChange(change.String)
	return r, err
}

// contactWords are a contact's words as searched, by column: its names, organisation and addresses.
func contactWords(d model.ContactDetails) (names, organization, emails string) {
	names = truncate(strings.Join([]string{d.DisplayName, d.GivenName, d.FamilyName}, " "), maxContactWords)
	var addresses []string
	for _, e := range d.Emails[:min(len(d.Emails), maxContactEmails)] {
		addresses = append(addresses, e.Value)
	}
	return names, truncate(d.Organization, maxContactWords), truncate(strings.Join(addresses, " "), maxContactWords)
}

// phoneDigits are the digits of each phone number, each between spaces.
func phoneDigits(d model.ContactDetails) string {
	var b strings.Builder
	b.WriteByte(' ')
	for _, p := range d.Phones[:min(len(d.Phones), maxContactPhones)] {
		for _, r := range truncate(p.Value, maxPhoneText) {
			if r >= '0' && r <= '9' {
				b.WriteRune(r)
			}
		}
		b.WriteByte(' ')
	}
	return b.String()
}

// reindexContact replaces what the contact is found by: its addresses, its words and its phone
// numbers' digits.
func reindexContact(ctx context.Context, tx execer, id int64, account string, d model.ContactDetails) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM contact_email WHERE contact = ?`, id); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, e := range d.Emails[:min(len(d.Emails), maxContactEmails)] {
		email := strings.ToLower(e.Value)
		if email == "" || seen[email] {
			continue
		}
		seen[email] = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO contact_email (contact, account, email) VALUES (?, ?, ?)`, id, account, email); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE contact SET phone_digits = ? WHERE id = ?`, phoneDigits(d), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contact_fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	names, organization, emails := contactWords(d)
	_, err := tx.ExecContext(ctx, `INSERT INTO contact_fts (rowid, names, organization, emails) VALUES (?, ?, ?, ?)`, id, names, organization, emails)
	return err
}

// AddressBooks is the account's address books the server lists, by name.
func (s *Store) AddressBooks(ctx context.Context, account model.AccountID) ([]model.AddressBook, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, account, href, name, is_read_only FROM address_book WHERE account = ? AND gone = 0
		ORDER BY name, id LIMIT ?`, string(account), maxRows)
	if err != nil {
		return nil, wrap("address books", err)
	}
	defer rows.Close()
	var out []model.AddressBook
	for rows.Next() {
		var b model.AddressBook
		if err := rows.Scan(&b.ID, &b.AccountID, &b.Href, &b.Name, &b.IsReadOnly); err != nil {
			return nil, wrap("address books", err)
		}
		out = append(out, b)
	}
	return out, wrap("address books", rows.Err())
}

// BookListing is an address book as the server lists it.
type BookListing struct {
	Href, Name string
	IsReadOnly bool
}

// ReplaceAddressBooks takes the account's address books as the server lists them, matched by
// href (at most maxBooks). A book no longer listed goes with its contacts, except those with an
// unsettled change: they stay (marked failed, the change dropped) in a book no longer listed. A
// contact the owner deleted goes with it. An account without contacts keeps none.
func (s *Store) ReplaceAddressBooks(ctx context.Context, account model.AccountID, listed []BookListing) error {
	return s.write(ctx, "replace address books", func(tx execer) error {
		a, ok, err := accountIn(ctx, tx, string(account))
		if err != nil {
			return err
		}
		if !ok || !hasContacts(a) {
			listed = nil
		}
		listed = listed[:min(len(listed), maxBooks)]
		keep := map[string]bool{}
		for _, b := range listed {
			if _, err := tx.ExecContext(ctx, `INSERT INTO address_book (account, href, name, is_read_only) VALUES (?, ?, ?, ?)
				ON CONFLICT (account, href) DO UPDATE SET name = excluded.name, is_read_only = excluded.is_read_only, gone = 0`,
				string(account), b.Href, b.Name, b.IsReadOnly); err != nil {
				return err
			}
			keep[b.Href] = true
		}
		known, err := idsAndHrefs(ctx, tx, `SELECT id, href FROM address_book WHERE account = ? LIMIT ?`, string(account), maxRows)
		if err != nil {
			return err
		}
		for _, k := range known {
			if keep[k.href] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM contact WHERE address_book = ?
				AND (pending_change = 'delete' OR NOT `+protectedContact+`)`, k.id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE contact SET change_failed = 1, pending_change = NULL
				WHERE address_book = ? AND conflict_json IS NULL`, k.id); err != nil {
				return err
			}
			if err := dropOrMarkGone(ctx, tx, "address_book", "contact", "address_book", k.id); err != nil {
				return err
			}
		}
		return nil
	})
}

// AddressBookSyncToken is the book's last sync token; "" for none.
func (s *Store) AddressBookSyncToken(ctx context.Context, id model.AddressBookID) (string, error) {
	var token sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT sync_token FROM address_book WHERE id = ?`, int64(id)).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return token.String, wrap("address book sync token", err)
}

// SetAddressBookSyncToken keeps the book's sync token; "" forgets it.
func (s *Store) SetAddressBookSyncToken(ctx context.Context, id model.AddressBookID, token string) error {
	_, err := s.exec(ctx, `UPDATE address_book SET sync_token = ? WHERE id = ?`, nullable(token), int64(id))
	return wrap("set address book sync token", err)
}

// RemoteContactETags is href to ETag of every card of the book the server has (not one only
// created here).
func (s *Store) RemoteContactETags(ctx context.Context, book model.AddressBookID) (map[string]string, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT href, etag FROM contact WHERE address_book = ? AND href IS NOT NULL LIMIT ?`,
		int64(book), maxRows*10)
	if err != nil {
		return nil, wrap("remote contact tags", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var href string
		var etag sql.NullString
		if err := rows.Scan(&href, &etag); err != nil {
			return nil, wrap("remote contact tags", err)
		}
		out[href] = etag.String
	}
	return out, wrap("remote contact tags", rows.Err())
}

// RemoteContact is a card as the server has it, with the details and inline photo read from it.
// KeepsPhoto: the server keeps photos apart (Graph), so the one held stays.
type RemoteContact struct {
	Book       model.AddressBookID
	Href, ETag string
	VCard      []byte
	Details    model.ContactDetails
	Photo      []byte
	KeepsPhoto bool
}

// UpsertRemoteContact stores a card as the server has it. A contact with a change queued, or a
// failed one, is left alone: false.
func (s *Store) UpsertRemoteContact(ctx context.Context, c RemoteContact) (bool, error) {
	kept := true
	err := s.write(ctx, "upsert remote contact", func(tx execer) error {
		var account string
		err := tx.QueryRowContext(ctx, `SELECT account FROM address_book WHERE id = ?`, int64(c.Book)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAddressBook
		}
		if err != nil {
			return err
		}
		var id int64
		var change sql.NullString
		var failed bool
		err = tx.QueryRowContext(ctx, `SELECT id, pending_change, change_failed FROM contact WHERE address_book = ? AND href = ? LIMIT 1`,
			int64(c.Book), c.Href).Scan(&id, &change, &failed)
		switch {
		case err == nil:
			if change.Valid || failed {
				kept = false
				return nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE contact SET etag = ?, vcard = ?, details_json = ?, sort_key = ?, name_key = ?,
				photo = CASE WHEN ? THEN photo ELSE ? END WHERE id = ?`,
				c.ETag, c.VCard, encoded(c.Details), c.Details.SortKey(), c.Details.NameKey(), c.KeepsPhoto, c.Photo, id); err != nil {
				return err
			}
		case errors.Is(err, sql.ErrNoRows):
			res, err := tx.ExecContext(ctx, `INSERT INTO contact (account, address_book, href, etag, vcard, details_json, sort_key, name_key, photo)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, account, int64(c.Book), c.Href, c.ETag, c.VCard, encoded(c.Details), c.Details.SortKey(), c.Details.NameKey(), c.Photo)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		default:
			return err
		}
		return reindexContact(ctx, tx, id, account, c.Details)
	})
	return kept, err
}

// RemoveRemoteContacts drops the cards the server no longer has, except those with an unsettled
// change.
func (s *Store) RemoveRemoteContacts(ctx context.Context, book model.AddressBookID, hrefs []string) error {
	return s.write(ctx, "remove remote contacts", func(tx execer) error {
		for _, href := range hrefs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM contact WHERE address_book = ? AND href = ? AND NOT `+protectedContact,
				int64(book), href); err != nil {
				return err
			}
		}
		return nil
	})
}

// ContactAt is a contact's place in the list in the order of the names shown: its sort key and
// id. The zero place is before the first.
type ContactAt struct {
	Key string
	ID  model.ContactID
}

// contactsGroup is how many contacts one read of ContactsAfter takes; maxContactsRead the most it
// reads for one page, so text few contacts hold ends a page early (more says to go on).
const (
	contactsGroup   = 200
	maxContactsRead = 2_000
)

// ContactsAfter is Contacts a page at a time: up to limit contacts after the place at, read in the
// order of the names shown by the sort index from there, and the place to go on from; more is
// whether contacts after it may be kept too.
func (s *Store) ContactsAfter(ctx context.Context, books []model.AddressBookID, text string, at ContactAt, limit int) (
	found []model.Contact, next ContactAt, more bool, err error) {
	limit = clampLimit(limit, maxRows)
	if limit == 0 || (books != nil && len(books) == 0) {
		return nil, at, false, nil
	}
	needle := folded(strings.TrimSpace(truncate(text, maxQueryText)))
	filter, args := "", []any{}
	if books != nil {
		filter = " AND address_book IN (SELECT value FROM json_each(?))"
		ids := make([]int64, len(books))
		for i, b := range books {
			ids[i] = int64(b)
		}
		args = append(args, jsonOf(ids))
	}
	next = at
	for read := 0; read < maxContactsRead; {
		rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+contactColumns+`, sort_key FROM contact WHERE `+listedContact+filter+`
			AND (sort_key, id) > (?, ?) ORDER BY sort_key, id LIMIT ?`, append(slices.Clone(args), next.Key, int64(next.ID), contactsGroup)...)
		if err != nil {
			return nil, at, false, wrap("contacts", err)
		}
		n := 0
		for rows.Next() && len(found) < limit {
			var key string
			c, err := scanContact(keyed{rows, &key})
			if err != nil {
				rows.Close()
				return nil, at, false, wrap("contacts", err)
			}
			n++
			next = ContactAt{Key: key, ID: c.ID}
			if needle == "" || contactHolds(c.Details, needle) {
				found = append(found, c)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, at, false, wrap("contacts", err)
		}
		read += n
		if len(found) == limit {
			return found, next, true, nil
		}
		if n < contactsGroup {
			return found, next, false, nil
		}
	}
	return found, next, true, nil
}

// keyed is a row scanned with one more column, after those its reader takes.
type keyed struct {
	rows interface{ Scan(dest ...any) error }
	key  *string
}

func (k keyed) Scan(dest ...any) error { return k.rows.Scan(append(dest, k.key)...) }

// contactHolds is whether a name, the organisation or an address holds needle, folded.
func contactHolds(d model.ContactDetails, needle string) bool {
	fields := []string{d.DisplayName, d.GivenName, d.FamilyName, d.Organization, d.GivenName + " " + d.FamilyName}
	for _, e := range d.Emails {
		fields = append(fields, e.Value)
	}
	return slices.ContainsFunc(fields, func(f string) bool { return strings.Contains(folded(f), needle) })
}

// Contact is one contact; false when it is not held.
func (s *Store) Contact(ctx context.Context, id model.ContactID) (model.Contact, bool, error) {
	c, err := scanContact(s.readDB(ctx).QueryRowContext(ctx, `SELECT `+contactColumns+` FROM contact WHERE id = ?`, int64(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Contact{}, false, nil
	}
	if err != nil {
		return model.Contact{}, false, wrap("contact", err)
	}
	return c, true, nil
}

// ContactHref is where the server keeps the contact; "" before its first send.
func (s *Store) ContactHref(ctx context.Context, id model.ContactID) (string, error) {
	var href sql.NullString
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT href FROM contact WHERE id = ?`, int64(id)).Scan(&href)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return href.String, wrap("contact href", err)
}

// ContactIsShown is whether the contact is held and not waiting to be deleted.
func (s *Store) ContactIsShown(ctx context.Context, id model.ContactID) (bool, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM contact WHERE id = ? AND `+shownContact, int64(id)).Scan(&n)
	return n > 0, wrap("contact is shown", err)
}

// ContactsHolding is the contacts holding any of the addresses (any case), in the order of the
// names shown; a queued delete is left out. At most maxRows addresses are looked up.
func (s *Store) ContactsHolding(ctx context.Context, emails []string) ([]model.Contact, error) {
	if len(emails) == 0 {
		return nil, nil
	}
	emails = emails[:min(len(emails), maxRows)]
	args := make([]any, 0, len(emails)+1)
	for _, e := range emails {
		args = append(args, strings.ToLower(e))
	}
	// Sorted here: the contacts read are those of the addresses given, never more.
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT `+contactColumns+`, sort_key FROM contact WHERE `+listedContact+`
		AND id IN (SELECT contact FROM contact_email WHERE email IN (`+placeholders(len(emails))+`)) LIMIT ?`, append(args, maxRows)...)
	if err != nil {
		return nil, wrap("contacts holding", err)
	}
	defer rows.Close()
	type placed struct {
		c   model.Contact
		key string
	}
	var found []placed
	for rows.Next() {
		var p placed
		if p.c, err = scanContact(keyed{rows, &p.key}); err != nil {
			return nil, wrap("contacts holding", err)
		}
		found = append(found, p)
	}
	if err := rows.Err(); err != nil {
		return nil, wrap("contacts holding", err)
	}
	slices.SortFunc(found, func(a, b placed) int {
		return cmp.Or(strings.Compare(a.key, b.key), cmp.Compare(a.c.ID, b.c.ID))
	})
	out := make([]model.Contact, len(found))
	for i, p := range found {
		out[i] = p.c
	}
	return out, nil
}

// ContactsWithEmail is the contacts holding an address, any case.
func (s *Store) ContactsWithEmail(ctx context.Context, email string) ([]model.Contact, error) {
	return s.contactsWhere(ctx, "contacts with email", `SELECT `+contactColumns+` FROM contact WHERE `+listedContact+`
		AND id IN (SELECT contact FROM contact_email WHERE email = ?) ORDER BY sort_key, id LIMIT ?`, strings.ToLower(email), maxRows)
}

// ContactEmails is the lowercase addresses of the account's contacts.
func (s *Store) ContactEmails(ctx context.Context, account model.AccountID) (map[string]bool, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT DISTINCT e.email FROM contact_email e JOIN contact c ON c.id = e.contact
		WHERE e.account = ? AND (c.pending_change IS NULL OR c.pending_change != 'delete') LIMIT ?`, string(account), maxRows*10)
	if err != nil {
		return nil, wrap("contact emails", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, wrap("contact emails", err)
		}
		out[e] = true
	}
	return out, wrap("contact emails", rows.Err())
}

// KnownSenders is the addresses the account has written to or holds as contacts: mail from them
// is not bulk.
func (s *Store) KnownSenders(ctx context.Context, account model.AccountID) (map[string]bool, error) {
	known, err := s.Correspondents(ctx, account)
	if err != nil {
		return nil, err
	}
	contacts, err := s.ContactEmails(ctx, account)
	if err != nil {
		return nil, err
	}
	for e := range contacts {
		known[e] = true
	}
	return known, nil
}

// SenderCheck is how the account's senders are told known (KnownSenders: written to, or held as
// contacts), a sender at a time: from the accounts' people kept as mail is written and the
// contacts, by their indexes, once the people are filled; until then from the set KnownSenders
// reads.
func (s *Store) SenderCheck(ctx context.Context, account model.AccountID) (func(ctx context.Context, address string) (bool, error), error) {
	filled, err := fillDone(ctx, s.readDB(ctx), fillPeopleAccount)
	if err != nil {
		return nil, wrap("sender check", err)
	}
	if !filled {
		known, err := s.KnownSenders(ctx, account)
		if err != nil {
			return nil, err
		}
		return func(_ context.Context, address string) (bool, error) {
			return known[strings.ToLower(address)], nil
		}, nil
	}
	return func(ctx context.Context, address string) (bool, error) {
		var known bool
		err := s.readDB(ctx).QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_account WHERE account = ?1 AND address = ?2 AND sent > 0)
			OR EXISTS (SELECT 1 FROM contact_email e JOIN contact c ON c.id = e.contact
				WHERE e.account = ?1 AND e.email = ?3 AND (c.pending_change IS NULL OR c.pending_change != 'delete'))`,
			string(account), personKey(address), strings.ToLower(strings.TrimSpace(address))).Scan(&known)
		return known, wrap("sender check", err)
	}, nil
}

// FocusContactsMail moves the account's mail from a contact out of Other into Focused, unless the
// owner sorted that sender by hand; it gives how many messages moved.
func (s *Store) FocusContactsMail(ctx context.Context, account model.AccountID) (int, error) {
	const contactsMail = `account = ?1 AND inbox_class = 'other'
		AND from_key IN (SELECT e.email FROM contact_email e JOIN contact c ON c.id = e.contact
			WHERE e.account = ?1 AND (c.pending_change IS NULL OR c.pending_change != 'delete'))
		AND from_key NOT IN (SELECT email FROM sender_override)`
	moved := 0
	err := s.inPages(ctx, "focus contacts' mail", `SELECT id FROM message WHERE `+contactsMail, []any{string(account)}, func(tx execer, ids []int64) error {
		res, err := tx.ExecContext(ctx, `UPDATE message SET inbox_class = 'focused'
			WHERE id IN (SELECT value FROM json_each(?2)) AND `+contactsMail, string(account), jsonOf(ids))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		moved += int(n)
		return err
	})
	return moved, err
}

// requireContacts refuses an edit of an account without contacts.
func requireContacts(ctx context.Context, tx execer, account string) error {
	a, ok, err := accountIn(ctx, tx, account)
	if err != nil {
		return err
	}
	if !ok || !hasContacts(a) {
		return ErrNoCardDAV
	}
	return nil
}

// keepsPhotosApart: the account's contacts come over Graph, which keeps a contact's photo apart
// from it; a CardDAV card carries its own.
func keepsPhotosApart(ctx context.Context, tx execer, account string) (bool, error) {
	a, ok, err := accountIn(ctx, tx, account)
	return ok && a.ContactsVia == model.ContactsViaGraph, err
}

func requireWritableBook(ctx context.Context, tx execer, book int64) error {
	var readOnly bool
	err := tx.QueryRowContext(ctx, `SELECT is_read_only FROM address_book WHERE id = ?`, book).Scan(&readOnly)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoSuchAddressBook
	}
	if err != nil {
		return err
	}
	if readOnly {
		return ErrReadOnlyAddressBook
	}
	return nil
}

func requireWritableContact(ctx context.Context, tx execer, contact int64) error {
	var book int64
	if err := tx.QueryRowContext(ctx, `SELECT address_book FROM contact WHERE id = ?`, contact).Scan(&book); err != nil {
		return err
	}
	return requireWritableBook(ctx, tx, book)
}

// CreateContact makes a contact in the book, queued as a create; photo nil for none.
func (s *Store) CreateContact(ctx context.Context, d model.ContactDetails, photo []byte, book model.AddressBookID) (model.ContactID, error) {
	var id int64
	err := s.write(ctx, "create contact", func(tx execer) error {
		var account string
		err := tx.QueryRowContext(ctx, `SELECT account FROM address_book WHERE id = ?`, int64(book)).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchAddressBook
		}
		if err != nil {
			return err
		}
		if err := requireContacts(ctx, tx, account); err != nil {
			return err
		}
		if err := requireWritableBook(ctx, tx, int64(book)); err != nil {
			return err
		}
		apart, err := keepsPhotosApart(ctx, tx, account)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO contact (account, address_book, details_json, sort_key, name_key, photo, photo_pending,
			pending_change, revision) VALUES (?, ?, ?, ?, ?, ?, ?, 'create', 1)`,
			account, int64(book), encoded(d), d.SortKey(), d.NameKey(), photo, photo != nil && apart)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return reindexContact(ctx, tx, id, account, d)
	})
	return model.ContactID(id), err
}

// UpdateContact is the owner's edit of the details; the photo held stays.
func (s *Store) UpdateContact(ctx context.Context, id model.ContactID, d model.ContactDetails) error {
	return s.updateContact(ctx, id, d, false, nil)
}

// UpdateContactAndPhoto is the owner's edit with the photo given (nil: none) in place of the one held.
func (s *Store) UpdateContactAndPhoto(ctx context.Context, id model.ContactID, d model.ContactDetails, photo []byte) error {
	return s.updateContact(ctx, id, d, true, photo)
}

func (s *Store) updateContact(ctx context.Context, id model.ContactID, d model.ContactDetails, replacesPhoto bool, photo []byte) error {
	return s.write(ctx, "update contact", func(tx execer) error {
		r, err := fetchContact(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := requireContacts(ctx, tx, r.account); err != nil {
			return err
		}
		if err := requireWritableContact(ctx, tx, r.id); err != nil {
			return err
		}
		if _, ok := decoded[model.ContactDetails](r.details); !ok {
			return ErrUnreadableContact
		}
		kind := model.ContactUpdate
		if r.href == "" {
			kind = model.ContactCreate
		}
		// A fresh edit settles a held conflict; a photo the server did not take goes again.
		if _, err := tx.ExecContext(ctx, `UPDATE contact SET details_json = ?, sort_key = ?, name_key = ?, pending_change = ?, change_failed = 0,
			conflict_json = NULL, attempts = 0, revision = revision + 1, photo_pending = MAX(photo_pending, photo_failed),
			photo_failed = 0 WHERE id = ?`, encoded(d), d.SortKey(), d.NameKey(), string(kind), r.id); err != nil {
			return err
		}
		if replacesPhoto {
			apart, err := keepsPhotosApart(ctx, tx, r.account)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE contact SET photo = ?, photo_pending = ? WHERE id = ?`, photo, apart, r.id); err != nil {
				return err
			}
		}
		return reindexContact(ctx, tx, r.id, r.account, d)
	})
}

// DeleteContact hides the contact until its delete is sent. One the server never got stays a
// queued delete too (its create may be on the way): the sync drops it without a request, or sends
// the delete once the create's answer gives it an address. Its photo no longer goes.
func (s *Store) DeleteContact(ctx context.Context, id model.ContactID) error {
	return s.write(ctx, "delete contact", func(tx execer) error {
		r, err := fetchContact(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := requireContacts(ctx, tx, r.account); err != nil {
			return err
		}
		if err := requireWritableContact(ctx, tx, r.id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE contact SET pending_change = 'delete', change_failed = 0, attempts = 0, photo_pending = 0,
			photo_failed = 0, revision = revision + 1 WHERE id = ?`, r.id)
		return err
	})
}

// PhotoToSend is a photo waiting to go to a server keeping photos apart from the contact (Graph).
type PhotoToSend struct {
	Contact model.ContactID
	// Href is where the server keeps the contact.
	Href string
	// Photo nil: the owner took the photo away.
	Photo    []byte
	Revision int
	// ServerCopy is the server's copy as last read.
	ServerCopy []byte
}

// PhotosToSend is the photos the owner gave or took away that wait to go to a server keeping
// photos apart, for contacts the server has with no change of their fields queued, failed or held.
func (s *Store) PhotosToSend(ctx context.Context, account model.AccountID) ([]PhotoToSend, error) {
	rows, err := s.readDB(ctx).QueryContext(ctx, `SELECT id, href, photo, revision, vcard FROM contact
		WHERE account = ? AND photo_pending = 1 AND pending_change IS NULL AND change_failed = 0 AND conflict_json IS NULL
			AND href IS NOT NULL AND href != '' ORDER BY id LIMIT ?`, string(account), maxRows)
	if err != nil {
		return nil, wrap("photos to send", err)
	}
	defer rows.Close()
	var out []PhotoToSend
	for rows.Next() {
		var p PhotoToSend
		if err := rows.Scan(&p.Contact, &p.Href, &p.Photo, &p.Revision, &p.ServerCopy); err != nil {
			return nil, wrap("photos to send", err)
		}
		out = append(out, p)
	}
	return out, wrap("photos to send", rows.Err())
}

// ContactServerCopyMoved keeps the server's new tag and copy when they moved without the details
// changing (a photo went to Graph), so the next edit is sent against them.
func (s *Store) ContactServerCopyMoved(ctx context.Context, id model.ContactID, etag string, vcard []byte) error {
	_, err := s.exec(ctx, `UPDATE contact SET etag = ?, vcard = ? WHERE id = ?`, etag, vcard, int64(id))
	return wrap("contact server copy moved", err)
}

// PhotoSent: the photo went out; one changed since (a later revision) still waits.
func (s *Store) PhotoSent(ctx context.Context, id model.ContactID, revision int) error {
	_, err := s.exec(ctx, `UPDATE contact SET photo_pending = 0, attempts = 0 WHERE id = ? AND revision = ?`, int64(id), revision)
	return wrap("photo sent", err)
}

// PhotoGivenUp: the server did not take the photo. It stays the owner's and the contact is marked
// failed until RetryFailedPhoto or a discard; one changed since still waits.
func (s *Store) PhotoGivenUp(ctx context.Context, id model.ContactID, revision int) error {
	_, err := s.exec(ctx, `UPDATE contact SET photo_pending = 0, photo_failed = 1, change_failed = 1, attempts = 0
		WHERE id = ? AND revision = ?`, int64(id), revision)
	return wrap("photo given up", err)
}

// RetryFailedPhoto sends a photo the server did not take once more, with all its tries.
func (s *Store) RetryFailedPhoto(ctx context.Context, id model.ContactID) error {
	_, err := s.exec(ctx, `UPDATE contact SET photo_pending = 1, photo_failed = 0, change_failed = 0, attempts = 0
		WHERE id = ? AND photo_failed = 1`, int64(id))
	return wrap("retry failed photo", err)
}

// SetServerPhoto is the photo the server keeps apart from the contact, as read: never over one of
// the owner's waiting to be sent or not taken, nor on any failed change.
func (s *Store) SetServerPhoto(ctx context.Context, id model.ContactID, photo []byte) error {
	_, err := s.exec(ctx, `UPDATE contact SET photo = ? WHERE id = ? AND photo_pending = 0 AND change_failed = 0 AND photo IS NOT ?`,
		photo, int64(id), photo)
	return wrap("set server photo", err)
}

// ServerCard is the card as the server last gave it; nil when it never had the contact.
func (s *Store) ServerCard(ctx context.Context, id model.ContactID) ([]byte, error) {
	var card []byte
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT vcard FROM contact WHERE id = ?`, int64(id)).Scan(&card)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return card, wrap("server card", err)
}

// RestoreContactServerVersion: the owner gave up a change the server did not take. The server's
// version (details, read from ServerCard) is the contact again, and the change, its failure, any
// held conflict and any photo of the owner's not on the server go. A contact the server never had
// (details nil, no address) is removed. For one it has, its ETag and its book's sync token go, so
// the next sync fetches its card again (the details kept when the held card cannot be read).
func (s *Store) RestoreContactServerVersion(ctx context.Context, id model.ContactID, d *model.ContactDetails, photo []byte) error {
	return s.write(ctx, "restore contact", func(tx execer) error {
		r, err := fetchContact(ctx, tx, id)
		if err != nil {
			return err
		}
		if d == nil {
			if r.href == "" {
				_, err := tx.ExecContext(ctx, `DELETE FROM contact WHERE id = ?`, r.id)
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE contact SET pending_change = NULL, change_failed = 0, conflict_json = NULL, attempts = 0,
				photo_pending = 0, photo_failed = 0, revision = revision + 1 WHERE id = ?`, r.id); err != nil {
				return err
			}
			return forgetContactServerState(ctx, tx, r.id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE contact SET details_json = ?, sort_key = ?, name_key = ?, photo = ?, pending_change = NULL,
			change_failed = 0, conflict_json = NULL, attempts = 0, new_href = NULL, new_card = NULL, photo_pending = 0, photo_failed = 0,
			revision = revision + 1 WHERE id = ?`, encoded(*d), d.SortKey(), d.NameKey(), photo, r.id); err != nil {
			return err
		}
		if r.href != "" {
			if err := forgetContactServerState(ctx, tx, r.id); err != nil {
				return err
			}
		}
		return reindexContact(ctx, tx, r.id, r.account, *d)
	})
}

// forgetContactServerState: the server may have changed the card while its failure waited, which
// sync did not apply. Its ETag and its book's sync token go, so the next sync fetches it again.
func forgetContactServerState(ctx context.Context, tx execer, id int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE contact SET etag = NULL WHERE id = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE address_book SET sync_token = NULL WHERE id = (SELECT address_book FROM contact WHERE id = ?)`, id)
	return err
}

// UnreadableContact is a contact whose stored details cannot be read, with the server's card (nil
// when there is none).
type UnreadableContact struct {
	Contact model.ContactID
	VCard   []byte
}

// UnreadableContacts is the account's contacts whose stored details cannot be read. Only details
// written since they were last read back are read (details_check), as many as maxRows*10 a call;
// those that read well are marked so, and the rest stay marked until repaired. The details are read
// outside any write, so the owner's changes never wait for them.
func (s *Store) UnreadableContacts(ctx context.Context, account model.AccountID) ([]UnreadableContact, error) {
	readable, out, err := s.checkedContacts(ctx, account)
	if err != nil {
		return nil, err
	}
	return out, s.clearChecked(ctx, readable)
}

// checkedContact is a contact whose details read well, with the stamp they were read at.
type checkedContact struct {
	id    int64
	stamp int64
}

// checkedContacts reads the account's marked contacts: those whose details read well, and those
// whose details cannot be read.
func (s *Store) checkedContacts(ctx context.Context, account model.AccountID) ([]checkedContact, []UnreadableContact, error) {
	var readable []checkedContact
	var out []UnreadableContact
	err := s.read(ctx, "unreadable contacts", func(tx execer) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, stamp, details_json, vcard FROM contact
			WHERE account = ? AND details_check = 1 ORDER BY id LIMIT ?`, string(account), maxRows*10)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var u UnreadableContact
			var stamp int64
			var details sql.NullString
			if err := rows.Scan(&u.Contact, &stamp, &details, &u.VCard); err != nil {
				return err
			}
			if _, ok := decoded[model.ContactDetails](details); ok {
				readable = append(readable, checkedContact{int64(u.Contact), stamp})
			} else {
				out = append(out, u)
			}
		}
		return rows.Err()
	})
	return readable, out, err
}

// clearChecked marks contacts read back as readable, each only while it holds the details read
// (its stamp unchanged): details written since are checked again. It writes a few hundred at a
// time, so the owner's changes go between.
func (s *Store) clearChecked(ctx context.Context, readable []checkedContact) error {
	for chunk := range slices.Chunk(readable, 500) {
		err := s.write(ctx, "unreadable contacts", func(tx execer) error {
			for _, c := range chunk {
				if _, err := tx.ExecContext(ctx, `UPDATE contact SET details_check = 0 WHERE id = ? AND stamp = ?`,
					c.id, c.stamp); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// RepairContactDetails writes unreadable details again, read from the server's card (or empty
// without one). A queued create or edit of them cannot be known any more: it is marked failed.
func (s *Store) RepairContactDetails(ctx context.Context, id model.ContactID, d model.ContactDetails, photo []byte) error {
	return s.write(ctx, "repair contact", func(tx execer) error {
		r, err := fetchContact(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE contact SET details_json = ?, sort_key = ?, name_key = ?, photo = ?,
			change_failed = CASE WHEN pending_change IN ('create', 'update') THEN 1 ELSE change_failed END,
			pending_change = CASE WHEN pending_change = 'delete' THEN 'delete' ELSE NULL END WHERE id = ?`,
			encoded(d), d.SortKey(), d.NameKey(), photo, r.id); err != nil {
			return err
		}
		return reindexContact(ctx, tx, r.id, r.account, d)
	})
}

// ClearContacts removes the account's address books and contacts, unsent changes with them:
// CardDAV was turned off for it (the server keeps them).
func (s *Store) ClearContacts(ctx context.Context, account model.AccountID) error {
	_, err := s.exec(ctx, `DELETE FROM address_book WHERE account = ?`, string(account))
	return wrap("clear contacts", err)
}

// PendingContactChangeCount is how many of the account's contacts have a change not on the server
// yet.
func (s *Store) PendingContactChangeCount(ctx context.Context, account model.AccountID) (int, error) {
	var n int
	err := s.readDB(ctx).QueryRowContext(ctx, `SELECT count(*) FROM contact WHERE account = ? AND pending_change IS NOT NULL`, string(account)).Scan(&n)
	return n, wrap("pending contact change count", err)
}
