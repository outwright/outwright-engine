// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/model"
)

// The caps on what Graph sends.
const (
	// maxAnswer is one answer's body.
	maxAnswer = 4 << 20
	// maxPages is the pages of one listing.
	maxPages = 200
	// maxListing is all the pages of one listing together.
	maxListing = 32 << 20
	// maxRetryAfter is the longest one call waits for throttles, all its waits together.
	maxRetryAfter = 60 * time.Second
	// maxErrorCode is the longest error code read from an error body.
	maxErrorCode = 64
)

// TokenFunc hands out the account's current access token.
type TokenFunc func(ctx context.Context) (model.Secret, error)

// RenewFunc drops the token Graph refused and says whether to ask TokenFunc for another.
type RenewFunc func(ctx context.Context, refused model.Secret) bool

// Client speaks Graph v1.0 over HTTPS with a bearer token. Every request stays on the base URL's
// scheme, host and port (@odata.nextLink included); redirects are not followed; answers are
// capped at 4 MiB and listings at 200 pages and 32 MiB in all, and a listing whose next link
// leads back to a page it gave ends. A 401 asks Renew once with the refused token and, when it
// says so, is tried again with a fresh one. A 429 or 503 that gives a Retry-After is tried again
// once after it; one without stays a failure. The waits of one call (a request, a whole listing, a
// whole upload) come to at most a minute in all, past which it is KindThrottled.
type Client struct {
	base  *url.URL
	token TokenFunc
	renew RenewFunc
	// HTTP is the client to send with; nil is NewHTTPClient with no options.
	HTTP *http.Client
	// sleep waits before a throttled call is tried again; nil waits on a timer (tests set it).
	sleep func(ctx context.Context, d time.Duration) error
	// uploadAllowed is whether an upload session's URL may be sent to; nil is microsoftUpload
	// (tests allow loopback).
	uploadAllowed func(u *url.URL) bool
}

var defaultHTTP = sync.OnceValue(func() *http.Client { return NewHTTPClient(lineconn.Options{}) })

// NewClient is a client for the Graph at base (such as "https://graph.example.org/v1.0/"), its
// token from token. A base that is not an absolute URL is KindMalformed.
func NewClient(base string, token TokenFunc, renew RenewFunc) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" || token == nil {
		return nil, fail(KindMalformed)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
		u.RawPath = ""
	}
	if renew == nil {
		renew = func(context.Context, model.Secret) bool { return false }
	}
	return &Client{base: u, token: token, renew: renew}, nil
}

// Base is the Graph base URL.
func (c *Client) Base() string { return c.base.String() }

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return httpx.NoRedirects(c.HTTP)
	}
	return defaultHTTP()
}

// param is one query item, kept in order.
type param struct{ name, value string }

// url is path (its segments already escaped) with query under the base URL.
func (c *Client) url(path string, query ...param) (*url.URL, error) {
	ref, err := url.Parse(path)
	if err != nil || ref.Scheme != "" || ref.Host != "" || !plainSegments(ref) {
		return nil, fail(KindMalformed)
	}
	u := c.base.ResolveReference(ref)
	u.RawQuery = encodeQuery(query)
	return u, nil
}

// plainSegments is whether no segment of ref's path is "." or "..", or holds an escaped slash: an
// id that is one would move the request to another path.
func plainSegments(ref *url.URL) bool {
	for raw := range strings.SplitSeq(ref.EscapedPath(), "/") {
		seg, err := url.PathUnescape(raw)
		if err != nil || seg == "." || seg == ".." || strings.Contains(seg, "/") {
			return false
		}
	}
	return true
}

// queryKeep are characters Graph's query syntax uses that are left as they are.
var queryKeep = strings.NewReplacer("%24", "$", "%2C", ",", "%28", "(", "%29", ")", "%27", "'", "%3A", ":", "+", "%20")

func encodeQuery(query []param) string {
	parts := make([]string, 0, len(query))
	for _, p := range query {
		parts = append(parts, queryKeep.Replace(url.QueryEscape(p.name))+"="+queryKeep.Replace(url.QueryEscape(p.value)))
	}
	return strings.Join(parts, "&")
}

