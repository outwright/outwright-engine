// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package graphserver is the Graph contact, calendar, mail and subscription calls Outwright makes, on
// 127.0.0.1 for tests: a port of Sources/OutwrightFakes/FakeGraphServer. The base URL to give the
// client is URL ("http://127.0.0.1:port/v1.0/"). The default Contacts folder is "me"; other
// folders are "me/contactFolders/<id>". Contact ETags are W/"<n>", bumped on every write; a write
// with a stale If-Match answers 412.
package graphserver

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// maxBody is the largest request body read.
const maxBody = 4 << 20

// Request is one request the server received: the target as sent (path and query).
type Request struct {
	Method, Path string
	Header       http.Header
	Body         []byte
}

// response is what a route answers; drop closes the connection without an answer.
type response struct {
	status int
	body   []byte
	header map[string]string
	drop   bool
}

func status(n int) response { return response{status: n} }

// ok is a JSON answer.
func ok(v any, code int) response {
	b, err := json.Marshal(v)
	if err != nil {
		return status(500)
	}
	return response{status: code, body: b, header: map[string]string{"Content-Type": "application/json"}}
}

type folder struct{ id, name string }

type storedContact struct {
	id, folder string
	json       map[string]any
	version    int
}

// Server is a running fake Graph.
type Server struct {
	// holding is which requests' answers are held until released is closed; waiting counts them.
	holding  func(Request) bool
	released chan struct{}
	waiting  int
	// reports are the reportMessage calls received; reportRefusals the statuses the next answer.
	reports        []MailReport
	reportRefusals []int
	// URL is the base URL to give the client.
	URL    string
	server *httptest.Server
	port   string

	mu       sync.Mutex
	folders  []folder
	contacts []*storedContact
	counter  int
	failures []Failure
	// mailRefusal, when set, answers every mail request (RefuseMail).
	mailRefusal *Failure

	// freshDeltaFailures are what the next first requests of a delta (no token) answer.
	freshDeltaFailures []int

	dropPost bool
	foreign  string
	endless  bool
	loop     bool
	pageSize int
	accepted map[string]bool
	requests []Request
	// me is GET me's answer (its mail and proxyAddresses), nil for 404.
	me map[string]any

	photos
	calendars
	subscriptions
	mail
	rules       rules
	autoReplies autoReplies
}

// Start starts a fake Graph for the length of the test.
func Start(t testing.TB) *Server {
	t.Helper()
	s := &Server{pageSize: 500}
	s.server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.server.Close)
	u, err := url.Parse(s.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.port = u.Port()
	s.URL = s.server.URL + "/v1.0/"
	return s
}

// SetMe makes GET me answer the user's mail and proxyAddresses.
func (s *Server) SetMe(mail string, proxyAddresses ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.me = map[string]any{"mail": mail, "proxyAddresses": proxyAddresses}
}

// Close stops the server; the test's end does it too.
func (s *Server) Close() { s.server.Close() }

// AddFolder adds a contact folder under the default one; its path for the client is
// "me/contactFolders/<id>".
func (s *Server) AddFolder(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counter++
	id := fmt.Sprintf("folder-%d", s.counter)
	s.folders = append(s.folders, folder{id, name})
	return id
}

// Put stores a contact (Graph JSON without an id) in folder ("" for the default one); its id.
func (s *Server) Put(data []byte, folder string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counter++
	id := fmt.Sprintf("contact-%d", s.counter)
	s.contacts = append(s.contacts, &storedContact{id: id, folder: folder, json: objectOf(data), version: 1})
	return id
}

// ContactsJSON is the JSON of the contacts in folder ("" for the default one), as the client
// would read them.
func (s *Server) ContactsJSON(folder string) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]byte
	for _, c := range s.contacts {
		if c.folder == folder {
			out = append(out, render(c))
		}
	}
	return out
}

// Edit changes a stored contact as another client would (its ETag moves).
func (s *Server) Edit(id, key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.contact(id); c != nil {
		c.json[key] = value
		c.version++
	}
}

// Remove takes a contact away.
func (s *Server) Remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.contacts = slices.DeleteFunc(s.contacts, func(c *storedContact) bool { return c.id == id })
}

// FailNext makes the next request answer status, before normal service (several queue up).
func (s *Server) FailNext(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, Failure{Status: status})
}

// DropAnswerOfNextPost carries out the next POST but never answers it.
func (s *Server) DropAnswerOfNextPost() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropPost = true
}

// NextLinkTo points listings' next page at host, on the fake's own scheme and port: only the host
// differs from the base URL.
func (s *Server) NextLinkTo(host string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.foreign = host
}

// EndlessPages makes listings never end: every page has a next link.
func (s *Server) EndlessPages() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endless = true
}

