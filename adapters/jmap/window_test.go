// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/model"
)

// afterQuery is a transport that runs then once, after the first answer to a request holding an
// Email/query.
type afterQuery struct {
	once sync.Once
	then func()
}

func (a *afterQuery) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && bytes.Contains(body, []byte(`"Email/query"`)) {
		a.once.Do(a.then)
	}
	return res, err
}

// An Email the window's first page held that goes before the next page is asked for costs the
// window no other Email: pages follow on from the last id had (RFC 8620 §5.5 anchor), not from a
// position that moved, and from the one before it when the last itself went (anchorNotFound).
func TestAWindowLosesNoEmailWhenOneGoesBetweenPages(t *testing.T) {
	for name, gone := range map[string]int{"the newest": 0, "the last had": 2} {
		t.Run(name, func(t *testing.T) {
			s := jmapserver.New(t)
			s.SetQueryLimit(3)
			at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
			var ids []string
			for i := range 7 {
				ids = append(ids, s.DeliverAt("Inbox", letter("letter "+strconv.Itoa(i)), at.Add(-time.Duration(i)*time.Hour)))
			}
			side := openFake(t, s)
			hook := &afterQuery{then: func() {
				if _, err := side.SetEmails(context.Background(), nil, []string{ids[gone]}); err != nil {
					t.Errorf("destroying %s: %v", ids[gone], err)
				}
			}}
			c, _, err := Open(context.Background(), &http.Client{Transport: hook}, s.URL(), Auth{User: jmapserver.User, Password: model.NewSecret(jmapserver.Password)})
			if err != nil {
				t.Fatal(err)
			}
			got, _, more, err := c.QueryWindow(context.Background(), Query{}, 100)
			if err != nil {
				t.Fatal(err)
			}
			for i, id := range ids {
				if i != gone && !slices.Contains(got, id) {
					t.Errorf("the window lost %s: got %v", id, got)
				}
			}
			if more {
				t.Error("the whole query came, yet more is said to be left")
			}
		})
	}
}

// pageOfOne is a server answering one id a page however many are asked, with a total far beyond
// what it holds.
func pageOfOne(t *testing.T) (*httpCounter, string) {
	t.Helper()
	counter := &httpCounter{}
	srv := jmapserver.New(t)
	for i := range 50 {
		srv.Deliver("Inbox", letter("letter "+strconv.Itoa(i)))
	}
	srv.SetQueryLimit(1)
	counter.rewrite = func(body []byte) []byte {
		var answer struct {
			MethodResponses [][]json.RawMessage `json:"methodResponses"`
			SessionState    string              `json:"sessionState"`
		}
		if json.Unmarshal(body, &answer) != nil {
			return body
		}
		for _, r := range answer.MethodResponses {
			var name string
			if len(r) == 3 && json.Unmarshal(r[0], &name) == nil && name == "Email/query" {
				var args map[string]any
				if json.Unmarshal(r[1], &args) == nil {
					args["total"] = 1 << 30
					delete(args, "limit")
					r[1], _ = json.Marshal(args)
				}
			}
		}
		out, err := json.Marshal(answer)
		if err != nil {
			return body
		}
		return out
	}
	return counter, srv.URL()
}

// httpCounter counts the API requests and may rewrite their answers.
type httpCounter struct {
	mu       sync.Mutex
	requests int
	rewrite  func([]byte) []byte
}

func (h *httpCounter) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err != nil || r.Method != http.MethodPost {
		return res, err
	}
	h.mu.Lock()
	h.requests++
	h.mu.Unlock()
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		return nil, err
	}
	body = h.rewrite(body)
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	res.Header.Del("Content-Length")
	return res, nil
}

// A window never answers more than it was asked for, and a server answering one id a page with a
// total far beyond them costs a bounded number of requests, not one per id asked.
func TestAWindowIsBoundedInIdsAndRequests(t *testing.T) {
	counter, url := pageOfOne(t)
	c, _, err := Open(context.Background(), &http.Client{Transport: counter}, url, Auth{User: jmapserver.User, Password: model.NewSecret(jmapserver.Password)})
	if err != nil {
		t.Fatal(err)
	}
	counter.mu.Lock()
	counter.requests = 0
	counter.mu.Unlock()
	got, _, _, err := c.QueryWindow(context.Background(), Query{}, 40)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) > 40 {
		t.Errorf("%d ids for a window of 40", len(got))
	}
	counter.mu.Lock()
	defer counter.mu.Unlock()
	if counter.requests > maxWindowRequests {
		t.Errorf("%d requests for one window, at most %d", counter.requests, maxWindowRequests)
	}
}
