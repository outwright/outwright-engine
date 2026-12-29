// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/model"
)

var bg = context.Background()

const (
	user     = "owner@example.org"
	password = "synthetic"
	p256dh   = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	auth     = "BTBZMqHH6r4Tts7J_aSIgg"
)

type fakeSub struct {
	DeviceClientID, URL, P256DH, Auth, Expires, Code string
	Types                                            []string
	Verified                                         bool
}

// fakeServer is a JMAP server's session (behind a redirect) and its PushSubscription/set.
type fakeServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	subs    map[string]*fakeSub
	session string // forced session body, "" for the real one
	next    int
	// identities, when not nil, are the submission account's Identity/get list, the session
	// naming that account; idAnswer, when set, is Identity/get's answer as it is.
	identities []map[string]string
	idAnswer   string
	idAccount  string // the accountId Identity/get was asked for
}

func startServer(t *testing.T) (*fakeServer, string) {
	t.Helper()
	f := &fakeServer{subs: map[string]*fakeSub{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	u, _ := url.Parse(f.srv.URL)
	return f, u.Host
}

func (f *fakeServer) authorised(r *http.Request) bool {
	return r.Header.Get("Authorization") == "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.authorised(r) {
		w.WriteHeader(401)
		return
	}
	switch r.URL.Path {
	case "/.well-known/jmap":
		http.Redirect(w, r, "/jmap/session", http.StatusTemporaryRedirect)
	case "/jmap/session":
		w.Header().Set("Server", "Fake/1.0")
		if f.session != "" {
			_, _ = w.Write([]byte(f.session))
			return
		}
		session := map[string]any{"apiUrl": f.srv.URL + "/jmap/", "username": user}
		if f.identities != nil {
			session["primaryAccounts"] = map[string]string{"urn:ietf:params:jmap:mail": "A1", "urn:ietf:params:jmap:submission": "A1"}
		}
		_ = json.NewEncoder(w).Encode(session)
	case "/jmap/":
		var env struct {
			MethodCalls [][]json.RawMessage `json:"methodCalls"`
		}
		_ = json.NewDecoder(r.Body).Decode(&env)
		var method string
		_ = json.Unmarshal(env.MethodCalls[0][0], &method)
		var args map[string]json.RawMessage
		_ = json.Unmarshal(env.MethodCalls[0][1], &args)
		if method == "Identity/get" {
			_ = json.Unmarshal(args["accountId"], &f.idAccount)
			if f.idAnswer != "" {
				_, _ = w.Write([]byte(f.idAnswer))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get",
				map[string]any{"accountId": "A1", "list": f.identities}, "0"}}})
			return
		}
		result := map[string]any{}
		if raw, ok := args["create"]; ok {
			var create map[string]struct {
				DeviceClientID string            `json:"deviceClientId"`
				URL            string            `json:"url"`
				Keys           map[string]string `json:"keys"`
				Expires        string            `json:"expires"`
				Types          []string          `json:"types"`
			}
			_ = json.Unmarshal(raw, &create)
			created := map[string]any{}
			for k, c := range create {
				f.next++
				id := "ps" + string(rune('0'+f.next))
				f.subs[id] = &fakeSub{DeviceClientID: c.DeviceClientID, URL: c.URL, P256DH: c.Keys["p256dh"], Auth: c.Keys["auth"],
					Expires: c.Expires, Types: c.Types, Code: "code-" + id}
				created[k] = map[string]string{"id": id}
			}
			result["created"] = created
		}
		if raw, ok := args["update"]; ok {
			var update map[string]map[string]string
			_ = json.Unmarshal(raw, &update)
			updated, not := map[string]any{}, map[string]any{}
			for id, patch := range update {
				s, found := f.subs[id]
				switch {
				case !found:
					not[id] = map[string]string{"type": "notFound"}
				case patch["verificationCode"] != "" && patch["verificationCode"] != s.Code:
					not[id] = map[string]string{"type": "invalidProperties"}
				default:
					if patch["verificationCode"] != "" {
						s.Verified = true
					}
					if patch["expires"] != "" {
						s.Expires = patch["expires"]
					}
					updated[id] = nil
				}
			}
			result["updated"], result["notUpdated"] = updated, not
		}
		if raw, ok := args["destroy"]; ok {
			var ids []string
			_ = json.Unmarshal(raw, &ids)
			gone, not := []string{}, map[string]any{}
			for _, id := range ids {
				if _, found := f.subs[id]; found {
					delete(f.subs, id)
					gone = append(gone, id)
				} else {
					not[id] = map[string]string{"type": "notFound"}
				}
			}
			result["destroyed"], result["notDestroyed"] = gone, not
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"PushSubscription/set", result, "0"}}})
	default:
		w.WriteHeader(404)
	}
}

