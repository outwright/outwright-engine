// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// pauses is a retry.Waits on a clock and timers the test runs by hand.
type pauses struct {
	*retry.Waits
	mu      sync.Mutex
	now     time.Time
	started []pauseTimer
	notes   []retry.Note
}

type pauseTimer struct {
	wait time.Duration
	does func()
}

func newPauses() *pauses {
	p := &pauses{now: time.Unix(1e9, 0)}
	p.Waits = &retry.Waits{
		Jitter: func(n int64) int64 { return n - 1 },
		Now: func() time.Time {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.now
		},
		After: func(d time.Duration, f func()) func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.started = append(p.started, pauseTimer{wait: d, does: f})
			return func() bool { return true }
		},
		Noted: func(n retry.Note) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.notes = append(p.notes, n)
		},
	}
	return p
}

// next is the next timer started; the test runs it out with runOut.
func (p *pauses) next(t testing.TB) pauseTimer {
	t.Helper()
	var got pauseTimer
	wait.Until(t, "a timer", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.started) == 0 {
			return false
		}
		got, p.started = p.started[0], p.started[1:]
		return true
	})
	return got
}

// runOut moves the clock on by the timer's wait and fires it.
func (p *pauses) runOut(tm pauseTimer) {
	p.mu.Lock()
	p.now = p.now.Add(tm.wait)
	p.mu.Unlock()
	tm.does()
}

func (p *pauses) noted() []retry.Note {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.notes)
}

// answering is a server that answers each request with the next of its statuses (the last one
// for every request after), and keeps what it was sent.
type answering struct {
	mu       sync.Mutex
	statuses []int
	headers  []http.Header
	bodies   []string
	server   *httptest.Server
}

func answer(t *testing.T, statuses []int, headers ...http.Header) *answering {
	t.Helper()
	a := &answering{statuses: statuses, headers: headers}
	a.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		n := len(a.bodies)
		a.bodies = append(a.bodies, string(body))
		status := a.statuses[min(n, len(a.statuses)-1)]
		var h http.Header
		if n < len(a.headers) {
			h = a.headers[n]
		}
		a.mu.Unlock()
		for k, v := range h {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "answer")
	}))
	t.Cleanup(a.server.Close)
	return a
}

func (a *answering) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.bodies)
}

