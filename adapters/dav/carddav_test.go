// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

// The CardDAV client against the fake server, one address book of cards added to as the steps go,
// its answer, card and batch caps set small.
func TestCardDAVAgainstTheFakeServer(t *testing.T) {
	server, root := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	client := cardDAV(root, "secret")

	step(t, "every address book is found, a read-only one marked, and a well-known address is followed", func(t *testing.T) {
		server.AddBook("Shared", true)
		books, err := client.AddressBooks(bg)
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]AddressBook{}
		for _, b := range books {
			byName[b.Name] = b
			if !b.OffersSyncCollection || b.CTag == "" || b.SyncToken == "" {
				t.Errorf("%+v", b)
			}
		}
		if len(byName) != 2 || !byName["Shared"].ReadOnly || byName["Work"].ReadOnly {
			t.Errorf("%+v", books)
		}
		followed, err := cardDAV(root.JoinPath(".well-known/carddav"), "secret").AddressBooks(bg)
		if err != nil || len(followed) != 2 {
			t.Errorf("a trusted redirect from well-known: %+v %v", followed, err)
		}
		plain, plainRoot := startCardDAV(t, davserver.Options{NoSyncCollection: true})
		plain.AddBook("Work", false)
		if books, err := cardDAV(plainRoot, "secret").AddressBooks(bg); err != nil || len(books) != 1 || books[0].OffersSyncCollection || books[0].CTag == "" {
			t.Errorf("a book without sync-collection says so: %+v %v", books, err)
		}
		if _, err := cardDAV(root, "wrong").AddressBooks(bg); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("a wrong password: %v", err)
		}
		if n := len(server.Requests()); n < 1 {
			t.Errorf("%d requests", n)
		}
		if got, err := NewCardDAV(Client{User: "jk@example.org", Password: model.NewSecret("secret")}, root).AddressBooks(bg); err != nil || len(got) != 2 {
			t.Errorf("a client given no hosts sends the credential to the context's host: %+v %v", got, err)
		}
	})

	step(t, "sync-collection reports changes and removals, follows a truncated answer to the end and reports a member without an ETag", func(t *testing.T) {
		for i := range 7 {
			server.PutCard(vcard("u"+strconv.Itoa(i), "N"), "u"+strconv.Itoa(i), book)
		}
		server.PageSyncCollection(3)
		first, err := client.Changes(bg, book, "")
		if err != nil || len(first.Changed) != 7 || len(first.Removed) != 0 || first.Token == "" {
			t.Fatalf("%d %v", len(first.Changed), err)
		}
		before := reports(server.Requests())
		for i := range 4 {
			server.PutCard(vcard("u"+strconv.Itoa(i), "M"), "u"+strconv.Itoa(i), book)
		}
		server.RemoveCard("u5", book)
		server.RemoveCard("u6", book)
		second, err := client.Changes(bg, book, first.Token)
		if err != nil || !slices.Equal(names(second.Changed, changeHref), []string{"u0.vcf", "u1.vcf", "u2.vcf", "u3.vcf"}) ||
			!slices.Equal(names(second.Removed, itself), []string{"u5.vcf", "u6.vcf"}) || second.Token == "" || second.Token == first.Token {
			t.Fatalf("%+v %v", second, err)
		}
		if n := reports(server.Requests()) - before; n != 2 {
			t.Errorf("%d reports for 6 changes in pages of 3", n)
		}
		server.PageSyncCollection(0)
		server.OmitSyncETags(true)
		all, err := client.Changes(bg, book, "")
		if err != nil || len(all.Changed) != 5 {
			t.Fatalf("%+v %v", all, err)
		}
		for _, c := range all.Changed {
			if c.ETag != "" {
				t.Errorf("%s has %q", c.Href, c.ETag)
			}
		}
		server.OmitSyncETags(false)
		server.ForgetSyncTokens()
		if _, err := client.Changes(bg, book, second.Token); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("a forgotten token: %v", err)
		}
		for _, uid := range []string{"u0", "u1", "u2", "u3", "u4"} {
			server.RemoveCard(uid, book)
		}
	})

	step(t, "ETags and multiget read every card exactly, in batches, and ignore hrefs outside the book's origin", func(t *testing.T) {
		batched := cardDAV(root, "secret")
		batched.client.Limits.MultigetBatch = 3
		for i := range 7 {
			uid := "c" + strconv.Itoa(i)
			server.PutCard(vcard(uid, "N"+strconv.Itoa(i)), uid, book)
		}
		server.PutCard(vcard("exact", "E")+"\r\n  ", "exact", book)
		port, _ := strconv.Atoi(root.Port())
		for _, href := range []string{"https://evil.example.net/books/b1/x.vcf", fmt.Sprintf("http://127.0.0.1:%d/books/b1/y.vcf", port+1)} {
			server.AddForeignMember(href, book)
		}
		etags, err := batched.ETags(bg, book)
		if err != nil || len(etags) != 8 {
			t.Fatalf("%v %v", keyNames(etags), err)
		}
		before := reports(server.Requests())
		cards, err := batched.Cards(bg, book, hrefsOf(t, etags))
		if err != nil || len(cards) != 8 {
			t.Fatalf("%d %v", len(cards), err)
		}
		if n := reports(server.Requests()) - before; n != 3 {
			t.Errorf("%d reports for 8 cards in batches of 3", n)
		}
		for _, c := range cards {
			uid := strings.TrimSuffix(base(c.Href), ".vcf")
			if etags[c.Href.String()] != c.ETag || !strings.Contains(string(c.Data), "UID:"+uid+"\r\n") {
				t.Errorf("%s: %q", c.Href, c.ETag)
			}
			if uid == "exact" && !bytes.Equal(c.Data, []byte(vcard("exact", "E")+"\r\n  ")) {
				t.Errorf("the card's bytes changed: %q", c.Data)
			}
		}
		changes, err := batched.Changes(bg, book, "")
		if err != nil || slices.ContainsFunc(names(changes.Changed, changeHref), func(n string) bool { return n == "x.vcf" || n == "y.vcf" }) {
			t.Errorf("changes %v %v", names(changes.Changed, changeHref), err)
		}
	})

	step(t, "a card past the card cap is left out, one too large for any answer is skipped, and a batch past the answer cap is fetched in parts", func(t *testing.T) {
		limited := cardDAV(root, "secret")
		limited.client.Limits.MaxVCardBytes = 2 << 10
		limited.client.Limits.MaxResponseBytes = 8 << 10
		card := func(uid string, size int) string {
			return "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nNOTE:" + strings.Repeat("x", size) + "\r\nEND:VCARD\r\n"
		}
		server.PutCard(card("over", 3<<10), "over", book)
		server.PutCard(card("huge", 9<<10), "huge", book)
		var hrefs []*url.URL
		for _, uid := range []string{"c0", "over", "huge", "c1"} {
			hrefs = append(hrefs, book.JoinPath(uid+".vcf"))
		}
		cards, err := limited.Cards(bg, book, hrefs)
		if err != nil || !slices.Equal(names(cards, resourceHref), []string{"c0.vcf", "c1.vcf"}) {
			t.Errorf("%v %v", names(cards, resourceHref), err)
		}
		fetched, err := limited.client.multiget(bg, book, hrefs[:2], multigetKind{root: cardDAVName("addressbook-multiget"),
			data: cardDAVName("address-data"), maxBytes: limited.client.limits().MaxVCardBytes, prefix: "c"}, MaxCardsPerAddressBook)
		if err != nil || !slices.Equal(names(fetched.Oversized, itself), []string{"over.vcf"}) {
			t.Errorf("oversized %v %v", names(fetched.Oversized, itself), err)
		}
		var parts []*url.URL
		var want []string
		for i := range 9 {
			uid := "p" + strconv.Itoa(i)
			server.PutCard(card(uid, 1<<10), uid, book)
			parts = append(parts, book.JoinPath(uid+".vcf"))
			want = append(want, uid+".vcf")
		}
		before := reports(server.Requests())
		got, err := limited.Cards(bg, book, parts)
		if err != nil || !slices.Equal(names(got, resourceHref), want) {
			t.Errorf("%v %v", names(got, resourceHref), err)
		}
		if n := reports(server.Requests()) - before; n < 2 {
			t.Errorf("%d reports: one answer would pass the cap, the batch is fetched in parts", n)
		}
	})

	step(t, "a put creates and updates with preconditions and returns a new card's location, a delete honours the ETag", func(t *testing.T) {
		href := book.JoinPath("new.vcf")
		put, err := client.Put(bg, href, []byte(vcard("new", "New")), "")
		if err != nil || put.ETag == "" || put.Location != nil || server.Cards(book)["new"] != vcard("new", "New") {
			t.Fatalf("%+v %v", put, err)
		}
		if _, err := client.Put(bg, href, []byte(vcard("new", "Other")), ""); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("a second create: %v", err)
		}
		if _, err := client.Put(bg, href, []byte(vcard("new", "Stale")), `"stale"`); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("stale: %v", err)
		}
		updated, err := client.Put(bg, href, []byte(vcard("new", "Newer")), put.ETag)
		if err != nil || updated.ETag == "" || updated.ETag == put.ETag || server.Cards(book)["new"] != vcard("new", "Newer") {
			t.Errorf("%+v %v", updated, err)
		}
		if err := client.Delete(bg, href, `"stale"`); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("a stale delete: %v", err)
		}
		if err := client.Delete(bg, href, updated.ETag); err != nil {
			t.Fatal(err)
		}
		if _, ok := server.Cards(book)["new"]; ok {
			t.Error("not deleted")
		}
		if err := client.Delete(bg, href, updated.ETag); err != nil {
			t.Errorf("deleting what is gone: %v", err)
		}
		server.RenameNew()
		moved, err := client.Put(bg, book.JoinPath("mine.vcf"), []byte(vcard("mine", "Mine")), "")
		if err != nil || moved.Location == nil || moved.Location.String() != book.JoinPath("srv-1.vcf").String() {
			t.Errorf("a new card's location: %+v %v", moved, err)
		}
	})

	step(t, "a cancelled call returns, plain HTTP goes only to real loopback, and a redirect off the domain sends no password", func(t *testing.T) {
		ctx, cancel := context.WithCancel(bg)
		cancel()
		if _, err := client.ETags(ctx, book); !errors.Is(err, ErrNet) {
			t.Errorf("a cancelled call: %v", err)
		}
		for _, text := range []string{"http://dav.example.org/", "http://127.example.org/", "http://127.0.0.1.example.org/", "http://localhost.example.org/"} {
			remote := mustURL(t, text)
			dav := NewCardDAV(Client{User: "jk@example.org", Password: model.NewSecret("secret"), Hosts: []string{remote.Hostname()}}, remote)
			if _, err := dav.AddressBooks(bg); !errors.Is(err, ErrPlainRefused) {
				t.Errorf("%s: books %v", text, err)
			}
			if _, err := dav.ETags(bg, remote); !errors.Is(err, ErrPlainRefused) {
				t.Errorf("%s: etags %v", text, err)
			}
		}
		hop, hopRoot := startCardDAV(t, davserver.Options{})
		hop.RedirectWellKnown("/hop/")
		hop.Redirect("/hop/", "https://other.example.net/dav/")
		_, err := cardDAV(hopRoot.JoinPath(".well-known/carddav"), "secret").AddressBooks(bg)
		checkOffDomain(t, hop.Requests(), err, "/.well-known/carddav")
	})
}