func discover(t *testing.T, host string) *Client {
	t.Helper()
	c, _, err := Discover(context.Background(), nil, "http://"+host, user, model.NewSecret(password))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var expires = time.Unix(1_800_000_000, 0)

func create(t *testing.T, c *Client) string {
	t.Helper()
	id, err := c.CreatePushSubscription(context.Background(), "device-1", "http://127.0.0.1:1/v1/push/abc", p256dh, auth, expires)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// verificationCodeSeeds are FuzzVerificationCode's seeds, run as unit cases by
// TestVerificationCodeSeeds.
func verificationCodeSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"@type":"PushVerification","pushSubscriptionId":"x","verificationCode":"c"}`))
}

func TestVerificationCodeSeeds(t *testing.T) {
	verificationCodeSeeds(t, func(b []byte) { checkVerificationCode(t, b) })
}

func checkVerificationCode(t *testing.T, b []byte) { _ = VerificationCode(b, "x") }

// setAnswerSeeds are FuzzSetAnswer's seeds, run as unit cases by TestSetAnswerSeeds.
func setAnswerSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"methodResponses":[["PushSubscription/set",{"created":{"c1":{"id":"a"}}},"0"]]}`))
}

func TestSetAnswerSeeds(t *testing.T) {
	setAnswerSeeds(t, func(b []byte) { checkSetAnswer(t, b) })
}

func checkSetAnswer(t *testing.T, b []byte) { _, _ = readSet(b) }

// endpointOfSeeds are FuzzEndpointOf's seeds, run as unit cases by TestEndpointOfSeeds.
func endpointOfSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"mail.example.org", "mail.example.org:443", "127.0.0.1:8080", "[::1]:99",
		"mail.example.org:99999", "mail.example.org:0", "user@host", "host/path", "host?q", ":443", ""} {
		add(seed)
	}
}

func TestEndpointOfSeeds(t *testing.T) {
	endpointOfSeeds(t, func(text string) { checkEndpointOf(t, text) })
}

func checkEndpointOf(t *testing.T, text string) {
	e, err := endpointOf(text)
	if err != nil {
		return
	}
	if e.host == "" || e.host != strings.ToLower(e.host) {
		t.Fatalf("%q: host %q", text, e.host)
	}
	if p := e.effectivePort(); p < 1 || p > 65535 {
		t.Fatalf("%q: port %d", text, p)
	}
}

// sessionBodyRig sets up what FuzzSessionBody reads against, hands its seeds to add and gives back
// its check; TestSessionBodySeeds runs the seeds as unit cases.
func sessionBodyRig(f testing.TB, add func(b []byte)) func(*testing.T, []byte) {
	add([]byte(`{"apiUrl":"https://mail.example.org/jmap/","username":"a"}`))
	e, _ := endpointOf("mail.example.org")
	return func(t *testing.T, b []byte) { _, _ = readSession(b, e) }
}

func TestSessionBodySeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = sessionBodyRig(t, func(b []byte) { cases = append(cases, func() { check(t, b) }) })
	for _, c := range cases {
		c()
	}
}

