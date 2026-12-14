// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/outwright/outwright-engine/adapters/httpx"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/graphserver"
)

// withMail is a fake Graph and a client whose waits are recorded.
func withMail(t *testing.T) (*graphserver.Server, *Client, *waits) {
	t.Helper()
	server, client, _, w := withGraphWaits(t)
	return server, client, w
}

var day = utcDay(2026, 11, 20)

func utcDay(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 9, 0, 0, 0, time.UTC) }

func mailOn(subject string, at time.Time) graphserver.MailMessage {
	return graphserver.MailMessage{Subject: subject, From: "bo@example.org", To: []string{"me@example.org"}, Received: at,
		InternetMessageID: "<" + strings.ReplaceAll(subject, " ", ".") + "@example.org>", ConversationID: "conv-" + subject,
		Headers: [][2]string{{"Message-ID", "<" + subject + "@example.org>"}, {"Subject", subject}}}
}

func TestMailFoldersWalksChildrenAndNamesWellKnown(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	sent := server.AddMailFolder(graphserver.MailFolder{Name: "Sent Items", WellKnown: "sentitems"})
	projects := server.AddMailFolder(graphserver.MailFolder{Name: "Projects"})
	alpha := server.AddMailFolder(graphserver.MailFolder{Name: "Alpha", Parent: projects})
	deep := server.AddMailFolder(graphserver.MailFolder{Name: "Deep", Parent: alpha})
	under := server.AddMailFolder(graphserver.MailFolder{Name: "Receipts", Parent: inbox})
	folders, err := client.MailFolders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []MailFolder{
		{ID: inbox, DisplayName: "Inbox", WellKnown: "inbox"},
		{ID: sent, DisplayName: "Sent Items", WellKnown: "sentitems"},
		{ID: projects, DisplayName: "Projects"},
		{ID: alpha, ParentID: projects, DisplayName: "Alpha"},
		{ID: deep, ParentID: alpha, DisplayName: "Deep"},
		{ID: under, ParentID: inbox, DisplayName: "Receipts"},
	}
	byID := func(a, b MailFolder) int { return strings.Compare(a.ID, b.ID) }
	slices.SortFunc(folders, byID)
	slices.SortFunc(want, byID)
	if !slices.Equal(folders, want) {
		t.Errorf("got %+v\nwant %+v", folders, want)
	}
}

func TestAWellKnownFolderGraphLacksIsAbsent(t *testing.T) {
	server, client, _ := withMail(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	server.AddMailFolder(graphserver.MailFolder{Name: "Archive"})
	folders, err := client.MailFolders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != 2 {
		t.Fatalf("got %+v", folders)
	}
	for _, f := range folders {
		if f.DisplayName == "Archive" && f.WellKnown != "" {
			t.Errorf("a plain folder named Archive is %q", f.WellKnown)
		}
	}
	lastRequest(t, server, "mailFolders/archive")
}

func TestMailFoldersStopsAtTheCap(t *testing.T) {
	server, client, _ := withMail(t)
	for i := range maxMailFolders + 5 {
		server.AddMailFolder(graphserver.MailFolder{Name: fmt.Sprintf("F%d", i)})
	}
	folders, err := client.MailFolders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) != maxMailFolders {
		t.Errorf("%d folders", len(folders))
	}

	server, client, _ = withMail(t)
	parent := ""
	for i := range maxFolderDepth + 10 {
		parent = server.AddMailFolder(graphserver.MailFolder{Name: fmt.Sprintf("D%d", i), Parent: parent})
	}
	folders, err = client.MailFolders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(folders) > maxFolderDepth+1 || len(folders) == 0 {
		t.Errorf("%d folders down a chain", len(folders))
	}
}

func TestMailDeltaPagesGiveNextThenDelta(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	for i := range 5 {
		server.PutMail(inbox, mailOn(fmt.Sprintf("m%d", i), day.Add(time.Duration(i)*time.Hour)))
	}
	server.PutMail(inbox, mailOn("old", day.AddDate(0, 0, -100)))
	server.SetMailPageSize(2)
	since := day.AddDate(0, 0, -90)
	seen := map[string]bool{}
	link := ""
	for page := 0; ; page++ {
		if page > 5 {
			t.Fatal("no delta link")
		}
		delta, err := client.MailDeltaPage(context.Background(), inbox, since, link)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range delta.Changed {
			if m.FolderID != inbox || m.Subject == "old" {
				t.Errorf("got %+v", m)
			}
			seen[m.ID] = true
		}
		if (delta.Next == "") == (delta.Delta == "") {
			t.Fatalf("page %d: next %q, delta %q", page, delta.Next, delta.Delta)
		}
		if delta.Delta != "" {
			break
		}
		link = delta.Next
	}
	if len(seen) != 5 {
		t.Errorf("%d messages", len(seen))
	}
}

