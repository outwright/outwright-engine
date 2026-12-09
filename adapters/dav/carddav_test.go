// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// The tests of Tests/OutwrightDAVTests/CardDAVClientTests.swift. Its credentialsNeverPrint is
// TestCredentialsNeverPrint in http_test.go.

func startCardDAV(t *testing.T, o davserver.Options) (*davserver.CardDAV, *url.URL) {
	t.Helper()
	server := davserver.StartCardDAV(t, o)
	return server, server.URL("/")
}

func cardDAV(context *url.URL, password string) *CardDAV {
	return NewCardDAV(account(password), context)
}

func vcard(uid, name string) string {
	return "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:" + name + "\r\nEND:VCARD\r\n"
}

func TestFindsEveryAddressBook(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	server.AddBook("Work", false)
	server.AddBook("Shared", true)
	books, err := cardDAV(context, "secret").AddressBooks(bg)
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
}

func TestBooksWithoutSyncCollectionSaySo(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{NoSyncCollection: true})
	server.AddBook("Work", false)
	books, err := cardDAV(context, "secret").AddressBooks(bg)
	if err != nil || len(books) != 1 || books[0].OffersSyncCollection || books[0].CTag == "" {
		t.Errorf("%+v %v", books, err)
	}
}

func TestFollowsTrustedRedirectFromWellKnown(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	server.AddBook("Work", false)
	books, err := cardDAV(context.JoinPath(".well-known/carddav"), "secret").AddressBooks(bg)
	if err != nil || len(books) != 1 || books[0].Name != "Work" {
		t.Errorf("%+v %v", books, err)
	}
}

func TestCardSyncCollectionReportsChangesAndRemovals(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	for _, uid := range []string{"a", "b", "c"} {
		server.PutCard(vcard(uid, uid), uid, book)
	}
	dav := cardDAV(context, "secret")
	first, err := dav.Changes(bg, book, "")
	if err != nil || !slices.Equal(names(first.Changed, changeHref), []string{"a.vcf", "b.vcf", "c.vcf"}) || len(first.Removed) != 0 || first.Token == "" {
		t.Fatalf("%+v %v", first, err)
	}
	server.PutCard(vcard("b", "Bea"), "b", book)
	server.RemoveCard("c", book)
	second, err := dav.Changes(bg, book, first.Token)
	if err != nil || !slices.Equal(names(second.Changed, changeHref), []string{"b.vcf"}) || !slices.Equal(names(second.Removed, itself), []string{"c.vcf"}) {
		t.Errorf("%+v %v", second, err)
	}
	if second.Token == "" || second.Token == first.Token {
		t.Errorf("token %q", second.Token)
	}
}

func TestCardForgottenTokenIsReported(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	server.PutCard(vcard("a", "A"), "a", book)
	dav := cardDAV(context, "secret")
	first, err := dav.Changes(bg, book, "")
	if err != nil || first.Token == "" {
		t.Fatal(err)
	}
	server.ForgetSyncTokens()
	if _, err := dav.Changes(bg, book, first.Token); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("got %v", err)
	}
}

func TestETagsAndMultigetReadEveryCard(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	for i := range 250 {
		uid := "u" + strconv.Itoa(i)
		server.PutCard(vcard(uid, "N"+strconv.Itoa(i)), uid, book)
	}
	dav := cardDAV(context, "secret")
	etags, err := dav.ETags(bg, book)
	if err != nil || len(etags) != 250 {
		t.Fatalf("%d %v", len(etags), err)
	}
	cards, err := dav.Cards(bg, book, hrefsOf(t, etags))
	if err != nil || len(cards) != 250 {
		t.Fatalf("%d %v", len(cards), err)
	}
	if n := reports(server.Requests()); n != 3 {
		t.Errorf("%d reports", n)
	}
	for _, c := range cards {
		uid := strings.TrimSuffix(base(c.Href), ".vcf")
		if etags[c.Href.String()] != c.ETag || !strings.Contains(string(c.Data), "UID:"+uid+"\r\n") {
			t.Errorf("%s: %q", c.Href, c.ETag)
		}
	}
}

func TestMultigetKeepsCardBytesExactly(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	text := vcard("a", "A") + "\r\n  "
	server.PutCard(text, "a", book)
	cards, err := cardDAV(context, "secret").Cards(bg, book, []*url.URL{book.JoinPath("a.vcf")})
	if err != nil || len(cards) != 1 || !bytes.Equal(cards[0].Data, []byte(text)) {
		t.Errorf("%+v %v", cards, err)
	}
}

