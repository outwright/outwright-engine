// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/vcard"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/syncerr"
	"github.com/outwright/outwright-engine/store"
)

// ctagPrefix starts a sync token slot holding a ctag (for a book without sync-collection).
const ctagPrefix = "ctag:"

// googleCardDAVHost is Google's CardDAV, which refuses sync-collection without a token (a 400,
// though RFC 6578 › 3.8 starts a sync so) and leaves each book's sync-token out of the home's
// listing, while the book's own PROPFIND gives it (seen 2026-11-26).
const googleCardDAVHost = "www.googleapis.com"

// Config is what a Syncer works with.
type Config struct {
	Account  model.Account
	Store    *store.Store
	Accounts *accounts.Service
	// Lock is the account's turn, shared with its mail; nil gives the syncer one of its own.
	Lock *accounts.Lock
	// HTTP is the client DAV goes over; nil is dav's own.
	HTTP *http.Client
	// Now is the clock a written card's REV is stamped with; nil is time.Now.
	Now func() time.Time
	// Refused is told each queued change the server refused that is given up, with the server's
	// refusal (a *SyncError over the DAV adapter's error); nil tells no one.
	Refused func(err error)
}

// Syncer keeps one account's address books in step with its CardDAV server: the owner's queued
// changes first, then every book by sync-collection (or ctag and ETags where the server has
// none). Each step runs under the account's lock, between the mail operations.
type Syncer struct {
	account  model.Account
	store    *store.Store
	accounts *accounts.Service
	lock     *accounts.Lock
	http     *http.Client
	now      func() time.Time
	// googleCardDAVHost is Google's CardDAV host (googleCardDAVHost; a test's own server in tests).
	googleCardDAVHost string
	onRefused         func(err error)

	mu      sync.Mutex
	retired bool
	sorted  sorting
}