func TestMailDeltaFromALinkGivesChangesAndRemovals(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	read := server.PutMail(inbox, mailOn("read later", day))
	gone := server.PutMail(inbox, mailOn("gone", day))
	server.PutMail(inbox, mailOn("same", day))
	first, err := client.MailDeltaPage(context.Background(), inbox, day.AddDate(0, 0, -90), "")
	if err != nil || first.Delta == "" || len(first.Changed) != 3 {
		t.Fatalf("first: %+v %v", first, err)
	}
	server.MarkMail(read, true, true)
	server.RemoveMail(gone)
	added := server.PutMail(inbox, mailOn("new", day.Add(time.Hour)))
	next, err := client.MailDeltaPage(context.Background(), inbox, time.Time{}, first.Delta)
	if err != nil {
		t.Fatal(err)
	}
	changed := map[string]MailMessage{}
	for _, m := range next.Changed {
		changed[m.ID] = m
	}
	if len(changed) != 2 || !changed[read].IsRead || !changed[read].Flagged || changed[added].Subject != "new" {
		t.Errorf("changed %+v", next.Changed)
	}
	if !slices.Equal(next.Removed, []string{gone}) || next.Delta == "" {
		t.Errorf("removed %v, delta %q", next.Removed, next.Delta)
	}
}

func TestAnExpiredDeltaLinkIsErrDeltaExpired(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	first, err := client.MailDeltaPage(context.Background(), inbox, day, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []graphserver.Failure{{Status: 410}, {Status: 400, Code: "SyncStateNotFound"}} {
		server.FailNextWith(f)
		if _, err := client.MailDeltaPage(context.Background(), inbox, day, first.Delta); !errors.Is(err, ErrDeltaExpired) {
			t.Errorf("%+v: got %v", f, err)
		}
	}
	server.FailNextWith(graphserver.Failure{Status: 400, Code: "BadRequest"})
	if _, err := client.MailDeltaPage(context.Background(), inbox, day, first.Delta); err == nil || errors.Is(err, ErrDeltaExpired) {
		t.Errorf("another 400: %v", err)
	}
}

func TestTheErrorCodeIsReadAndCapped(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	id := server.PutMail(inbox, mailOn("a", day))
	server.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	_, err := client.MailMIME(context.Background(), id, 1<<20)
	var e *Error
	if !errors.As(err, &e) || e.Code != "ErrorAccessDenied" || !errors.Is(err, ErrForbidden) {
		t.Errorf("got %#v", err)
	}
	for _, code := range []string{strings.Repeat("X", 10_000), "Bad\r\nCode", "Код"} {
		server.FailNextWith(graphserver.Failure{Status: 400, Code: code})
		_, err = client.MailMIME(context.Background(), id, 1<<20)
		if !errors.As(err, &e) || len(e.Code) > maxErrorCode || strings.ContainsAny(e.Code, "\r\n") || e.Code == code {
			t.Errorf("code %.20q read as %.40q", code, e.Code)
		}
	}
}

// batchBodies is the sub-requests of every $batch the client posted.
func batchBodies(t *testing.T, s *graphserver.Server) [][]map[string]any {
	t.Helper()
	var out [][]map[string]any
	for _, r := range s.Requests() {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.Path, "$batch") {
			continue
		}
		list, _ := object(t, r.Body)["requests"].([]any)
		var subs []map[string]any
		for _, item := range list {
			m, _ := item.(map[string]any)
			subs = append(subs, m)
		}
		out = append(out, subs)
	}
	return out
}