// segment is a Graph id as one path segment.
func segment(id string) string { return url.PathEscape(id) }

// request is how one call is sent.
type request struct {
	body                []byte
	ifMatch, prefer     string
	contentType, accept string
	limit               int
}

// send is the body of a 2xx answer to method on u.
func (c *Client) send(ctx context.Context, method string, u *url.URL, r request) ([]byte, error) {
	ctx = withWaitBudget(ctx)
	if err := c.check(u); err != nil {
		return nil, err
	}
	if r.limit <= 0 {
		r.limit = maxAnswer
	}
	if r.accept == "" {
		r.accept = "application/json"
	}
	if r.contentType == "" {
		r.contentType = "application/json"
	}
	renewed, waited := false, false
	for {
		bearer, err := c.token(ctx)
		if err != nil {
			return nil, &Error{Kind: KindToken, Err: err}
		}
		req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(r.body))
		if err != nil {
			return nil, fail(KindMalformed)
		}
		req.Header.Set("Authorization", "Bearer "+lineconn.Clean(bearer.Reveal()))
		req.Header.Set("Accept", r.accept)
		if r.body != nil {
			req.Header.Set("Content-Type", r.contentType)
		}
		if r.ifMatch != "" {
			req.Header.Set("If-Match", lineconn.Clean(r.ifMatch))
		}
		if r.prefer != "" {
			req.Header.Set("Prefer", lineconn.Clean(r.prefer))
		}
		answer, err := cappedFetch(ctx, c.http(), req, r.limit)
		if err != nil {
			return nil, err
		}
		status := answer.status
		if status >= 200 && status < 300 {
			return answer.body, nil
		}
		throttled := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
		switch {
		case status == http.StatusUnauthorized && !renewed && c.renew(ctx, bearer):
			renewed = true
		case throttled:
			given, wait := retryAfter(answer.retryAfter)
			if !given || waited {
				return nil, throttledWith(status, given, answer.body)
			}
			waited = true
			if err := c.wait(ctx, wait); err != nil {
				return nil, err
			}
		default:
			return nil, failureWith(status, answer.body)
		}
	}
}

// waitBudget is what one call (a request, a whole listing, a whole upload) has left to wait for
// throttles: maxRetryAfter in all.
type waitBudget struct {
	mu   sync.Mutex
	left time.Duration
}

type waitBudgetKey struct{}

// withWaitBudget is ctx carrying a call's wait budget: the one it carries already, else a new one.
// A call of several requests takes one first, so its requests share it.
func withWaitBudget(ctx context.Context) context.Context {
	if _, ok := ctx.Value(waitBudgetKey{}).(*waitBudget); ok {
		return ctx
	}
	return context.WithValue(ctx, waitBudgetKey{}, &waitBudget{left: maxRetryAfter})
}

// CleanupLimit is the longest a cleanup after a failed call takes in all, its throttle waits
// included.
const CleanupLimit = 30 * time.Second

// ForCleanup is ctx for a cleanup after a call that failed (a draft deleted): it outlives ctx's
// end, has a wait budget of its own (the failed call may have spent its own), and ends after
// CleanupLimit.
func ForCleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	fresh := context.WithValue(context.WithoutCancel(ctx), waitBudgetKey{}, &waitBudget{left: CleanupLimit})
	return context.WithTimeout(fresh, CleanupLimit)
}

// spend takes d from ctx's wait budget; false when it has not that much left.
func spend(ctx context.Context, d time.Duration) bool {
	b, ok := ctx.Value(waitBudgetKey{}).(*waitBudget)
	if !ok {
		return d <= maxRetryAfter
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if d > b.left {
		return false
	}
	b.left -= d
	return true
}

// wait waits d, or less when the context ends (KindNet); KindThrottled, without waiting, when the
// call's wait budget has not d left.
func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if !spend(ctx, d) {
		return fail(KindThrottled)
	}
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return netErr(ctx)
	}
}

