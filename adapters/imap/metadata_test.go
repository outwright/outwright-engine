// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// The tests of Tests/OutwrightIMAPTests/MetadataTests.swift and IDTests.swift: server entries of
// IMAP METADATA (RFC 5464), the server's identity (RFC 2971), and the push check's search.

const metadataEntry = "/private/vendor/vendor.example/a"

func text(s string) *string { return &s }

func metadataServer(t *testing.T) (*imapserver.Server, *Client) {
	t.Helper()
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferMetadata(true)
	return s, signedIn(t, s)
}

func TestMetadataSetThenGetRoundTrips(t *testing.T) {
	s, c := metadataServer(t)
	if !c.OffersServerMetadata() {
		t.Fatal("METADATA not offered")
	}
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); err != nil {
		t.Fatal(err)
	}
	got, err := c.ServerMetadata(bg, []string{metadataEntry})
	if err != nil || !maps.Equal(got, map[string]string{metadataEntry: "x"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if !maps.Equal(s.ServerMetadata(), map[string]string{metadataEntry: "x"}) {
		t.Fatalf("server has %v", s.ServerMetadata())
	}
}

func TestMetadataNilRemoves(t *testing.T) {
	_, c := metadataServer(t)
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: nil}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.ServerMetadata(bg, []string{metadataEntry}); err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestMetadataDepthInfinityListsUnderPrefix(t *testing.T) {
	_, c := metadataServer(t)
	prefix := "/private/vendor/vendor.example/push"
	err := c.SetServerMetadata(bg, map[string]*string{prefix + "/one": text("1"), prefix + "/two": text("2"),
		"/private/vendor/vendor.example/other": text("3")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.MetadataEntries(bg, prefix)
	if err != nil || !maps.Equal(got, map[string]string{prefix + "/one": "1", prefix + "/two": "2"}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestMetadataRefusedWithoutCapability(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	if c.OffersServerMetadata() {
		t.Fatal("offered without the capability")
	}
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); kindOf(err) != KindExtensionMissing {
		t.Fatalf("got %v", err)
	}
	if _, err := c.MetadataEntries(bg, "/private"); kindOf(err) != KindExtensionMissing {
		t.Fatalf("got %v", err)
	}
}

func TestMetadataRefusedWriteIsNo(t *testing.T) {
	s, c := metadataServer(t)
	s.RefuseMetadataWrites()
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); kindOf(err) != KindNo {
		t.Fatalf("got %v", err)
	}
}

func TestMetadataPassingNoIsUnavailableAndOtherNoIsNo(t *testing.T) {
	s, c := metadataServer(t)
	s.FailMetadata("[SERVERBUG] Try again later")
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); kindOf(err) != KindUnavailable {
		t.Fatalf("got %v", err)
	}
	s.FailMetadata("[NOPERM] Not yours")
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); kindOf(err) != KindNo {
		t.Fatalf("got %v", err)
	}
}

// A NO keeps its response code, and RFC 5530's passing ones are temporary: a full mailbox, a
// resource in use, a limit reached, besides UNAVAILABLE and SERVERBUG. Any other NO is not. The
// client itself waits out a NO asking to wait (busy_test.go), so those are read off the completion.
func TestANoKeepsItsCodeAndTheTemporaryOnesAreKnown(t *testing.T) {
	for _, tc := range []struct{ code string }{{"INUSE"}, {"LIMIT"}, {"UNAVAILABLE"}} {
		err := failure(&completion{status: statusNo, code: tc.code, hasCode: true, text: "Later"})
		var e *Error
		if !errors.As(err, &e) || e.Code != tc.code || !IsTemporary(err) {
			t.Errorf("%s: %#v, temporary %v", tc.code, err, IsTemporary(err))
		}
	}
	s, c := metadataServer(t)
	for _, tc := range []struct {
		answer, code string
		temporary    bool
	}{
		{"[OVERQUOTA] Mailbox is full", "OVERQUOTA", true},
		{"[SERVERBUG] Oops", "SERVERBUG", true}, {"[NOPERM] Not yours", "NOPERM", false}, {"Not now", "", false},
	} {
		s.FailMetadata(tc.answer)
		err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")})
		var e *Error
		if !errors.As(err, &e) || e.Code != tc.code || IsTemporary(err) != tc.temporary {
			t.Errorf("%s: %#v, temporary %v", tc.answer, err, IsTemporary(err))
		}
	}
	s.FailMetadata("[OVERQUOTA] Mailbox is full")
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("x")}); !errors.Is(err, ErrNo) {
		t.Errorf("a full mailbox is no NO: %v", err)
	}
}

func TestMetadataNonASCIIIsRefusedBeforeItIsSent(t *testing.T) {
	_, c := metadataServer(t)
	if err := c.SetServerMetadata(bg, map[string]*string{metadataEntry: text("räksmörgås")}); kindOf(err) != KindNo {
		t.Fatalf("got %v", err)
	}
}

func TestMetadataEntriesSkipNilAndNonText(t *testing.T) {
	var responses []response
	for _, line := range []string{`* METADATA "" (/private/a "1" /private/b NIL)`, `* METADATA "INBOX" (/private/c "2")`,
		`* METADATA "" (/private/d)`} {
		r, err := parseResponse([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		responses = append(responses, r)
	}
	if got := metadataEntries(responses); !maps.Equal(got, map[string]string{"/private/a": "1"}) {
		t.Fatalf("got %v", got)
	}
}

func TestServerNamesItself(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.Identify(map[string]string{"name": "Dovecot", "version": "2.4.1"})
	c := signedIn(t, s)
	got, err := c.ServerID(bg)
	if err != nil || !maps.Equal(got, map[string]string{"name": "Dovecot", "version": "2.4.1"}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestWithoutIDCapabilityNothingIsAsked(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	if got, err := c.ServerID(bg); err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	if s.IDRequests() != 0 {
		t.Fatalf("%d ID requests", s.IDRequests())
	}
}

func TestIDNilIsEmpty(t *testing.T) {
	r, err := parseResponse([]byte("* ID NIL"))
	if err != nil {
		t.Fatal(err)
	}
	if got := idFields([]response{r}); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestUIDsDeletedWithSubject(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	check := s.Deliver([]byte("Subject: Outwright push check AAAA\r\n\r\nx\r\n"), "INBOX", `\Seen`, `\Deleted`)
	s.Deliver([]byte("Subject: Outwright push check BBBB\r\n\r\nx\r\n"), "INBOX", `\Seen`)
	s.Deliver([]byte("Subject: Lunch\r\n\r\nx\r\n"), "INBOX", `\Deleted`)
	c := inbox(t, s)
	got, err := c.UIDsDeletedWithSubject(bg, "Outwright push check ")
	if err != nil || !slices.Equal(got, []uint32{check}) {
		t.Fatalf("got %v, %v", got, err)
	}
}