func TestMailHeadersBatchesTwentyWithPreferInEach(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	var ids []string
	for i := range 45 {
		ids = append(ids, server.PutMail(inbox, mailOn(fmt.Sprintf("m%d", i), day)))
	}
	headers, err := client.MailHeaders(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(headers) != 45 {
		t.Fatalf("%d answers", len(headers))
	}
	if !bytes.Contains(headers[ids[7]], []byte("Subject: m7")) {
		t.Errorf("headers of m7: %q", headers[ids[7]])
	}
	batches := batchBodies(t, server)
	if len(batches) != 3 {
		t.Fatalf("%d batches", len(batches))
	}
	for _, subs := range batches {
		if len(subs) > 20 {
			t.Errorf("%d in one batch", len(subs))
		}
		for _, sub := range subs {
			h, _ := sub["headers"].(map[string]any)
			prefer, _ := h["Prefer"].(string)
			if !strings.Contains(prefer, `IdType="ImmutableId"`) {
				t.Errorf("sub-request without immutable ids: %v", sub)
			}
		}
	}
}

// A throttled $batch sub-request is asked again once its Retry-After is waited out, however long,
// and again while it is throttled, at most retry.Tries times; throttled still, the call is
// KindThrottled.
func TestABatchSubAnswerThrottledIsRetried(t *testing.T) {
	server, client, w := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	ids := []string{server.PutMail(inbox, mailOn("a", day)), server.PutMail(inbox, mailOn("b", day)),
		server.PutMail(inbox, mailOn("c", day))}
	server.ThrottleBatch(2, "3600")
	headers, err := client.MailHeaders(context.Background(), ids)
	if err != nil || len(headers) != 3 {
		t.Fatalf("got %d, %v", len(headers), err)
	}
	if got := w.all(); !slices.Equal(got, []time.Duration{time.Hour}) {
		t.Errorf("waited %v", got)
	}

	server.ThrottleBatch(10, "1")
	if headers, err := client.MailHeaders(context.Background(), ids); err != nil || len(headers) != 3 {
		t.Errorf("throttled again and again: %d, %v", len(headers), err)
	}
	server.ThrottleBatch(3*(retry.Tries+1), "1")
	_, err = client.MailHeaders(context.Background(), ids)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindThrottled || !e.Retryable() {
		t.Errorf("throttled past the tries: %v", err)
	}
}

// Sub-requests throttled again and again without a Retry-After wait longer each time, though the
// $batch around them is answered: the backoff grows as for any ask to wait.
func TestABatchThrottledAgainWithoutRetryAfterWaitsLongerEachTime(t *testing.T) {
	server, client, w := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	ids := []string{server.PutMail(inbox, mailOn("a", day))}
	server.ThrottleBatch(3, "")
	if headers, err := client.MailHeaders(context.Background(), ids); err != nil || len(headers) != 1 {
		t.Fatalf("got %d, %v", len(headers), err)
	}
	got := w.all()
	if len(got) != 3 || got[2] <= got[0] {
		t.Errorf("waited %v, want three waits, the last longer than the first", got)
	}
}

// A call whose context ends while a throttled sub-request waits ends with the context's error.
func TestABatchWaitingOutAThrottleEndsWithItsContext(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	ids := []string{server.PutMail(inbox, mailOn("a", day))}
	ctx, cancel := context.WithCancel(context.Background())
	client.waits.After = func(time.Duration, func()) func() bool {
		cancel()
		return func() bool { return true }
	}
	server.ThrottleBatch(1, "3600")
	_, err := client.MailHeaders(ctx, ids)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindNet || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestMailHeadersStripsCRLFNUL(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	m := mailOn("x", day)
	m.Headers = [][2]string{{"Subject", "hi\r\nBcc: evil@example.org"}, {"X-Nul", "a\x00b"}, {"Bad\r\nName", "v"}}
	id := server.PutMail(inbox, m)
	bare := mailOn("draft", day)
	bare.Headers = nil
	none := server.PutMail(inbox, bare)
	headers, err := client.MailHeaders(context.Background(), []string{id, none})
	if err != nil {
		t.Fatal(err)
	}
	block, ok := headers[id]
	if !ok {
		t.Fatal("no headers")
	}
	if bytes.ContainsRune(block, 0) {
		t.Errorf("NUL in %q", block)
	}
	lines := strings.Split(strings.TrimSuffix(string(block), "\r\n"), "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "Bcc:") || strings.ContainsAny(line, "\r\n") {
			t.Errorf("injected line %q", line)
		}
	}
	if len(lines) > 3 {
		t.Errorf("%d lines from three headers: %q", len(lines), block)
	}
	if _, ok := headers[none]; ok {
		t.Error("a message without headers has some")
	}
}

func TestMailStateReportsMissingIDs(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	held := server.PutMail(inbox, mailOn("held", day))
	gone := server.PutMail(inbox, mailOn("gone", day))
	server.MarkMail(held, true, false)
	server.RemoveMail(gone)
	found, missing, err := client.MailState(context.Background(), []string{held, gone, "never-was"})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := found[held]; !ok || !m.IsRead || m.Flagged || m.FolderID != inbox || len(found) != 1 {
		t.Errorf("found %+v", found)
	}
	slices.Sort(missing)
	want := []string{gone, "never-was"}
	slices.Sort(want)
	if !slices.Equal(missing, want) {
		t.Errorf("missing %v", missing)
	}
}

func TestMailMIMEIsCapped(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	m := mailOn("big", day)
	m.MIME = bytes.Repeat([]byte("a"), 1000)
	id := server.PutMail(inbox, m)
	if _, err := client.MailMIME(context.Background(), id, 100); !errors.Is(err, ErrTooLarge) {
		t.Errorf("past the limit: %v", err)
	}
	got, err := client.MailMIME(context.Background(), id, 2000)
	if err != nil || !bytes.Equal(got, m.MIME) {
		t.Errorf("got %d bytes, %v", len(got), err)
	}
}

func TestMailOlderAsksBeforeTheDate(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	for i := range 6 {
		server.PutMail(inbox, mailOn(fmt.Sprintf("d%d", i), day.AddDate(0, 0, -i)))
	}
	older, err := olderMail(client, inbox, day.AddDate(0, 0, -2), false, 2)
	if err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for _, m := range older {
		subjects = append(subjects, m.Subject)
	}
	if !slices.Equal(subjects, []string{"d3", "d4"}) {
		t.Errorf("got %v", subjects)
	}
}

// olderMail is the first n messages MailOlder lists.
func olderMail(client *Client, folder string, before time.Time, inclusive bool, n int) ([]MailMessage, error) {
	var found []MailMessage
	_, err := client.MailOlder(context.Background(), folder, before, inclusive, n, func(page []MailMessage) (bool, error) {
		found = append(found, page[:min(len(page), n-len(found))]...)
		return len(found) < n, nil
	})
	return found, err
}

func TestMailOlderInclusiveAsksLe(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	for i := range 4 {
		server.PutMail(inbox, mailOn(fmt.Sprintf("d%d", i), day.AddDate(0, 0, -i)))
	}
	older, err := olderMail(client, inbox, day.AddDate(0, 0, -1), true, 2)
	if err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for _, m := range older {
		subjects = append(subjects, m.Subject)
	}
	if !slices.Equal(subjects, []string{"d1", "d2"}) {
		t.Errorf("got %v", subjects)
	}
	var filters []string
	for _, r := range server.Requests() {
		if u, err := url.Parse(r.Path); err == nil && strings.HasSuffix(u.Path, "/messages") {
			filters = append(filters, u.Query().Get("$filter"))
		}
	}
	want := "receivedDateTime le " + day.AddDate(0, 0, -1).UTC().Format("2006-01-02T15:04:05Z")
	if len(filters) == 0 || filters[0] != want {
		t.Errorf("filters %q, want %q", filters, want)
	}
}

// TestMailOlderPagesOnPastTop: the listing goes on past $top through Graph's next links, for as
// long as the caller asks.
func TestMailOlderPagesOnPastTop(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	for i := range 7 {
		server.PutMail(inbox, mailOn(fmt.Sprintf("d%d", i), day.AddDate(0, 0, -i)))
	}
	var pages [][]string
	ended, err := client.MailOlder(context.Background(), inbox, day, true, 3, func(page []MailMessage) (bool, error) {
		var subjects []string
		for _, m := range page {
			subjects = append(subjects, m.Subject)
		}
		pages = append(pages, subjects)
		return true, nil
	})
	if err != nil || !ended {
		t.Fatalf("ended %v, %v", ended, err)
	}
	var all []string
	for _, p := range pages {
		all = append(all, p...)
	}
	if !slices.Equal(all, []string{"d0", "d1", "d2", "d3", "d4", "d5", "d6"}) || len(pages) != 3 {
		t.Errorf("pages %v", pages)
	}
	stopped, err := client.MailOlder(context.Background(), inbox, day, true, 3, func([]MailMessage) (bool, error) {
		return false, nil
	})
	if err != nil || stopped {
		t.Errorf("stopped at the first page: ended %v, %v", stopped, err)
	}
}

func TestMailSearchFindsInTheFolder(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	other := server.AddMailFolder(graphserver.MailFolder{Name: "Other"})
	server.PutMail(inbox, mailOn("quarterly plan", day))
	server.PutMail(inbox, mailOn("lunch", day))
	server.PutMail(other, mailOn("plan b", day))
	found, err := client.MailSearch(context.Background(), inbox, `subject:"plan"`, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Subject != "quarterly plan" {
		t.Errorf("got %+v", found)
	}
}

func TestEveryMailCallAsksImmutableIDsAndPageSize(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	server.AddMailFolder(graphserver.MailFolder{Name: "Child", Parent: inbox})
	id := server.PutMail(inbox, mailOn("a", day))
	ctx := context.Background()
	calls := []error{}
	_, err := client.MailFolders(ctx)
	calls = append(calls, err)
	_, err = client.MailDeltaPage(ctx, inbox, day.AddDate(0, 0, -90), "")
	calls = append(calls, err)
	_, err = client.MailHeaders(ctx, []string{id})
	calls = append(calls, err)
	_, _, err = client.MailState(ctx, []string{id})
	calls = append(calls, err)
	_, err = client.MailMIME(ctx, id, 1<<20)
	calls = append(calls, err)
	_, err = olderMail(client, inbox, day, false, 5)
	calls = append(calls, err)
	_, err = client.MailSearch(ctx, inbox, "a", 5)
	calls = append(calls, err)
	for i, err := range calls {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	listings := 0
	for _, r := range server.Requests() {
		prefer := strings.Join(r.Header.Values("Prefer"), ",")
		if !strings.Contains(prefer, `IdType="ImmutableId"`) {
			t.Errorf("%s %s without immutable ids", r.Method, r.Path)
		}
		path, _, _ := strings.Cut(r.Path, "?")
		if strings.HasSuffix(path, "/mailFolders") || strings.HasSuffix(path, "/childFolders") ||
			strings.HasSuffix(path, "/messages") || strings.HasSuffix(path, "/delta") {
			listings++
			if !strings.Contains(prefer, "odata.maxpagesize=200") {
				t.Errorf("listing %s without a page size", r.Path)
			}
		}
	}
	if listings < 5 {
		t.Errorf("%d listings", listings)
	}
}

// MARK: writes

// withUploads is withMail with upload sessions allowed to the fake's loopback host.
func withUploads(t *testing.T) (*graphserver.Server, *Client) {
	t.Helper()
	server, client, _ := withMail(t)
	client.uploadAllowed = func(u *url.URL) bool { return httpx.IsLoopback(u.Hostname()) }
	return server, client
}

// graphCallsAskImmutableIDs fails t for a request to Graph without Prefer: IdType="ImmutableId".
func graphCallsAskImmutableIDs(t *testing.T, s *graphserver.Server) {
	t.Helper()
	for _, r := range s.Requests() {
		if strings.HasPrefix(r.Path, "/v1.0/") && !strings.Contains(strings.Join(r.Header.Values("Prefer"), ","), `IdType="ImmutableId"`) {
			t.Errorf("%s %s without immutable ids", r.Method, r.Path)
		}
	}
}

func TestSetReadAndFlaggedPatch(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	id := server.PutMail(inbox, mailOn("a", day))
	ctx := context.Background()
	state := func() MailMessage {
		t.Helper()
		found, _, err := client.MailState(ctx, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		return found[id]
	}
	if err := client.SetRead(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if err := client.SetFlagged(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if m := state(); !m.IsRead || !m.Flagged {
		t.Errorf("after setting: %+v", m)
	}
	if err := client.SetRead(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if err := client.SetFlagged(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if m := state(); m.IsRead || m.Flagged {
		t.Errorf("after clearing: %+v", m)
	}
	for _, r := range server.Requests() {
		if strings.HasPrefix(r.Path, "/v1.0/me/messages/"+id) && r.Method != http.MethodPatch && r.Method != http.MethodGet {
			t.Errorf("changed by %s", r.Method)
		}
	}
	if err := client.SetRead(ctx, "never-was", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("a message Graph lacks: %v", err)
	}
	graphCallsAskImmutableIDs(t, server)
}

// A message is known by its immutable id whichever id it is asked by: Graph's regular id is
// translated, also among immutable ones Graph will not translate with it, one Graph no longer has
// is left out, and a translation that fails is the error, never the regular id kept.
func TestImmutableIDsTranslatesRegularIDs(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	kept := server.PutMail(inbox, mailOn("kept", day))
	other := server.PutMail(inbox, mailOn("other", day))
	gone := server.PutMail(inbox, mailOn("gone", day))
	server.RemoveMail(gone)
	ctx := context.Background()
	to, err := client.ImmutableIDs(ctx, []string{graphserver.RegularID(kept), graphserver.RegularID(gone)})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{graphserver.RegularID(kept): kept}; !maps.Equal(to, want) {
		t.Errorf("translated %v, want %v", to, want)
	}
	to, err = client.ImmutableIDs(ctx, []string{kept, graphserver.RegularID(kept), other, graphserver.RegularID(other)})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{kept: kept, graphserver.RegularID(kept): kept, other: other, graphserver.RegularID(other): other}
	if !maps.Equal(to, want) {
		t.Errorf("both forms: %v, want %v", to, want)
	}
	server.FailNextWith(graphserver.Failure{Status: 500})
	if to, err := client.ImmutableIDs(ctx, []string{graphserver.RegularID(kept)}); err == nil {
		t.Errorf("a failed translation answered %v", to)
	}
	before := len(server.Requests())
	server.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	to, err = client.ImmutableIDs(ctx, []string{kept, gone})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{kept: kept}; !maps.Equal(to, want) {
		t.Errorf("looked up %v, want %v", to, want)
	}
	if !slices.ContainsFunc(server.Requests()[before:], func(r graphserver.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.Path, "/$batch")
	}) {
		t.Error("the forbidden translation was not followed by a lookup")
	}
	graphCallsAskImmutableIDs(t, server)
}

func TestMoveMessageAnswersTheID(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	archive := server.AddMailFolder(graphserver.MailFolder{Name: "Archive", WellKnown: "archive"})
	id := server.PutMail(inbox, mailOn("a", day))
	moved, err := client.MoveMessage(context.Background(), id, archive)
	if err != nil {
		t.Fatal(err)
	}
	found, _, err := client.MailState(context.Background(), []string{moved})
	if err != nil || found[moved].FolderID != archive {
		t.Errorf("moved to %+v, %v", found, err)
	}
	if _, err := client.MoveMessage(context.Background(), id, "no-such-folder"); !errors.Is(err, ErrNotFound) {
		t.Errorf("to a folder Graph lacks: %v", err)
	}
	graphCallsAskImmutableIDs(t, server)
}

func TestDeleteMessageRemovesIt(t *testing.T) {
	server, client, _ := withMail(t)
	trash := server.AddMailFolder(graphserver.MailFolder{Name: "Deleted Items", WellKnown: "deleteditems"})
	id := server.PutMail(trash, mailOn("a", day))
	if err := client.DeleteMessage(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, held := server.HeldMail(id); held {
		t.Error("still held")
	}
}

func TestDeleteMailFolderIsPermanent(t *testing.T) {
	server, client, _ := withMail(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	server.AddMailFolder(graphserver.MailFolder{Name: "Deleted Items", WellKnown: "deleteditems"})
	old := server.AddMailFolder(graphserver.MailFolder{Name: "Old"})
	child := server.AddMailFolder(graphserver.MailFolder{Name: "Older", Parent: old})
	if err := client.DeleteMailFolder(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	folders, err := client.MailFolders(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		if f.ID == old || f.ID == child {
			t.Errorf("still there: %+v", f)
		}
	}
	if len(folders) != 2 {
		t.Errorf("got %+v", folders)
	}
}

func TestMailFolderCreateRenameMove(t *testing.T) {
	server, client, _ := withMail(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	ctx := context.Background()
	projects, err := client.CreateMailFolder(ctx, "", "Projects")
	if err != nil || projects.ID == "" || projects.DisplayName != "Projects" || projects.ParentID != "" {
		t.Fatalf("top: %+v, %v", projects, err)
	}
	alpha, err := client.CreateMailFolder(ctx, projects.ID, "Alpha")
	if err != nil || alpha.ParentID != projects.ID || alpha.DisplayName != "Alpha" {
		t.Fatalf("child: %+v, %v", alpha, err)
	}
	if err := client.RenameMailFolder(ctx, alpha.ID, "Beta"); err != nil {
		t.Fatal(err)
	}
	if err := client.MoveMailFolder(ctx, alpha.ID, ""); err != nil {
		t.Fatal(err)
	}
	folders, err := client.MailFolders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(folders, MailFolder{ID: alpha.ID, DisplayName: "Beta"}) {
		t.Errorf("renamed and moved to the top: %+v", folders)
	}
	if err := client.MoveMailFolder(ctx, alpha.ID, projects.ID); err != nil {
		t.Fatal(err)
	}
	folders, err = client.MailFolders(ctx)
	if err != nil || !slices.Contains(folders, MailFolder{ID: alpha.ID, ParentID: projects.ID, DisplayName: "Beta"}) {
		t.Errorf("moved back under Projects: %+v, %v", folders, err)
	}
	if _, err := client.CreateMailFolder(ctx, "", "Projects"); !errors.Is(err, ErrConflict) {
		t.Errorf("a name taken: %v", err)
	}
	graphCallsAskImmutableIDs(t, server)
}

var plainMIME = []byte("From: me@example.org\r\nTo: bo@example.org\r\nBcc: hidden@example.org\r\nSubject: hi\r\n\r\nhello\r\n")

func TestSendMIMEIsBase64TextPlain(t *testing.T) {
	server, client, _ := withMail(t)
	if err := client.SendMIME(context.Background(), plainMIME); err != nil {
		t.Fatal(err)
	}
	sent := server.Sent()
	if len(sent) != 1 || !bytes.Equal(sent[0].MIME, plainMIME) {
		t.Fatalf("sent %+v", sent)
	}
	r := lastRequest(t, server, "/me/sendMail")
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("%s with %q", r.Method, r.Header.Get("Content-Type"))
	}
	graphCallsAskImmutableIDs(t, server)
}

func TestOverTheLimitIsErrTooLargeForMIMEAndSendsNothing(t *testing.T) {
	server, client, _ := withMail(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	ctx := context.Background()
	largest := graphMIMELimit / 4 * 3
	over := bytes.Repeat([]byte("a"), largest+1)
	if err := client.SendMIME(ctx, over); !errors.Is(err, ErrTooLargeForMIME) {
		t.Errorf("send: %v", err)
	}
	if _, err := client.SaveDraftMIME(ctx, over); !errors.Is(err, ErrTooLargeForMIME) {
		t.Errorf("draft: %v", err)
	}
	if n := len(server.Requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
	if err := client.SendMIME(ctx, over[:largest]); err != nil {
		t.Errorf("at the limit: %v", err)
	}
}

func TestSaveDraftMIMEAnswersTheID(t *testing.T) {
	server, client, _ := withMail(t)
	drafts := server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	ctx := context.Background()
	id, err := client.SaveDraftMIME(ctx, plainMIME)
	if err != nil {
		t.Fatal(err)
	}
	found, _, err := client.MailState(ctx, []string{id})
	if err != nil || found[id].FolderID != drafts {
		t.Errorf("state %+v, %v", found, err)
	}
	mime, err := client.MailMIME(ctx, id, 1<<20)
	if err != nil || !bytes.Equal(mime, plainMIME) {
		t.Errorf("MIME %q, %v", mime, err)
	}
	if r := lastRequest(t, server, "/drafts/messages"); !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("sent as %q", r.Header.Get("Content-Type"))
	}
}

// pseudoBytes is n bytes that are not all alike.
func pseudoBytes(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/251)
	}
	return b
}

func largeDraft(sizes ...int) OutgoingParts {
	p := OutgoingParts{Subject: "big", From: &MailAddress{Email: "me@example.org"},
		To: []MailAddress{{Name: "Bo", Email: "bo@example.org"}}, Bcc: []MailAddress{{Email: "hidden@example.org"}},
		BodyText: "see attached", Headers: map[string]string{"X-Mailer": "Outwright"}}
	for i, n := range sizes {
		p.Attachments = append(p.Attachments, OutgoingAttachment{Name: fmt.Sprintf("file%d.bin", i),
			ContentType: "application/octet-stream", Data: pseudoBytes(n)})
	}
	return p
}

func TestCreateDraftPartsUploadsLargeAttachments(t *testing.T) {
	server, client := withUploads(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	parts := largeDraft(1000, 7_000_000)
	id, err := client.CreateDraftParts(context.Background(), parts)
	if err != nil {
		t.Fatal(err)
	}
	m, held := server.HeldMail(id)
	if !held || m.Subject != "big" || !slices.Equal(m.To, []string{"bo@example.org"}) || !slices.Equal(m.Bcc, []string{"hidden@example.org"}) {
		t.Fatalf("draft %+v", m)
	}
	if len(m.Attachments) != 2 {
		t.Fatalf("%d attachments", len(m.Attachments))
	}
	for _, want := range parts.Attachments {
		i := slices.IndexFunc(m.Attachments, func(a graphserver.MailAttachment) bool { return a.Name == want.Name })
		if i < 0 || !bytes.Equal(m.Attachments[i].Data, want.Data) {
			t.Errorf("%s did not arrive whole", want.Name)
		}
	}
	for _, r := range server.Requests() {
		if len(r.Body) > graphMIMELimit {
			t.Errorf("%s %s with %d bytes", r.Method, r.Path, len(r.Body))
		}
	}
	graphCallsAskImmutableIDs(t, server)
}

func TestTheUploadCarriesNoBearerToken(t *testing.T) {
	server, client := withUploads(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	if _, err := client.CreateDraftParts(context.Background(), largeDraft(4_000_000)); err != nil {
		t.Fatal(err)
	}
	uploads := 0
	for _, r := range server.Requests() {
		upload := strings.HasPrefix(r.Path, "/upload/")
		if upload {
			uploads++
		}
		if bearer := r.Header.Get("Authorization") != ""; bearer == upload {
			t.Errorf("%s %s: bearer %v", r.Method, r.Path, bearer)
		}
	}
	if uploads == 0 {
		t.Error("nothing uploaded")
	}
}

func TestAnUploadURLOffMicrosoftIsRefused(t *testing.T) {
	server, client, _ := withMail(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	_, err := client.CreateDraftParts(context.Background(), largeDraft(4_000_000))
	if !errors.Is(err, ErrOffHost) {
		t.Errorf("got %v", err)
	}
	for _, r := range server.Requests() {
		if strings.HasPrefix(r.Path, "/upload/") {
			t.Errorf("uploaded to %s", r.Path)
		}
	}
	if len(server.Sent()) != 0 {
		t.Error("sent")
	}
	for _, link := range []string{"https://outlook.office.com/api/v2.0/x", "https://OUTLOOK.office365.com/x?y=1"} {
		u, _ := url.Parse(link)
		if !microsoftUpload(u) {
			t.Errorf("%s refused", link)
		}
	}
	for _, link := range []string{"http://outlook.office.com/x", "https://outlook.office.com.example.org/x",
		"https://evil.example.org/x", "https://user@outlook.office.com/x", "https://outlook.office.com:8443/x",
		"https://graph.microsoft.com/x"} {
		u, _ := url.Parse(link)
		if microsoftUpload(u) {
			t.Errorf("%s allowed", link)
		}
	}
}

func TestAFailedUploadLeavesNoDraft(t *testing.T) {
	server, client, _ := withMail(t)
	drafts := server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	if _, err := client.CreateDraftParts(context.Background(), largeDraft(4_000_000)); err == nil {
		t.Fatal("no error")
	}
	if held, err := olderMail(client, drafts, day.AddDate(10, 0, 0), false, 10); err != nil || len(held) != 0 {
		t.Errorf("drafts left %+v, %v", held, err)
	}
}

func TestSendDraftSends(t *testing.T) {
	server, client := withUploads(t)
	server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	server.AddMailFolder(graphserver.MailFolder{Name: "Sent Items", WellKnown: "sentitems"})
	ctx := context.Background()
	id, err := client.CreateDraftParts(ctx, largeDraft(10))
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SendDraft(ctx, id); err != nil {
		t.Fatal(err)
	}
	sent := server.Sent()
	if len(sent) != 1 || sent[0].Message.Subject != "big" || len(sent[0].Message.Attachments) != 1 {
		t.Fatalf("sent %+v", sent)
	}
	// Sent, the draft is gone from Drafts: its copy in Sent Items has an id of its own, as Graph's.
	found, missing, err := client.MailState(ctx, []string{id})
	if err != nil || len(found) != 0 || !slices.Equal(missing, []string{id}) {
		t.Errorf("state %+v, missing %q, %v", found, missing, err)
	}
	graphCallsAskImmutableIDs(t, server)
}

func TestMailWithMessageIDFindsOnlyThatOneInTheFolder(t *testing.T) {
	server, client, _ := withMail(t)
	sent := server.AddMailFolder(graphserver.MailFolder{Name: "Sent Items", WellKnown: "sentitems"})
	other := server.AddMailFolder(graphserver.MailFolder{Name: "Other"})
	quoted := mailOn("it's", day)
	quoted.InternetMessageID = "<it's@example.org>"
	want := server.PutMail(sent, quoted)
	server.PutMail(sent, mailOn("lunch", day))
	server.PutMail(other, quoted)
	found, err := client.MailWithMessageID(context.Background(), sent, "<it's@example.org>")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(found, []string{want}) {
		t.Errorf("found %v, want %v", found, want)
	}
	none, err := client.MailWithMessageID(context.Background(), sent, "<nowhere@example.org>")
	if err != nil || len(none) != 0 {
		t.Errorf("found %v, %v", none, err)
	}
}

// What a failed call may still have done: a lost answer, or a server's failure that may have
// come after it took the call (a 503 too, whatever it says of coming back: a gateway's 503 may come
// after the server behind it took a send), may; a refusal, or a 429, may not.
func TestWhetherAFailedCallMayHaveBeenDone(t *testing.T) {
	for _, c := range []struct {
		failures []graphserver.Failure
		may      bool
	}{
		{[]graphserver.Failure{{Status: 500}}, true},
		{[]graphserver.Failure{{Status: 502}}, true},
		{[]graphserver.Failure{{Status: 504}}, true},
		{[]graphserver.Failure{{Status: 503}}, true},
		{[]graphserver.Failure{{Status: 503, RetryAfter: "1"}}, true},
		{[]graphserver.Failure{{Status: 429, RetryAfter: "1"}}, false},
		{[]graphserver.Failure{{Status: 429}}, false},
		{[]graphserver.Failure{{Status: 400, Code: "ErrorInvalidRecipients"}}, false},
	} {
		server, client, _ := withMail(t)
		// A throttle as the client sees it when its HTTP client did not wait it out.
		client.HTTP = &http.Client{}
		for _, f := range c.failures {
			server.FailNextWith(f)
		}
		err := client.SendMIME(context.Background(), []byte("From: me@example.org\r\nTo: bo@example.org\r\n\r\nHi"))
		if err == nil || MayHaveBeenDone(err) != c.may {
			t.Errorf("%+v: %v, may have been done %v", c.failures, err, MayHaveBeenDone(err))
		}
	}
	if !MayHaveBeenDone(&Error{Kind: KindNet}) {
		t.Error("a lost answer may have been done")
	}
}

// A cleanup after a call whose run was stopped goes on, and ends within CleanupLimit (its waits
// for a throttling server included).
func TestACleanupOfAStoppedRunEndsWithinItsLimit(t *testing.T) {
	server, client, _ := withMail(t)
	drafts := server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
	id := server.PutMail(drafts, mailOn("half made", day))
	stopped, stop := context.WithCancel(context.Background())
	stop()
	cleanup, cancel := ForCleanup(stopped)
	defer cancel()
	if at, ok := cleanup.Deadline(); !ok || at.After(time.Now().Add(CleanupLimit)) {
		t.Errorf("the cleanup may last until %v", at)
	}
	if err := client.DeleteMessage(cleanup, id); err != nil {
		t.Fatalf("the cleanup: %v", err)
	}
	if held, err := olderMail(client, drafts, day.AddDate(10, 0, 0), false, 10); err != nil || len(held) != 0 {
		t.Errorf("drafts left %+v, %v", held, err)
	}
}

// TestReportMessageAsksNoMove: reportMessage carries the report and never asks Graph to move the
// message (the queue moves it, as any move).
func TestReportMessageAsksNoMove(t *testing.T) {
	server, client, _ := withMail(t)
	inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
	id := server.PutMail(inbox, mailOn("a", day))
	for _, action := range []string{"junk", "phish", "notJunk"} {
		if err := client.ReportMessage(context.Background(), id, action); err != nil {
			t.Fatal(err)
		}
	}
	got := server.MailReports()
	want := []graphserver.MailReport{{ID: id, Action: "junk"}, {ID: id, Action: "phish"}, {ID: id, Action: "notJunk"}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
	server.RefuseNextReport(403)
	if err := client.ReportMessage(context.Background(), id, "junk"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a refusal: %v", err)
	}
	graphCallsAskImmutableIDs(t, server)
}
