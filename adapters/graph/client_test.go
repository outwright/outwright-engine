// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/model"
)

func TestTheBearerTokenIsSent(t *testing.T) {
	server, client, _ := withGraph(t)
	if _, err := client.Folders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := server.Requests()[0].Header.Get("Authorization"); got != "Bearer token-1" {
		t.Errorf("authorization %q", got)
	}
}

// An ETag from the server and the token go into headers with CR, LF and NUL taken out.
func TestHeaderValuesCarryNoLineBreaks(t *testing.T) {
	server, client, r := withGraph(t)
	r.setToken("token-1\r\nX-Injected: 1")
	id := server.Put(jsonOf(t, fullContact()), "")
	if err := client.Delete(context.Background(), id, "W/\"\r\n1\x00\""); err != nil {
		t.Fatal(err)
	}
	all := server.Requests()
	last := all[len(all)-1]
	if last.Header.Get("X-Injected") != "" {
		t.Error("a header was injected")
	}
	if got := last.Header.Get("Authorization"); got != "Bearer token-1X-Injected: 1" {
		t.Errorf("authorization %q", got)
	}
	if got := last.Header.Get("If-Match"); got != `W/"1"` {
		t.Errorf("if-match %q", got)
	}
}

func TestPlainHTTPOnlyToLoopback(t *testing.T) {
	client, err := NewClient("http://graph.example.org/v1.0/",
		func(context.Context) (model.Secret, error) { return model.NewSecret("t"), nil },
		func(context.Context, model.Secret) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Folders(context.Background()); !errors.Is(err, ErrPlainRefused) {
		t.Errorf("got %v", err)
	}
}

// A next link differing only in its host (localhost, which reaches the fake too, against a
// 127.0.0.1 base) is refused, and never asked.
func TestANextLinkOffTheHostIsRefused(t *testing.T) {
	server, client, _ := withGraph(t)
	server.Put(jsonOf(t, map[string]any{"displayName": "A"}), "")
	server.NextLinkTo("localhost")
	if _, err := client.Contacts(context.Background(), DefaultFolder); !errors.Is(err, ErrOffHost) {
		t.Errorf("got %v", err)
	}
	if n := len(server.Requests()); n != 1 {
		t.Errorf("%d requests", n)
	}
}

func TestPagesStopAtTheCap(t *testing.T) {
	server, client, _ := withGraph(t)
	server.EndlessPages()
	if _, err := client.Contacts(context.Background(), DefaultFolder); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
	if n := len(server.Requests()); n != maxPages {
		t.Errorf("%d requests, want %d", n, maxPages)
	}
}

// A next link the listing gave before ends it at once, not at the page cap.
func TestALoopingNextLinkIsBounded(t *testing.T) {
	server, client, _ := withGraph(t)
	server.Put(jsonOf(t, map[string]any{"displayName": "A"}), "")
	server.LoopNextLink()
	if _, err := client.Contacts(context.Background(), DefaultFolder); !errors.Is(err, ErrLoop) {
		t.Errorf("got %v", err)
	}
	if n := len(server.Requests()); n > 3 {
		t.Errorf("%d requests for a loop", n)
	}
}

func TestPagesAreFollowed(t *testing.T) {
	server, client, _ := withGraph(t)
	for i := range 5 {
		server.Put(jsonOf(t, map[string]any{"displayName": fmt.Sprintf("P%d", i)}), "")
	}
	server.SetPageSize(2)
	found, err := client.Contacts(context.Background(), DefaultFolder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, c := range found {
		names = append(names, c.Fields.DisplayName)
	}
	if strings.Join(names, ",") != "P0,P1,P2,P3,P4" {
		t.Errorf("got %v", names)
	}
}

// Pages each under the answer cap still stop once the listing as a whole passes its cap.
func TestAListingStopsAtItsTotalCap(t *testing.T) {
	server, client, _ := withGraph(t)
	big := strings.Repeat("x", 1<<20)
	for range 40 {
		server.Put(jsonOf(t, map[string]any{"personalNotes": big}), "")
	}
	server.SetPageSize(2)
	if _, err := client.Contacts(context.Background(), DefaultFolder); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
	if n := len(server.Requests()); n > maxListing/(2<<20)+1 {
		t.Errorf("%d requests", n)
	}
}

func TestAnAnswerPastTheCapIsTooLarge(t *testing.T) {
	server, client, _ := withGraph(t)
	huge := strings.Repeat("x", 1<<20)
	for range 5 {
		server.Put(jsonOf(t, map[string]any{"personalNotes": huge}), "")
	}
	if _, err := client.Contacts(context.Background(), DefaultFolder); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestUnauthorizedRenewsOnceThenFails(t *testing.T) {
	server, client, r := withGraph(t)
	server.SetAcceptedTokens([]string{"token-2"})
	if _, err := client.Folders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.Count() != 1 {
		t.Errorf("%d renewals", r.Count())
	}
	server.SetAcceptedTokens([]string{})
	if _, err := client.Folders(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("got %v", err)
	}
	if r.Count() != 2 {
		t.Errorf("%d renewals", r.Count())
	}
}

// A renewal that says not to try again ends with the refusal, without asking for another token.
func TestARenewalThatDeclinesEndsTheRequest(t *testing.T) {
	server, _, _ := withGraph(t)
	server.SetAcceptedTokens([]string{})
	asked := 0
	client, err := NewClient(server.URL,
		func(context.Context) (model.Secret, error) { asked++; return model.NewSecret("t"), nil },
		func(context.Context, model.Secret) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Folders(context.Background()); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("got %v", err)
	}
	if asked != 1 || len(server.Requests()) != 1 {
		t.Errorf("asked %d, %d requests", asked, len(server.Requests()))
	}
}

// The token function's own error (the account needs signing in) comes through, and nothing is sent.
func TestATokenErrorComesThrough(t *testing.T) {
	server, _, _ := withGraph(t)
	needsSignIn := errors.New("needs sign-in")
	client, err := NewClient(server.URL,
		func(context.Context) (model.Secret, error) { return model.Secret{}, needsSignIn },
		func(context.Context, model.Secret) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Folders(context.Background()); !errors.Is(err, needsSignIn) || !isKind(err, KindToken) {
		t.Errorf("got %v", err)
	}
	if len(server.Requests()) != 0 {
		t.Error("a request went out without a token")
	}
}

func TestStatusCodesMap(t *testing.T) {
	cases := []struct {
		status    int
		want      error
		retryable bool
	}{
		{404, ErrNotFound, false}, {412, ErrPreconditionFailed, false}, {429, ErrThrottled, true},
		{503, ErrThrottled, true}, {500, &Error{Kind: KindStatus, Status: 500}, true},
		{400, &Error{Kind: KindStatus, Status: 400}, false}, {403, ErrForbidden, false}, {409, ErrConflict, false},
	}
	for _, c := range cases {
		server, client, _ := withGraph(t)
		// A 429 or 503 as the client sees it when its HTTP client did not wait it out.
		client.HTTP = &http.Client{}
		server.FailNext(c.status)
		_, err := client.Folders(context.Background())
		if !errors.Is(err, c.want) {
			t.Errorf("%d: got %v", c.status, err)
		}
		var e *Error
		if !errors.As(err, &e) || e.Retryable() != c.retryable {
			t.Errorf("%d: retryable %v", c.status, err)
		}
	}
	if (&Error{Kind: KindStatus, Status: 500}).Is(&Error{Kind: KindStatus, Status: 400}) {
		t.Error("one status matched another")
	}
}

func TestADroppedConnectionIsRetryable(t *testing.T) {
	server, client, _ := withGraph(t)
	server.DropAnswerOfNextPost()
	_, err := client.Create(context.Background(), ContactFields{DisplayName: "x"}, "6f1c2c8e-0b6a-4c52-9a6e-3d2f4f0e9b11", DefaultFolder)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindNet || !e.Retryable() {
		t.Errorf("got %v", err)
	}
}

// No error names the token, an id's query or the server's text.
func TestErrorsCarryNoSecrets(t *testing.T) {
	server, client, r := withGraph(t)
	r.setToken("secret-token-value")
	server.FailNext(400)
	_, _, err := client.Contact(context.Background(), "the-id?$filter=secret")
	if err == nil {
		t.Fatal("no error")
	}
	for _, s := range []string{"secret-token-value", "filter", "the-id"} {
		if strings.Contains(err.Error(), s) || strings.Contains(fmt.Sprintf("%#v", err), s) {
			t.Errorf("%q in %v", s, err)
		}
	}
}

func TestArbitraryBytesNeverCrashTheContactReader(t *testing.T) {
	for _, data := range arbitraryJSON(2000, []string{`{"value":[`, `{"id":`, `"x"`, "1", "null", "[", "]", "{", "}", ",", ":",
		`"@odata.etag"`, `"emailAddresses"`, `"homeAddress"`, "true", `"\u0000"`}) {
		_, _, _ = contactPage(data)
		_, _ = parseContact(data)
	}
}

// An id that is a dot segment or holds a slash would move the request to another path: refused
// before any URL is made.
func TestADotOrSlashIDIsRefused(t *testing.T) {
	_, client, _ := withGraph(t)
	for _, id := range []string{".", "..", "a/b", "../me"} {
		if _, _, err := client.Contact(context.Background(), id); !errors.Is(err, ErrMalformed) {
			t.Errorf("contact %q: %v", id, err)
		}
		if _, _, err := client.Event(context.Background(), id); !errors.Is(err, ErrMalformed) {
			t.Errorf("event %q: %v", id, err)
		}
	}
	if _, err := client.url("me/contactFolders/../messages"); !errors.Is(err, ErrMalformed) {
		t.Errorf("a dot segment in a path: %v", err)
	}
}

// arbitraryJSON is n answers: half random bytes, half random runs of JSON pieces.
func arbitraryJSON(n int, pieces []string) [][]byte {
	r := rand.New(rand.NewPCG(1, 2))
	out := make([][]byte, 0, n)
	for range n {
		if r.IntN(2) == 0 {
			b := make([]byte, r.IntN(64))
			for i := range b {
				b[i] = byte(r.UintN(256))
			}
			out = append(out, b)
			continue
		}
		var sb strings.Builder
		for range r.IntN(24) {
			sb.WriteString(pieces[r.IntN(len(pieces))])
		}
		out = append(out, []byte(sb.String()))
	}
	return out
}

// notSent is a transport whose every request ended waiting out its server's pause, unsent.
type notSent struct{}

func (notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.Canceled)
}

// A call that ended while it waited out its server's pause, before it was sent, was not carried
// out: a throttle, never a lost answer that may have been done (a send is not held as maybe sent).
func TestACallEndedBeforeItWasSentWasNotDone(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "https://graph.example.org/v1.0/me/sendMail", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cappedFetch(context.Background(), &http.Client{Transport: notSent{}}, req, 1<<10)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindThrottled || MayHaveBeenDone(err) {
		t.Fatalf("a call never sent: %v", err)
	}
}
