// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package jmap is the part of JMAP (RFC 8620) the engine speaks: the session and PushSubscription
// (§7.2), with the PushVerification a server sends through the push, and the account's sending
// identities (RFC 8621 §6). Everything a server answers
// is capped and read as hostile.
package jmap

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/model"
)

// Why a JMAP call failed. No error carries a secret.
var (
	ErrAuth      = errors.New("jmap: sign-in refused")
	ErrMalformed = errors.New("jmap: malformed answer")
	ErrRefused   = errors.New("jmap: the server refused the request")
	ErrNotFound  = errors.New("jmap: the server does not have it")
	ErrTransport = errors.New("jmap: server unreachable")
	ErrTimeout   = errors.New("jmap: timed out")
	// ErrCancelled is a request whose context ended.
	ErrCancelled = errors.New("jmap: cancelled")
	// ErrTooLarge is a blob larger than what was asked for.
	ErrTooLarge = errors.New("jmap: larger than asked for")
	// ErrSessionStale is an API or upload url the server no longer answers (a 404): the session it came from
	// is old and is read again; it is no refusal of JMAP, which only the session can say.
	ErrSessionStale = errors.New("jmap: the session is out of date")
	// ErrCannotCalculate is a state the server can no longer tell changes from
	// (cannotCalculateChanges): what is held is asked for again.
	ErrCannotCalculate = errors.New("jmap: cannot calculate changes")
)

// httpError is resp's status as an HTTPError.
func httpError(resp *http.Response) *HTTPError {
	return &HTTPError{Status: resp.StatusCode}
}

// HTTPError is a status the server answered that no other error names.
type HTTPError struct {
	Status int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("jmap: answered HTTP %d", e.Status) }

const (
	maxResponse     = 1 << 20
	maxVerification = 8 * 1024
	timeout         = 20 * time.Second
)

// endpoint is the server named by a host[:port]: https, or plain http to loopback when named so.
type endpoint struct {
	scheme, host string
	port         int
}

var loopback = map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true}

func endpointOf(text string) (endpoint, error) {
	// A server may be named with its scheme: https, or http to loopback alone (a fake in a test).
	// Without one, it is https, loopback too: plain http carries the password in the clear, so it
	// is taken only when named.
	scheme, rest, named := "", text, false
	for _, s := range []string{"https", "http"} {
		if r, ok := strings.CutPrefix(text, s+"://"); ok {
			scheme, rest, named = s, r, true
			break
		}
	}
	u, err := url.Parse("x://" + rest)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" {
		return endpoint{}, ErrMalformed
	}
	e := endpoint{host: strings.ToLower(u.Hostname()), scheme: "https"}
	switch {
	case named && scheme == "http" && !loopback[e.host]:
		return endpoint{}, ErrMalformed
	case named:
		e.scheme = scheme
	}
	if p := u.Port(); p != "" {
		if e.port, err = strconv.Atoi(p); err != nil || e.port < 1 || e.port > 65535 {
			return endpoint{}, ErrMalformed
		}
	}
	return e, nil
}

func (e endpoint) effectivePort() int {
	if e.port != 0 {
		return e.port
	}
	if e.scheme == "https" {
		return 443
	}
	return 80
}

// owns is whether u is on this server, over https (or plain http to loopback).
func (e endpoint) owns(u *url.URL) bool {
	if u == nil || strings.ToLower(u.Hostname()) != e.host || u.Scheme != e.scheme {
		return false
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		port = n
	}
	return port == e.effectivePort()
}

func (e endpoint) wellKnown() string {
	host := e.host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if e.port != 0 {
		host += ":" + strconv.Itoa(e.port)
	}
	return e.scheme + "://" + host + "/.well-known/jmap"
}

// Client is a signed-in JMAP session's API: the session as the server gave it (Session), its
// authorization, and the slots that keep the requests in flight within the session's limits.
type Client struct {
	http          *http.Client
	e             endpoint
	api           *url.URL
	authorization string
	// submission is the session's primary account for submission, "" when it has none.
	submission string
	session    Session
	// slots hold one place per API request or download in flight (maxConcurrentRequests);
	// uploads their own (maxConcurrentUpload).
	slots, uploads chan struct{}
	// waiting is how many wait for a place in slots now (Waiting).
	waiting atomic.Int32
	// stale is whether the session is no longer the server's (Stale).
	stale atomic.Bool
}

// Auth is how a session signs in: a password over Basic, or a token (OAuth's access token) over
// Bearer when Token is set.
type Auth struct {
	User     string
	Password model.Secret
	Token    model.Secret
}