func openFake(t *testing.T, s *jmapserver.Server) *Client {
	t.Helper()
	c, _, err := Open(context.Background(), nil, s.URL(), Auth{User: jmapserver.User, Password: model.NewSecret(jmapserver.Password)})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func letter(subject string) []byte {
	return []byte("From: Ann <ann@example.org>\r\nTo: jk@example.org\r\nSubject: " + subject +
		"\r\nMessage-ID: <" + strings.ReplaceAll(subject, " ", "-") + "@example.org>\r\n\r\nAbout " + subject + ".\r\n")
}

// emailGetSeeds are FuzzEmailGet's seeds, run as unit cases by TestEmailGetSeeds.
func emailGetSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte(`{"state":"1","list":[{"id":"e1","blobId":"b1","mailboxIds":{"m1":true,"m2":false},"keywords":` +
		`{"$seen":true,"bad word":true},"size":12,"receivedAt":"2026-01-01T00:00:00Z","headers":[{"name":"From",` +
		`"value":" a@example.org"},{"name":"Bad:Name","value":"x"}],"bodyStructure":{"type":"multipart/mixed","subParts":` +
		`[{"partId":"1","type":"text/plain"},{"type":"multipart/alternative","subParts":[{"partId":"2","type":"text/html"}]}]},` +
		`"bodyValues":{"1":{"value":"hi","isTruncated":true}}}],"notFound":["x"]}`))
	add([]byte(`{"list":[{"id":"","size":-1},{"id":"e2","bodyStructure":{"type":"multipart/x","subParts":[{"type":"multipart/x","subParts":[]}]}}]}`))
}

func TestEmailGetSeeds(t *testing.T) {
	emailGetSeeds(t, func(b []byte) { checkEmailGet(t, b) })
}

func checkEmailGet(t *testing.T, b []byte) {
	list, missing, _, err := readEmails(b)
	if err != nil {
		return
	}
	for _, e := range list {
		if !validID(e.ID) || e.Size < 0 || len(e.Headers) > maxHeaders || len(e.MailboxIDs) > maxPerEmail {
			t.Fatalf("email %+v", e)
		}
		for _, h := range e.Headers {
			if !validFieldName(h.Name) {
				t.Fatalf("header %q", h.Name)
			}
		}
	}
	for _, id := range missing {
		if !validID(id) {
			t.Fatalf("not found %q", id)
		}
	}
}

// eventSourceSeeds are FuzzEventSource's seeds, run as unit cases by TestEventSourceSeeds.
func eventSourceSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte("event: state\ndata: {\"@type\":\"StateChange\",\"changed\":{\"a1\":{\"Email\":\"2\"}}}\n\n: comment\r\n" +
		"event: ping\r\ndata: {}\r\n\r\ndata: one\ndata: two\n\n"))
	add([]byte("data:" + strings.Repeat("x", 70000) + "\n\n"))
}

func TestEventSourceSeeds(t *testing.T) {
	eventSourceSeeds(t, func(b []byte) { checkEventSource(t, b) })
}

func checkEventSource(t *testing.T, b []byte) {
	err := readEvents(strings.NewReader(string(b)), nil, func(event, data string) {
		if len(data) > maxEventData {
			t.Fatalf("an event of %d bytes", len(data))
		}
		for account, states := range readStateChange([]byte(data)) {
			if !validID(account) || len(states) > maxChangedTypes {
				t.Fatalf("changed %q %v", account, states)
			}
		}
	})
	if err == nil {
		t.Fatal("a stream read to its end with no error")
	}
}

