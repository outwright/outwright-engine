// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package davserver is in-process CalDAV and CardDAV servers on 127.0.0.1 for tests, ports of
// Sources/OutwrightFakes/FakeCalDAVServer and FakeCardDAVServer: HTTP/1.1, plain or TLS with a
// test CA, Basic authentication for one account, a principal at /principals/jk/, ETags and sync
// tokens from one counter.
package davserver

import (
	"encoding/base64"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
)

const (
	principal   = "/principals/jk/"
	tokenPrefix = "http://fake.example/sync/"
	// maxBody is the largest request body read.
	maxBody = 64 << 20
)

// Options are how a fake starts.
type Options struct {
	// CA, when set, serves TLS with a certificate from it for 127.0.0.1; else plain HTTP.
	CA *fakes.CA
	// User and Password are the account's; jk@example.org and secret when empty.
	User, Password string
	// NoSyncCollection leaves sync-collection (RFC 6578) out.
	NoSyncCollection bool
}

// Request is one request a fake got.
type Request struct {
	Method, Path, Authorization string
}

// request is a request as the fakes read it: the path without its query, as sent.
type request struct {
	method, path string
	header       http.Header
	body         string
}

// value is a header's value, and whether it was sent.
func (r request) value(name string) (string, bool) {
	values, ok := r.header[http.CanonicalHeaderKey(name)]
	if !ok || len(values) == 0 {
		return "", false
	}
	return values[0], true
}

// answer is what a fake answers.
type answer struct {
	status int
	header [][2]string
	body   string
}

func respond(status int, header ...[2]string) answer { return answer{status: status, header: header} }

func xmlAnswer(status int, text string) answer {
	return answer{status, [][2]string{{"Content-Type", "application/xml; charset=utf-8"}}, `<?xml version="1.0" encoding="utf-8"?>` + text}
}

// escape is text for XML content, CR written as a character reference so it survives.
func escape(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#13;").Replace(text)
}

// host is a fake's own part: it answers what is resource-shaped. The core holds its lock
// throughout.
type host interface {
	// handle is the answer to an authorised, unredirected request.
	handle(r request) answer
	// preempt is an answer given before redirects, once the user is known (a failing write).
	preempt(r request) (answer, bool)
	// dropsAnswer is whether the answer is dropped, closing the connection.
	dropsAnswer(r request) bool
}

// core is what the fakes share: the server, the Basic gate, redirects, the request log, and the
// revision and sync-token bookkeeping.
type core struct {
	mu        sync.Mutex
	server    *httptest.Server
	user      string
	password  string
	wellKnown string
	revision  int
	epoch     int
	// wellKnownTarget is where the well-known path redirects; the principal when empty.
	wellKnownTarget string
	// redirects are path → where it redirects, after asking for credentials like any other path.
	redirects map[string]string
	// beforeNextPut runs once as the next authorised PUT arrives, before it is answered.
	beforeNextPut func()
	// beforeNext runs once as the next request of any kind arrives, before it is answered.
	beforeNext func()
	requests   []Request
	// token is the OAuth access token taken as Bearer beside the password; none when "".
	token string
}

func newCore(o Options, wellKnown string) *core {
	c := &core{user: o.User, password: o.Password, wellKnown: wellKnown, redirects: map[string]string{}}
	if c.user == "" {
		c.user = "jk@example.org"
	}
	if c.password == "" {
		c.password = "secret"
	}
	return c
}

func (c *core) start(t testing.TB, o Options, h host) {
	t.Helper()
	c.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.serve(h, w, r) }))
	if o.CA != nil {
		c.server.TLS = o.CA.ServerConfig(t)
		c.server.StartTLS()
	} else {
		c.server.Start()
	}
	t.Cleanup(c.server.Close)
}

func (c *core) serve(h host, w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(data) > maxBody {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	c.mu.Lock()
	before := c.beforeNext
	c.beforeNext = nil
	c.mu.Unlock()
	if before != nil {
		before()
	}
	path, _, _ := strings.Cut(r.RequestURI, "?")
	req := request{method: r.Method, path: path, header: r.Header, body: string(data)}
	a, drop := c.answer(h, req)
	if drop {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}
	for _, kv := range a.header {
		w.Header().Add(kv[0], kv[1])
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(a.body)))
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

func (c *core) answer(h host, r request) (answer, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	a := c.respond(h, r)
	return a, h.dropsAnswer(r)
}

func (c *core) respond(h host, r request) answer {
	auth, _ := r.value("Authorization")
	c.requests = append(c.requests, Request{r.method, r.path, auth})
	if r.path == c.wellKnown {
		target := c.wellKnownTarget
		if target == "" {
			target = principal
		}
		return respond(http.StatusMovedPermanently, [2]string{"Location", target})
	}
	if auth != "Basic "+base64.StdEncoding.EncodeToString([]byte(c.user+":"+c.password)) && (c.token == "" || auth != "Bearer "+c.token) {
		return respond(http.StatusUnauthorized, [2]string{"WWW-Authenticate", `Basic realm="fake"`})
	}
	if r.method == http.MethodPut && c.beforeNextPut != nil {
		action := c.beforeNextPut
		c.beforeNextPut = nil
		c.mu.Unlock()
		action()
		c.mu.Lock()
	}
	if a, ok := h.preempt(r); ok {
		return a
	}
	if target, ok := c.redirects[r.path]; ok {
		return respond(http.StatusMovedPermanently, [2]string{"Location", target})
	}
	return h.handle(r)
}

func (c *core) bump() int {
	c.revision++
	return c.revision
}

func (c *core) syncToken() string { return fmt.Sprintf("%s%d-%d", tokenPrefix, c.epoch, c.revision) }

// revisionOf is the revision a token was handed out at; false when it is not, or no longer, valid.
func (c *core) revisionOf(token string) (int, bool) {
	rest, ok := strings.CutPrefix(token, tokenPrefix)
	if !ok {
		return 0, false
	}
	parts := strings.Split(rest, "-")
	if len(parts) != 2 {
		return 0, false
	}
	epoch, err1 := strconv.Atoi(parts[0])
	issued, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || epoch != c.epoch || issued > c.revision {
		return 0, false
	}
	return issued, true
}

// URL is path on this server.
func (c *core) URL(path string) *url.URL {
	u, err := url.Parse(c.server.URL)
	if err != nil {
		return &url.URL{Path: path}
	}
	u.Path = path
	return u
}

// AcceptToken takes this OAuth access token as a Bearer credential from now on, beside the
// password, replacing any earlier one.
func (c *core) AcceptToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.token = token
}