// NewSyncer is a syncer for c.Account.
func NewSyncer(c Config) *Syncer {
	s := &Syncer{account: c.Account, store: c.Store, accounts: c.Accounts, lock: c.Lock, http: c.HTTP, now: c.Now,
		googleCardDAVHost: googleCardDAVHost, onRefused: c.Refused}
	if s.lock == nil {
		s.lock = &accounts.Lock{}
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// Account is the account the syncer was made for.
func (s *Syncer) Account() model.Account { return s.account }

// Retire stops the syncer: replaced by another for the account, it does nothing more.
func (s *Syncer) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}

// Sync sends the queued changes, then brings every address book in step (also when the server
// failed a change). A book that fails is skipped and its error returned once the others are done;
// a connection or sign-in failure stops at once. Stored mail is sorted again whatever failed. An
// account without a CardDAV address, with its contacts turned off or over Graph, syncs nothing.
func (s *Syncer) Sync(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	var first error
	var books []pairedBook
	err = s.exclusive(ctx, func(ctx context.Context) error {
		if err := s.runQueue(ctx, client); err != nil {
			// The server's trouble with one change does not keep its changes from coming in.
			if !isServerTrouble(err) {
				return err
			}
			first = err
		}
		var err error
		books, err = s.listBooks(ctx, client)
		return err
	})
	if err != nil {
		first = err
	}
	for _, b := range books {
		err := s.exclusive(ctx, func(ctx context.Context) error { return s.syncBook(ctx, b.remote, b.local, client) })
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		if stopsTheRound(err) {
			break
		}
	}
	return s.finish(ctx, first)
}

// RunChanges sends the queued changes only, then sorts stored mail again.
func (s *Syncer) RunChanges(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	return s.finish(ctx, s.exclusive(ctx, func(ctx context.Context) error { return s.runQueue(ctx, client) }))
}

// finish sorts stored mail again whatever step failed (the owner's own edits change the contacts
// too), then is the first failure.
func (s *Syncer) finish(ctx context.Context, failure error) error {
	return s.sorted.finish(ctx, s.store, s.account.ID, failure)
}

// sorting is the contact addresses stored mail was last sorted against (none before the first
// sort, when there is nothing to sort for either).
type sorting struct {
	mu        sync.Mutex
	addresses map[string]bool
}

// finish sorts the account's stored mail again, then is failure, or the sort's own failure when
// there was none.
func (r *sorting) finish(ctx context.Context, st *store.Store, account model.AccountID, failure error) error {
	if err := r.resort(ctx, st, account); err != nil && failure == nil {
		return err
	}
	return failure
}

// resort moves stored mail from contacts to Focused when the account's contact addresses changed.
func (r *sorting) resort(ctx context.Context, st *store.Store, account model.AccountID) error {
	emails, err := st.ContactEmails(ctx, account)
	if err != nil {
		return storeErr(err)
	}
	r.mu.Lock()
	same := maps.Equal(emails, r.addresses)
	r.mu.Unlock()
	if same {
		return nil
	}
	if _, err := st.FocusContactsMail(ctx, account); err != nil {
		return storeErr(err)
	}
	r.mu.Lock()
	r.addresses = emails
	r.mu.Unlock()
	return nil
}

// pairedBook is a book the server lists and its id here.
type pairedBook struct {
	remote dav.AddressBook
	local  model.AddressBookID
}

// listBooks stores the server's books and pairs them with their ids here.
func (s *Syncer) listBooks(ctx context.Context, client *dav.CardDAV) ([]pairedBook, error) {
	remote, err := client.AddressBooks(ctx)
	if err != nil {
		return nil, davErr(err)
	}
	listed := make([]store.BookListing, 0, len(remote))
	for _, b := range remote {
		listed = append(listed, store.BookListing{Href: b.Href.String(), Name: b.Name, IsReadOnly: b.ReadOnly})
	}
	if err := s.store.ReplaceAddressBooks(ctx, s.account.ID, listed); err != nil {
		return nil, storeErr(err)
	}
	local, err := s.store.AddressBooks(ctx, s.account.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	ids := map[string]model.AddressBookID{}
	for _, b := range local {
		if _, ok := ids[b.Href]; !ok {
			ids[b.Href] = b.ID
		}
	}
	var out []pairedBook
	for _, b := range remote {
		if id, ok := ids[b.Href.String()]; ok {
			out = append(out, pairedBook{remote: b, local: id})
		}
	}
	return out, nil
}

// bookDiff is what a book's sync found: the cards to fetch, the hrefs gone, the token to keep.
type bookDiff struct {
	fetch   []*url.URL
	removed []string
	token   string
}

// syncBook brings one book's cards in step: sync-collection from the token held, else (no
// sync-collection, or a token the server no longer knows) the ETag listing, skipped while the
// book's ctag is unchanged.
func (s *Syncer) syncBook(ctx context.Context, remote dav.AddressBook, local model.AddressBookID, client *dav.CardDAV) error {
	token, err := s.store.AddressBookSyncToken(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	known, err := s.store.RemoteContactETags(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	var d bookDiff
	if remote.OffersSyncCollection && token == "" && s.onGoogle() {
		// Google's CardDAV refuses sync-collection without a token.
		return s.listGoogleBook(ctx, remote, local, known, client)
	}
	if remote.OffersSyncCollection && !strings.HasPrefix(token, ctagPrefix) {
		if token != "" && token == remote.SyncToken {
			return nil
		}
		changes, err := client.Changes(ctx, remote.Href, token)
		switch {
		case errors.Is(err, dav.ErrTokenInvalid):
			if s.onGoogle() {
				// Google's listing of the books carries no token: the book's own is taken.
				return s.listGoogleBook(ctx, remote, local, known, client)
			}
			if d, err = s.etagDiff(ctx, remote, known, client); err != nil {
				return err
			}
			d.token = remote.SyncToken
		case err != nil:
			return davErr(err)
		default:
			d.token = changes.Token
			for _, c := range changes.Changed {
				if c.ETag == "" || known[c.Href.String()] != c.ETag {
					d.fetch = append(d.fetch, c.Href)
				}
			}
			for _, href := range changes.Removed {
				d.removed = append(d.removed, href.String())
			}
		}
	} else {
		ctag := ""
		if remote.CTag != "" {
			ctag = ctagPrefix + remote.CTag
		}
		if ctag != "" && ctag == token && !remote.OffersSyncCollection {
			return nil
		}
		if d, err = s.etagDiff(ctx, remote, known, client); err != nil {
			return err
		}
		d.token = ctag
		if remote.OffersSyncCollection {
			d.token = remote.SyncToken
		}
	}
	return s.apply(ctx, d, remote, local, client)
}

// listGoogleBook brings a book on Google's CardDAV in step by its ETag listing, under the token
// the book gives first, so what changes meanwhile comes with the next sync, by sync-collection.
func (s *Syncer) listGoogleBook(ctx context.Context, remote dav.AddressBook, local model.AddressBookID, known map[string]string,
	client *dav.CardDAV) error {
	token, err := client.SyncToken(ctx, remote.Href)
	if err != nil {
		return davErr(err)
	}
	d, err := s.etagDiff(ctx, remote, known, client)
	if err != nil {
		return err
	}
	d.token = token
	return s.apply(ctx, d, remote, local, client)
}

// onGoogle is whether the account's CardDAV is Google's.
func (s *Syncer) onGoogle() bool {
	u, err := url.Parse(s.account.CardDAV)
	return err == nil && strings.EqualFold(u.Hostname(), s.googleCardDAVHost)
}

// etagDiff is what differs between the ETags held and the server's listing of the book.
func (s *Syncer) etagDiff(ctx context.Context, remote dav.AddressBook, known map[string]string, client *dav.CardDAV) (bookDiff, error) {
	server, err := client.ETags(ctx, remote.Href)
	if err != nil {
		return bookDiff{}, davErr(err)
	}
	var d bookDiff
	for key, etag := range server {
		if known[key] == etag {
			continue
		}
		if u, err := url.Parse(key); err == nil {
			d.fetch = append(d.fetch, u)
		}
	}
	for key := range known {
		if _, ok := server[key]; !ok {
			d.removed = append(d.removed, key)
		}
	}
	return d, nil
}

// apply fetches the changed cards and stores them, drops the removed ones, then keeps the token.
// A card the server left out (gone meanwhile, past the size cap) is not removed, and the token
// still moves on: it is fetched again when it next changes, never deleted here.
func (s *Syncer) apply(ctx context.Context, d bookDiff, remote dav.AddressBook, local model.AddressBookID, client *dav.CardDAV) error {
	if len(d.fetch) > 0 {
		cards, err := client.Cards(ctx, remote.Href, d.fetch)
		if err != nil {
			return davErr(err)
		}
		for _, c := range cards {
			if err := s.keep(ctx, c, local); err != nil {
				return err
			}
		}
	}
	if len(d.removed) > 0 {
		if err := s.store.RemoveRemoteContacts(ctx, local, d.removed); err != nil {
			return storeErr(err)
		}
	}
	return storeErr(s.store.SetAddressBookSyncToken(ctx, local, d.token))
}

// keep stores a card as the server has it. Groups are not contacts: they are left on the server
// untouched and not stored. A card that cannot be read is skipped.
func (s *Syncer) keep(ctx context.Context, c dav.Resource, book model.AddressBookID) error {
	parsed, ok := parse(c.Data)
	if !ok || parsed.IsGroup() {
		return nil
	}
	details, photo := ContactFrom(parsed)
	_, err := s.store.UpsertRemoteContact(ctx, store.RemoteContact{Book: book, Href: c.Href.String(), ETag: c.ETag,
		VCard: c.Data, Details: details, Photo: photo})
	return storeErr(err)
}

// parse is the first card of data; false when there is none to read.
func parse(data []byte) (vcard.Card, bool) {
	if len(data) == 0 {
		return vcard.Card{}, false
	}
	cards, err := vcard.Read(data)
	if err != nil || len(cards) == 0 {
		return vcard.Card{}, false
	}
	return cards[0], true
}

// client is a CardDAV client for the account's address; false when it has none, the owner
// turned the contacts off, or they come over Graph. The credential goes only to
// accounts.DAVHosts.
func (s *Syncer) client(ctx context.Context) (*dav.CardDAV, bool, error) {
	a := s.account
	if a.CardDAVOff || a.CardDAV == "" || a.ContactsVia == model.ContactsViaGraph {
		return nil, false, nil
	}
	at, err := url.Parse(a.CardDAV)
	if err != nil || at.Hostname() == "" {
		return nil, false, nil
	}
	if s.accounts == nil {
		return nil, false, &SyncError{Kind: KindNoPassword}
	}
	c, err := s.accounts.Credentials(ctx, a)
	if err != nil {
		return nil, false, credentialErr(err)
	}
	client := dav.Client{HTTP: s.http, User: a.User, Password: c.Password, Token: c.AccessToken, Hosts: accounts.DAVHosts(at, a),
		TokenRefusedAs400: s.onGoogle(), Renew: s.accounts.Renewal(a), Account: string(a.ID)}
	return dav.NewCardDAV(client, at), true, nil
}

// exclusive runs body with no other operation of this account in between.
func (s *Syncer) exclusive(ctx context.Context, body func(context.Context) error) error {
	ctx = model.TurnOf(ctx)
	if err := s.lock.Acquire(ctx); err != nil {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	defer s.lock.Release()
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return &SyncError{Kind: KindCancelled}
	}
	return body(ctx)
}

// ErrorKind is which part of a sync failed (syncerr.Kind).
type ErrorKind = syncerr.Kind

// The kinds of failure.
const (
	KindDAV         = syncerr.KindDAV
	KindStore       = syncerr.KindStore
	KindNoPassword  = syncerr.KindNoPassword
	KindNeedsSignIn = syncerr.KindNeedsSignIn
	KindSecrets     = syncerr.KindSecrets
	KindCancelled   = syncerr.KindCancelled
	KindGraph       = syncerr.KindGraph
)

// syncOf names this service's failures.
type syncOf struct{}

func (syncOf) SyncOf() string { return "contacts" }

// SyncError is why a contact sync or a queued change failed (syncerr.Error).
type SyncError = syncerr.Error[syncOf]

var (
	davErr          = syncerr.DAV[syncOf]
	storeErr        = syncerr.Store[syncOf]
	credentialErr   = syncerr.Credential[syncOf]
	graphErr        = syncerr.Graph[syncOf]
	davKind         = syncerr.DAVKind[syncOf]
	graphKind       = syncerr.GraphKind[syncOf]
	stopsTheRound   = syncerr.StopsTheRound[syncOf]
	isServerTrouble = syncerr.IsServerTrouble[syncOf]
	isGraphTrouble  = syncerr.IsGraphTrouble[syncOf]
	isPassing       = syncerr.IsPassing[syncOf]
	tryGap          = syncerr.TryGap[syncOf]
	failureCode     = syncerr.CodeOf[syncOf]
)
