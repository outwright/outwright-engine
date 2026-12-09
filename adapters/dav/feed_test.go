// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/httpserver"
)

// The tests of Tests/OutwrightDAVTests/FeedClientTests.swift.

// serve is a server answering every request with response, and the requests it got.
func serve(t *testing.T, response httpserver.Response) (string, func() []httpserver.Request) {
	t.Helper()
	var mu sync.Mutex
	var seen []httpserver.Request
	server := httpserver.Start(t, func(r httpserver.Request) httpserver.Response {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r)
		return response
	})
	return server.URL + "/feed/calendar.ics", func() []httpserver.Request {
		mu.Lock()
		defer mu.Unlock()
		return append([]httpserver.Request(nil), seen...)
	}
}

func TestAFeedComesWithItsValidators(t *testing.T) {
	body := fakes.WorkFeed()
	address, _ := serve(t, httpserver.Response{Status: 200, Body: body,
		Header: map[string]string{"ETag": `"a"`, "Last-Modified": "Wed, 11 Nov 2026 10:00:00 GMT"}})
	answer, err := FeedClient{}.Fetch(bg, mustURL(t, address), "", "")
	if err != nil || answer.Unchanged || !bytes.Equal(answer.Body, body) || answer.ETag != `"a"` || answer.LastModified != "Wed, 11 Nov 2026 10:00:00 GMT" {
		t.Errorf("%+v %v", answer, err)
	}
}

func TestConditionalHeadersAreSent(t *testing.T) {
	address, seen := serve(t, httpserver.Response{Status: 304})
	answer, err := FeedClient{}.Fetch(bg, mustURL(t, address), `"a"`, "x")
	if err != nil || !answer.Unchanged {
		t.Errorf("%+v %v", answer, err)
	}
	requests := seen()
	if len(requests) != 1 || requests[0].Header.Get("If-None-Match") != `"a"` || requests[0].Header.Get("If-Modified-Since") != "x" ||
		requests[0].Header.Get("Authorization") != "" {
		t.Errorf("%+v", requests)
	}
}

func TestFeedStatusesMap(t *testing.T) {
	for status, want := range map[int]error{401: ErrUnauthorized, 403: ErrUnauthorized, 404: ErrNotFound, 410: ErrNotFound,
		500: &Error{Kind: KindStatus, Status: 500}} {
		address, _ := serve(t, httpserver.Response{Status: status})
		if _, err := (FeedClient{}).Fetch(bg, mustURL(t, address), "", ""); !errors.Is(err, want) {
			t.Errorf("%d: %v", status, err)
		}
	}
}

func TestAFeedRedirectToPlainIsRefused(t *testing.T) {
	address, _ := serve(t, httpserver.Response{Status: 302, Header: map[string]string{"Location": "http://example.org/c.ics"}})
	if _, err := (FeedClient{}).Fetch(bg, mustURL(t, address), "", ""); !errors.Is(err, ErrPlainRefused) {
		t.Errorf("got %v", err)
	}
}

func TestAFeedAddressNormalizes(t *testing.T) {
	for text, want := range map[string]string{
		" webcal://example.org/c.ics\n": "https://example.org/c.ics",
		// A link broken across lines in a mail.
		"https://example.org/owa/\n  calendar/c.ics": "https://example.org/owa/calendar/c.ics",
		"https://example.org/c.ics":                  "https://example.org/c.ics",
		"WEBCAL://example.org/c.ics":                 "https://example.org/c.ics",
		// Plain HTTP to loopback only, for tests.
		"http://127.0.0.1:8080/c.ics": "http://127.0.0.1:8080/c.ics",
	} {
		if got, ok := FeedAddress(text); !ok || got.String() != want {
			t.Errorf("%q: %v", text, got)
		}
	}
	for _, bad := range []string{"http://example.org/c.ics", "ftp://example.org/c.ics", "", "https://", "example.org/c.ics"} {
		if got, ok := FeedAddress(bad); ok {
			t.Errorf("%q: %v", bad, got)
		}
	}
}