// LoopNextLink makes every contact listing page point at one and the same next page.
func (s *Server) LoopNextLink() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loop = true
}

// SetPageSize is how many contacts a listing page holds.
func (s *Server) SetPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageSize = max(1, n)
}

// SetAcceptedTokens accepts only these bearer tokens from now on, others getting 401; nil accepts
// any.
func (s *Server) SetAcceptedTokens(tokens []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tokens == nil {
		s.accepted = nil
		return
	}
	s.accepted = map[string]bool{}
	for _, t := range tokens {
		s.accepted[t] = true
	}
}

// HoldAnswers keeps the answer to every request match accepts until ReleaseAnswers, as a server
// still busy with them.
func (s *Server) HoldAnswers(match func(Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holding, s.released = match, make(chan struct{})
}

// ReleaseAnswers answers every request held, and holds none after.
func (s *Server) ReleaseAnswers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released != nil {
		close(s.released)
	}
	s.holding, s.released = nil, nil
}

// HeldAnswers is how many requests are waiting for their answer now.
func (s *Server) HeldAnswers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiting
}

// Requests is every request received, oldest first.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// MARK: serving

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		write(w, response{drop: true})
		return
	}
	req := Request{Method: r.Method, Path: r.RequestURI, Header: r.Header.Clone(), Body: body}
	s.runBeforeRemoval(req)
	s.mu.Lock()
	s.requests = append(s.requests, req)
	if s.holding != nil && s.holding(req) {
		released := s.released
		s.waiting++
		s.mu.Unlock()
		select {
		case <-released:
		case <-r.Context().Done():
		}
		s.mu.Lock()
		s.waiting--
	}
	if refused, ok := s.gate(req); ok {
		s.mu.Unlock()
		write(w, refused)
		return
	}
	path, query := split(req.Path)
	if isSubscriptionPath(path) {
		s.mu.Unlock()
		write(w, s.subscriptionRoute(req, path, query))
		return
	}
	answer := s.handle(req, path, query)
	s.mu.Unlock()
	write(w, answer)
}

func write(w http.ResponseWriter, a response) {
	if a.drop || a.status == 0 {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		panic(http.ErrAbortHandler)
	}
	for k, v := range a.header {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(a.body)))
	w.WriteHeader(a.status)
	_, _ = w.Write(a.body)
}

// gate is the answer for a refused token or a queued failure, if any.
func (s *Server) gate(r Request) (response, bool) {
	if s.accepted != nil {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !s.accepted[token] {
			return status(401), true
		}
	}
	if len(s.failures) > 0 {
		f := s.failures[0]
		s.failures = s.failures[1:]
		return failed(f), true
	}
	if s.mailRefusal != nil && isMailPath(r.Path) {
		return failed(*s.mailRefusal), true
	}
	return response{}, false
}