// retryAfter is whether a Retry-After header was given, and the wait it asks for: its seconds or
// its date, at most maxRetryAfter, zero for one that is neither.
func retryAfter(value string) (bool, time.Duration) {
	value = strings.TrimSpace(value)
	if value == "" {
		return false, 0
	}
	if len(value) > 64 {
		return true, 0
	}
	var wait time.Duration
	if secs, err := strconv.ParseInt(value, 10, 64); err == nil {
		wait = time.Duration(min(max(secs, 0), int64(maxRetryAfter/time.Second))) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		wait = time.Until(at)
	}
	return true, min(max(wait, 0), maxRetryAfter)
}

// codeChars are the characters an error code may hold.
const codeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-"

// errorCode is an error body's error.code when it is at most maxErrorCode of codeChars, else "".
func errorCode(body []byte) string {
	var answer struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil || len(answer.Error.Code) > maxErrorCode+2 {
		return ""
	}
	var code string
	if json.Unmarshal(answer.Error.Code, &code) != nil || len(code) > maxErrorCode || strings.Trim(code, codeChars) != "" {
		return ""
	}
	return code
}

// throttledWith is a throttle's failure, saying whether it asked to come back after a while.
func throttledWith(status int, given bool, body []byte) error {
	err := failureWith(status, body)
	if e, ok := err.(*Error); ok {
		e.RetryAfter = given
	}
	return err
}

// failureWith is what a status other than 2xx means, with the body's error code.
func failureWith(status int, body []byte) error {
	err := failure(status)
	if e, ok := err.(*Error); ok {
		e.Code = errorCode(body)
	}
	return err
}

// check is nil for https, or plain http to loopback, on the base URL's scheme, host and port.
func (c *Client) check(u *url.URL) error {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme != strings.ToLower(c.base.Scheme) || host != strings.ToLower(c.base.Hostname()) || u.Port() != c.base.Port() {
		return fail(KindOffHost)
	}
	if scheme != "https" && (scheme != "http" || !httpx.IsLoopback(host)) {
		return fail(KindPlainRefused)
	}
	return nil
}

// pages is every page of a listing, following @odata.nextLink on the same host.
func (c *Client) pages(ctx context.Context, first *url.URL, prefer string) ([][]byte, error) {
	ctx = withWaitBudget(ctx)
	next := first
	seen := map[string]bool{first.String(): true}
	var pages [][]byte
	total := 0
	for range maxPages {
		data, err := c.send(ctx, http.MethodGet, next, request{prefer: prefer})
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > maxListing {
			return nil, fail(KindTooLarge)
		}
		pages = append(pages, data)
		link, err := nextLink(data)
		if err != nil {
			return nil, err
		}
		if link == nil {
			return pages, nil
		}
		if seen[link.String()] {
			return nil, fail(KindLoop)
		}
		seen[link.String()] = true
		next = link
	}
	return nil, fail(KindTooLarge)
}

// rootObject is an answer's top-level JSON object.
func rootObject(data []byte) (map[string]json.RawMessage, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		return nil, fail(KindMalformed)
	}
	return root, nil
}

// rawEntries is a listing's value array, nil when it has none.
func rawEntries(root map[string]json.RawMessage) []json.RawMessage {
	var entries []json.RawMessage
	if err := json.Unmarshal(root["value"], &entries); err != nil {
		return nil
	}
	return entries
}

// nextLink is a listing page's next link, nil on the last.
func nextLink(data []byte) (*url.URL, error) {
	root, err := rootObject(data)
	if err != nil {
		return nil, err
	}
	return linkOf(root)
}

func linkOf(root map[string]json.RawMessage) (*url.URL, error) {
	raw, ok := root["@odata.nextLink"]
	if !ok {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil || text == "" {
		return nil, fail(KindMalformed)
	}
	u, err := url.Parse(text)
	if err != nil {
		return nil, fail(KindMalformed)
	}
	return u, nil
}

// objectOf is data as a JSON object, false when it is not one.
func objectOf(data []byte) (map[string]any, bool) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// isReachable is whether u is https, or plain http to loopback (tests).
func isReachable(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		return parsed.Hostname() != ""
	case "http":
		return httpx.IsLoopback(parsed.Hostname())
	}
	return false
}