func TestTruncatedSyncCollectionIsFollowedToTheEnd(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	for i := range 25 {
		server.PutCard(vcard("u"+strconv.Itoa(i), "N"), "u"+strconv.Itoa(i), book)
	}
	server.PageSyncCollection(10)
	dav := cardDAV(context, "secret")
	first, err := dav.Changes(bg, book, "")
	if err != nil || len(names(first.Changed, changeHref)) != 25 || first.Token == "" {
		t.Fatalf("%d %v", len(first.Changed), err)
	}
	for i := range 12 {
		server.PutCard(vcard("u"+strconv.Itoa(i), "M"), "u"+strconv.Itoa(i), book)
	}
	for i := 20; i < 23; i++ {
		server.RemoveCard("u"+strconv.Itoa(i), book)
	}
	second, err := dav.Changes(bg, book, first.Token)
	if err != nil {
		t.Fatal(err)
	}
	var wantChanged, wantRemoved []string
	for i := range 12 {
		wantChanged = append(wantChanged, fmt.Sprintf("u%d.vcf", i))
	}
	for i := 20; i < 23; i++ {
		wantRemoved = append(wantRemoved, fmt.Sprintf("u%d.vcf", i))
	}
	slices.Sort(wantChanged)
	if !slices.Equal(names(second.Changed, changeHref), wantChanged) || !slices.Equal(names(second.Removed, itself), wantRemoved) {
		t.Errorf("%v %v", names(second.Changed, changeHref), names(second.Removed, itself))
	}
	if n := reports(server.Requests()); n != 5 {
		t.Errorf("%d reports", n)
	}
}

func TestSyncMemberWithoutETagIsStillReported(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	for _, uid := range []string{"a", "b"} {
		server.PutCard(vcard(uid, uid), uid, book)
	}
	server.OmitSyncETags(true)
	changes, err := cardDAV(context, "secret").Changes(bg, book, "")
	if err != nil || !slices.Equal(names(changes.Changed, changeHref), []string{"a.vcf", "b.vcf"}) {
		t.Fatalf("%+v %v", changes, err)
	}
	for _, c := range changes.Changed {
		if c.ETag != "" {
			t.Errorf("%s has %q", c.Href, c.ETag)
		}
	}
}

func TestHrefsOutsideTheBooksOriginAreIgnored(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	server.PutCard(vcard("a", "A"), "a", book)
	port, _ := strconv.Atoi(context.Port())
	for _, href := range []string{"https://evil.example.net/books/b1/x.vcf", fmt.Sprintf("http://127.0.0.1:%d/books/b1/y.vcf", port+1)} {
		server.AddForeignMember(href, book)
	}
	dav := cardDAV(context, "secret")
	etags, err := dav.ETags(bg, book)
	if err != nil || !slices.Equal(keyNames(etags), []string{"a.vcf"}) {
		t.Errorf("etags %v %v", etags, err)
	}
	changes, err := dav.Changes(bg, book, "")
	if err != nil || !slices.Equal(names(changes.Changed, changeHref), []string{"a.vcf"}) {
		t.Errorf("changes %+v %v", changes, err)
	}
	cards, err := dav.Cards(bg, book, []*url.URL{book.JoinPath("a.vcf")})
	if err != nil || !slices.Equal(names(cards, resourceHref), []string{"a.vcf"}) {
		t.Errorf("cards %+v %v", cards, err)
	}
}

func TestAlreadyCancelledCallReturns(t *testing.T) {
	server, root := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	ctx, cancel := context.WithCancel(bg)
	cancel()
	done := make(chan error, 1)
	go func() {
		_, err := cardDAV(root, "secret").ETags(ctx, book)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNet) {
			t.Errorf("got %v", err)
		}
	case <-wait.Timeout():
		t.Fatal("the call did not return")
	}
}

func TestPutCreatesAndUpdatesWithPreconditions(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	dav := cardDAV(context, "secret")
	href := book.JoinPath("new.vcf")
	put, err := dav.Put(bg, href, []byte(vcard("new", "New")), "")
	etag := put.ETag
	if err != nil || etag == "" || put.Location != nil || server.Cards(book)["new"] != vcard("new", "New") {
		t.Fatalf("%+v %v", put, err)
	}
	if _, err := dav.Put(bg, href, []byte(vcard("new", "Other")), ""); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("a second create: %v", err)
	}
	if _, err := dav.Put(bg, href, []byte(vcard("new", "Stale")), `"stale"`); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("stale: %v", err)
	}
	if server.Cards(book)["new"] != vcard("new", "New") {
		t.Error("a refused write went through")
	}
	updated, err := dav.Put(bg, href, []byte(vcard("new", "Newer")), etag)
	if err != nil || updated.ETag == "" || updated.ETag == etag || server.Cards(book)["new"] != vcard("new", "Newer") {
		t.Errorf("%+v %v", updated, err)
	}
}