func (s *Server) handle(r Request, path string, query map[string]string) response {
	if key, isUpload := strings.CutPrefix(path, "/upload/"); isUpload {
		return s.uploadChunk(r, key)
	}
	rest, found := strings.CutPrefix(path, "/v1.0/")
	if !found {
		return status(404)
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if a, ok := s.calendarRoute(r, parts, query); ok {
		return a
	}
	if a, ok := s.photoRoute(r, parts); ok {
		return a
	}
	if a, ok := s.rulesRoute(r, parts); ok {
		return a
	}
	if a, ok := s.mailboxSettingsRoute(r, parts); ok {
		return a
	}
	if a, ok := s.mailRoute(r, parts, query); ok {
		return a
	}
	n := len(parts)
	switch {
	case r.Method == "GET" && n == 1 && parts[0] == "me":
		if s.me == nil {
			return status(404)
		}
		return ok(s.me, 200)
	case r.Method == "GET" && n == 2 && parts[0] == "me" && parts[1] == "contactFolders":
		list := []map[string]any{}
		for _, f := range s.folders {
			list = append(list, map[string]any{"id": f.id, "displayName": f.name})
		}
		return ok(map[string]any{"value": list}, 200)
	case r.Method == "GET" && n == 2 && parts[0] == "me" && parts[1] == "contacts":
		return s.list("", query)
	case r.Method == "GET" && n == 4 && parts[1] == "contactFolders" && parts[3] == "contacts":
		return s.list(parts[2], query)
	case r.Method == "POST" && n == 2 && parts[0] == "me" && parts[1] == "contacts":
		return s.create(r, "")
	case r.Method == "POST" && n == 4 && parts[1] == "contactFolders" && parts[3] == "contacts":
		return s.create(r, parts[2])
	case r.Method == "GET" && n == 3 && parts[1] == "contacts":
		c := s.contact(parts[2])
		if c == nil {
			return status(404)
		}
		return response{status: 200, body: render(c)}
	case r.Method == "PATCH" && n == 3 && parts[1] == "contacts":
		return s.update(r, parts[2])
	case r.Method == "DELETE" && n == 3 && parts[1] == "contacts":
		c := s.contact(parts[2])
		if c == nil {
			return status(404)
		}
		if m := r.Header.Get("If-Match"); m != "" && m != etag(c.version) {
			return status(412)
		}
		s.contacts = slices.DeleteFunc(s.contacts, func(o *storedContact) bool { return o == c })
		return status(204)
	}
	return status(404)
}

func (s *Server) contact(id string) *storedContact {
	for _, c := range s.contacts {
		if c.id == id {
			return c
		}
	}
	return nil
}

// markerValue is the value a create-marker $filter looks for: "... ep/value eq '<value>')".
func markerValue(filter string) string {
	parts := strings.Split(filter, "ep/value eq '")
	value, _, _ := strings.Cut(parts[len(parts)-1], "'")
	return value
}

func (s *Server) list(in string, query map[string]string) response {
	if in != "" && !slices.ContainsFunc(s.folders, func(f folder) bool { return f.id == in }) {
		return status(404)
	}
	var held []*storedContact
	for _, c := range s.contacts {
		if c.folder == in {
			held = append(held, c)
		}
	}
	if filter, ok := query["$filter"]; ok {
		value := markerValue(filter)
		held = slices.DeleteFunc(held, func(c *storedContact) bool { return marker(c.json) != value })
	}
	skip, _ := strconv.Atoi(query["$skip"])
	skip = max(skip, 0)
	from := min(skip, len(held))
	page := held[from:min(len(held), from+s.pageSize)]
	values := []map[string]any{}
	for _, c := range page {
		values = append(values, contactObject(c))
	}
	body := map[string]any{"value": values}
	base := "me/contacts"
	if in != "" {
		base = "me/contactFolders/" + in + "/contacts"
	}
	switch {
	case s.foreign != "":
		body["@odata.nextLink"] = fmt.Sprintf("http://%s:%s/v1.0/me/contacts?$skip=%d", s.foreign, s.port, skip+s.pageSize)
	case s.loop:
		body["@odata.nextLink"] = fmt.Sprintf("http://127.0.0.1:%s/v1.0/%s?$skip=0", s.port, base)
	case skip+len(page) < len(held) || s.endless:
		body["@odata.nextLink"] = fmt.Sprintf("http://127.0.0.1:%s/v1.0/%s?$skip=%d", s.port, base, skip+s.pageSize)
	}
	return ok(body, 200)
}

func (s *Server) create(r Request, folder string) response {
	object, isObject := parseObject(r.Body)
	if !isObject {
		return status(400)
	}
	s.counter++
	c := &storedContact{id: fmt.Sprintf("contact-%d", s.counter), folder: folder, json: object, version: 1}
	s.contacts = append(s.contacts, c)
	if s.dropPost {
		s.dropPost = false
		return response{drop: true}
	}
	return response{status: 201, body: render(c)}
}

func (s *Server) update(r Request, id string) response {
	c := s.contact(id)
	if c == nil {
		return status(404)
	}
	if m := r.Header.Get("If-Match"); m != "" && m != etag(c.version) {
		return status(412)
	}
	object, isObject := parseObject(r.Body)
	if !isObject {
		return status(400)
	}
	for k, v := range object {
		c.json[k] = v
	}
	c.version++
	return response{status: 200, body: render(c)}
}

// MARK: JSON

func etag(version int) string { return fmt.Sprintf(`W/"%d"`, version) }

func marker(object map[string]any) string {
	props, _ := object["singleValueExtendedProperties"].([]any)
	if len(props) == 0 {
		return ""
	}
	first, _ := props[0].(map[string]any)
	v, _ := first["value"].(string)
	return v
}

func contactObject(c *storedContact) map[string]any {
	object := make(map[string]any, len(c.json)+2)
	for k, v := range c.json {
		object[k] = v
	}
	delete(object, "singleValueExtendedProperties")
	object["id"] = c.id
	object["@odata.etag"] = etag(c.version)
	return object
}

func render(c *storedContact) []byte {
	b, _ := json.Marshal(contactObject(c))
	return b
}

func parseObject(data []byte) (map[string]any, bool) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// objectOf is data as a JSON object; an empty one when it is not one.
func objectOf(data []byte) map[string]any {
	m, isObject := parseObject(data)
	if !isObject {
		return map[string]any{}
	}
	return m
}

// split is a request target's path and query, the query's names and values unescaped.
func split(target string) (string, map[string]string) {
	path, raw, _ := strings.Cut(target, "?")
	query := map[string]string{}
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		key, err := url.PathUnescape(k)
		if err != nil {
			continue
		}
		value, err := url.PathUnescape(v)
		if err != nil {
			value = ""
		}
		query[key] = value
	}
	return path, query
}
