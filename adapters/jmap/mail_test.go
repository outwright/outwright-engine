// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/pauses"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

const blockScript = "require [\"fileinto\"];\r\nif address :is \"from\" \"spam@example.org\" { fileinto \"Junk\"; }\r\n"

func openWith(t *testing.T, s *jmapserver.Server, auth Auth) *Client {
	t.Helper()
	auth.User, auth.Password = jmapserver.User, model.NewSecret(jmapserver.Password)
	c, _, err := Open(bg, nil, s.URL(), auth)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The JMAP client against the fake server (fakes/jmapserver, with Sieve and vacation), the
// server's limits and the client's caps set small.
func TestJMAPMail(t *testing.T) {
	s := jmapserver.New(t, jmapserver.Options{Sieve: true, Vacation: true})
	c := openFake(t, s)
	inbox := func() string { return s.MailboxID("Inbox") }

	step(t, "a Bearer session reads the server's limits and calls with its token", func(t *testing.T) {
		bearer := jmapserver.New(t)
		bearer.AcceptToken("access-1")
		bearer.SetLimits(jmapserver.Limits{MaxConcurrentRequests: 2, MaxObjectsInGet: 7})
		b, _, err := Open(bg, nil, bearer.URL(), Auth{User: jmapserver.User, Token: model.NewSecret("access-1")})
		if err != nil {
			t.Fatal(err)
		}
		got := b.Session()
		if got.MailAccount != jmapserver.AccountID || got.Limits.MaxConcurrentRequests != 2 || got.Limits.MaxObjectsInGet != 7 ||
			got.DownloadURL == "" || got.UploadURL == "" || got.EventSourceURL == "" {
			t.Fatalf("session %+v", got)
		}
		if _, _, err := b.Mailboxes(bg); err != nil {
			t.Errorf("a Bearer session's call: %v", err)
		}
		if _, _, err := Open(bg, nil, bearer.URL(), Auth{User: jmapserver.User, Token: model.NewSecret("other")}); !errors.Is(err, ErrAuth) {
			t.Errorf("a token the server does not take: %v", err)
		}
		if c.Session().HasSieve() != true || c.Session().HasVacation() != true || !slices.Contains(c.Session().SieveExtensions, "special-use") {
			t.Errorf("the fake's session %+v", c.Session())
		}
		e, _ := endpointOf("mail.example.org")
		with, err := readSession([]byte(`{"apiUrl":"https://mail.example.org/jmap/","capabilities":{"urn:ietf:params:jmap:sieve":{},"urn:ietf:params:jmap:vacationresponse":{}},`+
			`"primaryAccounts":{"urn:ietf:params:jmap:sieve":"s1","urn:ietf:params:jmap:vacationresponse":"a1"},"accounts":{"s1":{"accountCapabilities":`+
			`{"urn:ietf:params:jmap:sieve":{"sieveExtensions":["fileinto","Special-Use",7]}}}}}`), e)
		if err != nil || !with.HasSieve() || with.SieveAccount != "s1" || !with.HasVacation() || with.VacationAccount != "a1" || !slices.Equal(with.SieveExtensions, []string{"fileinto", "special-use"}) {
			t.Errorf("with the capabilities: %+v %v", with, err)
		}
		without, err := readSession([]byte(`{"apiUrl":"https://mail.example.org/jmap/","capabilities":{},"primaryAccounts":{"urn:ietf:params:jmap:sieve":"s1","urn:ietf:params:jmap:vacationresponse":"a1"}}`), e)
		if err != nil || without.HasSieve() || without.SieveAccount != "" || without.HasVacation() {
			t.Errorf("without them: %+v %v", without, err)
		}
	})

	step(t, "emails are got in batches within the server's limits, and a query with its emails keeps within the get limit", func(t *testing.T) {
		s.SetLimits(jmapserver.Limits{MaxObjectsInGet: 3, MaxCallsInRequest: 2})
		var ids []string
		for _, subject := range []string{"One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight"} {
			ids = append(ids, s.Deliver("Inbox", letter(subject)))
		}
		limited := openFake(t, s)
		s.ForgetRequests()
		got, missing, state, err := limited.Emails(bg, append(slices.Clone(ids), "nope"), GetOptions{Properties: PropertiesRow})
		if err != nil || len(got) != 8 || len(missing) != 1 || state == "" {
			t.Fatalf("got %d, missing %v, state %q: %v", len(got), missing, state, err)
		}
		if len(got[0].Headers) == 0 || got[0].BlobID == "" || len(got[0].MailboxIDs) != 1 {
			t.Errorf("email %+v", got[0])
		}
		if n := strings.Count(strings.Join(s.Requests(), " "), "Email/get"); n != 3 {
			t.Errorf("Email/get calls for 9 ids in batches of 3: %v", s.Requests())
		}
		s.SetLimits(jmapserver.Limits{MaxObjectsInGet: 3})
		queried, more, err := openFake(t, s).QueryEmails(bg, Query{InMailboxes: []string{inbox()}, Limit: 500}, GetOptions{Properties: PropertiesRow})
		if err != nil || len(queried) != 3 || !more {
			t.Errorf("a query with its emails: %d, more %v, %v", len(queried), more, err)
		}
		s.SetLimits(jmapserver.Limits{})
		s.ForgetRequests()
		found, _, err := c.QueryEmails(bg, Query{Subject: []string{"seven"}, Limit: 10}, GetOptions{Properties: PropertiesRow})
		if r := s.Requests(); err != nil || len(found) != 1 || len(r) != 2 || r[0] != "Email/query" || r[1] != "Email/get" {
			t.Errorf("a query is one request: %v %v %v", found, r, err)
		}
	})

	step(t, "an API answer over its cap is asked for again in halves, headers however large", func(t *testing.T) {
		var pad strings.Builder
		for i := range 8 {
			pad.WriteString("X-Pad-" + strconv.Itoa(i) + ": " + strings.Repeat("p", 1000) + "\r\n")
		}
		var ids []string
		for i := range 12 {
			ids = append(ids, s.Deliver("Inbox", []byte("From: Ann <ann@example.org>\r\nSubject: Letter "+strconv.Itoa(i)+"\r\n"+pad.String()+"\r\nHello.\r\n")))
		}
		s.SetLimits(jmapserver.Limits{MaxObjectsInGet: 1000, MaxCallsInRequest: 64})
		capped := openWith(t, s, Auth{MaxAPIResponse: 24 << 10})
		s.ForgetRequests()
		got, missing, _, err := capped.Emails(bg, ids, GetOptions{Properties: PropertiesRow})
		if err != nil || len(got) != len(ids) || len(missing) != 0 {
			t.Fatalf("%d found, %d missing of %d: %v", len(got), len(missing), len(ids), err)
		}
		if n := strings.Count(strings.Join(s.Requests(), " "), "Email/get"); n < 3 {
			t.Errorf("an answer over its cap is asked for again in halves: %d Email/get calls", n)
		}
		s.SetLimits(jmapserver.Limits{})
	})

	step(t, "downloads stay within the concurrent requests the server takes, and one over the limit is too large", func(t *testing.T) {
		s.SetLimits(jmapserver.Limits{MaxConcurrentRequests: 2})
		limited := openFake(t, s)
		blobs := make([]string, 0, 5)
		for _, e := range s.Emails()[:5] {
			blobs = append(blobs, e.BlobID)
		}
		s.Hold()
		var wg sync.WaitGroup
		for _, b := range blobs {
			wg.Go(func() {
				if _, err := limited.Download(bg, b, 1<<20); err != nil {
					t.Error(err)
				}
			})
		}
		wait.Until(t, "two downloads at the server and three waiting", func() bool { return s.Held() == 2 && limited.Waiting() == 3 })
		s.Release()
		wait.Returns(t, "the downloads end", wg.Wait)
		if p := s.PeakConcurrent(); p != 2 {
			t.Errorf("peak %d with the limit of 2", p)
		}
		s.SetLimits(jmapserver.Limits{})
		if _, err := c.Download(bg, s.Emails()[0].BlobID, 10); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a download over the limit: %v", err)
		}
	})

	step(t, "a download whose headers never come frees its place, and the headers wait starts once the body is written and leaves out the server's pause", func(t *testing.T) {
		s.SetLimits(jmapserver.Limits{MaxConcurrentRequests: 1})
		one := openFake(t, s)
		blob := s.Emails()[0].BlobID
		bounds := make(chan func(), 4)
		was := headersTimer
		headersTimer = func(_ time.Duration, f func()) func() bool {
			bounds <- f
			return func() bool { return true }
		}
		s.Hold()
		ended := make(chan error, 1)
		go func() {
			_, err := one.Download(bg, blob, 1<<20)
			ended <- err
		}()
		runOut := wait.Recv(t, "the download starts its bound", bounds)
		wait.Until(t, "the server holds the download", func() bool { return s.Held() == 1 })
		next := make(chan struct{})
		go func() {
			_, _ = one.Download(bg, blob, 1<<20)
			close(next)
		}()
		wait.Until(t, "the next download waits for a place", func() bool { return one.Waiting() == 1 })
		runOut()
		if err := wait.Recv(t, "the download ends", ended); !errors.Is(err, ErrTransport) {
			t.Errorf("err = %v", err)
		}
		wait.Recv(t, "the next download has its place and goes", bounds)
		s.Release()
		wait.Recv(t, "the next download ends", next)
		headersTimer = was
		s.SetLimits(jmapserver.Limits{})

		var armed headersBounds
		armed.watch(t)
		reading, read := make(chan struct{}), make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-read:
			default:
				close(read)
			}
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(reading)
			<-read
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte("{}"))
		}))
		t.Cleanup(srv.Close)
		raw := &Client{http: httpx.New(httpx.Config{Protocol: "jmap", Waits: &retry.Waits{}})}
		done := make(chan error, 1)
		go func() {
			_, _, err := raw.do(bg, request{method: http.MethodPost, target: srv.URL, body: bytes.Repeat([]byte("x"), 64<<20),
				contentType: "application/octet-stream", limit: 1 << 10, tooLarge: ErrMalformed, wait: time.Hour})
			done <- err
		}()
		wait.Recv(t, "the server has the request's headers", reading)
		if n := armed.armed(); n != 0 {
			t.Errorf("%d headers' waits run while the body is still being sent", n)
		}
		close(read)
		if err := wait.Recv(t, "the upload ends", done); err != nil || armed.starts == 0 {
			t.Errorf("%v, %d headers' waits started once the body was written", err, armed.starts)
		}

		var second headersBounds
		second.watch(t)
		var asked atomic.Int32
		pausing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if asked.Add(1) == 1 {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte("{}"))
		}))
		t.Cleanup(pausing.Close)
		inPause := make(chan int, 4)
		waits := pauses.Skipped()
		waits.Noted = func(retry.Note) { inPause <- second.armed() }
		paused := &Client{http: httpx.New(httpx.Config{Protocol: "jmap", Waits: waits})}
		if _, _, err := paused.do(bg, request{method: http.MethodGet, target: pausing.URL, limit: 1 << 10, tooLarge: ErrMalformed, wait: time.Hour}); err != nil {
			t.Fatal(err)
		}
		if n := wait.Recv(t, "the pause noted", inPause); n != 0 || asked.Load() != 2 || second.starts != 2 {
			t.Errorf("%d headers' waits in the pause, asked %d, %d started", n, asked.Load(), second.starts)
		}
	})

	step(t, "changes are read from a state, a forgotten state cannot be calculated, and a window loses no email when one goes between pages", func(t *testing.T) {
		_, state, _, err := c.QueryWindow(bg, Query{}, 10)
		if err != nil {
			t.Fatal(err)
		}
		id := s.Deliver("Inbox", letter("New"))
		ch, err := c.EmailChanges(bg, state, 100)
		if err != nil || len(ch.Created) != 1 || ch.Created[0] != id {
			t.Fatalf("changes %+v, %v", ch, err)
		}
		s.ForgetStates()
		if _, err := c.EmailChanges(bg, state, 100); !errors.Is(err, ErrCannotCalculate) {
			t.Errorf("a forgotten state: %v", err)
		}
		for name, gone := range map[string]int{"the newest": 0, "the last had": 2} {
			w := jmapserver.New(t)
			w.SetQueryLimit(3)
			at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			var ids []string
			for i := range 7 {
				ids = append(ids, w.DeliverAt("Inbox", letter("letter "+strconv.Itoa(i)), at.Add(-time.Duration(i)*time.Hour)))
			}
			side := openFake(t, w)
			hook := &afterQuery{then: func() {
				if _, err := side.SetEmails(bg, nil, []string{ids[gone]}); err != nil {
					t.Errorf("destroying %s: %v", ids[gone], err)
				}
			}}
			wc, _, err := Open(bg, &http.Client{Transport: hook}, w.URL(), Auth{User: jmapserver.User, Password: model.NewSecret(jmapserver.Password)})
			if err != nil {
				t.Fatal(err)
			}
			got, _, more, err := wc.QueryWindow(bg, Query{}, 100)
			if err != nil || more {
				t.Errorf("%s: %v, more %v", name, err, more)
			}
			for i, want := range ids {
				if i != gone && !slices.Contains(got, want) {
					t.Errorf("%s: the window lost %s", name, want)
				}
			}
		}
		counter, url := pageOfOne(t)
		bounded, _, err := Open(bg, &http.Client{Transport: counter}, url, Auth{User: jmapserver.User, Password: model.NewSecret(jmapserver.Password)})
		if err != nil {
			t.Fatal(err)
		}
		counter.mu.Lock()
		counter.requests = 0
		counter.mu.Unlock()
		window, _, _, err := bounded.QueryWindow(bg, Query{}, 12)
		counter.mu.Lock()
		defer counter.mu.Unlock()
		if err != nil || len(window) > 12 || counter.requests > maxWindowRequests {
			t.Errorf("a window of 12: %d ids, %d requests (at most %d): %v", len(window), counter.requests, maxWindowRequests, err)
		}
	})

	step(t, "upload, import, set and mailboxes work, and a keyword is queried", func(t *testing.T) {
		blob, err := c.Upload(bg, letter("Draft"), "message/rfc822")
		if err != nil {
			t.Fatal(err)
		}
		id, err := c.Import(bg, blob, []string{s.MailboxID("Drafts")}, []string{"$draft", "$seen"}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if r, err := c.SetEmails(bg, map[string]EmailUpdate{id: {Keywords: map[string]bool{"$flagged": true}}}, nil); err != nil || len(r.Updated) != 1 {
			t.Errorf("set %+v, %v", r, err)
		}
		if made, err := c.SetMailboxes(bg, map[string]MailboxProps{"m": {Name: "Projects"}}, nil, nil); err != nil || made.Created["m"] == "" {
			t.Errorf("made %+v, %v", made, err)
		}
		if boxes, _, err := c.Mailboxes(bg); err != nil || len(boxes) != 7 {
			t.Errorf("mailboxes %v, %v", boxes, err)
		}
		kept, err := c.Import(bg, blob, []string{inbox()}, []string{"$seen", "$kept"}, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if got, _, _, err := c.QueryWindow(bg, Query{InMailboxes: []string{inbox()}, Keyword: "$kept"}, 10); err != nil || !slices.Equal(got, []string{kept}) {
			t.Errorf("found %v, %v", got, err)
		}
		c = openFake(t, s)
		c.session.State = ""
		if _, _, err := c.Mailboxes(bg); err != nil || c.Stale() {
			t.Errorf("an answer to a session with no state is not stale: %v", err)
		}
		c.session.UploadURL = s.URL() + "/gone/{accountId}/"
		_, err = c.Upload(bg, []byte("synthetic"), "message/rfc822")
		var h *HTTPError
		if err == nil || !c.Stale() || (errors.As(err, &h) && h.Status == 404) {
			t.Errorf("an upload url gone is a session out of date: %v, stale %v", err, c.Stale())
		}
		c = openFake(t, s)
		c.session.Limits.MaxSizeRequest = 16
		s.ForgetRequests()
		if _, _, err := c.Mailboxes(bg); !errors.Is(err, ErrTooLarge) || len(s.Requests()) != 0 {
			t.Errorf("a request over the server's size: %v, sent %v", err, s.Requests())
		}
		refused := openFake(t, s)
		s.SetLimits(jmapserver.Limits{MaxSizeRequest: 16})
		_, _, err = refused.Mailboxes(bg)
		if !errors.As(err, &h) || h.Status != 400 || h.Problem != "limit" {
			t.Errorf("a refused request keeps its problem type: %v (%+v)", err, h)
		}
		s.SetLimits(jmapserver.Limits{})
		c = openFake(t, s)
	})

	step(t, "an import in the server's state adds the message, one in a stale state adds nothing", func(t *testing.T) {
		blob, err := c.Upload(bg, letter("In state"), "message/rfc822")
		if err != nil {
			t.Fatal(err)
		}
		state, err := c.EmailState(bg)
		if err != nil {
			t.Fatal(err)
		}
		before := len(s.Emails())
		id, err := c.ImportInState(bg, state, blob, []string{inbox()}, []string{"$seen"})
		if err != nil || id == "" || len(s.Emails()) != before+1 {
			t.Fatalf("in the state: %q %v, %d emails of %d", id, err, len(s.Emails()), before)
		}
		_, err = c.ImportInState(bg, state, blob, []string{inbox()}, []string{"$seen"})
		if n := len(s.Emails()); n != before+1 {
			t.Errorf("in a stale state: %d emails, want %d", n, before+1)
		}
		if !errors.Is(err, ErrStateMismatch) {
			t.Errorf("in a stale state: %v", err)
		}
	})

	step(t, "the watch tells a state change, ends when cancelled, and an event source that breaks, is no stream or never answers is given up", func(t *testing.T) {
		ctx, cancel := context.WithCancel(wait.Context(t))
		defer cancel()
		opened := make(chan struct{})
		told := make(chan map[string]string, 4)
		done := make(chan error, 1)
		var heard atomic.Int32
		go func() {
			done <- c.Watch(ctx, []string{"Email", "Mailbox"}, time.Minute, func() { close(opened) }, func() { heard.Add(1) }, func(m map[string]string) { told <- m })
		}()
		wait.Recv(t, "the watch opened", opened)
		s.Deliver("Inbox", letter("Pushed"))
		if m := wait.Recv(t, "a state event", told); m["Email"] == "" || heard.Load() == 0 {
			t.Errorf("told %v, heard %d lines", m, heard.Load())
		}
		cancel()
		if err := wait.Recv(t, "the watch ends", done); !errors.Is(err, ErrCancelled) {
			t.Errorf("ended with %v", err)
		}
		s.CutEventSources(true)
		opens := false
		err := c.Watch(wait.Context(t), []string{"Email"}, time.Minute, func() { opens = true }, nil, func(map[string]string) {})
		if !opens || !errors.Is(err, ErrTransport) {
			t.Errorf("cut: opened %v, ended with %v", opens, err)
		}
		s.CutEventSources(false)
		s.ServeEventSourcesAsPage(true)
		opens = false
		err = c.Watch(wait.Context(t), []string{"Email"}, time.Minute, func() { opens = true }, nil, func(map[string]string) {})
		if opens || !errors.Is(err, ErrMalformed) {
			t.Errorf("page: opened %v, ended with %v", opens, err)
		}
		s.ServeEventSourcesAsPage(false)

		var base string
		reached := make(chan struct{}, 1)
		hold := make(chan struct{})
		t.Cleanup(func() { close(hold) })
		silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/.well-known/jmap" {
				_, _ = w.Write([]byte(`{"capabilities":{"urn:ietf:params:jmap:core":{},"urn:ietf:params:jmap:mail":{}},` +
					`"primaryAccounts":{"urn:ietf:params:jmap:mail":"a1"},"username":"a","state":"1","apiUrl":"` + base +
					`/jmap/","eventSourceUrl":"` + base + `/es?types={types}&closeafter={closeafter}&ping={ping}"}`))
				return
			}
			reached <- struct{}{}
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(silent.Close)
		base = silent.URL
		w, _, err := Open(bg, nil, silent.URL, Auth{User: "a", Password: model.NewSecret("x")})
		if err != nil {
			t.Fatal(err)
		}
		bound := make(chan func(), 1)
		was := eventHeadersTimer
		eventHeadersTimer = func(_ time.Duration, f func()) func() bool {
			bound <- f
			return func() bool { return true }
		}
		t.Cleanup(func() { eventHeadersTimer = was })
		ended := make(chan error, 1)
		go func() {
			ended <- w.Watch(wait.Context(t), []string{"Email"}, time.Minute, nil, nil, func(map[string]string) {})
		}()
		runOut := wait.Recv(t, "the watch starts its bound", bound)
		wait.Recv(t, "the server holds the stream's request", reached)
		runOut()
		if err := wait.Recv(t, "the watch ends", ended); errors.Is(err, ErrCancelled) || err == nil {
			t.Errorf("headers that never came: %v", err)
		}
		if _, _, whole := leaves(json.RawMessage(`{"type":"multipart/mixed","subParts":[{"type":"text/plain","partId":"1"}]}`)); !whole {
			t.Error("a structure read whole is not")
		}
		deep := `{"type":"text/plain","partId":"1"}`
		for range maxDepth + 2 {
			deep = `{"type":"multipart/mixed","subParts":[` + deep + `]}`
		}
		for name, in := range map[string]json.RawMessage{"none": nil, "a part that does not read": json.RawMessage(`{"type":"multipart/mixed","subParts":[7]}`), "cut at depth": json.RawMessage(deep)} {
			if _, _, whole := leaves(in); whole {
				t.Errorf("a structure with %s is whole", name)
			}
		}
	})

	step(t, "Sieve: scripts are put, activated, changed, validated and destroyed, a stale state or a refusal changes nothing", func(t *testing.T) {
		_, state, err := c.SieveScripts(bg)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.PutSieve(bg, state, SieveWrite{Name: "outwright", Content: blockScript, Activate: true}); err != nil {
			t.Fatal(err)
		}
		scripts, _, err := c.SieveScripts(bg)
		if err != nil || len(scripts) != 1 || scripts[0].Name != "outwright" || !scripts[0].IsActive || scripts[0].ID == "" {
			t.Fatalf("scripts %+v %v", scripts, err)
		}
		if content, err := c.SieveContent(bg, scripts[0].BlobID); err != nil || content != blockScript {
			t.Errorf("content %q %v", content, err)
		}
		changed := blockScript + "# two\r\n"
		if err := c.PutSieve(bg, "", SieveWrite{ID: scripts[0].ID, Name: "outwright", Content: changed, Activate: true}); err != nil {
			t.Fatal(err)
		}
		if got := s.SieveScripts(jmapserver.User); len(got) != 1 || got[0].Content != changed || !got[0].Active {
			t.Errorf("after the change %+v", got)
		}
		if err := c.PutSieve(bg, "", SieveWrite{ID: scripts[0].ID, Destroy: true}); err == nil {
			t.Error("an active script destroyed")
		}
		if err := c.PutSieve(bg, state, SieveWrite{Name: "other", Content: "keep;\r\n"}); !errors.Is(err, ErrStateMismatch) {
			t.Errorf("a stale state: %v", err)
		}
		if got := s.SieveScripts(jmapserver.User); len(got) != 1 || got[0].Name != "outwright" {
			t.Errorf("a refused set changed %+v", got)
		}
		if err := c.ValidateSieve(bg, blockScript); err != nil {
			t.Errorf("a valid script: %v", err)
		}
		s.RefuseSieve("unknown extension")
		if err := c.ValidateSieve(bg, blockScript); err == nil {
			t.Error("a refused script validated")
		}
		if err := c.PutSieve(bg, "", SieveWrite{Name: "refused", Content: blockScript}); err == nil {
			t.Error("a refused script kept")
		}
		s.RefuseSieve("")
		_, state, err = c.SieveScripts(bg)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.PutSieve(bg, state, SieveWrite{ID: scripts[0].ID, Destroy: true, Deactivate: true}); err != nil || len(s.SieveScripts(jmapserver.User)) != 0 {
			t.Errorf("destroying the active one with Deactivate: %v", err)
		}
		bare := jmapserver.New(t)
		b := openFake(t, bare)
		bare.ForgetRequests()
		if _, _, err := b.SieveScripts(bg); !errors.Is(err, ErrNotFound) {
			t.Errorf("scripts without the capability: %v", err)
		}
		if err := b.PutSieve(bg, "", SieveWrite{Name: "outwright", Content: blockScript}); !errors.Is(err, ErrNotFound) || len(bare.Requests()) != 0 {
			t.Errorf("put without the capability: %v, asked %v", err, bare.Requests())
		}
	})

	step(t, "the vacation response round trips, keeps its message when switched off, and a refusal is a method error", func(t *testing.T) {
		from, to := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), time.Date(2027, 1, 7, 8, 0, 0, 0, time.UTC)
		if err := c.SetVacation(bg, VacationResponse{IsEnabled: true, FromDate: from, ToDate: to, TextBody: "Away."}, true); err != nil {
			t.Fatal(err)
		}
		got, err := c.Vacation(bg)
		if err != nil || !got.IsEnabled || !got.FromDate.Equal(from) || !got.ToDate.Equal(to) || got.TextBody != "Away." || got.HTMLBody {
			t.Fatalf("read back %+v %v", got, err)
		}
		if s.Vacation(jmapserver.User)["htmlBody"] != nil {
			t.Error("htmlBody kept")
		}
		s.SetVacation(map[string]any{"isEnabled": true, "textBody": "x", "htmlBody": "<p>x</p>"})
		if err := c.SetVacation(bg, VacationResponse{}, false); err != nil {
			t.Fatal(err)
		}
		held := s.Vacation(jmapserver.User)
		if held["isEnabled"] != false || held["textBody"] != "x" || held["htmlBody"] != "<p>x</p>" {
			t.Errorf("held %v", held)
		}
		s.RefuseVacation()
		var m *MethodError
		if err := c.SetVacation(bg, VacationResponse{IsEnabled: true}, false); !errors.As(err, &m) {
			t.Errorf("a refused set gave %v", err)
		}
	})
}