// header is the Authorization header's value. It carries the secret: it is never logged.
func (a Auth) header() string {
	if !a.Token.IsZero() {
		return "Bearer " + headerSafe(a.Token.Reveal())
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(a.User+":"+a.Password.Reveal()))
}

// headerSafe is s without CR, LF and NUL, so it can go in a header line.
func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, s)
}

// Discover signs in to the server at host (host[:port]) with a password through its session
// resource, and answers the client and the server's Server header (its identity, "" when none),
// for the account's server workarounds. A session on another host is ErrMalformed; one signed in
// to nobody ErrAuth.
func Discover(ctx context.Context, h *http.Client, host, user string, password model.Secret) (*Client, string, error) {
	return Open(ctx, h, host, Auth{User: user, Password: password})
}

// Open is Discover with the account's credential: Basic for a password, Bearer for a token.
func Open(ctx context.Context, h *http.Client, host string, auth Auth) (*Client, string, error) {
	e, err := endpointOf(host)
	if err != nil {
		return nil, "", err
	}
	if h == nil {
		h = defaultHTTP()
	}
	c := &Client{http: h, e: e, authorization: auth.header()}
	data, identity, err := c.fetch(ctx, "GET", e.wellKnown(), nil, 1)
	if err != nil {
		return nil, "", err
	}
	session, err := readSession(data, e)
	if err != nil {
		return nil, "", err
	}
	api, err := url.Parse(session.APIURL)
	if err != nil {
		return nil, "", ErrMalformed
	}
	c.api, c.submission, c.session = api, session.Submission, session
	c.slots = make(chan struct{}, session.Limits.MaxConcurrentRequests)
	c.uploads = make(chan struct{}, session.Limits.MaxConcurrentUpload)
	return c, identity, nil
}

// Session is the session the client signed in to.
func (c *Client) Session() Session { return c.session }

// submissionCapability is RFC 8621's capability for sending, whose primary account has the
// identities.
const submissionCapability = "urn:ietf:params:jmap:submission"

// The capabilities the engine reads (RFC 8620 §2, RFC 8621 §1.3.1).
const (
	coreCapability = "urn:ietf:params:jmap:core"
	mailCapability = "urn:ietf:params:jmap:mail"
)

// Session is the server's session resource (RFC 8620 §2) as the engine keeps it: where to ask,
// the account mail is in, and the limits every request keeps to.
type Session struct {
	// APIURL, DownloadURL, UploadURL and EventSourceURL are the server's, on its own host; the
	// last three are templates (RFC 6570 level 1), "" when the server gave none.
	APIURL, DownloadURL, UploadURL, EventSourceURL string
	// MailAccount is the primary account for mail, "" when the server offers no mail.
	MailAccount string
	// Submission is the primary account for submission, "" for none.
	Submission string
	// State is the session's state.
	State  string
	Limits Limits
}

// HasMail is whether the session offers mail (RFC 8621) in an account of its own.
func (s Session) HasMail() bool { return s.MailAccount != "" }

// Limits are the session's core capability (RFC 8620 §2), each at least 1 and at most what the
// engine takes.
type Limits struct {
	MaxSizeUpload         int
	MaxConcurrentUpload   int
	MaxSizeRequest        int
	MaxConcurrentRequests int
	MaxCallsInRequest     int
	MaxObjectsInGet       int
	MaxObjectsInSet       int
}

// The bounds put on a session's limits: the engine never asks more of a server than these
// whatever it advertises, and a limit not given is taken as RFC 8620 §2's recommended minimum.
var (
	limitFloor = Limits{MaxSizeUpload: 1, MaxConcurrentUpload: 1, MaxSizeRequest: 1, MaxConcurrentRequests: 1,
		MaxCallsInRequest: 1, MaxObjectsInGet: 1, MaxObjectsInSet: 1}
	limitCeiling = Limits{MaxSizeUpload: 64 << 20, MaxConcurrentUpload: 4, MaxSizeRequest: 10 << 20,
		MaxConcurrentRequests: 8, MaxCallsInRequest: 64, MaxObjectsInGet: 1000, MaxObjectsInSet: 1000}
	limitDefault = Limits{MaxSizeUpload: 50_000_000, MaxConcurrentUpload: 4, MaxSizeRequest: 10_000_000,
		MaxConcurrentRequests: 4, MaxCallsInRequest: 16, MaxObjectsInGet: 500, MaxObjectsInSet: 500}
)

