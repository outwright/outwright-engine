// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/davserver"
)

// The caps on what a collection's answers may hold, each at its edge.

func TestChangesPastTheCollectionCapAreRefused(t *testing.T) {
	server, _ := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	for i := range 4 {
		server.PutCard(vcard("u"+strconv.Itoa(i), "N"), "u"+strconv.Itoa(i), book)
	}
	c := account("secret")
	if changes, err := c.changes(bg, book, "", 4); err != nil || len(changes.Changed) != 4 {
		t.Errorf("at the cap: %d %v", len(changes.Changed), err)
	}
	if _, err := c.changes(bg, book, "", 3); !errors.Is(err, ErrTooLarge) {
		t.Errorf("past the cap: %v", err)
	}
}

// TestATruncatedAnswerRepeatingItsTokenEnds: a server answering 507 with the token it was asked
// with would be asked forever; the second such answer is malformed.
func TestATruncatedAnswerRepeatingItsTokenEnds(t *testing.T) {
	server, seen := plainServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`+
			`<d:response><d:href>/books/work/</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response>`+
			`<d:sync-token>http://example.org/sync/1</d:sync-token></d:multistatus>`)
	})
	collection := mustURL(t, server.URL+"/books/work/")
	if _, err := (&Client{}).changes(bg, collection, "", MaxCardsPerAddressBook); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
	if n := seen.count(); n != 2 {
		t.Errorf("%d requests", n)
	}
}

// TestACardPastTheVCardCapIsLeftOut: a card over MaxVCardBytes in an answer well under the answer
// cap is left out, the others read.
func TestACardPastTheVCardCapIsLeftOut(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	server.PutCard("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:big\r\nNOTE:"+strings.Repeat("x", MaxVCardBytes)+"\r\nEND:VCARD\r\n", "big", book)
	server.PutCard(vcard("a", "A"), "a", book)
	hrefs := []*url.URL{book.JoinPath("big.vcf"), book.JoinPath("a.vcf")}
	cards, err := cardDAV(context, "secret").Cards(bg, book, hrefs)
	if err != nil || !slices.Equal(names(cards, resourceHref), []string{"a.vcf"}) {
		t.Errorf("%v %v", names(cards, resourceHref), err)
	}
	c := account("secret")
	fetched, err := c.multiget(bg, book, hrefs, multigetKind{root: cardDAVName("addressbook-multiget"),
		data: cardDAVName("address-data"), maxBytes: MaxVCardBytes, prefix: "c"}, MaxCardsPerAddressBook)
	if err != nil || !slices.Equal(names(fetched.Oversized, itself), []string{"big.vcf"}) {
		t.Errorf("oversized %v %v", names(fetched.Oversized, itself), err)
	}
}
