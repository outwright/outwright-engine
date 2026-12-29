// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"syscall"
)

// AddressBook is an address book collection on the server.
type AddressBook struct {
	Href *url.URL
	Name string
	// CTag is the CalendarServer getctag: it changes whenever any card in the book does.
	CTag                 string
	SyncToken            string
	OffersSyncCollection bool
	ReadOnly             bool
}

// CardDAV is CardDAV (RFC 6352) against one account's server: discovery, sync-collection (RFC
// 6578), ETags, multiget, and writes with preconditions.
type CardDAV struct {
	client  Client
	context *url.URL
}

// NewCardDAV is a CardDAV client starting from context, the account's address on the server.
// The credential goes to c.Hosts, or to the context's host when c has none.
func NewCardDAV(c Client, context *url.URL) *CardDAV {
	if len(c.Hosts) == 0 {
		c.Hosts = []string{context.Hostname()}
	}
	// A token Renew gives is kept for every later request.
	c.renewed = &renewedToken{}
	return &CardDAV{client: c, context: context}
}

// AddressBooks is every address book: current-user-principal, then addressbook-home-set, then
// the home's members, at most MaxAddressBooks.
func (d *CardDAV) AddressBooks(ctx context.Context) ([]AddressBook, error) {
	home, err := d.client.home(ctx, d.context, cardDAVName("addressbook-home-set"), "c")
	if err != nil {
		return nil, err
	}
	props := "<d:resourcetype/><d:displayname/><cs:getctag/><d:sync-token/><d:supported-report-set/><d:current-user-privilege-set/>"
	members, at, err := d.client.propfind(ctx, home, 1, props)
	if err != nil {
		return nil, err
	}
	var books []AddressBook
	for _, r := range members.Responses {
		if len(books) == MaxAddressBooks {
			break
		}
		if b, ok := collection(r, at, cardDAVName("addressbook")); ok {
			books = append(books, AddressBook{Href: b.href, Name: b.name, CTag: b.ctag, SyncToken: b.token,
				OffersSyncCollection: b.offersSyncCollection, ReadOnly: b.readOnly})
		}
	}
	return books, nil
}

// Changes is what changed since token (empty: everything), by sync-collection.
func (d *CardDAV) Changes(ctx context.Context, book *url.URL, token string) (Changes, error) {
	return d.client.changes(ctx, book, token, MaxCardsPerAddressBook)
}

// SyncToken is the book's own sync-token by PROPFIND Depth 0; "" when it gives none.
func (d *CardDAV) SyncToken(ctx context.Context, book *url.URL) (string, error) {
	status, _, err := d.client.propfind(ctx, book, 0, "<d:sync-token/>")
	if err != nil {
		return "", err
	}
	for _, r := range status.Responses {
		if token, ok := r.Property(davName("sync-token")); ok && token.Text != "" {
			return token.Text, nil
		}
	}
	return "", nil
}

// ETags are every card's ETag by PROPFIND Depth 1, href → ETag.
func (d *CardDAV) ETags(ctx context.Context, book *url.URL) (map[string]string, error) {
	return d.client.etags(ctx, book, MaxCardsPerAddressBook)
}

// Cards are the cards at hrefs, by addressbook-multiget in batches of 100. Cards the server does
// not have, or past the vCard size cap, are left out.
func (d *CardDAV) Cards(ctx context.Context, book *url.URL, hrefs []*url.URL) ([]Resource, error) {
	kind := multigetKind{root: cardDAVName("addressbook-multiget"), data: cardDAVName("address-data"), maxBytes: d.client.limits().MaxVCardBytes, prefix: "c"}
	fetched, err := d.client.multiget(ctx, book, hrefs, kind, MaxCardsPerAddressBook)
	return fetched.Found, err
}

// Put writes a card; an empty ifMatch creates it (If-None-Match: *). The answer has the new ETag
// when the server gives one, and where it kept a new card when that is elsewhere.
func (d *CardDAV) Put(ctx context.Context, href *url.URL, data []byte, ifMatch string) (PutAnswer, error) {
	return d.client.put(ctx, href, data, ifMatch, "text/vcard; charset=utf-8")
}

// Delete deletes a card if it still has etag; one already gone counts as deleted.
func (d *CardDAV) Delete(ctx context.Context, href *url.URL, etag string) error {
	return d.client.delete(ctx, href, etag, nil)
}

// ProbeWellKnown finds where a CardDAV or CalDAV server keeps its context (RFC 6764 › 5): it GETs
// u without credentials, following up to five redirects, and is the URL that answered 401 or 207
// (a DAV server asking who it is talking to). A plain 2xx does not count: a website answers every
// path so. answered is false when no answer came (unanswered): whether a DAV server is there is
// not known. h is the HTTP client (nil for NewHTTPClient's).
func ProbeWellKnown(ctx context.Context, h *http.Client, u *url.URL) (found *url.URL, ok, answered bool) {
	c := Client{HTTP: h, headersOnly: true}
	reply, err := c.Send(ctx, http.MethodGet, u, nil, nil)
	if err != nil {
		return nil, false, !unanswered(err)
	}
	if reply.Status != 207 && reply.Status != 401 {
		return nil, false, true
	}
	return reply.URL, true, true
}

// unanswered is whether err says nothing about the host: the request timed out or was cut short,
// any DNS failure (offline, a resolver says "no such host" too), or the network or the host could not
// be reached. Everything else is the host's answer (the connection refused, a certificate not
// trusted, a status).
func unanswered(err error) bool {
	if errors.Is(err, ErrUnknownHost) {
		return true
	}
	if !errors.Is(err, ErrNet) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETDOWN)
}