// within is l with every limit between the floor and the ceiling, an unset one its default.
func (l Limits) within() Limits {
	pick := func(v, floor, ceiling, def int) int {
		if v <= 0 {
			v = def
		}
		return min(max(v, floor), ceiling)
	}
	f, c, d := limitFloor, limitCeiling, limitDefault
	return Limits{
		MaxSizeUpload:         pick(l.MaxSizeUpload, f.MaxSizeUpload, c.MaxSizeUpload, d.MaxSizeUpload),
		MaxConcurrentUpload:   pick(l.MaxConcurrentUpload, f.MaxConcurrentUpload, c.MaxConcurrentUpload, d.MaxConcurrentUpload),
		MaxSizeRequest:        pick(l.MaxSizeRequest, f.MaxSizeRequest, c.MaxSizeRequest, d.MaxSizeRequest),
		MaxConcurrentRequests: pick(l.MaxConcurrentRequests, f.MaxConcurrentRequests, c.MaxConcurrentRequests, d.MaxConcurrentRequests),
		MaxCallsInRequest:     pick(l.MaxCallsInRequest, f.MaxCallsInRequest, c.MaxCallsInRequest, d.MaxCallsInRequest),
		MaxObjectsInGet:       pick(l.MaxObjectsInGet, f.MaxObjectsInGet, c.MaxObjectsInGet, d.MaxObjectsInGet),
		MaxObjectsInSet:       pick(l.MaxObjectsInSet, f.MaxObjectsInSet, c.MaxObjectsInSet, d.MaxObjectsInSet),
	}
}

