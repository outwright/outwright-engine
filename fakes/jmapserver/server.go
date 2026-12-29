// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package jmapserver is an in-process JMAP server for mail on 127.0.0.1 for tests (RFC 8620,
// RFC 8621), in memory, with one account (AccountID) signed in to with User and Password over
// Basic, or a token AcceptToken was given over Bearer. It speaks plain HTTP, as the JMAP adapter
// allows to loopback.
//
// New(t) *Server starts one for the test; it stops at the test's end. URL is its base
// ("http://127.0.0.1:port"), Addr its host and port as an account's JMAP host names them.
//
// It serves the session at /.well-known/jmap (the limits Limits sets, the API, upload, download and
// event source URLs) and, in one request, several method calls with back-references (RFC 8620 §3.7)
// and creation ids: Mailbox/get, Mailbox/changes, Mailbox/set, Email/get (with bodyStructure,
// textBody, htmlBody, attachments, bodyValues and headers), Email/query, Email/changes, Email/set
// (keywords, mailboxIds and destroy; it makes an Email only by import) and Email/import from an
// uploaded blob; blob upload and download; the event source (RFC 8620 §7.3, text/event-stream with
// state events); with Options.Sieve, SieveScript/get, /set and /validate (RFC 9661); and
// PushSubscription/get and /set (§7.2), sending each new subscription's
// PushVerification and, once verified, each StateChange to its URL, encrypted to its keys
// (RFC 8291). A request over a limit is refused as RFC 8620 says.
//
// Seeding and inspection: AddMailbox, Deliver, DeliverAt, MailboxID, Mailboxes, Emails,
// PushSubscriptions, DropPushSubscription, SieveScripts.
//
// Counters: Requests (each method call by name, and "session", "upload", "download" and
// "eventsource" for the other requests), ForgetRequests, PeakConcurrent (API requests and
// downloads in flight at once, refused ones counted), OpenEventSources.
//
// Controls: SetLimits, AcceptPassword, AcceptToken, ForgetStates (every state before now answers
// cannotCalculateChanges), Refuse (every request answers a status), Hold (every answer held back,
// after its work is done), WithholdVerification, RefuseSieve, RefuseEmailUpdates (every Email/set
// update notUpdated with a SetError).
package jmapserver

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The one account the fake has.
const (
	User      = "jk@example.org"
	Password  = "secret"
	AccountID = "a1"
)

// The capabilities it serves.
const (
	coreCapability = "urn:ietf:params:jmap:core"
	mailCapability = "urn:ietf:params:jmap:mail"
)

// Limits is the session's core capability (RFC 8620 §2), kept to; a zero field keeps its default.
type Limits struct {
	MaxSizeUpload         int
	MaxConcurrentUpload   int
	MaxSizeRequest        int
	MaxConcurrentRequests int
	MaxCallsInRequest     int
	MaxObjectsInGet       int
	MaxObjectsInSet       int
}

// defaults are the limits a fake starts with; maxSizeUpload is also the most it ever reads.
var defaults = Limits{MaxSizeUpload: 16 << 20, MaxConcurrentUpload: 4, MaxSizeRequest: 10 << 20,
	MaxConcurrentRequests: 4, MaxCallsInRequest: 16, MaxObjectsInGet: 500, MaxObjectsInSet: 500}

// Server is the fake. It is safe for concurrent use.
type Server struct {
	srv  *httptest.Server
	done chan struct{}
	wg   sync.WaitGroup

	mu       sync.Mutex
	user     string
	password string
	tokens   map[string]bool
	limits   Limits
	status   int
	// lostBlobs answers every download 404 (LoseBlobs).
	lostBlobs bool
	// throttle is how many downloads are still to be answered 429, with retryAfter (LimitDownloads).
	throttle   int
	retryAfter string
	// holding keeps every answer back once its work is done (Hold); heldNow is how many are kept
	// back now (Held).
	holding bool
	heldNow int
	// latency is how long each answer is kept back, for a perf run (Delay).
	latency time.Duration
	// apiPath is where the API is under /jmap/ ("" for api/; MoveAPI).
	apiPath string
	// lose is the methods whose next request is done and its answer lost, by the status answered
	// instead (LoseAnswer, AnswerDoneWith).
	lose     map[string]int
	requests []string
	inFlight int
	uploads  int
	peak     int
	session  int

	mail
	push
	sieve    sieve
	vacation vacation
}

