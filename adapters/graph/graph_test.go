// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
)

// TestGraphClientAndMail is a session against a fake Graph on loopback: how a call is sent and
// read and what is refused, the mail folders and messages, what is sent, drafts and their uploads,
// and the settings that go with the mailbox.
func TestGraphClientAndMail(t *testing.T) {
	ctx := context.Background()

	if !t.Run("a call is sent with its token, and what Graph sends is bounded", func(t *testing.T) {
		server, client, r := withGraph(t)
		if _, err := client.Folders(ctx); err != nil || server.Requests()[0].Header.Get("Authorization") != "Bearer token-1" {
			t.Fatalf("bearer: %v", err)
		}
		// A token and an ETag go into headers with CR, LF and NUL taken out.
		r.setToken("token-1\r\nX-Injected: 1")
		id := server.Put(jsonOf(t, fullContact()), "")
		if err := client.Delete(ctx, id, "W/\"\r\n1\x00\""); err != nil {
			t.Fatal(err)
		}
		last := server.Requests()[len(server.Requests())-1]
		if last.Header.Get("X-Injected") != "" || last.Header.Get("Authorization") != "Bearer token-1X-Injected: 1" || last.Header.Get("If-Match") != `W/"1"` {
			t.Errorf("headers %v", last.Header)
		}
		plain, err := NewClient("http://graph.example.org/v1.0/", func(context.Context) (model.Secret, error) { return model.NewSecret("t"), nil },
			func(context.Context, model.Secret) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		if _, err := plain.Folders(ctx); !errors.Is(err, ErrPlainRefused) {
			t.Errorf("plain HTTP off loopback: %v", err)
		}

		// A next link off the host is refused and never asked; pages are followed; a listing stops at
		// its page cap, and at a link it gave before.
		off, offClient, _ := withGraph(t)
		off.Put(jsonOf(t, map[string]any{"displayName": "A"}), "")
		off.NextLinkTo("localhost")
		if _, err := offClient.Contacts(ctx, DefaultFolder); !errors.Is(err, ErrOffHost) || len(off.Requests()) != 1 {
			t.Errorf("off the host: %v, %d requests", err, len(off.Requests()))
		}
		paged, pagedClient, _ := withGraph(t)
		for i := range 5 {
			paged.Put(jsonOf(t, map[string]any{"displayName": fmt.Sprintf("P%d", i)}), "")
		}
		paged.SetPageSize(2)
		found, err := pagedClient.Contacts(ctx, DefaultFolder)
		var names []string
		for _, c := range found {
			names = append(names, c.Fields.DisplayName)
		}
		if err != nil || strings.Join(names, ",") != "P0,P1,P2,P3,P4" {
			t.Fatalf("pages: %v, %v", names, err)
		}
		endless, endlessClient, _ := withGraph(t)
		endlessClient.MaxPages = 3
		endless.EndlessPages()
		if _, err := endlessClient.Contacts(ctx, DefaultFolder); !errors.Is(err, ErrTooLarge) || len(endless.Requests()) != 3 {
			t.Errorf("page cap: %v, %d requests", err, len(endless.Requests()))
		}
		loop, loopClient, _ := withGraph(t)
		loop.Put(jsonOf(t, map[string]any{"displayName": "A"}), "")
		loop.LoopNextLink()
		if _, err := loopClient.Contacts(ctx, DefaultFolder); !errors.Is(err, ErrLoop) || len(loop.Requests()) > 3 {
			t.Errorf("a loop: %v, %d requests", err, len(loop.Requests()))
		}

		// A listing past its total cap, and an answer past its own, are too large.
		note := strings.Repeat("x", 1<<10)
		listing, listingClient, _ := withGraph(t)
		listingClient.Limits = Limits{Listing: 5 << 10}
		for range 10 {
			listing.Put(jsonOf(t, map[string]any{"personalNotes": note}), "")
		}
		listing.SetPageSize(2)
		if _, err := listingClient.Contacts(ctx, DefaultFolder); !errors.Is(err, ErrTooLarge) || len(listing.Requests()) > 4 {
			t.Errorf("listing cap: %v, %d requests", err, len(listing.Requests()))
		}
		answer, answerClient, _ := withGraph(t)
		answerClient.Limits = Limits{Answer: 4 << 10}
		for range 5 {
			answer.Put(jsonOf(t, map[string]any{"personalNotes": note}), "")
		}
		if _, err := answerClient.Contacts(ctx, DefaultFolder); !errors.Is(err, ErrTooLarge) {
			t.Errorf("answer cap: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a refused token is renewed once, and every failure is told by its kind", func(t *testing.T) {
		server, client, r := withGraph(t)
		server.SetAcceptedTokens([]string{"token-2"})
		if _, err := client.Folders(ctx); err != nil || r.Count() != 1 {
			t.Fatalf("one renewal: %v, %d", err, r.Count())
		}
		server.SetAcceptedTokens([]string{})
		if _, err := client.Folders(ctx); !errors.Is(err, ErrUnauthorized) || r.Count() != 2 {
			t.Errorf("then fails: %v, %d renewals", err, r.Count())
		}
		// An edit that meets a 429 and then a 401 still reaches Graph: the throttle is waited out, the
		// token renewed once, and the edit sent again.
		edited, editor, renewed, paused := withGraphWaits(t)
		id := edited.Put(jsonOf(t, map[string]any{"displayName": "Gus"}), "")
		edited.FailNext(429)
		edited.FailNext(401)
		if _, err := editor.Update(ctx, id, ContactFields{DisplayName: "Gus Ek"}, ""); err != nil || renewed.Count() != 1 || len(paused.all()) == 0 {
			t.Fatalf("edit after a 429 and a 401: %v, %d renewals, waits %v", err, renewed.Count(), paused.all())
		}
		if got, err := editor.Contacts(ctx, DefaultFolder); err != nil || len(got) != 1 || got[0].Fields.DisplayName != "Gus Ek" {
			t.Errorf("the edit did not reach Graph: %+v (%v)", got, err)
		}
		// A renewal that declines ends it; the token function's own error comes through unsent.
		asked := 0
		declining, err := NewClient(server.URL, func(context.Context) (model.Secret, error) { asked++; return model.NewSecret("t"), nil },
			func(context.Context, model.Secret) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		before := len(server.Requests())
		if _, err := declining.Folders(ctx); !errors.Is(err, ErrUnauthorized) || asked != 1 || len(server.Requests()) != before+1 {
			t.Errorf("declined: %v, asked %d", err, asked)
		}
		needsSignIn := errors.New("needs sign-in")
		broken, err := NewClient(server.URL, func(context.Context) (model.Secret, error) { return model.Secret{}, needsSignIn },
			func(context.Context, model.Secret) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		before = len(server.Requests())
		if _, err := broken.Folders(ctx); !errors.Is(err, needsSignIn) || !isKind(err, KindToken) || len(server.Requests()) != before {
			t.Errorf("token error: %v", err)
		}
		for _, c := range []struct {
			status int
			want   error
		}{{404, ErrNotFound}, {412, ErrPreconditionFailed}, {429, ErrThrottled}, {503, ErrThrottled}, {500, &Error{Kind: KindStatus, Status: 500}},
			{400, &Error{Kind: KindStatus, Status: 400}}, {403, ErrForbidden}, {409, ErrConflict}} {
			s, cl, _ := withGraph(t)
			cl.HTTP = &http.Client{} // a throttle as the client sees it when its HTTP client did not wait it out
			s.FailNext(c.status)
			if _, err := cl.Folders(ctx); !errors.Is(err, c.want) {
				t.Errorf("%d: %v", c.status, err)
			}
		}
		if (&Error{Kind: KindStatus, Status: 500}).Is(&Error{Kind: KindStatus, Status: 400}) {
			t.Error("one status matched another")
		}
		drop, dropClient, _ := withGraph(t)
		drop.DropAnswerOfNextPost()
		var e *Error
		if _, err := dropClient.Create(ctx, ContactFields{DisplayName: "x"}, contactCreateID, DefaultFolder); !errors.As(err, &e) || e.Kind != KindNet {
			t.Errorf("dropped: %v", err)
		}
		// No error names the token, an id's query or the server's text, an id that is a dot or holds a
		// slash is refused before a URL is made, and a call ended before it was sent was not done.
		leaky, leakyClient, lr := withGraph(t)
		lr.setToken("secret-token-value")
		leaky.FailNext(400)
		_, _, err = leakyClient.Contact(ctx, "the-id?$filter=secret")
		if err == nil {
			t.Fatal("no error")
		}
		for _, s := range []string{"secret-token-value", "filter", "the-id"} {
			if strings.Contains(err.Error(), s) || strings.Contains(fmt.Sprintf("%#v", err), s) {
				t.Errorf("%q in %v", s, err)
			}
		}
		for _, id := range []string{".", "..", "a/b", "../me"} {
			if _, _, err := client.Contact(ctx, id); !errors.Is(err, ErrMalformed) {
				t.Errorf("contact %q: %v", id, err)
			}
			if _, _, err := client.Event(ctx, id); !errors.Is(err, ErrMalformed) {
				t.Errorf("event %q: %v", id, err)
			}
		}
		if _, err := client.url("me/contactFolders/../messages"); !errors.Is(err, ErrMalformed) {
			t.Errorf("a dot segment in a path: %v", err)
		}
		req, err := http.NewRequest(http.MethodPost, "https://graph.example.org/v1.0/me/sendMail", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cappedFetch(ctx, &http.Client{Transport: notSent{}}, req, 1<<10); !errors.As(err, &e) || e.Kind != KindThrottled || MayHaveBeenDone(err) {
			t.Errorf("a call never sent: %v", err)
		}
		for _, data := range arbitraryJSON(200, []string{`{"value":[`, `{"id":`, `"x"`, "1", "null", "[", "]", "{", "}", ",", ":", `"@odata.etag"`, `"emailAddresses"`, `"homeAddress"`, "true", `"\u0000"`}) {
			_, _, _ = contactPage(data)
			_, _ = parseContact(data)
		}
		// A redirect is not followed with the token; a certificate or a name is the setup's.
		srv, reached := redirecting(t)
		redirected, err := NewClient(srv.URL+"/v1.0/", func(context.Context) (model.Secret, error) { return model.NewSecret("token"), nil }, nil)
		if err != nil {
			t.Fatal(err)
		}
		redirected.HTTP = &http.Client{}
		if _, err := redirected.Calendars(ctx); err == nil || reached.Load() != 0 {
			t.Errorf("a redirect: %v, followed %d", err, reached.Load())
		}
	}) {
		return
	}

	if !t.Run("mail folders are walked, cut at their cap, and written", func(t *testing.T) {
		server, client, _ := withMail(t)
		inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
		sent := server.AddMailFolder(graphserver.MailFolder{Name: "Sent Items", WellKnown: "sentitems"})
		projects := server.AddMailFolder(graphserver.MailFolder{Name: "Projects"})
		alpha := server.AddMailFolder(graphserver.MailFolder{Name: "Alpha", Parent: projects})
		deep := server.AddMailFolder(graphserver.MailFolder{Name: "Archive", Parent: alpha})
		under := server.AddMailFolder(graphserver.MailFolder{Name: "Receipts", Parent: inbox})
		folders, err := client.MailFolders(ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := []MailFolder{{ID: inbox, DisplayName: "Inbox", WellKnown: "inbox"}, {ID: sent, DisplayName: "Sent Items", WellKnown: "sentitems"},
			{ID: projects, DisplayName: "Projects"}, {ID: alpha, ParentID: projects, DisplayName: "Alpha"}, {ID: deep, ParentID: alpha, DisplayName: "Archive"},
			{ID: under, ParentID: inbox, DisplayName: "Receipts"}}
		byID := func(a, b MailFolder) int { return strings.Compare(a.ID, b.ID) }
		slices.SortFunc(folders, byID)
		slices.SortFunc(want, byID)
		// A folder named like a well-known one is not it, and a well-known folder Graph lacks is absent.
		if !slices.Equal(folders, want) {
			t.Fatalf("got %+v\nwant %+v", folders, want)
		}
		lastRequest(t, server, "mailFolders/archive")

		capped, cappedClient, _ := withMail(t)
		cappedClient.Limits = Limits{Folders: 3}
		for i := range 8 {
			capped.AddMailFolder(graphserver.MailFolder{Name: fmt.Sprintf("F%d", i)})
		}
		if got, err := cappedClient.MailFolders(ctx); err != nil || len(got) != 3 {
			t.Errorf("folder cap: %d, %v", len(got), err)
		}
		chain, chainClient, _ := withMail(t)
		parent := ""
		for i := range maxFolderDepth + 3 {
			parent = chain.AddMailFolder(graphserver.MailFolder{Name: fmt.Sprintf("D%d", i), Parent: parent})
		}
		if got, err := chainClient.MailFolders(ctx); err != nil || len(got) > maxFolderDepth+1 || len(got) == 0 {
			t.Errorf("a chain: %d, %v", len(got), err)
		}

		// A folder is made, renamed, moved, hidden, listed from the top and deleted for good.
		hidden, err := client.CreateMailFolder(ctx, "", "Outwright Vault", true)
		if err != nil || hidden.ID == "" {
			t.Fatalf("hidden: %+v, %v", hidden, err)
		}
		if listed, _ := client.MailFolders(ctx); slices.ContainsFunc(listed, func(f MailFolder) bool { return f.ID == hidden.ID }) {
			t.Error("a hidden folder is listed")
		}
		top := func() []string {
			list, err := client.TopFolderMessages(ctx, func(string) bool { return true })
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, f := range list {
				out = append(out, f.Name)
			}
			slices.Sort(out)
			return out
		}
		if got := top(); !slices.Contains(got, "Outwright Vault") {
			t.Errorf("top folders with hidden %v", got)
		}
		id, err := client.PostMIME(ctx, hidden.ID, plainMIME)
		if err != nil || id == "" {
			t.Fatalf("posted: %q, %v", id, err)
		}
		if got, err := client.MailMIME(ctx, id, 1<<20); err != nil || !bytes.Equal(got, plainMIME) {
			t.Errorf("read back %q, %v", got, err)
		}
		made, err := client.CreateMailFolder(ctx, projects, "Beta", false)
		if err != nil || made.ParentID != projects || made.DisplayName != "Beta" {
			t.Fatalf("child: %+v, %v", made, err)
		}
		if err := client.RenameMailFolder(ctx, made.ID, "Gamma"); err != nil {
			t.Fatal(err)
		}
		if err := client.MoveMailFolder(ctx, made.ID, ""); err != nil {
			t.Fatal(err)
		}
		if listed, _ := client.MailFolders(ctx); !slices.Contains(listed, MailFolder{ID: made.ID, DisplayName: "Gamma"}) {
			t.Errorf("renamed and moved to the top: %+v", listed)
		}
		if _, err := client.CreateMailFolder(ctx, "", "Projects", false); !errors.Is(err, ErrConflict) {
			t.Errorf("a name taken: %v", err)
		}
		server.AddMailFolder(graphserver.MailFolder{Name: "Deleted Items", WellKnown: "deleteditems"})
		if err := client.DeleteMailFolder(ctx, projects); err != nil {
			t.Fatal(err)
		}
		listed, _ := client.MailFolders(ctx)
		for _, f := range listed {
			if f.ID == projects || f.ID == alpha || f.ID == deep {
				t.Errorf("still there: %+v", f)
			}
		}
		graphCallsAskImmutableIDs(t, server)
	}) {
		return
	}

	if !t.Run("delta pages, expired links, headers in batches, and a throttle waited out", func(t *testing.T) {
		server, client, w := withMail(t)
		inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
		for i := range 5 {
			server.PutMail(inbox, mailOn(fmt.Sprintf("m%d", i), day.Add(time.Duration(i)*time.Hour)))
		}
		server.PutMail(inbox, mailOn("old", day.AddDate(0, 0, -100)))
		server.SetMailPageSize(2)
		seen := map[string]bool{}
		link := ""
		var first MailDelta
		for page := 0; ; page++ {
			if page > 5 {
				t.Fatal("no delta link")
			}
			delta, err := client.MailDeltaPage(ctx, inbox, day.AddDate(0, 0, -90), link)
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
				first = delta
				break
			}
			link = delta.Next
		}
		if len(seen) != 5 {
			t.Errorf("%d messages", len(seen))
		}
		// From the delta link: changes and removals.
		var read, gone string
		for id := range seen {
			if read == "" {
				read = id
			} else if gone == "" {
				gone = id
			}
		}
		server.SetMailPageSize(200)
		server.MarkMail(read, true, true)
		server.RemoveMail(gone)
		added := server.PutMail(inbox, mailOn("new", day.Add(10*time.Hour)))
		next, err := client.MailDeltaPage(ctx, inbox, time.Time{}, first.Delta)
		if err != nil {
			t.Fatal(err)
		}
		changed := map[string]MailMessage{}
		for _, m := range next.Changed {
			changed[m.ID] = m
		}
		if len(changed) != 2 || !changed[read].IsRead || !changed[read].Flagged || changed[added].Subject != "new" || !slices.Equal(next.Removed, []string{gone}) || next.Delta == "" {
			t.Errorf("changed %+v, removed %v, delta %q", next.Changed, next.Removed, next.Delta)
		}
		for _, f := range []graphserver.Failure{{Status: 410}, {Status: 400, Code: "SyncStateNotFound"}} {
			server.FailNextWith(f)
			if _, err := client.MailDeltaPage(ctx, inbox, day, first.Delta); !errors.Is(err, ErrDeltaExpired) {
				t.Errorf("%+v: got %v", f, err)
			}
		}
		server.FailNextWith(graphserver.Failure{Status: 400, Code: "BadRequest"})
		if _, err := client.MailDeltaPage(ctx, inbox, day, first.Delta); err == nil || errors.Is(err, ErrDeltaExpired) {
			t.Errorf("another 400: %v", err)
		}
		// The error code is read and capped.
		some := server.PutMail(inbox, mailOn("some", day))
		server.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
		var e *Error
		if _, err := client.MailMIME(ctx, some, 1<<20); !errors.As(err, &e) || e.Code != "ErrorAccessDenied" || !errors.Is(err, ErrForbidden) {
			t.Errorf("code: %#v", err)
		}
		for _, code := range []string{strings.Repeat("X", 200), "Bad\r\nCode", "Код"} {
			server.FailNextWith(graphserver.Failure{Status: 400, Code: code})
			if _, err := client.MailMIME(ctx, some, 1<<20); !errors.As(err, &e) || len(e.Code) > maxErrorCode || strings.ContainsAny(e.Code, "\r\n") || e.Code == code {
				t.Errorf("code %.20q read as %.40q", code, e.Code)
			}
		}

		// Headers go in batches of twenty with Prefer in each, cleaned of line breaks.
		var ids []string
		for i := range 21 {
			ids = append(ids, server.PutMail(inbox, mailOn(fmt.Sprintf("b%d", i), day)))
		}
		before := len(batchBodies(t, server))
		headers, err := client.MailHeaders(ctx, ids)
		if err != nil || len(headers) != 21 || !bytes.Contains(headers[ids[7]], []byte("Subject: b7")) {
			t.Fatalf("%d headers, %v", len(headers), err)
		}
		batches := batchBodies(t, server)[before:]
		if len(batches) != 2 {
			t.Fatalf("%d batches", len(batches))
		}
		for _, subs := range batches {
			if len(subs) > 20 {
				t.Errorf("%d in one batch", len(subs))
			}
			for _, sub := range subs {
				h, _ := sub["headers"].(map[string]any)
				if prefer, _ := h["Prefer"].(string); !strings.Contains(prefer, `IdType="ImmutableId"`) {
					t.Errorf("sub-request without immutable ids: %v", sub)
				}
			}
		}
		odd := mailOn("x", day)
		odd.Headers = [][2]string{{"Subject", "hi\r\nBcc: evil@example.org"}, {"X-Nul", "a\x00b"}, {"Bad\r\nName", "v"}}
		oddID := server.PutMail(inbox, odd)
		bare := mailOn("draft", day)
		bare.Headers = nil
		bareID := server.PutMail(inbox, bare)
		got, err := client.MailHeaders(ctx, []string{oddID, bareID})
		if err != nil || bytes.ContainsRune(got[oddID], 0) {
			t.Fatalf("odd headers: %v", err)
		}
		lines := strings.Split(strings.TrimSuffix(string(got[oddID]), "\r\n"), "\r\n")
		for _, line := range lines {
			if strings.HasPrefix(line, "Bcc:") {
				t.Errorf("injected line %q", line)
			}
		}
		if _, ok := got[bareID]; ok || len(lines) > 3 {
			t.Errorf("a message without headers has some, or %d lines from three headers", len(lines))
		}

		// A throttled sub-request is retried once its Retry-After is waited out, and waited for longer
		// each time with none; past the tries it is throttled; a waiting call ends with its context.
		three := ids[:3]
		server.ThrottleBatch(2, "3600")
		if h, err := client.MailHeaders(ctx, three); err != nil || len(h) != 3 || !slices.Equal(w.all(), []time.Duration{time.Hour}) {
			t.Fatalf("throttled: %d, %v, waited %v", len(h), err, w.all())
		}
		server.ThrottleBatch(3, "")
		waited := len(w.all())
		if h, err := client.MailHeaders(ctx, three[:1]); err != nil || len(h) != 1 {
			t.Fatalf("throttled with none: %d, %v", len(h), err)
		}
		if got := w.all()[waited:]; len(got) != 3 || got[2] <= got[0] {
			t.Errorf("waited %v, want three waits, the last longer than the first", got)
		}
		server.ThrottleBatch(3*(retry.Tries+1), "1")
		if _, err := client.MailHeaders(ctx, three); !errors.As(err, &e) || e.Kind != KindThrottled {
			t.Errorf("throttled past the tries: %v", err)
		}
		fresh, freshClient, _ := withMail(t)
		freshInbox := fresh.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
		one := []string{fresh.PutMail(freshInbox, mailOn("a", day))}
		cancelled, cancel := context.WithCancel(ctx)
		freshClient.waits.After = func(time.Duration, func()) func() bool {
			cancel()
			return func() bool { return true }
		}
		fresh.ThrottleBatch(1, "3600")
		if _, err := freshClient.MailHeaders(cancelled, one); !errors.As(err, &e) || e.Kind != KindNet || !errors.Is(err, context.Canceled) {
			t.Errorf("waiting out a throttle ends with its context: %v", err)
		}
	}) {
		return
	}

	if !t.Run("messages are read, listed, searched, changed and moved", func(t *testing.T) {
		server, client, _ := withMail(t)
		inbox := server.AddMailFolder(graphserver.MailFolder{Name: "Inbox", WellKnown: "inbox"})
		archive := server.AddMailFolder(graphserver.MailFolder{Name: "Archive", WellKnown: "archive"})
		other := server.AddMailFolder(graphserver.MailFolder{Name: "Other"})
		for i := range 7 {
			server.PutMail(inbox, mailOn(fmt.Sprintf("d%d", i), day.AddDate(0, 0, -i)))
		}
		held := server.PutMail(inbox, mailOn("held", day.AddDate(0, 0, -20)))
		gone := server.PutMail(inbox, mailOn("gone", day.AddDate(0, 0, -21)))
		server.MarkMail(held, true, false)
		server.RemoveMail(gone)
		found, missing, err := client.MailState(ctx, []string{held, gone, "never-was"})
		if err != nil || len(found) != 1 || !found[held].IsRead || found[held].Flagged || found[held].FolderID != inbox {
			t.Fatalf("state %+v, %v", found, err)
		}
		slices.Sort(missing)
		if wantMissing := []string{gone, "never-was"}; !slices.Equal(missing, func() []string { slices.Sort(wantMissing); return wantMissing }()) {
			t.Errorf("missing %v", missing)
		}
		big := mailOn("big", day)
		big.MIME = bytes.Repeat([]byte("a"), 1000)
		bigID := server.PutMail(other, big)
		if _, err := client.MailMIME(ctx, bigID, 100); !errors.Is(err, ErrTooLarge) {
			t.Errorf("past the limit: %v", err)
		}
		if got, err := client.MailMIME(ctx, bigID, 2000); err != nil || !bytes.Equal(got, big.MIME) {
			t.Errorf("%d bytes, %v", len(got), err)
		}

		subjects := func(list []MailMessage) []string {
			var out []string
			for _, m := range list {
				out = append(out, m.Subject)
			}
			return out
		}
		older, err := olderMail(client, inbox, day.AddDate(0, 0, -2), false, 2)
		if err != nil || !slices.Equal(subjects(older), []string{"d3", "d4"}) {
			t.Errorf("older: %v, %v", subjects(older), err)
		}
		older, err = olderMail(client, inbox, day.AddDate(0, 0, -1), true, 2)
		if err != nil || !slices.Equal(subjects(older), []string{"d1", "d2"}) {
			t.Errorf("older, inclusive: %v, %v", subjects(older), err)
		}
		var filters []string
		for _, r := range server.Requests() {
			if u, err := url.Parse(r.Path); err == nil && strings.HasSuffix(u.Path, "/messages") {
				filters = append(filters, u.Query().Get("$filter"))
			}
		}
		if wantFilter := "receivedDateTime le " + day.AddDate(0, 0, -1).UTC().Format("2006-01-02T15:04:05Z"); !slices.Contains(filters, wantFilter) {
			t.Errorf("filters %q, want %q", filters, wantFilter)
		}
		var pages [][]string
		ended, err := client.MailOlder(ctx, inbox, day, true, 3, func(page []MailMessage) (bool, error) {
			pages = append(pages, subjects(page))
			return true, nil
		})
		if err != nil || !ended || len(pages) < 3 {
			t.Errorf("paging past top: ended %v, %d pages, %v", ended, len(pages), err)
		}
		if stopped, err := client.MailOlder(ctx, inbox, day, true, 3, func([]MailMessage) (bool, error) { return false, nil }); err != nil || stopped {
			t.Errorf("stopped at the first page: %v, %v", stopped, err)
		}
		server.PutMail(inbox, mailOn("quarterly plan", day))
		server.PutMail(other, mailOn("plan b", day))
		if list, err := client.MailSearch(ctx, inbox, `subject:"plan"`, 10); err != nil || len(list) != 1 || list[0].Subject != "quarterly plan" {
			t.Errorf("search: %+v, %v", list, err)
		}
		quoted := mailOn("it's", day)
		quoted.InternetMessageID = "<it's@example.org>"
		want := server.PutMail(archive, quoted)
		server.PutMail(other, quoted)
		if list, err := client.MailWithMessageID(ctx, archive, "<it's@example.org>"); err != nil || !slices.Equal(list, []string{want}) {
			t.Errorf("by message id: %v, %v", list, err)
		}
		if list, err := client.MailWithMessageID(ctx, archive, "<nowhere@example.org>"); err != nil || len(list) != 0 {
			t.Errorf("none: %v, %v", list, err)
		}

		// Read and flag, translated ids, move, delete, report: each asks immutable ids.
		id := server.PutMail(inbox, mailOn("a", day))
		state := func() MailMessage {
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
		_ = client.SetRead(ctx, id, false)
		_ = client.SetFlagged(ctx, id, false)
		if m := state(); m.IsRead || m.Flagged {
			t.Errorf("after clearing: %+v", m)
		}
		if err := client.SetRead(ctx, "never-was", true); !errors.Is(err, ErrNotFound) {
			t.Errorf("a message Graph lacks: %v", err)
		}
		to, err := client.ImmutableIDs(ctx, []string{graphserver.RegularID(id), graphserver.RegularID(gone), id})
		if err != nil || !maps.Equal(to, map[string]string{graphserver.RegularID(id): id, id: id}) {
			t.Errorf("translated %v, %v", to, err)
		}
		server.FailNextWith(graphserver.Failure{Status: 500})
		if to, err := client.ImmutableIDs(ctx, []string{graphserver.RegularID(id)}); err == nil {
			t.Errorf("a failed translation answered %v", to)
		}
		moved, err := client.MoveMessage(ctx, id, archive)
		if st, _, serr := client.MailState(ctx, []string{moved}); err != nil || serr != nil || st[moved].FolderID != archive {
			t.Errorf("moved: %v %v %+v", err, serr, st)
		}
		if _, err := client.MoveMessage(ctx, moved, "no-such-folder"); !errors.Is(err, ErrNotFound) {
			t.Errorf("to a folder Graph lacks: %v", err)
		}
		for _, action := range []string{"junk", "phish", "notJunk"} {
			if err := client.ReportMessage(ctx, moved, action); err != nil {
				t.Fatal(err)
			}
		}
		if got := server.MailReports(); len(got) != 3 || got[0] != (graphserver.MailReport{ID: moved, Action: "junk"}) {
			t.Fatalf("reports %+v", got)
		}
		server.RefuseNextReport(403)
		if err := client.ReportMessage(ctx, moved, "junk"); !errors.Is(err, ErrForbidden) {
			t.Errorf("a refusal: %v", err)
		}
		if err := client.DeleteMessage(ctx, moved); err != nil {
			t.Fatal(err)
		}
		if _, held := server.HeldMail(moved); held {
			t.Error("still held")
		}
		graphCallsAskImmutableIDs(t, server)
	}) {
		return
	}

	if !t.Run("a message is sent, saved as a draft, and large attachments are uploaded in pieces", func(t *testing.T) {
		server, client := withUploads(t)
		drafts := server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
		server.AddMailFolder(graphserver.MailFolder{Name: "Sent Items", WellKnown: "sentitems"})
		client.Limits = Limits{UploadThreshold: 4 << 10, UploadChunk: 4 << 10}
		if err := client.SendMIME(ctx, plainMIME); err != nil {
			t.Fatal(err)
		}
		if sent := server.Sent(); len(sent) != 1 || !bytes.Equal(sent[0].MIME, plainMIME) {
			t.Fatalf("sent %+v", sent)
		}
		if r := lastRequest(t, server, "/me/sendMail"); r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") {
			t.Errorf("%s with %q", r.Method, r.Header.Get("Content-Type"))
		}
		draft, err := client.SaveDraftMIME(ctx, plainMIME)
		if err != nil {
			t.Fatal(err)
		}
		if st, _, err := client.MailState(ctx, []string{draft}); err != nil || st[draft].FolderID != drafts {
			t.Errorf("draft state %+v, %v", st, err)
		}
		over := bytes.Repeat([]byte("a"), graphMIMELimit/4*3+1)
		requests := len(server.Requests())
		if err := client.SendMIME(ctx, over); !errors.Is(err, ErrTooLargeForMIME) {
			t.Errorf("send: %v", err)
		}
		if _, err := client.SaveDraftMIME(ctx, over); !errors.Is(err, ErrTooLargeForMIME) || len(server.Requests()) != requests {
			t.Errorf("draft: %v, %d requests", err, len(server.Requests())-requests)
		}

		parts := largeDraft(1000, 10<<10)
		id, err := client.CreateDraftParts(ctx, parts)
		if err != nil {
			t.Fatal(err)
		}
		m, held := server.HeldMail(id)
		if !held || m.Subject != "big" || !slices.Equal(m.To, []string{"bo@example.org"}) || !slices.Equal(m.Bcc, []string{"hidden@example.org"}) || len(m.Attachments) != 2 {
			t.Fatalf("draft %+v", m)
		}
		for _, want := range parts.Attachments {
			i := slices.IndexFunc(m.Attachments, func(a graphserver.MailAttachment) bool { return a.Name == want.Name })
			if i < 0 || !bytes.Equal(m.Attachments[i].Data, want.Data) {
				t.Errorf("%s did not arrive whole", want.Name)
			}
		}
		uploads := 0
		for _, r := range server.Requests() {
			upload := strings.HasPrefix(r.Path, "/upload/")
			if upload {
				uploads++
				if len(r.Body) > 4<<10 {
					t.Errorf("a piece of %d bytes", len(r.Body))
				}
			}
			if bearer := r.Header.Get("Authorization") != ""; upload && bearer {
				t.Errorf("%s carries a bearer token", r.Path)
			}
		}
		if uploads != 3 {
			t.Errorf("%d pieces uploaded, want 3", uploads)
		}
		if err := client.SendDraft(ctx, id); err != nil {
			t.Fatal(err)
		}
		if sent := server.Sent(); len(sent) != 2 || sent[1].Message.Subject != "big" || len(sent[1].Message.Attachments) != 2 {
			t.Fatalf("sent %+v", sent)
		}
		if found, missing, err := client.MailState(ctx, []string{id}); err != nil || len(found) != 0 || !slices.Equal(missing, []string{id}) {
			t.Errorf("state after sending %+v, missing %q, %v", found, missing, err)
		}
		graphCallsAskImmutableIDs(t, server)

		// An upload URL off Microsoft is refused and nothing is left behind; the host rules are exact.
		off, offClient, _ := withMail(t)
		offClient.Limits = Limits{UploadThreshold: 4 << 10, UploadChunk: 4 << 10}
		offDrafts := off.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
		if _, err := offClient.CreateDraftParts(ctx, largeDraft(10<<10)); !errors.Is(err, ErrOffHost) {
			t.Errorf("off host: %v", err)
		}
		for _, r := range off.Requests() {
			if strings.HasPrefix(r.Path, "/upload/") {
				t.Errorf("uploaded to %s", r.Path)
			}
		}
		if held, err := olderMail(offClient, offDrafts, day.AddDate(10, 0, 0), false, 10); err != nil || len(held) != 0 || len(off.Sent()) != 0 {
			t.Errorf("drafts left %+v, %v", held, err)
		}
		for _, link := range []string{"https://outlook.office.com/api/v2.0/x", "https://OUTLOOK.office365.com/x?y=1"} {
			if u, _ := url.Parse(link); !microsoftUpload(u) {
				t.Errorf("%s refused", link)
			}
		}
		for _, link := range []string{"http://outlook.office.com/x", "https://outlook.office.com.example.org/x", "https://evil.example.org/x",
			"https://user@outlook.office.com/x", "https://outlook.office.com:8443/x", "https://graph.microsoft.com/x"} {
			if u, _ := url.Parse(link); microsoftUpload(u) {
				t.Errorf("%s allowed", link)
			}
		}
	}) {
		return
	}

	if !t.Run("what a failed call may have done, and a cleanup of a stopped run", func(t *testing.T) {
		for _, c := range []struct {
			failure graphserver.Failure
			may     bool
		}{{graphserver.Failure{Status: 500}, true}, {graphserver.Failure{Status: 502}, true}, {graphserver.Failure{Status: 504}, true},
			{graphserver.Failure{Status: 503}, true}, {graphserver.Failure{Status: 503, RetryAfter: "1"}, true},
			{graphserver.Failure{Status: 429, RetryAfter: "1"}, false}, {graphserver.Failure{Status: 429}, false},
			{graphserver.Failure{Status: 400, Code: "ErrorInvalidRecipients"}, false}} {
			server, client, _ := withMail(t)
			client.HTTP = &http.Client{}
			server.FailNextWith(c.failure)
			err := client.SendMIME(ctx, []byte("From: me@example.org\r\nTo: bo@example.org\r\n\r\nHi"))
			if err == nil || MayHaveBeenDone(err) != c.may {
				t.Errorf("%+v: %v, may have been done %v", c.failure, err, MayHaveBeenDone(err))
			}
		}
		if !MayHaveBeenDone(&Error{Kind: KindNet}) {
			t.Error("a lost answer may have been done")
		}
		server, client, _ := withMail(t)
		drafts := server.AddMailFolder(graphserver.MailFolder{Name: "Drafts", WellKnown: "drafts"})
		id := server.PutMail(drafts, mailOn("half made", day))
		stopped, stop := context.WithCancel(ctx)
		stop()
		cleanup, cancel := ForCleanup(stopped)
		defer cancel()
		if at, ok := cleanup.Deadline(); !ok || at.After(time.Now().Add(CleanupLimit)) {
			t.Errorf("the cleanup may last until %v", at)
		}
		if err := client.DeleteMessage(cleanup, id); err != nil {
			t.Fatalf("the cleanup: %v", err)
		}
	}) {
		return
	}

	t.Run("automatic replies, rules, who I am and subscriptions", func(t *testing.T) {
		server, client, _ := withMail(t)
		start, end := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), time.Date(2027, 1, 7, 8, 0, 0, 0, time.UTC)
		in, out := "<p>Away</p>", "<p>Away, outside</p>"
		if err := client.SetAutomaticReplies(ctx, AutomaticRepliesPatch{Status: "scheduled", ExternalAudience: "all", InternalHTML: &in, ExternalHTML: &out, Start: start, End: end}); err != nil {
			t.Fatal(err)
		}
		got, err := client.AutomaticReplies(ctx)
		if err != nil || got.Status != "scheduled" || got.ExternalAudience != "all" || got.InternalHTML != in || got.ExternalHTML != out || !got.Start.Equal(start) || !got.End.Equal(end) {
			t.Fatalf("read back %+v (%v), %v", got, server.AutomaticReplies(), err)
		}
		if err := client.SetAutomaticReplies(ctx, AutomaticRepliesPatch{Status: "disabled"}); err != nil {
			t.Fatal(err)
		}
		if held := server.AutomaticReplies(); held["status"] != "disabled" || held["internalReplyMessage"] != in {
			t.Fatalf("a patch lost the messages: %v", held)
		}
		for zone, want := range map[string][2]time.Time{
			"Europe/Stockholm":        {time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)},
			"W. Europe Standard Time": {time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)},
		} {
			server.SetAutomaticReplies(map[string]any{"status": "scheduled",
				"scheduledStartDateTime": map[string]any{"dateTime": "2026-12-20T09:00:00.0000000", "timeZone": zone},
				"scheduledEndDateTime":   map[string]any{"dateTime": "2026-12-20T17:00:00.0000000", "timeZone": zone}})
			if got, err := client.AutomaticReplies(ctx); err != nil || !got.Start.Equal(want[0]) || !got.End.Equal(want[1]) {
				t.Errorf("%s: %v - %v, %v", zone, got.Start, got.End, err)
			}
		}
		server.DenyMailboxSettings()
		if _, err := client.AutomaticReplies(ctx); !errors.Is(err, ErrAccessDenied) {
			t.Errorf("replies denied: %v", err)
		}

		// A rule is made, listed, changed and deleted, and denied together.
		rule, err := client.CreateMessageRule(ctx, MessageRule{DisplayName: "Outwright blocked senders", Sequence: 1, FromAddresses: []string{"a@example.org"}, MoveToFolder: "junk-id", StopProcessingRules: true})
		if err != nil || rule.ID == "" {
			t.Fatalf("create: %+v, %v", rule, err)
		}
		if held := server.MessageRules(); len(held) != 1 || !slices.Equal(held[0].FromAddresses, []string{"a@example.org"}) || held[0].MoveToFolder != "junk-id" || !held[0].StopProcessingRules || !held[0].IsEnabled {
			t.Fatalf("the server holds %+v", held)
		}
		if list, err := client.MessageRules(ctx); err != nil || len(list) != 1 || list[0].ID != rule.ID || list[0].Sequence != 1 {
			t.Fatalf("list: %+v, %v", list, err)
		}
		rule.FromAddresses = []string{"a@example.org", "b@example.org"}
		if err := client.UpdateMessageRule(ctx, rule); err != nil || !slices.Equal(server.MessageRules()[0].FromAddresses, rule.FromAddresses) {
			t.Fatalf("update: %v", err)
		}
		if err := client.DeleteMessageRule(ctx, rule.ID); err != nil || len(server.MessageRules()) != 0 {
			t.Fatalf("delete: %v", err)
		}
		server.DenyRules()
		if _, err := client.MessageRules(ctx); !errors.Is(err, ErrAccessDenied) {
			t.Errorf("rules denied: %v", err)
		}
		if errors.Is(&Error{Kind: KindForbidden, Code: "ErrorQuotaExceeded"}, ErrAccessDenied) {
			t.Error("another 403 is taken for ErrorAccessDenied")
		}

		// Who I am.
		server.SetMe("anna@example.org", "SMTP:anna@example.org", "smtp:Info@example.org", "X500:/o=Org/cn=anna", "sip:anna@example.org")
		if got, err := client.MeAddresses(ctx); err != nil || !slices.Equal(got, []string{"anna@example.org", "Info@example.org"}) {
			t.Errorf("me: %v, %v", got, err)
		}
		server.SetMe("anna@example.org")
		if got, err := client.MeAddresses(ctx); err != nil || !slices.Equal(got, []string{"anna@example.org"}) {
			t.Errorf("me without proxy addresses: %v, %v", got, err)
		}
		server.FailNext(403)
		if _, err := client.MeAddresses(ctx); !errors.Is(err, ErrForbidden) {
			t.Errorf("me refused: %v", err)
		}
		meAddressesSeeds(t, func(b []byte) { checkMeAddresses(t, b) })

		// Subscriptions: created with the validation echoed, renewed, listed over pages, deleted.
		e := startEndpoint(t)
		const inboxResource = "me/mailFolders('inbox')/messages"
		asked := time.Now().Add(10_070 * time.Minute).Truncate(time.Second)
		made, err := createUntil(client, e.url(), inboxResource, asked)
		if err != nil || made.Resource != inboxResource || made.ChangeType != "created" || made.NotificationURL != e.url() || !made.Expires.Equal(asked) {
			t.Fatalf("made %+v, %v", made, err)
		}
		server.DeliverNewMail()
		e.mu.Lock()
		var note struct {
			Value []struct {
				ClientState    string `json:"clientState"`
				SubscriptionID string `json:"subscriptionId"`
			} `json:"value"`
		}
		if len(e.posts) != 1 || json.Unmarshal(e.posts[0], &note) != nil || len(note.Value) != 1 || note.Value[0].ClientState != "state-1" || note.Value[0].SubscriptionID != made.ID {
			t.Errorf("posts %q", e.posts)
		}
		e.mu.Unlock()
		if _, err := createUntil(client, e.url(), inboxResource, asked); !errors.Is(err, ErrConflict) {
			t.Errorf("a duplicate: %v", err)
		}
		later := time.Now().Add(10_000 * time.Minute)
		if expires, err := client.RenewSubscription(ctx, made.ID, later); err != nil || expires.Sub(later).Abs() > time.Second || server.Subscriptions()[0].Expires.Sub(later).Abs() > time.Second {
			t.Errorf("renewed %v, %v", expires, err)
		}
		server.SetPageSize(1)
		for _, r := range []string{"me/messages", "me/events"} {
			if _, err := createUntil(client, e.url(), r, asked); err != nil {
				t.Fatal(err)
			}
		}
		if list, err := client.Subscriptions(ctx); err != nil || len(list) != 3 {
			t.Errorf("listing: %d, %v", len(list), err)
		}
		if err := client.DeleteSubscription(ctx, made.ID); err != nil || len(server.Subscriptions()) != 2 {
			t.Errorf("delete: %v", err)
		}
		server.DropSubscriptions()
		if _, err := client.RenewSubscription(ctx, made.ID, later); !errors.Is(err, ErrNotFound) {
			t.Errorf("renew a missing one: %v", err)
		}
		if err := client.DeleteSubscription(ctx, made.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("delete a missing one: %v", err)
		}
		e.echo = false
		if _, err := createUntil(client, e.url(), "me/contacts", asked); !errors.Is(err, &Error{Kind: KindStatus, Status: 400}) {
			t.Errorf("an unechoed validation: %v", err)
		}
		server.RefuseSubscriptions(403)
		if _, err := createUntil(client, e.url(), "me/contacts", asked); !errors.Is(err, ErrForbidden) {
			t.Errorf("a forbidden create: %v", err)
		}
		before := len(server.Requests())
		if _, err := createUntil(client, "http://relay.example.org/v1/graph/c", inboxResource, asked); !errors.Is(err, ErrMalformed) || len(server.Requests()) != before {
			t.Errorf("plain off loopback: %v", err)
		}
		if s, err := subscriptionOf([]byte(`{"id":"s1","resource":"me/messages","changeType":"created","notificationUrl":"https://push.example.org/v1/graph/c","expirationDateTime":"2026-11-20T18:23:45.9356913Z"}`)); err != nil || s.Expires.Unix() != 1_795_199_025 {
			t.Errorf("seven-digit fractions: %v, %v", s.Expires, err)
		}
		subscriptionAnswerSeeds(t, func(b []byte) { checkSubscriptionAnswer(t, b) })
	})

	t.Run("what is past the MIME limit goes as a message's one file, uploaded in pieces", func(t *testing.T) {
		server, client := withUploads(t)
		client.Limits = Limits{UploadThreshold: 4 << 10, UploadChunk: 1 << 20}
		folder := server.AddMailFolder(graphserver.MailFolder{Name: "Large", Hidden: true})
		data := pseudoBytes(3_100_000)
		if _, err := client.PostMIME(ctx, folder, data); !errors.Is(err, ErrTooLargeForMIME) {
			t.Fatalf("as MIME: %v", err)
		}
		id, err := client.PostFile(ctx, folder, "large.bin", data)
		if err != nil || id == "" {
			t.Fatalf("posted: %q %v", id, err)
		}
		got, ok, err := client.MessageFile(ctx, id, "large.bin", len(data))
		if err != nil || !ok || !bytes.Equal(got, data) {
			t.Errorf("read back %d octets, %v %v", len(got), ok, err)
		}
		if _, _, err := client.MessageFile(ctx, id, "large.bin", len(data)-1); !errors.Is(err, ErrTooLarge) {
			t.Errorf("over the limit: %v", err)
		}
		plain, err := client.PostMIME(ctx, folder, plainMIME)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := client.MessageFile(ctx, plain, "large.bin", 1<<20); err != nil || ok {
			t.Errorf("in a message without it: %v %v", ok, err)
		}
		server.UploadsOn("elsewhere.example.org")
		client.uploadAllowed = nil
		if _, err := client.PostFile(ctx, folder, "large.bin", data); !errors.Is(err, ErrOffHost) {
			t.Errorf("an upload off Microsoft's hosts: %v", err)
		}
		if found, err := client.TopFolderMessages(ctx, func(name string) bool { return name == "Large" }); err != nil || len(found) != 1 || found[0].Total != 2 {
			t.Errorf("a message whose file did not go up is kept: %+v %v", found, err)
		}
	})

	t.Run("the top folders are listed with their messages' ids, the hidden ones too", func(t *testing.T) {
		server, client, _ := withMail(t)
		server.SetMailPageSize(2)
		server.AddMailFolder(graphserver.MailFolder{Name: "Deleted Items", WellKnown: "deleteditems"})
		want := []string{}
		var junk []string
		for i := range 4 {
			junk = append(junk, server.AddMailFolder(graphserver.MailFolder{Name: fmt.Sprintf("Junk %d", i)}))
			server.PutMail(junk[i], mailOn("junk", day))
			server.PutMail(junk[i], mailOn("junk", day))
			server.PutMail(junk[i], mailOn("junk", day))
		}
		hidden := server.AddMailFolder(graphserver.MailFolder{Name: "ov-link", Hidden: true})
		for range 3 {
			want = append(want, server.PutMail(hidden, mailOn("link", day)))
		}
		got, err := client.TopFolderMessages(ctx, func(name string) bool { return strings.HasPrefix(name, "ov-") })
		if err != nil || len(got) != 1 || got[0].ID != hidden || got[0].Name != "ov-link" {
			t.Fatalf("%+v %v", got, err)
		}
		slices.Sort(want)
		ids := slices.Sorted(slices.Values(got[0].Messages))
		if !slices.Equal(ids, want) || got[0].Total != 3 {
			t.Errorf("messages %v of %d, want %v", ids, got[0].Total, want)
		}
		for _, r := range server.Requests() {
			if slices.ContainsFunc(junk, func(id string) bool { return strings.Contains(r.Path, id+"/messages") }) {
				t.Errorf("a folder not asked for was paged: %s", r.Path)
			}
		}
		// What a server says it holds is bounded in all: past that, nothing is taken.
		was := maxTopMessages
		maxTopMessages = 2
		_, err = client.TopFolderMessages(ctx, func(name string) bool { return strings.HasPrefix(name, "ov-") })
		maxTopMessages = was
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("more messages than are taken: %v", err)
		}
		if err := client.TrashMailFolder(ctx, hidden); err != nil {
			t.Fatal(err)
		}
		if got, err := client.TopFolderMessages(ctx, func(name string) bool { return name == "ov-link" }); err != nil || len(got) != 0 {
			t.Errorf("after the delete: %+v %v", got, err)
		}
	})
}