// readSession is the session as the engine keeps it: its API url on the server's own host, and
// its other urls when they are on it too ("" otherwise), its mail and submission accounts ("" for
// none) and its limits kept within bounds. An anonymous session (an empty username, as Stalwart
// answers one it did not sign in with) is ErrAuth.
func readSession(data []byte, e endpoint) (Session, error) {
	var s struct {
		APIURL          string                     `json:"apiUrl"`
		DownloadURL     string                     `json:"downloadUrl"`
		UploadURL       string                     `json:"uploadUrl"`
		EventSourceURL  string                     `json:"eventSourceUrl"`
		State           string                     `json:"state"`
		Username        *string                    `json:"username"`
		PrimaryAccounts map[string]json.RawMessage `json:"primaryAccounts"`
		Capabilities    map[string]json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(data, &s) != nil {
		return Session{}, ErrMalformed
	}
	api, err := url.Parse(s.APIURL)
	if err != nil || !e.owns(api) {
		return Session{}, ErrMalformed
	}
	if s.Username != nil && *s.Username == "" {
		return Session{}, ErrAuth
	}
	out := Session{APIURL: api.String(), DownloadURL: ownTemplate(s.DownloadURL, e), UploadURL: ownTemplate(s.UploadURL, e),
		EventSourceURL: ownTemplate(s.EventSourceURL, e), Submission: primary(s.PrimaryAccounts, submissionCapability)}
	if len(s.State) <= maxAccountID {
		out.State = s.State
	}
	if _, ok := s.Capabilities[mailCapability]; ok {
		out.MailAccount = primary(s.PrimaryAccounts, mailCapability)
	}
	// Limits' fields read the capability's properties by name (encoding/json matches them
	// without case).
	var core Limits
	if raw, ok := s.Capabilities[coreCapability]; !ok || json.Unmarshal(raw, &core) != nil {
		core = Limits{}
	}
	out.Limits = core.within()
	return out, nil
}

// primary is the primary account for the capability, "" for none or one no Id can be.
func primary(accounts map[string]json.RawMessage, capability string) string {
	var id string
	if raw, ok := accounts[capability]; !ok || json.Unmarshal(raw, &id) != nil || len(id) > maxAccountID {
		return ""
	}
	return id
}

// ownTemplate is a url template when it is on the server's own host, else "".
func ownTemplate(template string, e endpoint) string {
	if template == "" || len(template) > maxTemplate {
		return ""
	}
	filled := strings.NewReplacer("{accountId}", "a", "{blobId}", "b", "{name}", "n", "{type}", "t", "{types}", "t",
		"{closeafter}", "no", "{ping}", "0").Replace(template)
	u, err := url.Parse(filled)
	if err != nil || !e.owns(u) {
		return ""
	}
	return template
}

// maxTemplate is the longest url template taken.
const maxTemplate = 2048

// maxAccountID is the longest account id taken (RFC 8620 §1.2: an Id is 1 to 255 octets).
const maxAccountID = 255

// Identity is an address the account may send from, as the server lists it.
type Identity struct {
	Email string
	Name  string
}

// maxIdentities is the most identities read from one answer.
const maxIdentities = 1000

// Identities is every identity of the session's submission account (Identity/get with no ids).
// A session without submission is ErrNotFound.
func (c *Client) Identities(ctx context.Context) ([]Identity, error) {
	if c.submission == "" {
		return nil, ErrNotFound
	}
	body, err := json.Marshal(map[string]any{"using": []string{"urn:ietf:params:jmap:core", submissionCapability},
		"methodCalls": []any{[]any{"Identity/get", map[string]any{"accountId": c.submission, "ids": nil}, "0"}}})
	if err != nil {
		return nil, ErrMalformed
	}
	data, _, err := c.fetch(ctx, "POST", c.api.String(), body, 0)
	if err != nil {
		return nil, err
	}
	return readIdentities(data)
}

// readIdentities is Identity/get's list: its emails and names as given, at most maxIdentities;
// any other method's answer is ErrRefused.
func readIdentities(data []byte) ([]Identity, error) {
	var root struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if json.Unmarshal(data, &root) != nil || len(root.MethodResponses) == 0 || len(root.MethodResponses[0]) < 2 {
		return nil, ErrMalformed
	}
	var name string
	if json.Unmarshal(root.MethodResponses[0][0], &name) != nil {
		return nil, ErrMalformed
	}
	if name != "Identity/get" {
		return nil, ErrRefused
	}
	var result struct {
		List []json.RawMessage `json:"list"`
	}
	if json.Unmarshal(root.MethodResponses[0][1], &result) != nil {
		return nil, ErrMalformed
	}
	out := []Identity{}
	for _, raw := range result.List {
		if len(out) == maxIdentities {
			break
		}
		var i struct {
			Email string `json:"email"`
			Name  string `json:"name"`
		}
		if json.Unmarshal(raw, &i) != nil || i.Email == "" {
			continue
		}
		out = append(out, Identity{Email: i.Email, Name: i.Name})
	}
	return out, nil
}

// CreatePushSubscription asks the server to push EmailDelivery to pushURL, encrypted to the keys,
// until expires; it answers the subscription's id.
func (c *Client) CreatePushSubscription(ctx context.Context, deviceClientID, pushURL, p256dh, auth string, expires time.Time) (string, error) {
	create := map[string]any{"deviceClientId": deviceClientID, "url": pushURL, "keys": map[string]string{"p256dh": p256dh, "auth": auth},
		"expires": utc(expires), "types": []string{"EmailDelivery"}}
	r, err := c.set(ctx, map[string]any{"create": map[string]any{"c1": create}})
	if err != nil {
		return "", err
	}
	var created map[string]struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(r["created"], &created) != nil || created["c1"].ID == "" {
		return "", refusal(r["notCreated"])
	}
	return created["c1"].ID, nil
}

// Verify sends the verification code the server pushed.
func (c *Client) Verify(ctx context.Context, id, code string) error {
	return c.update(ctx, id, map[string]string{"verificationCode": code})
}

// Renew moves the subscription's expiry on.
func (c *Client) Renew(ctx context.Context, id string, expires time.Time) error {
	return c.update(ctx, id, map[string]string{"expires": utc(expires)})
}

// Destroy removes the subscription.
func (c *Client) Destroy(ctx context.Context, id string) error {
	r, err := c.set(ctx, map[string]any{"destroy": []string{id}})
	if err != nil {
		return err
	}
	var gone []string
	if json.Unmarshal(r["destroyed"], &gone) != nil || !contains(gone, id) {
		return refusal(r["notDestroyed"])
	}
	return nil
}

func (c *Client) update(ctx context.Context, id string, patch map[string]string) error {
	r, err := c.set(ctx, map[string]any{"update": map[string]any{id: patch}})
	if err != nil {
		return err
	}
	var updated map[string]json.RawMessage
	if json.Unmarshal(r["updated"], &updated) == nil {
		if _, ok := updated[id]; ok {
			return nil
		}
	}
	var not map[string]struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(r["notUpdated"], &not) == nil && not[id].Type == "notFound" {
		return ErrNotFound
	}
	return refusal(r["notUpdated"])
}

func (c *Client) set(ctx context.Context, args map[string]any) (map[string]json.RawMessage, error) {
	// EmailDelivery is a mail type (RFC 8621), so the call uses mail beside core.
	body, err := json.Marshal(map[string]any{"using": []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"},
		"methodCalls": []any{[]any{"PushSubscription/set", args, "0"}}})
	if err != nil {
		return nil, ErrMalformed
	}
	data, _, err := c.fetch(ctx, "POST", c.api.String(), body, 0)
	if err != nil {
		return nil, err
	}
	return readSet(data)
}

// readSet is the first method response's arguments, when it is PushSubscription/set's.
func readSet(data []byte) (map[string]json.RawMessage, error) {
	var root struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if json.Unmarshal(data, &root) != nil || len(root.MethodResponses) == 0 || len(root.MethodResponses[0]) < 2 {
		return nil, ErrMalformed
	}
	var name string
	var result map[string]json.RawMessage
	if json.Unmarshal(root.MethodResponses[0][0], &name) != nil || json.Unmarshal(root.MethodResponses[0][1], &result) != nil || result == nil {
		return nil, ErrMalformed
	}
	if name != "PushSubscription/set" {
		return nil, ErrRefused
	}
	return result, nil
}

// fetch makes one request, following at most redirects redirects and only to this server, with
// the authorization carried over; anything but 200 is an error.
func (c *Client) fetch(ctx context.Context, method, target string, body []byte, redirects int) ([]byte, string, error) {
	contentType := ""
	if body != nil {
		contentType = "application/json"
	}
	return c.do(ctx, request{method: method, target: target, body: body, contentType: contentType, redirects: redirects,
		limit: maxResponse, wait: timeout, tooLarge: ErrMalformed})
}

// request is one HTTP request to the server.
type request struct {
	method, target, contentType string
	body                        []byte
	redirects                   int
	// limit is the most of the answer read; tooLarge the error for an answer over it.
	limit    int
	tooLarge error
	// wait is how long the request may take, the answer read.
	wait time.Duration
}

// do makes the request: 200 or 201 answers its body (at most r.limit) and the Server header.
func (c *Client) do(ctx context.Context, r request) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, r.wait)
	defer cancel()
	var reader io.Reader
	if r.body != nil {
		reader = bytes.NewReader(r.body)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, r.target, reader)
	if err != nil {
		return nil, "", ErrMalformed
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", c.authorization)
	if r.contentType != "" {
		req.Header.Set("Content-Type", headerSafe(r.contentType))
	}
	h := *c.http
	left := r.redirects
	h.CheckRedirect = func(next *http.Request, _ []*http.Request) error {
		if left <= 0 || !c.e.owns(next.URL) {
			return errors.New("jmap: redirect refused")
		}
		left--
		next.Header.Set("Authorization", c.authorization)
		return nil
	}
	resp, err := h.Do(req)
	if err != nil {
		if errors.Is(err, httpx.ErrNotSent) && req.Context().Err() == nil {
			// Ended waiting out the server's pause, never sent, the caller still waiting: the
			// server asking to wait. A caller that ended is cancelled, below.
			return nil, "", &HTTPError{Status: http.StatusTooManyRequests}
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, "", ErrTimeout
		}
		if errors.Is(err, context.Canceled) {
			return nil, "", ErrCancelled
		}
		return nil, "", ErrTransport
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 200, 201:
	case 401, 403:
		return nil, "", ErrAuth
	default:
		return nil, "", httpError(resp)
	}
	data, err := httpx.ReadCapped(resp, int64(r.limit))
	switch {
	case errors.Is(err, httpx.ErrTooLarge):
		return nil, "", r.tooLarge
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, "", ErrTimeout
	case err != nil:
		return nil, "", ErrTransport
	}
	identity := resp.Header.Get("Server")
	if len(identity) > 512 {
		identity = ""
	}
	return data, identity, nil
}

// VerificationCode is the code of a PushVerification for the subscription, "" for anything else.
func VerificationCode(body []byte, subscriptionID string) string {
	if len(body) > maxVerification {
		return ""
	}
	var v struct {
		Type string `json:"@type"`
		ID   string `json:"pushSubscriptionId"`
		Code string `json:"verificationCode"`
	}
	if json.Unmarshal(body, &v) != nil || v.Type != "PushVerification" || v.ID != subscriptionID {
		return ""
	}
	return v.Code
}

// refusal is a set's rejection: refused when the server said why, malformed when it said nothing.
func refusal(rejected json.RawMessage) error {
	if len(rejected) == 0 || string(rejected) == "null" {
		return ErrMalformed
	}
	return ErrRefused
}

func utc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