// New starts a fake JMAP server for the length of the test, with the usual mailboxes (Inbox,
// Drafts, Sent, Trash, Junk and Archive, each with its role), offering what opts name.
func New(t testing.TB, opts ...Options) *Server {
	t.Helper()
	s := &Server{done: make(chan struct{}), user: User, password: Password, tokens: map[string]bool{}, limits: defaults}
	for _, o := range opts {
		s.sieve.offered = s.sieve.offered || o.Sieve
		s.vacation.offered = s.vacation.offered || o.Vacation
	}
	s.mail.init()
	s.push.init()
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() {
		close(s.done)
		s.srv.CloseClientConnections()
		s.srv.Close()
		s.wg.Wait()
	})
	return s
}

// URL is the server's base, http://127.0.0.1:port.
func (s *Server) URL() string { return s.srv.URL }

// Host is the address the fake listens on.
func (s *Server) Host() string { return "127.0.0.1" }

// Port is the port the system chose.
func (s *Server) Port() uint16 {
	if a, ok := s.srv.Listener.Addr().(*net.TCPAddr); ok {
		return uint16(a.Port)
	}
	return 0
}

// SetLimits sets the session's limits (a zero field keeps the default) and changes its state.
func (s *Server) SetLimits(l Limits) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pick := func(v, d int) int {
		if v > 0 {
			return v
		}
		return d
	}
	s.limits = Limits{MaxSizeUpload: min(pick(l.MaxSizeUpload, defaults.MaxSizeUpload), defaults.MaxSizeUpload),
		MaxConcurrentUpload:   pick(l.MaxConcurrentUpload, defaults.MaxConcurrentUpload),
		MaxSizeRequest:        min(pick(l.MaxSizeRequest, defaults.MaxSizeRequest), defaults.MaxSizeRequest),
		MaxConcurrentRequests: pick(l.MaxConcurrentRequests, defaults.MaxConcurrentRequests),
		MaxCallsInRequest:     pick(l.MaxCallsInRequest, defaults.MaxCallsInRequest),
		MaxObjectsInGet:       pick(l.MaxObjectsInGet, defaults.MaxObjectsInGet),
		MaxObjectsInSet:       pick(l.MaxObjectsInSet, defaults.MaxObjectsInSet)}
	s.session++
}

// AcceptPassword makes user and password the account's sign-in instead of User and Password.
func (s *Server) AcceptPassword(user, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.user, s.password = user, password
	s.session++
}

// AcceptToken signs in a Bearer token as the account.
func (s *Server) AcceptToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[token] = true
}

// RefuseToken stops signing in token (one AcceptToken took): a token its provider has retired.
func (s *Server) RefuseToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, token)
}

// Refuse answers every request with status, an empty body; 0 answers them again.
func (s *Server) Refuse(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// LimitDownloads has the next n downloads answered 429 (RFC 6585 §4), with a Retry-After of retryAfter
// ("" for none), as a proxy that limits requests does.
func (s *Server) LimitDownloads(n int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.throttle, s.retryAfter = n, retryAfter
}

// throttled takes one of the 429s LimitDownloads asked for, and answers it.
func (s *Server) throttled(w http.ResponseWriter) bool {
	s.mu.Lock()
	refuse, retryAfter := s.throttle > 0, s.retryAfter
	if refuse {
		s.throttle--
	}
	s.mu.Unlock()
	if !refuse {
		return false
	}
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(http.StatusTooManyRequests)
	return true
}

// LoseBlobs has every download answered 404, the messages still there.
func (s *Server) LoseBlobs(lose bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lostBlobs = lose
}

// MoveAPI moves the API to another url, as a server reconfigured does: the session names the new
// one (its state changed), and the old one answers 404.
func (s *Server) MoveAPI() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session++
	s.apiPath = "api" + strconv.Itoa(s.session) + "/"
}