func TestDeleteHonoursETagAndCountsMissingAsDone(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	server.PutCard(vcard("a", "A"), "a", book)
	dav := cardDAV(context, "secret")
	href := book.JoinPath("a.vcf")
	etags, err := dav.ETags(bg, book)
	etag := etags[href.String()]
	if err != nil || etag == "" {
		t.Fatalf("%v %v", etags, err)
	}
	if err := dav.Delete(bg, href, `"stale"`); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("stale: %v", err)
	}
	if _, ok := server.Cards(book)["a"]; !ok {
		t.Error("a stale delete went through")
	}
	if err := dav.Delete(bg, href, etag); err != nil {
		t.Fatal(err)
	}
	if _, ok := server.Cards(book)["a"]; ok {
		t.Error("not deleted")
	}
	if err := dav.Delete(bg, href, etag); err != nil {
		t.Errorf("deleting what is gone: %v", err)
	}
}

func TestWrongPasswordIsUnauthorized(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	server.AddBook("Work", false)
	if _, err := cardDAV(context, "wrong").AddressBooks(bg); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("got %v", err)
	}
	if n := len(server.Requests()); n != 1 {
		t.Errorf("%d requests", n)
	}
}

func TestCardTooLargeForAnyAnswerIsSkippedAndTheRestRead(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	server.PutCard("BEGIN:VCARD\r\nNOTE:"+strings.Repeat("x", MaxResponseBytes)+"\r\nEND:VCARD\r\n", "big", book)
	for _, uid := range []string{"a", "b", "c"} {
		server.PutCard(vcard(uid, strings.ToUpper(uid)), uid, book)
	}
	var hrefs []*url.URL
	for _, uid := range []string{"a", "big", "b", "c"} {
		hrefs = append(hrefs, book.JoinPath(uid+".vcf"))
	}
	cards, err := cardDAV(context, "secret").Cards(bg, book, hrefs)
	if err != nil || !slices.Equal(names(cards, resourceHref), []string{"a.vcf", "b.vcf", "c.vcf"}) {
		t.Errorf("%v %v", names(cards, resourceHref), err)
	}
}

func TestBatchPastTheAnswerCapIsFetchedInParts(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	// 24 cards of 750 KB: one answer would pass 16 MiB, each card fits under the vCard cap.
	var hrefs []*url.URL
	var want []string
	for i := range 24 {
		uid := "p" + strconv.Itoa(i)
		server.PutCard("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:"+uid+"\r\nNOTE:"+strings.Repeat("y", 750_000)+"\r\nEND:VCARD\r\n", uid, book)
		hrefs = append(hrefs, book.JoinPath(uid+".vcf"))
		want = append(want, uid+".vcf")
	}
	slices.Sort(want)
	cards, err := cardDAV(context, "secret").Cards(bg, book, hrefs)
	if err != nil || !slices.Equal(names(cards, resourceHref), want) {
		t.Errorf("%v %v", names(cards, resourceHref), err)
	}
}

func TestPlainHTTPRefusedForRemoteHost(t *testing.T) {
	context := mustURL(t, "http://dav.example.org/")
	dav := NewCardDAV(Client{User: "jk@example.org", Password: model.NewSecret("secret"), Hosts: []string{"dav.example.org"}}, context)
	if _, err := dav.AddressBooks(bg); !errors.Is(err, ErrPlainRefused) {
		t.Errorf("books: %v", err)
	}
	if _, err := dav.ETags(bg, context); !errors.Is(err, ErrPlainRefused) {
		t.Errorf("etags: %v", err)
	}
}

func TestPlainHTTPOnlyToRealLoopback(t *testing.T) {
	for _, text := range []string{"http://127.example.org/", "http://127.0.0.1.example.org/", "http://localhost.example.org/"} {
		context := mustURL(t, text)
		dav := NewCardDAV(Client{User: "jk@example.org", Password: model.NewSecret("secret"), Hosts: []string{context.Hostname()}}, context)
		if _, err := dav.AddressBooks(bg); !errors.Is(err, ErrPlainRefused) {
			t.Errorf("%s: %v", text, err)
		}
	}
}

func TestCardOffDomainRedirectSendsNoPassword(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	// A trusted hop first (which needs the password), then off the domain.
	server.RedirectWellKnown("/hop/")
	server.Redirect("/hop/", "https://other.example.net/dav/")
	_, err := cardDAV(context.JoinPath(".well-known/carddav"), "secret").AddressBooks(bg)
	checkOffDomain(t, server.Requests(), err, "/.well-known/carddav")
}

