// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/fakes/jmapserver"
)

// A session that named no state has none to compare an answer's with: its answers leave it current.
func TestASessionWithNoStateIsNotStaleAtEveryAnswer(t *testing.T) {
	s := jmapserver.New(t)
	c := openFake(t, s)
	c.session.State = ""
	if _, _, err := c.Mailboxes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.Stale() {
		t.Fatal("an answer to a session with no state marked it stale")
	}
}

// An upload url the server no longer answers (a 404) is a session out of date, read again: never a
// server's refusal of JMAP, which a 404 from the session is.
func TestAnUploadURLGoneIsASessionOutOfDate(t *testing.T) {
	s := jmapserver.New(t)
	c := openFake(t, s)
	c.session.UploadURL = s.URL() + "/gone/{accountId}/"
	_, err := c.Upload(context.Background(), []byte("synthetic"), "message/rfc822")
	var h *HTTPError
	if errors.As(err, &h) && h.Status == 404 {
		t.Fatalf("an upload url gone answered as a 404: %v", err)
	}
	if err == nil || !c.Stale() {
		t.Fatalf("an upload url gone: %v, stale %v", err, c.Stale())
	}
}

// A query with its Emails asks Email/get for no more ids than the server takes in one: a limit
// asked past it is cut, and what was left is said to be more.
func TestAQueryWithItsEmailsKeepsWithinTheServersGet(t *testing.T) {
	s := jmapserver.New(t)
	s.SetLimits(jmapserver.Limits{MaxObjectsInGet: 3})
	for _, subject := range []string{"One", "Two", "Three", "Four", "Five"} {
		s.Deliver("Inbox", letter(subject))
	}
	c := openFake(t, s)
	got, more, err := c.QueryEmails(context.Background(), Query{InMailboxes: []string{s.MailboxID("Inbox")}, Limit: 500},
		GetOptions{Properties: PropertiesRow})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !more {
		t.Fatalf("got %d, more %v", len(got), more)
	}
}

// A request over the server's maxSizeRequest is not sent: the server said it takes none.
func TestARequestOverTheServersSizeIsNotSent(t *testing.T) {
	s := jmapserver.New(t)
	c := openFake(t, s)
	c.session.Limits.MaxSizeRequest = 16
	s.ForgetRequests()
	if _, _, err := c.Mailboxes(context.Background()); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a request over the server's size: %v", err)
	}
	if got := s.Requests(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
}
