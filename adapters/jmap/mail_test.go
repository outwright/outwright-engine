// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

func openFake(t *testing.T, s *jmapserver.Server) *Client {
	t.Helper()
	c, _, err := Open(context.Background(), nil, s.URL(), Auth{User: jmapserver.User, Password: model.NewSecret(jmapserver.Password)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func letter(subject string) []byte {
	return []byte("From: Ann <ann@example.org>\r\nTo: jk@example.org\r\nSubject: " + subject +
		"\r\nMessage-ID: <" + strings.ReplaceAll(subject, " ", "-") + "@example.org>\r\n\r\nAbout " + subject + ".\r\n")
}

// A token signs in over Bearer, and the session it reads keeps the server's limits and URLs.
func TestJMAPBearer(t *testing.T) {
	s := jmapserver.New(t)
	s.AcceptToken("access-1")
	s.SetLimits(jmapserver.Limits{MaxConcurrentRequests: 2, MaxObjectsInGet: 7})
	c, _, err := Open(context.Background(), nil, s.URL(), Auth{User: jmapserver.User, Token: model.NewSecret("access-1")})
	if err != nil {
		t.Fatal(err)
	}
	got := c.Session()
	if got.MailAccount != jmapserver.AccountID || got.Limits.MaxConcurrentRequests != 2 || got.Limits.MaxObjectsInGet != 7 ||
		got.DownloadURL == "" || got.UploadURL == "" || got.EventSourceURL == "" {
		t.Fatalf("session %+v", got)
	}
	if _, _, err := c.Mailboxes(context.Background()); err != nil {
		t.Fatalf("a Bearer session's call: %v", err)
	}
	if _, _, err := Open(context.Background(), nil, s.URL(), Auth{User: jmapserver.User, Token: model.NewSecret("other")}); !errors.Is(err, ErrAuth) {
		t.Fatalf("a token the server does not take: %v", err)
	}
}

func TestEmailsAreGotInBatchesWithinTheLimit(t *testing.T) {
	s := jmapserver.New(t)
	s.SetLimits(jmapserver.Limits{MaxObjectsInGet: 2, MaxCallsInRequest: 2})
	var ids []string
	for _, subject := range []string{"One", "Two", "Three", "Four", "Five"} {
		ids = append(ids, s.Deliver("Inbox", letter(subject)))
	}
	c := openFake(t, s)
	s.ForgetRequests()
	got, missing, state, err := c.Emails(context.Background(), append(ids, "nope"), GetOptions{Properties: PropertiesRow})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || len(missing) != 1 || state == "" {
		t.Fatalf("got %d, missing %v, state %q", len(got), missing, state)
	}
	if len(got[0].Headers) == 0 || got[0].BlobID == "" || len(got[0].MailboxIDs) != 1 {
		t.Fatalf("email %+v", got[0])
	}
	// Six ids, two to a call, two calls to a request: two requests of Email/get.
	if n := strings.Count(strings.Join(s.Requests(), " "), "Email/get"); n != 3 {
		t.Fatalf("Email/get calls: %v", s.Requests())
	}
}

func TestDownloadsStayWithinMaxConcurrentRequests(t *testing.T) {
	s := jmapserver.New(t)
	s.SetLimits(jmapserver.Limits{MaxConcurrentRequests: 2})
	var blobs []string
	for _, subject := range []string{"A", "B", "C", "D", "E", "F"} {
		s.Deliver("Inbox", letter(subject))
	}
	for _, e := range s.Emails() {
		blobs = append(blobs, e.BlobID)
	}
	c := openFake(t, s)
	s.Hold()
	var wg sync.WaitGroup
	for _, b := range blobs {
		wg.Go(func() {
			if _, err := c.Download(context.Background(), b, 1<<20); err != nil {
				t.Error(err)
			}
		})
	}
	// Two at the server, held, and the other four waiting for a place: no more can start.
	wait.Until(t, "two downloads at the server and four waiting", func() bool { return s.Held() == 2 && c.Waiting() == 4 })
	if p := s.PeakConcurrent(); p != 2 {
		t.Fatalf("peak %d with the limit of 2 reached", p)
	}
	s.Release()
	wait.Returns(t, "the downloads end", wg.Wait)
	if p := s.PeakConcurrent(); p > 2 {
		t.Fatalf("peak %d over the limit of 2", p)
	}
}

func TestADownloadOverTheLimitIsTooLarge(t *testing.T) {
	s := jmapserver.New(t)
	s.Deliver("Inbox", letter("Big"))
	c := openFake(t, s)
	if _, err := c.Download(context.Background(), s.Emails()[0].BlobID, 10); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestChangesAndCannotCalculate(t *testing.T) {
	s := jmapserver.New(t)
	c := openFake(t, s)
	_, state, _, err := c.QueryWindow(context.Background(), Query{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	id := s.Deliver("Inbox", letter("New"))
	ch, err := c.EmailChanges(context.Background(), state, 100)
	if err != nil || len(ch.Created) != 1 || ch.Created[0] != id {
		t.Fatalf("changes %+v, %v", ch, err)
	}
	s.ForgetStates()
	if _, err := c.EmailChanges(context.Background(), state, 100); !errors.Is(err, ErrCannotCalculate) {
		t.Fatalf("a forgotten state: %v", err)
	}
}

func TestQueryEmailsIsOneRequest(t *testing.T) {
	s := jmapserver.New(t)
	s.Deliver("Inbox", letter("Invoice March"))
	s.Deliver("Inbox", letter("Lunch"))
	c := openFake(t, s)
	s.ForgetRequests()
	got, _, err := c.QueryEmails(context.Background(), Query{Subject: []string{"invoice"}, Limit: 10},
		GetOptions{Properties: PropertiesRow})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	if r := s.Requests(); len(r) != 2 || r[0] != "Email/query" || r[1] != "Email/get" {
		t.Fatalf("requests %v", r)
	}
}

func TestUploadImportSetAndMailboxes(t *testing.T) {
	s := jmapserver.New(t)
	c := openFake(t, s)
	ctx := context.Background()
	blob, err := c.Upload(ctx, letter("Draft"), "message/rfc822")
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.Import(ctx, blob, []string{s.MailboxID("Drafts")}, []string{"$draft", "$seen"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.SetEmails(ctx, map[string]EmailUpdate{id: {Keywords: map[string]bool{"$flagged": true}}}, nil)
	if err != nil || len(r.Updated) != 1 {
		t.Fatalf("set %+v, %v", r, err)
	}
	made, err := c.SetMailboxes(ctx, map[string]MailboxProps{"m": {Name: "Projects"}}, nil, nil)
	if err != nil || made.Created["m"] == "" {
		t.Fatalf("made %+v, %v", made, err)
	}
	boxes, _, err := c.Mailboxes(ctx)
	if err != nil || len(boxes) != 7 {
		t.Fatalf("mailboxes %v, %v", boxes, err)
	}
}

func TestWatchTellsAStateChange(t *testing.T) {
	s := jmapserver.New(t)
	c := openFake(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	opened := make(chan struct{})
	told := make(chan map[string]string, 4)
	done := make(chan error, 1)
	go func() {
		done <- c.Watch(ctx, []string{"Email", "Mailbox"}, time.Minute, func() { close(opened) }, func(m map[string]string) { told <- m })
	}()
	<-opened
	s.Deliver("Inbox", letter("Pushed"))
	select {
	case m := <-told:
		if m["Email"] == "" {
			t.Fatalf("told %v", m)
		}
	case <-wait.Timeout():
		t.Fatal("no state event")
	}
	cancel()
	if err := <-done; !errors.Is(err, ErrCancelled) {
		t.Fatalf("ended with %v", err)
	}
}

// A body structure is whole only when every part was read: one past the depth, a part that does
// not read, or none at all is not.
func TestABodyStructureCutIsNotWhole(t *testing.T) {
	if _, _, whole := leaves(json.RawMessage(`{"type":"multipart/mixed","subParts":[{"type":"text/plain","partId":"1"}]}`)); !whole {
		t.Error("a structure read whole is not")
	}
	if _, _, whole := leaves(nil); whole {
		t.Error("no structure is whole")
	}
	if _, _, whole := leaves(json.RawMessage(`{"type":"multipart/mixed","subParts":[7]}`)); whole {
		t.Error("a structure with a part that does not read is whole")
	}
	deep := `{"type":"text/plain","partId":"1"}`
	for range maxDepth + 2 {
		deep = `{"type":"multipart/mixed","subParts":[` + deep + `]}`
	}
	if _, _, whole := leaves(json.RawMessage(deep)); whole {
		t.Error("a structure cut at its depth is whole")
	}
}

// emailGetSeeds are FuzzEmailGet's seeds, run as unit cases by TestEmailGetSeeds.
func emailGetSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"state":"1","list":[{"id":"e1","blobId":"b1","mailboxIds":{"m1":true,"m2":false},"keywords":` +
		`{"$seen":true,"bad word":true},"size":12,"receivedAt":"2026-01-01T00:00:00Z","headers":[{"name":"From",` +
		`"value":" a@example.org"},{"name":"Bad:Name","value":"x"}],"bodyStructure":{"type":"multipart/mixed","subParts":` +
		`[{"partId":"1","type":"text/plain"},{"type":"multipart/alternative","subParts":[{"partId":"2","type":"text/html"}]}]},` +
		`"bodyValues":{"1":{"value":"hi","isTruncated":true}}}],"notFound":["x"]}`))
	add([]byte(`{"list":[{"id":"","size":-1},{"id":"e2","bodyStructure":{"type":"multipart/x","subParts":[{"type":"multipart/x","subParts":[]}]}}]}`))
}

func TestEmailGetSeeds(t *testing.T) {
	emailGetSeeds(t, func(b []byte) { checkEmailGet(t, b) })
}

func checkEmailGet(t *testing.T, b []byte) {
	list, missing, _, err := readEmails(b)
	if err != nil {
		return
	}
	for _, e := range list {
		if !validID(e.ID) || e.Size < 0 || len(e.Headers) > maxHeaders || len(e.MailboxIDs) > maxPerEmail {
			t.Fatalf("email %+v", e)
		}
		for _, h := range e.Headers {
			if !validFieldName(h.Name) {
				t.Fatalf("header %q", h.Name)
			}
		}
	}
	for _, id := range missing {
		if !validID(id) {
			t.Fatalf("not found %q", id)
		}
	}
}

// eventSourceSeeds are FuzzEventSource's seeds, run as unit cases by TestEventSourceSeeds.
func eventSourceSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte("event: state\ndata: {\"@type\":\"StateChange\",\"changed\":{\"a1\":{\"Email\":\"2\"}}}\n\n: comment\r\n" +
		"event: ping\r\ndata: {}\r\n\r\ndata: one\ndata: two\n\n"))
	add([]byte("data:" + strings.Repeat("x", 70000) + "\n\n"))
}

func TestEventSourceSeeds(t *testing.T) {
	eventSourceSeeds(t, func(b []byte) { checkEventSource(t, b) })
}

func checkEventSource(t *testing.T, b []byte) {
	err := readEvents(strings.NewReader(string(b)), nil, func(event, data string) {
		if len(data) > maxEventData {
			t.Fatalf("an event of %d bytes", len(data))
		}
		for account, states := range readStateChange([]byte(data)) {
			if !validID(account) || len(states) > maxChangedTypes {
				t.Fatalf("changed %q %v", account, states)
			}
		}
	})
	if err == nil {
		t.Fatal("a stream read to its end with no error")
	}
}

// sessionRig sets up what FuzzSession reads against, hands its seeds to add and gives back its
// check; TestSessionSeeds runs the seeds as unit cases.
func sessionRig(f testing.TB, add func(b []byte)) func(*testing.T, []byte) {
	add([]byte(`{"apiUrl":"https://mail.example.org/jmap/","username":"a","capabilities":{"urn:ietf:params:jmap:core":` +
		`{"maxConcurrentRequests":2,"maxObjectsInGet":-5},"urn:ietf:params:jmap:mail":{}},"primaryAccounts":` +
		`{"urn:ietf:params:jmap:mail":"a1"},"downloadUrl":"https://evil.example.com/{blobId}","eventSourceUrl":` +
		`"https://mail.example.org/es?types={types}&closeafter={closeafter}&ping={ping}"}`))
	add([]byte(`{"apiUrl":"https://mail.example.org/jmap/","capabilities":{"urn:ietf:params:jmap:core":1e400}}`))
	e, _ := endpointOf("mail.example.org")
	return func(t *testing.T, b []byte) {
		s, err := readSession(b, e)
		if err != nil {
			return
		}
		l := s.Limits
		for _, v := range []int{l.MaxSizeUpload, l.MaxConcurrentUpload, l.MaxSizeRequest, l.MaxConcurrentRequests,
			l.MaxCallsInRequest, l.MaxObjectsInGet, l.MaxObjectsInSet} {
			if v < 1 {
				t.Fatalf("a limit below 1: %+v", l)
			}
		}
		if l.MaxConcurrentRequests > limitCeiling.MaxConcurrentRequests || l.MaxObjectsInGet > limitCeiling.MaxObjectsInGet {
			t.Fatalf("a limit over its ceiling: %+v", l)
		}
		for _, u := range []string{s.DownloadURL, s.UploadURL, s.EventSourceURL} {
			if strings.Contains(u, "evil.example.com") {
				t.Fatalf("a url on another host kept: %q", u)
			}
		}
	}
}

func TestSessionSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = sessionRig(t, func(b []byte) { cases = append(cases, func() { check(t, b) }) })
	for _, c := range cases {
		c()
	}
}