// sessionRig sets up what FuzzSession reads against, hands its seeds to add and gives back its
// check; TestSessionSeeds runs the seeds as unit cases.
func sessionRig(f testing.TB, add func(b []byte)) func(*testing.T, []byte) {
	add([]byte(`{"apiUrl":"https://mail.example.org/jmap/","username":"a","capabilities":{"urn:ietf:params:jmap:core":` +
		`{"maxConcurrentRequests":2,"maxObjectsInGet":-5},"urn:ietf:params:jmap:mail":{}},"primaryAccounts":` +
		`{"urn:ietf:params:jmap:mail":"a1"},"downloadUrl":"https://evil.example.com/{blobId}","eventSourceUrl":` +
		`"https://mail.example.org/es?types={types}&closeafter={closeafter}&ping={ping}"}`))
	add([]byte(`{"apiUrl":"https://mail.example.org/jmap/","capabilities":{"urn:ietf:params:jmap:core":1e400}}`))
	e, _ := endpointOf("mail.example.org")
	return func(t *testing.T, b []byte) {
		s, err := readSession(b, e)
		if err != nil {
			return
		}
		l := s.Limits
		for _, v := range []int{l.MaxSizeUpload, l.MaxConcurrentUpload, l.MaxSizeRequest, l.MaxConcurrentRequests,
			l.MaxCallsInRequest, l.MaxObjectsInGet, l.MaxObjectsInSet} {
			if v < 1 {
				t.Fatalf("a limit below 1: %+v", l)
			}
		}
		if l.MaxConcurrentRequests > limitCeiling.MaxConcurrentRequests || l.MaxObjectsInGet > limitCeiling.MaxObjectsInGet {
			t.Fatalf("a limit over its ceiling: %+v", l)
		}
		for _, u := range []string{s.DownloadURL, s.UploadURL, s.EventSourceURL} {
			if strings.Contains(u, "evil.example.com") {
				t.Fatalf("a url on another host kept: %q", u)
			}
		}
	}
}

func TestSessionSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = sessionRig(t, func(b []byte) { cases = append(cases, func() { check(t, b) }) })
	for _, c := range cases {
		c()
	}
}

// identitiesSeeds are FuzzIdentities's seeds, run as unit cases by TestIdentitiesSeeds.
func identitiesSeeds(_ testing.TB, add func(body string)) {
	add(`{"methodResponses":[["Identity/get",{"list":[{"email":"a@example.org","name":"A"}]},"0"]]}`)
	add(`{"methodResponses":[]}`)
	add(`{"methodResponses":[["Identity/get",{"list":[{"email":7}]},"0"]]}`)
}

func TestIdentitiesSeeds(t *testing.T) {
	identitiesSeeds(t, func(body string) { checkIdentities(t, body) })
}

func checkIdentities(t *testing.T, body string) {
	_, _ = readIdentities([]byte(body))
}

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

// headersBounds is the headers' waits started, run out by no one: how many run now, and how many
// were started at all.
type headersBounds struct {
	mu              sync.Mutex
	running, starts int
}

func (b *headersBounds) armed() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// watch has every headers' wait counted on b until the test ends.
func (b *headersBounds) watch(t *testing.T) {
	was := headersTimer
	headersTimer = func(time.Duration, func()) func() bool {
		b.mu.Lock()
		b.running++
		b.starts++
		b.mu.Unlock()
		var once sync.Once
		return func() bool {
			once.Do(func() {
				b.mu.Lock()
				b.running--
				b.mu.Unlock()
			})
			return true
		}
	}
	t.Cleanup(func() { headersTimer = was })
}

// roundTrip answers every request with what it gives.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func importSeeds(_ testing.TB, add func(b []byte)) {
	for _, s := range []string{`{"methodResponses":[["Email/import",{"accountId":"a","created":{"i":{"id":"m1"}}},"0"]]}`,
		`{"methodResponses":[["error",{"type":"stateMismatch"},"0"]]}`,
		`{"methodResponses":[["Email/import",{"notCreated":{"i":{"type":"overQuota"}}},"0"]]}`,
		`{"methodResponses":[["Email/import",{"created":{"i":{"id":""}}},"0"]]}`} {
		add([]byte(s))
	}
}

func TestImportSeeds(t *testing.T) {
	importSeeds(t, func(b []byte) { checkImportInState(t, b) })
}

// checkImportInState has the answer b come to an import in a state: an id, or an error.
func checkImportInState(t *testing.T, b []byte) {
	api, err := url.Parse("https://mail.example.org/jmap/")
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{api: api, slots: make(chan struct{}, 1), session: Session{MailAccount: "a", Limits: Limits{MaxSizeRequest: 1 << 20}},
		http: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(b))}, nil
		})}}
	if id, err := c.ImportInState(bg, "s1", "blob", []string{"box"}, []string{"$seen"}); err == nil && (id == "" || len(id) > maxString) {
		t.Errorf("an id of %d octets with no error", len(id))
	}
}