// A probe that got no answer (nothing listening, the network down) says so; a server's own answer
// that it is no DAV server is an answer.
func TestWellKnownProbeTellsNoAnswerFromNone(t *testing.T) {
	website := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(website.Close)
	at, err := url.Parse(website.URL + "/.well-known/carddav")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, answered := ProbeWellKnown(bg, nil, at); ok || !answered {
		t.Errorf("a 404: ok %v answered %v", ok, answered)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone := &url.URL{Scheme: "http", Host: l.Addr().String(), Path: "/.well-known/carddav"}
	_ = l.Close()
	if _, ok, answered := ProbeWellKnown(bg, nil, gone); ok || !answered {
		t.Errorf("the connection refused: ok %v answered %v", ok, answered)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, ok, answered := ProbeWellKnown(ctx, nil, at); ok || answered {
		t.Errorf("cut short: ok %v answered %v", ok, answered)
	}
}

// A probe that a host's network answered for (no such name, the connection refused, a certificate
// not trusted, also on a redirect's hop) settles the question; one that timed out, met a DNS
// failure that may pass or found the network or host unreachable did not.
func TestWellKnownProbeTellsWhichFailuresAreAnswers(t *testing.T) {
	unreachable := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}
	cases := []struct {
		name     string
		dial     error
		answered bool
	}{
		{"no such host (what an offline resolver may say)", &net.DNSError{Err: "no such host", Name: "dav.example.org", IsNotFound: true}, false},
		{"refused", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, true},
		{"a DNS failure that may pass", &net.DNSError{Err: "server misbehaving", Name: "dav.example.org", IsTemporary: true}, false},
		{"a DNS timeout", &net.DNSError{Err: "i/o timeout", Name: "dav.example.org", IsTimeout: true}, false},
		{"timed out", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, false},
		{"host unreachable", unreachable, false},
		{"network unreachable", &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, false},
	}
	at := &url.URL{Scheme: "https", Host: "dav.example.org", Path: "/.well-known/carddav"}
	for _, c := range cases {
		dial := c.dial
		h := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, dial
		}}}
		if _, ok, answered := ProbeWellKnown(bg, h, at); ok || answered != c.answered {
			t.Errorf("%s: ok %v answered %v", c.name, ok, answered)
		}
	}
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	bad, err := url.Parse(untrusted.URL + "/.well-known/carddav")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, answered := ProbeWellKnown(bg, nil, bad); ok || !answered {
		t.Errorf("a certificate not trusted: ok %v answered %v", ok, answered)
	}
	hop := httptest.NewServer(http.RedirectHandler(untrusted.URL+"/dav/", http.StatusMovedPermanently))
	t.Cleanup(hop.Close)
	first, err := url.Parse(hop.URL + "/.well-known/carddav")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, answered := ProbeWellKnown(bg, nil, first); ok || !answered {
		t.Errorf("a redirect to a certificate not trusted: ok %v answered %v", ok, answered)
	}
}

func TestWellKnownProbeFindsTheContext(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	found, ok, _ := ProbeWellKnown(bg, nil, context.JoinPath(".well-known/carddav"))
	if !ok || found.Path != "/principals/jk/" {
		t.Errorf("found %v %v", found, ok)
	}
	requests := server.Requests()
	if len(requests) != 2 {
		t.Errorf("%+v", requests)
	}
	for _, r := range requests {
		if r.Authorization != "" {
			t.Errorf("%s sent %q", r.Path, r.Authorization)
		}
	}
}

// TestAHostsListDefaultsToTheContextsHost: a client given no hosts sends the credential to the
// context's host only.
func TestAHostsListDefaultsToTheContextsHost(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	server.AddBook("Work", false)
	books, err := NewCardDAV(Client{User: "jk@example.org", Password: model.NewSecret("secret")}, context).AddressBooks(bg)
	if err != nil || len(books) != 1 {
		t.Errorf("%+v %v", books, err)
	}
}

// A server that keeps a new card elsewhere says where in Location; the answer carries it.
func TestPutReturnsTheLocationOfANewCard(t *testing.T) {
	server, context := startCardDAV(t, davserver.Options{})
	book := server.AddBook("Work", false)
	server.RenameNew()
	put, err := cardDAV(context, "secret").Put(bg, book.JoinPath("mine.vcf"), []byte(vcard("mine", "Mine")), "")
	if err != nil || put.Location == nil || put.Location.String() != book.JoinPath("srv-1.vcf").String() {
		t.Fatalf("%+v %v", put, err)
	}
}