// LoseAnswer has the next request calling method done in full and its answer lost: the client
// gets a 502, as from a proxy whose connection to the server broke after the work.
func (s *Server) LoseAnswer(method string) { s.AnswerDoneWith(method, http.StatusBadGateway) }

// AnswerDoneWith has the next request calling method done in full and answered status (an empty
// problem) instead of its answer: a 503 from a gateway whose server took the request.
func (s *Server) AnswerDoneWith(method string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lose == nil {
		s.lose = map[string]int{}
	}
	s.lose[method] = status
}

// Hold keeps every answer (the session, API calls, uploads and downloads) back once its work is
// done, until Release or the test's end: requests in flight for as long as a test likes.
func (s *Server) Hold() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holding = true
}

// Release sends the answers held back, and later ones at once.
func (s *Server) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holding = false
}

// Held is how many answers Hold keeps back now: a test waits for it to know its requests have
// reached the server.
func (s *Server) Held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heldNow
}

// Delay keeps every answer back this long once its work is done, as a slow server does; 0 answers
// at once. Only a perf run measures what a slow server costs: a test takes its order from Hold.
func (s *Server) Delay(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latency = d
}

// holdBack waits while answers are held (Hold), the server not closed and ctx (the request's,
// which ends when the client lets it go) not ended.
func (s *Server) holdBack(ctx context.Context) {
	s.mu.Lock()
	latency := s.latency
	s.mu.Unlock()
	if latency > 0 {
		timer := time.NewTimer(latency)
		select {
		case <-timer.C:
		case <-s.done:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	counted := false
	for {
		s.mu.Lock()
		held := s.holding
		select {
		case <-s.done:
			held = false
		case <-ctx.Done():
			held = false
		default:
		}
		switch {
		case held && !counted:
			s.heldNow++
			counted = true
		case !held && counted:
			s.heldNow--
		}
		s.mu.Unlock()
		if !held {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Requests is what was asked so far, in order: each method call by its name, and "session",
// "upload", "download" and "eventsource" for the other requests.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// ForgetRequests empties Requests.
func (s *Server) ForgetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// PeakConcurrent is the most API requests and downloads that were in flight at once.
func (s *Server) PeakConcurrent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}

// maxRequestLog is the most requests Requests keeps; older ones go first.
const maxRequestLog = 100000

func (s *Server) logRequest(names ...string) {
	s.requests = append(s.requests, names...)
	if over := len(s.requests) - maxRequestLog; over > 0 {
		s.requests = s.requests[over:]
	}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	s.mu.Lock()
	api := "/jmap/" + cmp.Or(s.apiPath, "api/")
	s.mu.Unlock()
	kind := ""
	switch {
	case path == "/.well-known/jmap" || path == "/jmap/session":
		kind = "session"
	case path == api:
		kind = "api"
	case strings.HasPrefix(path, "/jmap/upload/"):
		kind = "upload"
	case strings.HasPrefix(path, "/jmap/download/"):
		kind = "download"
	case path == "/jmap/eventsource/":
		kind = "eventsource"
	}
	s.mu.Lock()
	if kind != "api" {
		s.logRequest(kind)
	}
	status, signedIn := s.status, s.signedIn(r.Header.Get("Authorization"))
	s.mu.Unlock()
	switch {
	case status != 0:
		w.WriteHeader(status)
		return
	case !signedIn:
		w.Header().Set("WWW-Authenticate", `Basic realm="jmap"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch kind {
	case "session":
		if r.Method != "GET" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.mu.Lock()
		body := s.sessionObject()
		s.mu.Unlock()
		s.holdBack(r.Context())
		writeJSON(w, 200, body)
	case "api":
		s.inFlightDo(w, r, false, func() (int, any) { return s.api(r) })
	case "upload":
		s.inFlightDo(w, r, true, func() (int, any) { return s.upload(r) })
	case "download":
		if !s.throttled(w) {
			s.download(w, r)
		}
	case "eventsource":
		s.eventSource(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// signedIn is whether the authorization is the account's password or an accepted token.
func (s *Server) signedIn(authorization string) bool {
	if token, ok := strings.CutPrefix(authorization, "Bearer "); ok {
		return s.tokens[token]
	}
	encoded, ok := strings.CutPrefix(authorization, "Basic ")
	if !ok {
		return false
	}
	plain, err := base64.StdEncoding.DecodeString(encoded)
	return err == nil && string(plain) == s.user+":"+s.password
}

// enter counts a request in flight (an upload apart), and answers whether it is within the limit.
func (s *Server) enter(upload bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if upload {
		s.uploads++
		return s.uploads <= s.limits.MaxConcurrentUpload
	}
	s.inFlight++
	s.peak = max(s.peak, s.inFlight)
	return s.inFlight <= s.limits.MaxConcurrentRequests
}

func (s *Server) leave(upload bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if upload {
		s.uploads--
	} else {
		s.inFlight--
	}
}

// inFlightDo answers a request counted in flight: refused over the concurrency limit, else work's
// answer (held back while Hold holds answers).
func (s *Server) inFlightDo(w http.ResponseWriter, r *http.Request, upload bool, work func() (int, any)) {
	defer s.leave(upload)
	if !s.enter(upload) {
		limit := "maxConcurrentRequests"
		if upload {
			limit = "maxConcurrentUpload"
		}
		writeProblem(w, http.StatusTooManyRequests, "limit", limit)
		return
	}
	status, body := work()
	s.holdBack(r.Context())
	writeJSON(w, status, body)
}

// sessionObject is the session resource (RFC 8620 §2).
func (s *Server) sessionObject() map[string]any {
	base := s.srv.URL + "/jmap/"
	l := s.limits
	session := map[string]any{
		"capabilities": map[string]any{
			coreCapability: map[string]any{"maxSizeUpload": l.MaxSizeUpload, "maxConcurrentUpload": l.MaxConcurrentUpload,
				"maxSizeRequest": l.MaxSizeRequest, "maxConcurrentRequests": l.MaxConcurrentRequests,
				"maxCallsInRequest": l.MaxCallsInRequest, "maxObjectsInGet": l.MaxObjectsInGet,
				"maxObjectsInSet": l.MaxObjectsInSet, "collationAlgorithms": []string{"i;ascii-casemap"}},
			mailCapability: map[string]any{},
		},
		"accounts": map[string]any{AccountID: map[string]any{"name": s.user, "isPersonal": true, "isReadOnly": false,
			"accountCapabilities": map[string]any{mailCapability: map[string]any{"maxMailboxesPerEmail": nil,
				"maxMailboxDepth": nil, "maxSizeMailboxName": maxName, "maxSizeAttachmentsPerEmail": l.MaxSizeUpload,
				"emailQuerySortOptions": []string{"receivedAt", "size"}, "mayCreateTopLevelMailbox": true}}}},
		"primaryAccounts": map[string]string{mailCapability: AccountID},
		"username":        s.user,
		"apiUrl":          base + cmp.Or(s.apiPath, "api/"),
		"downloadUrl":     base + "download/{accountId}/{blobId}/{name}?accept={type}",
		"uploadUrl":       base + "upload/{accountId}/",
		"eventSourceUrl":  base + "eventsource/?types={types}&closeafter={closeafter}&ping={ping}",
		"state":           "s" + strconv.Itoa(s.session),
	}
	s.sieveSession(session)
	s.vacationSession(session)
	return session
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// problem is a request-level error (RFC 8620 §3.6.1, RFC 7807).
type problem struct {
	Type   string `json:"type"`
	Status int    `json:"status"`
	Limit  string `json:"limit,omitempty"`
	Detail string `json:"detail,omitempty"`
}

func writeProblem(w http.ResponseWriter, status int, kind, limit string) {
	w.Header().Set("Content-Type", "application/problem+json")
	data, err := json.Marshal(problem{Type: "urn:ietf:params:jmap:error:" + kind, Status: status, Limit: limit})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// readBody reads at most limit bytes of the request's body; more is false.
func readBody(r *http.Request, limit int) ([]byte, bool) {
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, false
	}
	return data, true
}

// call is one method call of a request, and what it answered.
type call struct {
	name string
	args map[string]json.RawMessage
	id   string
}

// request is what one API request's calls share: what they answered so far and the ids made for
// creation ids.
type request struct {
	using     map[string]bool
	responses []call
	created   map[string]string
}

// methodError is a method-level error (RFC 8620 §3.6.2).
type methodError struct {
	kind, description string
}

func errorOf(kind string) *methodError { return &methodError{kind: kind} }

// api serves one API request (RFC 8620 §3.3): its status and body.
func (s *Server) api(r *http.Request) (int, any) {
	s.mu.Lock()
	limit := s.limits
	s.mu.Unlock()
	if r.Method != "POST" {
		return http.StatusMethodNotAllowed, problem{Type: "urn:ietf:params:jmap:error:notRequest", Status: 405}
	}
	data, ok := readBody(r, limit.MaxSizeRequest)
	if !ok {
		s.mu.Lock()
		s.logRequest("api")
		s.mu.Unlock()
		return http.StatusBadRequest, problem{Type: "urn:ietf:params:jmap:error:limit", Status: 400, Limit: "maxSizeRequest"}
	}
	var envelope struct {
		Using       []string            `json:"using"`
		MethodCalls [][]json.RawMessage `json:"methodCalls"`
		CreatedIDs  map[string]string   `json:"createdIds"`
	}
	if !json.Valid(data) {
		s.mu.Lock()
		s.logRequest("api")
		s.mu.Unlock()
		return http.StatusBadRequest, problem{Type: "urn:ietf:params:jmap:error:notJSON", Status: 400}
	}
	if json.Unmarshal(data, &envelope) != nil || envelope.Using == nil || envelope.MethodCalls == nil {
		s.mu.Lock()
		s.logRequest("api")
		s.mu.Unlock()
		return http.StatusBadRequest, problem{Type: "urn:ietf:params:jmap:error:notRequest", Status: 400}
	}
	req := &request{using: map[string]bool{}, created: map[string]string{}}
	for _, c := range envelope.Using {
		if c != coreCapability && c != mailCapability && (c != sieveCapability || !s.sieveOffered()) &&
			(c != vacationCapability || !s.vacation.offered) {
			return http.StatusBadRequest, problem{Type: "urn:ietf:params:jmap:error:unknownCapability", Status: 400, Detail: c}
		}
		req.using[c] = true
	}
	for k, v := range envelope.CreatedIDs {
		if len(req.created) < limit.MaxObjectsInSet {
			req.created[k] = v
		}
	}
	calls := make([]call, 0, len(envelope.MethodCalls))
	for _, raw := range envelope.MethodCalls {
		var c call
		if len(raw) != 3 || json.Unmarshal(raw[0], &c.name) != nil || json.Unmarshal(raw[1], &c.args) != nil ||
			c.args == nil || json.Unmarshal(raw[2], &c.id) != nil {
			s.mu.Lock()
			s.logRequest("api")
			s.mu.Unlock()
			return http.StatusBadRequest, problem{Type: "urn:ietf:params:jmap:error:notRequest", Status: 400}
		}
		calls = append(calls, c)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.name)
	}
	s.logRequest(names...)
	if len(calls) > limit.MaxCallsInRequest {
		return http.StatusBadRequest, problem{Type: "urn:ietf:params:jmap:error:limit", Status: 400, Limit: "maxCallsInRequest"}
	}
	before := s.states()
	out := make([]any, 0, len(calls))
	for _, c := range calls {
		args, err := resolveReferences(c.args, req.responses)
		var name string
		var result map[string]any
		if err == nil {
			name, result, err = s.method(req, c.name, args)
		}
		answer := call{name: c.name, id: c.id}
		if err != nil {
			answer.name = "error"
			result = map[string]any{"type": err.kind}
			if err.description != "" {
				result["description"] = err.description
			}
		} else if name != "" {
			answer.name = name
		}
		answer.args = rawArgs(result)
		req.responses = append(req.responses, answer)
		out = append(out, []any{answer.name, answer.args, answer.id})
	}
	s.announce(before)
	for _, c := range calls {
		if status, ok := s.lose[c.name]; ok {
			delete(s.lose, c.name)
			return status, problem{Type: "about:blank", Status: status}
		}
	}
	body := map[string]any{"methodResponses": out, "sessionState": "s" + strconv.Itoa(s.session)}
	if envelope.CreatedIDs != nil {
		body["createdIds"] = req.created
	}
	return http.StatusOK, body
}

func rawArgs(result map[string]any) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range result {
		data, err := json.Marshal(v)
		if err != nil {
			data = []byte("null")
		}
		out[k] = data
	}
	return out
}

// method runs one call: the response's name ("" for the call's own) and arguments.
func (s *Server) method(req *request, name string, args map[string]json.RawMessage) (string, map[string]any, *methodError) {
	if strings.HasPrefix(name, "PushSubscription/") {
		return s.pushMethod(req, name, args)
	}
	if strings.HasPrefix(name, "SieveScript/") {
		result, err := s.sieveMethod(req, name, args)
		return "", result, err
	}
	if strings.HasPrefix(name, "VacationResponse/") {
		result, err := s.vacationMethod(req, name, args)
		return "", result, err
	}
	if !req.using[mailCapability] {
		return "", nil, errorOf("unknownMethod")
	}
	var account string
	if json.Unmarshal(args["accountId"], &account) != nil {
		return "", nil, errorOf("invalidArguments")
	}
	if account != AccountID {
		return "", nil, errorOf("accountNotFound")
	}
	result, err := s.mailMethod(req, name, args)
	return "", result, err
}

// maxPointer is the most tokens a result reference's path has.
const maxPointer = 64

// resolveReferences replaces each "#name" argument by what its result reference points at
// (RFC 8620 §3.7).
func resolveReferences(args map[string]json.RawMessage, earlier []call) (map[string]json.RawMessage, *methodError) {
	out := map[string]json.RawMessage{}
	for k, v := range args {
		out[k] = v
	}
	for k, v := range args {
		plain, ok := strings.CutPrefix(k, "#")
		if !ok {
			continue
		}
		if _, both := args[plain]; both {
			return nil, errorOf("invalidArguments")
		}
		var ref struct {
			ResultOf string `json:"resultOf"`
			Name     string `json:"name"`
			Path     string `json:"path"`
		}
		if json.Unmarshal(v, &ref) != nil {
			return nil, errorOf("invalidResultReference")
		}
		var found *call
		for i := range earlier {
			if earlier[i].id == ref.ResultOf {
				found = &earlier[i]
				break
			}
		}
		if found == nil || found.name != ref.Name {
			return nil, errorOf("invalidResultReference")
		}
		var root any
		data, err := json.Marshal(found.args)
		if err != nil || json.Unmarshal(data, &root) != nil {
			return nil, errorOf("invalidResultReference")
		}
		tokens := strings.Split(ref.Path, "/")
		if len(tokens) > maxPointer || tokens[0] != "" {
			return nil, errorOf("invalidResultReference")
		}
		value, ok := evaluate(root, tokens[1:])
		if !ok {
			return nil, errorOf("invalidResultReference")
		}
		resolved, err := json.Marshal(value)
		if err != nil {
			return nil, errorOf("invalidResultReference")
		}
		delete(out, k)
		out[plain] = resolved
	}
	return out, nil
}

// evaluate is a JSON Pointer with JMAP's "*" over arrays, whose results are flattened.
func evaluate(v any, tokens []string) (any, bool) {
	if len(tokens) == 0 {
		return v, true
	}
	token := strings.ReplaceAll(strings.ReplaceAll(tokens[0], "~1", "/"), "~0", "~")
	switch node := v.(type) {
	case map[string]any:
		next, ok := node[token]
		if !ok {
			return nil, false
		}
		return evaluate(next, tokens[1:])
	case []any:
		if token == "*" {
			out := []any{}
			for _, item := range node {
				got, ok := evaluate(item, tokens[1:])
				if !ok {
					return nil, false
				}
				if list, isList := got.([]any); isList {
					out = append(out, list...)
				} else {
					out = append(out, got)
				}
			}
			return out, true
		}
		i, err := strconv.Atoi(token)
		if err != nil || i < 0 || i >= len(node) {
			return nil, false
		}
		return evaluate(node[i], tokens[1:])
	}
	return nil, false
}
