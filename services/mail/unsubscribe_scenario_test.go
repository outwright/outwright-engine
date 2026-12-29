// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// listMailOn is a list message from news@example.org on the list with the unsubscribe fields given.
func listMailOn(list, subject string, fields ...string) []byte {
	head := "From: News <news@example.org>\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\n" +
		"Date: " + daysAgo(1).Format("Mon, 02 Jan 2006 15:04:05 -0700") + "\r\nList-Id: \"Weekly News\" <" + list + ">\r\n"
	for _, f := range fields {
		head += f + "\r\n"
	}
	return []byte(head + "\r\nHello there\r\n")
}

// oneClickMailOn is a list message whose owner's server vouches for a DKIM signature over both
// unsubscribe headers, offering one-click at target.
func (h *harness) oneClickMailOn(list, subject, target string) []byte {
	return listMailOn(list, subject,
		"Authentication-Results: "+h.imap.Host()+"; dkim=pass header.d=lists.example.org",
		"DKIM-Signature: v=1; d=lists.example.org; s=s1; h=from:list-unsubscribe:list-unsubscribe-post; b=abcdefgh1234",
		"List-Unsubscribe: <"+target+">, <mailto:leave@example.org>",
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click")
}

// TestLeavingAMailingList is how the owner leaves a list: what is offered for a message by where
// it lies and how the list asks (a mail, a page, one click, never one click over Graph), a mail
// sent once from the address it came to, a click that records only when it went through, a page
// or a list left already refused, and two asks at once leaving once.
func TestLeavingAMailingList(t *testing.T) {
	t.Parallel()
	var posts, concurrent atomic.Int32
	var fail atomic.Bool
	entered, release := make(chan struct{}, 2), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.URL.Path == "/once" {
			concurrent.Add(1)
			entered <- struct{}{}
			<-release
			return
		}
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	h := newHarness(t)
	h.imap.Deliver(listMailOn("mail.example.org", "Weekly", "List-Unsubscribe: <mailto:leave@example.org?subject=unsubscribe%20me&body=please&cc=x@example.org>"), "INBOX")
	h.imap.Deliver(listMailOn("page.example.org", "Page", "List-Unsubscribe: <https://example.org/leave>"), "INBOX")
	h.imap.Deliver(h.oneClickMailOn("click.example.org", "Click", srv.URL+"/u"), "INBOX")
	h.imap.Deliver(h.oneClickMailOn("once.example.org", "Once", srv.URL+"/once"), "INBOX")
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.OneClick = srv.Client() })
	c.RefreshAll(ctx())
	ids := map[string]model.MessageID{}
	for _, r := range h.rows(model.FolderInbox) {
		ids[r.Subject] = r.ID
	}
	left := func(list string) bool {
		done, err := h.store.Unsubscribed(ctx(), string(h.account.ID), list)
		must(t, err)
		return done
	}

	if !t.Run("a message offers its way in the Inbox only, a page gives its link, and over Graph one click is never offered", func(t *testing.T) {
		o, err := c.Open(ctx(), ids["Weekly"])
		must(t, err)
		got, err := c.UnsubscribeOffer(ctx(), o, model.FolderInbox)
		must(t, err)
		if got != (UnsubscribeOffer{Kind: model.UnsubscribeMail, List: "Weekly News", Key: "mail.example.org"}) {
			t.Fatalf("Inbox: %+v", got)
		}
		for _, kind := range []model.FolderKind{model.FolderJunk, model.FolderSent, model.FolderDrafts} {
			if got, err := c.UnsubscribeOffer(ctx(), o, kind); err != nil || got != (UnsubscribeOffer{}) {
				t.Fatalf("%s: %+v %v", kind, got, err)
			}
		}
		imap := model.Account{MailVia: model.MailViaIMAP, IMAP: model.Endpoint{Host: "imap.example.org"}}
		link := unsubscribeFor([]model.HeaderField{{Name: "List-Unsubscribe", Value: "<https://example.org/leave>"}},
			model.Address{Email: "news@example.org"}, imap)
		if offer := offerOf(link, false); offer.Kind != model.UnsubscribeLink || offer.Link != "https://example.org/leave" {
			t.Fatalf("link: %+v", offer)
		}
		if offer := offerOf(model.Unsubscribe{Kind: model.UnsubscribeOneClick, URI: "https://example.org/post"}, false); offer.Link != "" {
			t.Fatalf("one-click gave its address: %+v", offer)
		}
		fields := []model.HeaderField{
			{Name: "Authentication-Results", Value: "mail.example.org; dkim=pass header.d=lists.example.org"},
			{Name: "DKIM-Signature", Value: "v=1; d=lists.example.org; h=from:list-unsubscribe:list-unsubscribe-post; b=abcdefgh1234"},
			{Name: "List-Unsubscribe", Value: "<https://lists.example.org/u/1>, <mailto:leave@example.org>"},
			{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"},
		}
		from := model.Address{Email: "news@example.org"}
		if got := unsubscribeFor(fields, from, imap); got.Kind != model.UnsubscribeOneClick {
			t.Fatalf("over IMAP: %+v", got)
		}
		graph := imap
		graph.MailVia = model.MailViaGraph
		if got := unsubscribeFor(fields, from, graph); got.Kind != model.UnsubscribeMail {
			t.Fatalf("over Graph: %+v", got)
		}
	}) {
		return
	}

	if !t.Run("leaving by mail sends one message, from the address the list mail came to, to the list alone, with no signature, and keeps the list as left", func(t *testing.T) {
		if _, err := c.Unsubscribe(ctx(), ids["Page"]); !errors.Is(err, ErrUnsubscribeIsLink) {
			t.Fatalf("page: %v", err)
		}
		offer, err := c.Unsubscribe(ctx(), ids["Weekly"])
		must(t, err)
		if !offer.Done || offer.Kind != model.UnsubscribeMail {
			t.Fatalf("offer after: %+v", offer)
		}
		c.RefreshAll(ctx())
		received := h.smtp.Received()
		if len(received) != 1 {
			t.Fatalf("%d sent", len(received))
		}
		wire := string(received[0].Data)
		if received[0].From != "jk@example.org" || len(received[0].To) != 1 || received[0].To[0] != "leave@example.org" ||
			!strings.Contains(wire, "Subject: unsubscribe me") || !strings.Contains(wire, "please") || strings.Contains(wire, "x@example.org") {
			t.Fatalf("sent %s → %v:\n%s", received[0].From, received[0].To, wire)
		}
		if strings.Contains(wire, "-- \r\n") {
			t.Fatalf("a signature went with it:\n%s", wire)
		}
		if len(h.imap.Messages("Sent")) != 1 || !left("mail.example.org") {
			t.Fatal("no copy in Sent, or the list is not kept as left")
		}
		if _, err := c.Unsubscribe(ctx(), ids["Weekly"]); !errors.Is(err, ErrNoUnsubscribe) {
			t.Fatalf("left already: %v", err)
		}
	}) {
		return
	}

	if !t.Run("leaving by one click POSTs and keeps the list as left, a POST that fails keeps nothing, and two asks at once POST once", func(t *testing.T) {
		before := posts.Load()
		fail.Store(true)
		if _, err := c.Unsubscribe(ctx(), ids["Click"]); err == nil {
			t.Fatal("a failed POST taken as done")
		}
		if left("click.example.org") {
			t.Fatal("a failed POST kept the list as left")
		}
		fail.Store(false)
		sent := len(h.smtp.Received())
		offer, err := c.Unsubscribe(ctx(), ids["Click"])
		must(t, err)
		if !offer.Done || offer.Kind != model.UnsubscribeOneClick || posts.Load()-before != 2 || len(h.smtp.Received()) != sent {
			t.Fatalf("offer %+v, %d posts, %d mails", offer, posts.Load()-before, len(h.smtp.Received())-sent)
		}
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := c.Unsubscribe(ctx(), ids["Once"])
				errs <- err
			}()
		}
		wait.Recv(t, "the POST to be made", entered)
		close(release)
		first, second := wait.Recv(t, "the first ask to end", errs), wait.Recv(t, "the second ask to end", errs)
		if concurrent.Load() != 1 || (first == nil) == (second == nil) ||
			!errors.Is(first, ErrNoUnsubscribe) && !errors.Is(second, ErrNoUnsubscribe) {
			t.Fatalf("%d posts, %v, %v", concurrent.Load(), first, second)
		}
	}) {
		return
	}
}