func (a *answering) host(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(a.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

// do sends req with c in the background; its answer comes on the channel.
type done struct {
	resp *http.Response
	body string
	err  error
}

func do(c *http.Client, req *http.Request) <-chan done {
	ch := make(chan done, 1)
	go func() {
		resp, err := c.Do(req)
		var body []byte
		if err == nil {
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		ch <- done{resp, string(body), err}
	}()
	return ch
}

func get(t *testing.T, ctx context.Context, target string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// A server asking to wait (429) without saying how long is waited for 1 s, then 2 s, and the
// request goes again each time; its answer then is the one given back. Each ask is noted by the
// server and the method alone.
func TestA429IsWaitedOutAndTheRequestSentAgain(t *testing.T) {
	a := answer(t, []int{429, 429, 200})
	p := newPauses()
	c := New(Config{Dial: time.Second, Waits: p.Waits, Protocol: "jmap"})
	result := do(c, get(t, context.Background(), a.server.URL+"/path?secret=1"))
	first := p.next(t)
	p.runOut(first)
	second := p.next(t)
	p.runOut(second)
	got := wait.Recv(t, "the answer", result)
	if got.err != nil || got.resp.StatusCode != 200 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if first.wait != time.Second || second.wait != 2*time.Second {
		t.Errorf("waited %v and %v, want 1s and 2s", first.wait, second.wait)
	}
	if n := len(a.sent()); n != 3 {
		t.Errorf("sent %d times, want 3", n)
	}
	want := retry.Note{Protocol: "jmap", Server: a.host(t), Command: "GET", Code: "429", Pause: time.Second}
	if notes := p.noted(); len(notes) != 2 || notes[0] != want || notes[1].Pause != 2*time.Second {
		t.Errorf("noted %+v", notes)
	}
}

// A Retry-After is waited for as the server asks; a 503 is waited out as a 429 is.
func TestARetryAfterIsWaitedForAndA503IsWaitedOutToo(t *testing.T) {
	a := answer(t, []int{503, 200}, http.Header{"Retry-After": {"45"}})
	p := newPauses()
	result := do(New(Config{Waits: p.Waits}), get(t, context.Background(), a.server.URL))
	tm := p.next(t)
	p.runOut(tm)
	got := wait.Recv(t, "the answer", result)
	if got.err != nil || got.resp.StatusCode != 200 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if tm.wait != 45*time.Second {
		t.Errorf("waited %v, want 45s", tm.wait)
	}
	if notes := p.noted(); len(notes) != 1 || notes[0].Code != "503" {
		t.Errorf("noted %+v", notes)
	}
}

// A request with a body is sent again whole, when it can be read again.
func TestAPostIsSentAgainWithItsWholeBody(t *testing.T) {
	a := answer(t, []int{429, 200})
	p := newPauses()
	req, err := http.NewRequest(http.MethodPost, a.server.URL, strings.NewReader("the whole body"))
	if err != nil {
		t.Fatal(err)
	}
	result := do(New(Config{Waits: p.Waits}), req)
	p.runOut(p.next(t))
	if got := wait.Recv(t, "the answer", result); got.err != nil || got.resp.StatusCode != 200 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if sent := a.sent(); !slices.Equal(sent, []string{"the whole body", "the whole body"}) {
		t.Errorf("sent %q", sent)
	}
}

// A body that cannot be read again is not sent again: the 429 is the answer.
func TestABodyThatCannotBeReadAgainIsNotSentAgain(t *testing.T) {
	a := answer(t, []int{429, 200})
	p := newPauses()
	req, err := http.NewRequest(http.MethodPost, a.server.URL, io.NopCloser(strings.NewReader("once")))
	if err != nil {
		t.Fatal(err)
	}
	got := wait.Recv(t, "the answer", do(New(Config{Waits: p.Waits}), req))
	if got.err != nil || got.resp.StatusCode != 429 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if n := len(a.sent()); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
}

// A request whose context ends while it waits to be sent again has the server's 429 as its
// answer, body and all: what the server said (it did not take the request) is what the caller
// learns, never a lost answer.
func TestARequestWhoseContextEndsWhileItWaitsHasThe429(t *testing.T) {
	a := answer(t, []int{429})
	p := newPauses()
	ctx, cancel := context.WithCancel(context.Background())
	result := do(New(Config{Waits: p.Waits}), get(t, ctx, a.server.URL))
	p.next(t)
	cancel()
	got := wait.Recv(t, "the answer", result)
	if got.err != nil || got.resp.StatusCode != 429 || got.body != "answer" {
		t.Fatalf("answer %v, %q, %v", got.resp, got.body, got.err)
	}
	if n := len(a.sent()); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
}

// A request whose deadline comes before the wait is over is not kept waiting: the 429 is its
// answer at once.
func TestARequestThatCannotOutwaitThePauseHasThe429AtOnce(t *testing.T) {
	a := answer(t, []int{429, 200}, http.Header{"Retry-After": {"3600"}})
	p := newPauses()
	ctx := deadlineIn{context.Background(), time.Now().Add(time.Hour / 2)}
	got := wait.Recv(t, "the answer", do(New(Config{Waits: p.Waits}), get(t, ctx, a.server.URL)))
	if got.err != nil || got.resp.StatusCode != 429 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if n := len(a.sent()); n != 1 {
		t.Errorf("sent %d times, want once", n)
	}
}

// A request that ends while it waits out a pause before it is ever sent says so (ErrNotSent): the
// server never saw it.
func TestARequestEndedBeforeItWasSentSaysSo(t *testing.T) {
	a := answer(t, []int{429, 200}, http.Header{"Retry-After": {"45"}})
	p := newPauses()
	first := do(New(Config{Waits: p.Waits}), get(t, context.Background(), a.server.URL))
	firstTimer := p.next(t)
	ctx, cancel := context.WithCancel(context.Background())
	second := do(New(Config{Waits: p.Waits}), get(t, ctx, a.server.URL))
	p.next(t)
	cancel()
	if got := wait.Recv(t, "the answer", second); !errors.Is(got.err, ErrNotSent) || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	p.runOut(firstTimer)
	wait.Recv(t, "the first answer", first)
	if n := len(a.sent()); n != 2 {
		t.Errorf("sent %d times, want twice (the first request's)", n)
	}
}

// A 503 that does not ask to come back later may come after the server took the request: one that
// is not safe to repeat (a POST) is not sent again, while a GET is.
func TestA503WithoutRetryAfterRepeatsOnlyWhatIsSafeToRepeat(t *testing.T) {
	a := answer(t, []int{503, 200})
	p := newPauses()
	req, err := http.NewRequest(http.MethodPost, a.server.URL, strings.NewReader("send it"))
	if err != nil {
		t.Fatal(err)
	}
	got := wait.Recv(t, "the answer", do(New(Config{Waits: p.Waits}), req))
	if got.err != nil || got.resp.StatusCode != 503 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if n := len(a.sent()); n != 1 {
		t.Errorf("the POST was sent %d times, want once", n)
	}
	g := answer(t, []int{503, 200})
	gp := newPauses()
	result := do(New(Config{Waits: gp.Waits}), get(t, context.Background(), g.server.URL))
	gp.runOut(gp.next(t))
	if got := wait.Recv(t, "the GET's answer", result); got.err != nil || got.resp.StatusCode != 200 {
		t.Fatalf("the GET's answer %v, %v", got.resp, got.err)
	}
}

// Every client to a server that asked to wait waits the pause out before it sends.
func TestClientsToTheSameServerShareItsPause(t *testing.T) {
	a := answer(t, []int{429, 200}, http.Header{"Retry-After": {"45"}})
	p := newPauses()
	first := do(New(Config{Waits: p.Waits}), get(t, context.Background(), a.server.URL))
	firstTimer := p.next(t)
	second := do(New(Config{Waits: p.Waits}), get(t, context.Background(), a.server.URL))
	secondTimer := p.next(t)
	if secondTimer.wait != 45*time.Second {
		t.Errorf("the other client waits %v, want 45s", secondTimer.wait)
	}
	if n := len(a.sent()); n != 1 {
		t.Fatalf("sent %d times during the pause, want once", n)
	}
	p.runOut(firstTimer)
	secondTimer.does()
	for _, result := range []<-chan done{first, second} {
		if got := wait.Recv(t, "an answer", result); got.err != nil || got.resp.StatusCode != 200 {
			t.Fatalf("answer %v, %v", got.resp, got.err)
		}
	}
}

// Any other status is the answer, sent once.
func TestOtherStatusesAreNotSentAgain(t *testing.T) {
	for _, status := range []int{404, 500} {
		a := answer(t, []int{status, 200})
		p := newPauses()
		got := wait.Recv(t, "the answer", do(New(Config{Waits: p.Waits}), get(t, context.Background(), a.server.URL)))
		if got.err != nil || got.resp.StatusCode != status {
			t.Fatalf("%d: answer %v, %v", status, got.resp, got.err)
		}
		if n := len(a.sent()); n != 1 {
			t.Errorf("%d: sent %d times, want once", status, n)
		}
	}
}

// A server is paused under its host and port, however the URL writes them.
func TestAServerIsNamedByItsHostAndPort(t *testing.T) {
	for raw, want := range map[string]string{
		"https://JMAP.Example.org/api": "jmap.example.org:443", "https://jmap.example.org:443/": "jmap.example.org:443",
		"http://127.0.0.1/x": "127.0.0.1:80", "http://[::1]:8080/": "[::1]:8080", "https://example.org:8443": "example.org:8443",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := Server(u); got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
}

// A server that keeps asking to wait is sent the request retry.Tries times more, and its last 429
// is the answer.
func TestAServerThatKeepsAskingToWaitIsAnsweredWithItsLast429(t *testing.T) {
	a := answer(t, []int{429})
	p := newPauses()
	result := do(New(Config{Waits: p.Waits}), get(t, context.Background(), a.server.URL))
	for range retry.Tries {
		p.runOut(p.next(t))
	}
	got := wait.Recv(t, "the answer", result)
	if got.err != nil || got.resp.StatusCode != 429 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if n := len(a.sent()); n != retry.Tries+1 {
		t.Errorf("sent %d times, want %d", n, retry.Tries+1)
	}
}

// deadlineIn is a context whose deadline is at, which it never reaches by itself: a request's
// deadline to compare a pause with, no timer.
type deadlineIn struct {
	context.Context
	at time.Time
}

func (d deadlineIn) Deadline() (time.Time, bool) { return d.at, true }

// A request whose context ended before it was sent, with no pause to wait out, ends with the
// context's error alone: it was not the server that held it back.
func TestARequestEndedWithNoPauseIsNoServerAskingToWait(t *testing.T) {
	a := answer(t, []int{200})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), get(t, ctx, a.server.URL)))
	if !errors.Is(got.err, context.Canceled) || errors.Is(got.err, ErrNotSent) {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
}

// A request not safe to repeat (a POST: a token exchange, a send) is not sent again on a 503 even
// with a Retry-After: a gateway may answer so after the server behind it took it. A 429 refuses it
// outright, so that one is sent again.
func TestAPostIsSentAgainOnlyOnA429(t *testing.T) {
	a := answer(t, []int{503, 200}, http.Header{"Retry-After": {"5"}})
	req, err := http.NewRequest(http.MethodPost, a.server.URL, strings.NewReader("code=once"))
	if err != nil {
		t.Fatal(err)
	}
	got := wait.Recv(t, "the answer", do(New(Config{Waits: newPauses().Waits}), req))
	if got.err != nil || got.resp.StatusCode != 503 {
		t.Fatalf("answer %v, %v", got.resp, got.err)
	}
	if n := len(a.sent()); n != 1 {
		t.Errorf("the POST was sent %d times, want once", n)
	}
}

// Accounts on one host (a provider's shared API host) are paused apart: one account's 429 holds
// back that account's requests, never another's with its own credential.
func TestAccountsOnOneHostArePausedApart(t *testing.T) {
	a := answer(t, []int{429, 200, 200}, http.Header{"Retry-After": {"45"}})
	p := newPauses()
	c := New(Config{Waits: p.Waits})
	withAuth := func(token string) *http.Request {
		req := get(t, context.Background(), a.server.URL)
		req.Header.Set("Authorization", "Bearer "+token)
		return req
	}
	first := do(c, withAuth("one"))
	firstTimer := p.next(t)
	if got := wait.Recv(t, "the other account's answer", do(c, withAuth("two"))); got.err != nil || got.resp.StatusCode != 200 {
		t.Fatalf("the other account's answer %v, %v", got.resp, got.err)
	}
	p.runOut(firstTimer)
	wait.Recv(t, "the first account's answer", first)
}
