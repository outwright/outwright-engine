// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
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
// says so, is tried again with a fresh one. A 429 or 503 is waited out by the HTTP client
// (httpx.New), up to retry.Tries times and as long as the call's context and timeout allow; one
// that reaches the client then is KindThrottled.
type Client struct {
	base  *url.URL
	token TokenFunc
	renew RenewFunc
	// HTTP is the client to send with; nil is NewHTTPClient with no options.
	HTTP *http.Client
	// waits is the servers' pauses a throttled $batch sub-request is waited out with; nil is
	// retry.Shared (tests set the one their HTTP client has).
	waits *retry.Waits
	// uploadAllowed is whether an upload session's URL may be sent to; nil is microsoftUpload
	// (tests allow loopback).
	uploadAllowed func(u *url.URL) bool
	// Account is the account (its id) the client is for, named with its server's asks to wait;
	// "" for none.
	Account string
	// MaxPages is the most pages one listing is followed over; zero is maxPages.
	MaxPages int
	// Limits are the other bounds on what is read and sent; a zero field is the usual one. Only
	// tests set them, to cross a bound with little data.
	Limits Limits
}

// Limits are bounds a client keeps: an answer's size, a listing's size in all, the mail folders
// read, and the size past which an attachment goes by an upload session and the size of each
// piece of one.
type Limits struct {
	Answer, Listing, Folders, UploadThreshold, UploadChunk int
}

// limits is c.Limits with each zero field the usual bound.
func (c *Client) limits() Limits {
	l := c.Limits
	if l.Answer <= 0 {
		l.Answer = maxAnswer
	}
	if l.Listing <= 0 {
		l.Listing = maxListing
	}
	if l.Folders <= 0 {
		l.Folders = maxMailFolders
	}
	if l.UploadThreshold <= 0 {
		l.UploadThreshold = uploadThreshold
	}
	if l.UploadChunk <= 0 {
		l.UploadChunk = uploadChunk
	}
	return l
}

// named is ctx naming the client's account (retry.WithAccount), for its server's asks to wait.
func (c *Client) named(ctx context.Context) context.Context {
	if c.Account == "" || retry.AccountOf(ctx) != "" {
		return ctx
	}
	return retry.WithAccount(ctx, c.Account)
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
	if err := c.check(u); err != nil {
		return nil, err
	}
	if r.limit <= 0 {
		r.limit = c.limits().Answer
	}
	if r.accept == "" {
		r.accept = "application/json"
	}
	if r.contentType == "" {
		r.contentType = "application/json"
	}
	renewed := false
	for {
		bearer, err := c.token(ctx)
		if err != nil {
			return nil, &Error{Kind: KindToken, Err: err}
		}
		req, err := http.NewRequestWithContext(c.named(ctx), method, u.String(), bytes.NewReader(r.body))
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
		switch {
		case status == http.StatusUnauthorized && !renewed && c.renew(ctx, bearer):
			renewed = true
		default:
			return nil, failureWith(status, answer.body)
		}
	}
}

// CleanupLimit is the longest a cleanup after a failed call takes in all, its waits for a
// throttling server included.
const CleanupLimit = 30 * time.Second

// ForCleanup is ctx for a cleanup after a call that failed (a draft deleted): it outlives ctx's
// end, and ends after CleanupLimit.
func ForCleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), CleanupLimit)
}

// pauses is the servers' pauses the client's throttled sub-requests are waited out with.
func (c *Client) pauses() *retry.Waits {
	if c.waits != nil {
		return c.waits
	}
	return retry.Shared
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

// pageLimit is the pages one listing is followed over.
func (c *Client) pageLimit() int {
	if c.MaxPages > 0 {
		return c.MaxPages
	}
	return maxPages
}

// pages is every page of a listing, following @odata.nextLink on the same host.
func (c *Client) pages(ctx context.Context, first *url.URL, prefer string) ([][]byte, error) {
	next := first
	seen := map[string]bool{first.String(): true}
	var pages [][]byte
	total := 0
	for range c.pageLimit() {
		data, err := c.send(ctx, http.MethodGet, next, request{prefer: prefer})
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > c.limits().Listing {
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

// Pace waits for the place of a paced ctx's requests on Graph, by the account's token
// (httpx.Pace).
func (c *Client) Pace(ctx context.Context) error {
	if !retry.IsPaced(ctx) {
		return nil
	}
	bearer, err := c.token(ctx)
	if err != nil {
		// The call that follows meets it and says so.
		return nil
	}
	return httpx.Pace(ctx, c.http(), c.base, "Bearer "+lineconn.Clean(bearer.Reveal()))
}
