// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package httpx

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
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

// deadlineIn is a context whose deadline is at, which it never reaches by itself: a request's
// deadline to compare a pause with, no timer.
type deadlineIn struct {
	context.Context
	at time.Time
}

func (d deadlineIn) Deadline() (time.Time, bool) { return d.at, true }

// closing is a server on loopback that answers the first request on each connection, then reads the
// next one and closes the connection without an answer: a server ending a kept connection just as
// the client reuses it.
type closing struct{ url string }

func closingAfterOne(t *testing.T) closing {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				req, err := http.ReadRequest(r)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_, _ = io.WriteString(conn, "HTTP/1.1 207 Multi-Status\r\nContent-Length: 2\r\n\r\nok")
				if next, err := http.ReadRequest(r); err == nil {
					_, _ = io.Copy(io.Discard, next.Body)
				}
			}()
		}
	}()
	return closing{url: "http://" + ln.Addr().String() + "/dav/"}
}