// AcceptPassword makes password the account's from now on: a password changed on the server, the
// one the client keeps refused.
func (c *core) AcceptPassword(password string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.password = password
}

// Requests are the requests so far: method, path and Authorization.
func (c *core) Requests() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Request(nil), c.requests...)
}

// ForgetSyncTokens makes every sync token handed out so far invalid.
func (c *core) ForgetSyncTokens() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
}

// RedirectWellKnown sends the well-known path to target instead of the principal.
func (c *core) RedirectWellKnown(target string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wellKnownTarget = target
}

// Redirect answers path with 301 to target (for an authorised request).
func (c *core) Redirect(path, target string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.redirects[path] = target
}

// BeforeNext runs action once, as the next request of any kind arrives and before it is answered.
func (c *core) BeforeNext(action func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeNext = action
}

// BeforeNextPut runs action once as the next PUT arrives, before it is answered (the owner
// editing while a send is in flight, say).
func (c *core) BeforeNextPut(action func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeNextPut = action
}

// key is a collection URL's path with a trailing slash.
func key(collection *url.URL) string {
	path := collection.EscapedPath()
	if strings.HasSuffix(path, "/") {
		return path
	}
	return path + "/"
}

// memberPath is <collection><uid><suffix> with the uid percent-encoded.
func memberPath(collection, uid, suffix string) string {
	var b strings.Builder
	for i := range len(uid) {
		ch := uid[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.IndexByte("-._~@", ch) >= 0 {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return collection + b.String() + suffix
}

// locateMember splits a member path into its collection and uid; false when it is not one.
func locateMember(path, suffix string) (collection, uid string, ok bool) {
	slash := strings.LastIndexByte(path, '/')
	if !strings.HasSuffix(path, suffix) || slash < 0 {
		return "", "", false
	}
	name := strings.TrimSuffix(path[slash+1:], suffix)
	if name == "" {
		return "", "", false
	}
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}
	return path[:slash+1], name, true
}

// needPrivileges is a write's refusal for want of a privilege (RFC 3744 §7.1.1).
const needPrivileges = `<d:error xmlns:d="DAV:"><d:need-privileges/></d:error>`

// putRefusal is the refusal of a PUT: a read-only collection, a stale If-Match, or
// If-None-Match: * over a resource that exists.
func putRefusal(r request, etag string, exists, readOnly bool) (answer, bool) {
	if readOnly {
		return xmlAnswer(http.StatusForbidden, needPrivileges), true
	}
	if match, ok := r.value("If-Match"); ok && (!exists || match != etag) {
		return respond(http.StatusPreconditionFailed), true
	}
	if none, _ := r.value("If-None-Match"); none == "*" && exists {
		return respond(http.StatusPreconditionFailed), true
	}
	return answer{}, false
}

// deleteRefusal is the refusal of a DELETE of a resource that has etag.
func deleteRefusal(r request, etag string, readOnly bool) (answer, bool) {
	if readOnly {
		return xmlAnswer(http.StatusForbidden, needPrivileges), true
	}
	if match, ok := r.value("If-Match"); ok && match != etag {
		return respond(http.StatusPreconditionFailed), true
	}
	return answer{}, false
}

func davResponse(href, props string) string {
	return "<d:response><d:href>" + href + "</d:href><d:propstat><d:prop>" + props + "</d:prop>" +
		"<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>"
}

func notFound(href string) string {
	return "<d:response><d:href>" + href + "</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>"
}

func privileges(readOnly bool) string {
	names := []string{"read", "write", "write-content", "bind", "unbind"}
	if readOnly {
		names = names[:1]
	}
	var b strings.Builder
	b.WriteString("<d:current-user-privilege-set>")
	for _, n := range names {
		b.WriteString("<d:privilege><d:" + n + "/></d:privilege>")
	}
	b.WriteString("</d:current-user-privilege-set>")
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func itoa(n int) string { return strconv.Itoa(n) }
