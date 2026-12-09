// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Mail over JMAP (RFC 8621): mailboxes, emails, their changes, queries, blobs and imports, each
// request within the session's limits. Every answer is read as hostile: capped in size, count and
// length, and what does not read is left out or ErrMalformed.

const (
	// maxAPIResponse is the most of an API answer read: a batch of emails with their headers.
	maxAPIResponse = 32 << 20
	// apiTimeout is how long an API request may take.
	apiTimeout = 60 * time.Second
	// blobTimeout is how long a blob may take to come or go: a message as large as a server
	// takes, on a slow network.
	blobTimeout = 15 * time.Minute
	// maxResponses is the most method responses read from one answer.
	maxResponses = 256
	// maxListed is the most objects read from one /get's or /query's list.
	maxListed = 10_000
	// maxWindowRequests is the most Email/query requests one window (QueryWindow) makes: a window
	// of the sync's 5,000 fills in 20 pages at a server limit of 256 (Stalwart's default) and in 5
	// at 1,000, so 32 leaves room for a smaller limit, while a server answering an id or two a page
	// (with a total far beyond them) costs 32 requests, not one per id; what it did not give
	// counts as more left (the window cut).
	maxWindowRequests = 32
	// maxMailboxes is the most mailboxes read.
	maxMailboxes = 10_000
	// maxString bounds an id, a name, a type or a keyword.
	maxString = 1024
	// maxHeaders and maxHeaderBytes bound an email's header fields.
	maxHeaders     = 1000
	maxHeaderBytes = 256 << 10
	// maxPerEmail bounds an email's mailboxes, keywords and parts listed.
	maxPerEmail = 1000
	// maxValueBytes bounds one body value.
	maxValueBytes = 8 << 20
	// maxPreview bounds a preview.
	maxPreview = 1024
	// maxGetBatch is the most ids one Email/get asks for, whatever the server allows: a batch of
	// emails with their headers stays a few MB.
	maxGetBatch = 256
)

// errAnswerTooLarge is an API answer over maxAPIResponse: malformed to every caller, and asked for
// again in halves where it can be (emailsIn).
var errAnswerTooLarge = fmt.Errorf("%w: the answer is over its cap", ErrMalformed)

// MethodError is a method the server answered with an error (RFC 8620 §3.6.2).
type MethodError struct{ Type string }

func (e *MethodError) Error() string { return "jmap: method error " + e.Type }

// invocation is one method call or response: its name, arguments and call id.
type invocation struct {
	name string
	args json.RawMessage
	id   string
}

// call sends the method calls in one request and answers their responses by call id: an error
// response is a *MethodError (cannotCalculateChanges ErrCannotCalculate) in errs.
func (c *Client) call(ctx context.Context, calls []invocation) (map[string]invocation, error) {
	if c.api == nil {
		return nil, ErrMalformed
	}
	methodCalls := make([]any, 0, len(calls))
	for _, call := range calls {
		methodCalls = append(methodCalls, []any{call.name, call.args, call.id})
	}
	body, err := json.Marshal(map[string]any{"using": []string{coreCapability, mailCapability}, "methodCalls": methodCalls})
	if err != nil {
		return nil, ErrMalformed
	}
	if len(body) > c.session.Limits.MaxSizeRequest {
		// A request the server said it takes none of (maxSizeRequest) is not sent.
		return nil, ErrTooLarge
	}
	if err := c.take(ctx, c.slots); err != nil {
		return nil, err
	}
	data, _, err := c.do(ctx, request{method: "POST", target: c.api.String(), contentType: "application/json", body: body,
		limit: maxAPIResponse, wait: apiTimeout, tooLarge: errAnswerTooLarge})
	<-c.slots
	var h *HTTPError
	if errors.As(err, &h) && h.Status == 404 {
		// The API url is gone: the session it came from is old, and is read again.
		c.stale.Store(true)
		return nil, ErrSessionStale
	}
	if err != nil {
		return nil, err
	}
	out, state, err := readResponses(data)
	// A session that named no state has none to compare with: no answer tells it changed.
	if state != "" && c.session.State != "" && state != c.session.State {
		c.stale.Store(true)
	}
	return out, err
}

// Stale is whether the session the client was opened with is no longer the server's: an answer
// named another session state (RFC 8620 §3.4), or the API url is gone. Its next use reads the
// session again.
func (c *Client) Stale() bool { return c.stale.Load() }

// take waits for a place in slots, or for ctx.
func (c *Client) take(ctx context.Context, slots chan struct{}) error {
	if slots == nil {
		return ErrMalformed
	}
	select {
	case slots <- struct{}{}:
		return nil
	default:
	}
	if slots == c.slots {
		c.waiting.Add(1)
		defer c.waiting.Add(-1)
	}
	select {
	case slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ErrCancelled
	}
}

// Waiting is how many requests and downloads wait for a place within maxConcurrentRequests now:
// work that can wait (fetching ahead) starts nothing more while any does.
func (c *Client) Waiting() int { return int(c.waiting.Load()) }

// readResponses is an answer's method responses by call id, at most maxResponses, and the session
// state it names ("" for none).
func readResponses(data []byte) (map[string]invocation, string, error) {
	var root struct {
		MethodResponses []json.RawMessage `json:"methodResponses"`
		SessionState    string            `json:"sessionState"`
	}
	if json.Unmarshal(data, &root) != nil || root.MethodResponses == nil {
		return nil, "", ErrMalformed
	}
	// A state longer than the session's kept one can be (readSession) tells nothing.
	state := root.SessionState
	if len(state) > maxAccountID {
		state = ""
	}
	out := map[string]invocation{}
	for _, raw := range root.MethodResponses[:min(len(root.MethodResponses), maxResponses)] {
		var triple []json.RawMessage
		if json.Unmarshal(raw, &triple) != nil || len(triple) != 3 {
			return nil, "", ErrMalformed
		}
		var r invocation
		if json.Unmarshal(triple[0], &r.name) != nil || json.Unmarshal(triple[2], &r.id) != nil {
			return nil, "", ErrMalformed
		}
		r.args = triple[1]
		if _, seen := out[r.id]; !seen {
			out[r.id] = r
		}
	}
	return out, state, nil
}

// result is the response to the call id, when it is name's; an error response as its error.
func result(responses map[string]invocation, id, name string) (json.RawMessage, error) {
	r, ok := responses[id]
	if !ok {
		return nil, ErrMalformed
	}
	if r.name == "error" {
		var e struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(r.args, &e)
		if e.Type == "cannotCalculateChanges" {
			return nil, ErrCannotCalculate
		}
		return nil, &MethodError{Type: clip(e.Type, 64)}
	}
	if r.name != name {
		return nil, ErrMalformed
	}
	return r.args, nil
}

// args are a method's arguments with the account's id.
func (c *Client) args(fields map[string]any) json.RawMessage {
	fields["accountId"] = c.session.MailAccount
	b, err := json.Marshal(fields)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// clip is s when it is valid UTF-8 within n bytes, else "".
func clip(s string, n int) string {
	if len(s) > n || !utf8.ValidString(s) {
		return ""
	}
	return s
}

// MARK: mailboxes

// Mailbox is a mailbox as the server lists it (RFC 8621 §2).
type Mailbox struct {
	ID, Name, ParentID, Role string
	SortOrder                int
}

// Mailboxes is every mailbox of the account and the Mailbox state.
func (c *Client) Mailboxes(ctx context.Context) ([]Mailbox, string, error) {
	responses, err := c.call(ctx, []invocation{{name: "Mailbox/get", id: "0",
		args: c.args(map[string]any{"ids": nil, "properties": []string{"id", "name", "parentId", "role", "sortOrder"}})}})
	if err != nil {
		return nil, "", err
	}
	raw, err := result(responses, "0", "Mailbox/get")
	if err != nil {
		return nil, "", err
	}
	return readMailboxes(raw)
}

// readMailboxes is Mailbox/get's list, each with an id and a name, at most maxMailboxes.
func readMailboxes(raw json.RawMessage) ([]Mailbox, string, error) {
	var r struct {
		State string            `json:"state"`
		List  []json.RawMessage `json:"list"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, "", ErrMalformed
	}
	out := []Mailbox{}
	for _, item := range r.List {
		if len(out) == maxMailboxes {
			break
		}
		var m struct {
			ID        string  `json:"id"`
			Name      string  `json:"name"`
			ParentID  *string `json:"parentId"`
			Role      *string `json:"role"`
			SortOrder int     `json:"sortOrder"`
		}
		if json.Unmarshal(item, &m) != nil || !validID(m.ID) || clip(m.Name, maxString) == "" {
			continue
		}
		b := Mailbox{ID: m.ID, Name: m.Name, SortOrder: m.SortOrder}
		if m.ParentID != nil && validID(*m.ParentID) {
			b.ParentID = *m.ParentID
		}
		if m.Role != nil {
			b.Role = strings.ToLower(clip(*m.Role, 64))
		}
		out = append(out, b)
	}
	return out, clip(r.State, maxString), nil
}

// validID is an Id as RFC 8620 §1.2 has it: 1 to 255 octets of letters, digits, "-" and "_".
func validID(id string) bool {
	if id == "" || len(id) > 255 {
		return false
	}
	for i := 0; i < len(id); i++ {
		b := id[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

// MailboxProps are a mailbox's name and parent ("" for the top), as one is made or changed.
type MailboxProps struct {
	Name, ParentID string
}

func (m MailboxProps) object() map[string]any {
	var parent any
	if m.ParentID != "" {
		parent = m.ParentID
	}
	return map[string]any{"name": m.Name, "parentId": parent}
}

// SetResult is a /set's answer: what was made (by creation id), updated and destroyed, and why
// what was not was refused (by id, the SetError's type).
type SetResult struct {
	Created                              map[string]string
	Updated, Destroyed                   []string
	NotCreated, NotUpdated, NotDestroyed map[string]string
}

// SetMailboxes makes, changes (renamed, moved) and destroys mailboxes in one Mailbox/set; a
// destroyed mailbox's Emails go only from it (onDestroyRemoveEmails: those in it alone are
// destroyed).
func (c *Client) SetMailboxes(ctx context.Context, create, update map[string]MailboxProps, destroy []string) (SetResult, error) {
	fields := map[string]any{"onDestroyRemoveEmails": true}
	if len(create) > 0 {
		made := map[string]any{}
		for cid, m := range create {
			made[cid] = m.object()
		}
		fields["create"] = made
	}
	if len(update) > 0 {
		changed := map[string]any{}
		for id, m := range update {
			changed[id] = m.object()
		}
		fields["update"] = changed
	}
	if len(destroy) > 0 {
		fields["destroy"] = destroy
	}
	return c.setMethod(ctx, "Mailbox/set", fields)
}

func (c *Client) setMethod(ctx context.Context, name string, fields map[string]any) (SetResult, error) {
	responses, err := c.call(ctx, []invocation{{name: name, id: "0", args: c.args(fields)}})
	if err != nil {
		return SetResult{}, err
	}
	raw, err := result(responses, "0", name)
	if err != nil {
		return SetResult{}, err
	}
	return readSetResult(raw)
}

// readSetResult reads a /set's answer, at most maxListed of each.
func readSetResult(raw json.RawMessage) (SetResult, error) {
	var r struct {
		Created      map[string]json.RawMessage `json:"created"`
		Updated      map[string]json.RawMessage `json:"updated"`
		Destroyed    []string                   `json:"destroyed"`
		NotCreated   map[string]json.RawMessage `json:"notCreated"`
		NotUpdated   map[string]json.RawMessage `json:"notUpdated"`
		NotDestroyed map[string]json.RawMessage `json:"notDestroyed"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return SetResult{}, ErrMalformed
	}
	out := SetResult{Created: map[string]string{}, NotCreated: setErrors(r.NotCreated),
		NotUpdated: setErrors(r.NotUpdated), NotDestroyed: setErrors(r.NotDestroyed)}
	for cid, made := range r.Created {
		var m struct {
			ID string `json:"id"`
		}
		if len(out.Created) < maxListed && json.Unmarshal(made, &m) == nil && validID(m.ID) {
			out.Created[cid] = m.ID
		}
	}
	for id := range r.Updated {
		if len(out.Updated) < maxListed && validID(id) {
			out.Updated = append(out.Updated, id)
		}
	}
	for _, id := range r.Destroyed {
		if len(out.Destroyed) < maxListed && validID(id) {
			out.Destroyed = append(out.Destroyed, id)
		}
	}
	slices.Sort(out.Updated)
	return out, nil
}

func setErrors(m map[string]json.RawMessage) map[string]string {
	out := map[string]string{}
	for id, raw := range m {
		if len(out) == maxListed {
			break
		}
		var e struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(raw, &e)
		out[id] = clip(e.Type, 64)
	}
	return out
}

// MARK: emails

// Header is a header field as the server gives it, its value in Raw form (RFC 8621 §4.1.2).
type Header struct{ Name, Value string }

// BodyPart is one part of an email (RFC 8621 §4.1.4).
type BodyPart struct {
	PartID, BlobID, Type, Charset, Name, Disposition, CID string
	Size                                                  int
}

// BodyValue is a text part's content, decoded to UTF-8 (RFC 8621 §4.1.4).
type BodyValue struct {
	Value                        string
	IsTruncated, EncodingProblem bool
}

// Email is an email as Email/get gives it; a property not asked for is its zero value.
type Email struct {
	ID, BlobID, ThreadID string
	MailboxIDs           []string
	Keywords             []string
	Size                 int
	ReceivedAt           time.Time
	Headers              []Header
	Preview              string
	HasAttachment        bool
	Attachments          []BodyPart
	TextBody, HTMLBody   []BodyPart
	// BodyStructure is the email's single parts (leaves) in order, multiparts left out, and
	// Types every part's type, multiparts too.
	BodyStructure []BodyPart
	Types         []string
	// WholeStructure is whether bodyStructure was read whole: every part read, none past the
	// depth or count read. Without it, Types may miss a part.
	WholeStructure bool
	BodyValues     map[string]BodyValue
}

// The properties an email is asked for.
var (
	// PropertiesState are what a sync asks of an email it holds: where it is and its keywords.
	PropertiesState = []string{"id", "mailboxIds", "keywords"}
	// PropertiesRow are what a row is made of.
	PropertiesRow = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "headers",
		"preview", "hasAttachment", "attachments"}
	// PropertiesText are what an open shows first: the text parts and their values.
	PropertiesText = []string{"id", "blobId", "size", "bodyStructure", "textBody", "htmlBody", "bodyValues"}
)

// bodyProperties are the parts' properties asked for.
var bodyProperties = []string{"partId", "blobId", "size", "type", "charset", "name", "disposition", "cid", "subParts"}

// GetOptions are what Email/get is asked for: the properties, and the text and HTML parts' values
// (at most MaxValueBytes each, 0 for the server's choice).
type GetOptions struct {
	Properties             []string
	TextValues, HTMLValues bool
	MaxValueBytes          int
}

func (o GetOptions) fields(ids []string) map[string]any {
	f := map[string]any{"ids": ids, "properties": o.Properties}
	if slices.ContainsFunc(o.Properties, func(p string) bool {
		return p == "attachments" || p == "textBody" || p == "htmlBody" || p == "bodyStructure"
	}) {
		f["bodyProperties"] = bodyProperties
	}
	if o.TextValues {
		f["fetchTextBodyValues"] = true
	}
	if o.HTMLValues {
		f["fetchHTMLBodyValues"] = true
	}
	if o.MaxValueBytes > 0 {
		f["maxBodyValueBytes"] = o.MaxValueBytes
	}
	return f
}

// EmailState is the account's Email state, from an Email/get of no ids: the server answering one
// is the server serving its mail over JMAP.
func (c *Client) EmailState(ctx context.Context) (string, error) {
	responses, err := c.call(ctx, []invocation{
		{name: "Email/get", id: "0", args: c.args(map[string]any{"ids": []string{}, "properties": []string{"id"}})},
	})
	if err != nil {
		return "", err
	}
	raw, err := result(responses, "0", "Email/get")
	if err != nil {
		return "", err
	}
	_, _, state, err := readEmails(raw)
	return state, err
}

// The bytes an email's answer is expected to come to, by what is asked of it, and the most a
// request asks for: requestBudget is an eighth of maxAPIResponse (an email may come to eight times
// what is expected and the answer still be read), and at 1 Mbit/s comes in about 32 s, within
// apiTimeout. An answer over maxAPIResponse all the same is asked for again in halves.
const (
	// stateBytes: an id, its mailboxes and keywords.
	stateBytes = 512
	// rowBytes: a row's properties, its header fields the most of it (a few KiB in most mail).
	rowBytes = 8 << 10
	// valuesBytes: an email's text parts' values when the server chooses how much of them comes.
	valuesBytes = 256 << 10
	// requestBudget is the most an Email/get request is expected to come to.
	requestBudget = 4 << 20
)

// expectedBytes is what one email's answer is expected to come to.
func (o GetOptions) expectedBytes() int {
	switch {
	case o.TextValues || o.HTMLValues:
		values := valuesBytes
		if o.MaxValueBytes > 0 {
			values = 2 * min(o.MaxValueBytes, maxValueBytes)
		}
		return rowBytes + values
	case slices.ContainsFunc(o.Properties, func(p string) bool {
		return p == "headers" || p == "attachments" || p == "bodyStructure" || p == "textBody" || p == "htmlBody"
	}):
		return rowBytes
	}
	return stateBytes
}

// Emails is Email/get of ids, in batches of at most maxObjectsInGet ids, several batches to a
// request within maxCallsInRequest and requestBudget: the emails found, the ids not found, and the
// Email state of the first answer.
func (c *Client) Emails(ctx context.Context, ids []string, o GetOptions) ([]Email, []string, string, error) {
	per := min(c.session.Limits.MaxObjectsInGet, maxGetBatch)
	calls := max(1, c.session.Limits.MaxCallsInRequest)
	perRequest := max(1, min(per*calls, requestBudget/max(o.expectedBytes(), 1)))
	if len(ids) == 0 {
		return c.emailsIn(ctx, ids, o, per)
	}
	found, notFound, state := []Email{}, []string{}, ""
	for start := 0; start < len(ids); start += perRequest {
		list, missing, st, err := c.emailsIn(ctx, ids[start:min(start+perRequest, len(ids))], o, per)
		if err != nil {
			return nil, nil, "", err
		}
		if state == "" {
			state = st
		}
		found = append(found, list...)
		notFound = append(notFound, missing...)
	}
	return found, notFound, state, nil
}

// emailsIn is Email/get of ids in one request, a call per per ids; an answer too large for
// maxAPIResponse is asked for again in halves, down to one id a request.
func (c *Client) emailsIn(ctx context.Context, ids []string, o GetOptions, per int) ([]Email, []string, string, error) {
	chunks := [][]string{}
	for start := 0; start < len(ids); start += per {
		chunks = append(chunks, ids[start:min(start+per, len(ids))])
	}
	if len(chunks) == 0 {
		chunks = append(chunks, []string{}) // asked for none: the state alone
	}
	var batch []invocation
	for j, chunk := range chunks {
		batch = append(batch, invocation{name: "Email/get", id: strconv.Itoa(j), args: c.args(o.fields(chunk))})
	}
	responses, err := c.call(ctx, batch)
	if errors.Is(err, errAnswerTooLarge) && len(ids) > 1 {
		half := len(ids) / 2
		first, missing, state, err := c.emailsIn(ctx, ids[:half], o, per)
		if err != nil {
			return nil, nil, "", err
		}
		second, more, _, err := c.emailsIn(ctx, ids[half:], o, per)
		if err != nil {
			return nil, nil, "", err
		}
		return append(first, second...), append(missing, more...), state, nil
	}
	if err != nil {
		return nil, nil, "", err
	}
	found, notFound, state := []Email{}, []string{}, ""
	for _, call := range batch {
		raw, err := result(responses, call.id, "Email/get")
		if err != nil {
			return nil, nil, "", err
		}
		list, missing, st, err := readEmails(raw)
		if err != nil {
			return nil, nil, "", err
		}
		if state == "" {
			state = st
		}
		found = append(found, list...)
		notFound = append(notFound, missing...)
	}
	return found, notFound, state, nil
}

// readEmails is Email/get's answer: the emails with an id (at most maxListed), the ids not found,
// and the state.
func readEmails(raw json.RawMessage) ([]Email, []string, string, error) {
	var r struct {
		State    string            `json:"state"`
		List     []json.RawMessage `json:"list"`
		NotFound []string          `json:"notFound"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return nil, nil, "", ErrMalformed
	}
	out := []Email{}
	for _, item := range r.List {
		if len(out) == maxListed {
			break
		}
		if e, ok := readEmail(item); ok {
			out = append(out, e)
		}
	}
	var missing []string
	for _, id := range r.NotFound {
		if len(missing) < maxListed && validID(id) {
			missing = append(missing, id)
		}
	}
	return out, missing, clip(r.State, maxString), nil
}

// readEmail is one email; false when it has no id.
func readEmail(raw json.RawMessage) (Email, bool) {
	var m struct {
		ID            string                     `json:"id"`
		BlobID        string                     `json:"blobId"`
		ThreadID      string                     `json:"threadId"`
		MailboxIDs    map[string]bool            `json:"mailboxIds"`
		Keywords      map[string]bool            `json:"keywords"`
		Size          int64                      `json:"size"`
		ReceivedAt    string                     `json:"receivedAt"`
		Headers       []json.RawMessage          `json:"headers"`
		Preview       string                     `json:"preview"`
		HasAttachment bool                       `json:"hasAttachment"`
		Attachments   []json.RawMessage          `json:"attachments"`
		TextBody      []json.RawMessage          `json:"textBody"`
		HTMLBody      []json.RawMessage          `json:"htmlBody"`
		BodyStructure json.RawMessage            `json:"bodyStructure"`
		BodyValues    map[string]json.RawMessage `json:"bodyValues"`
	}
	if json.Unmarshal(raw, &m) != nil || !validID(m.ID) {
		return Email{}, false
	}
	e := Email{ID: m.ID, HasAttachment: m.HasAttachment, Preview: clip(m.Preview, maxPreview)}
	if validID(m.BlobID) {
		e.BlobID = m.BlobID
	}
	if validID(m.ThreadID) {
		e.ThreadID = m.ThreadID
	}
	if m.Size > 0 && m.Size < 1<<40 {
		e.Size = int(m.Size)
	}
	if at, err := time.Parse(time.RFC3339, m.ReceivedAt); err == nil {
		e.ReceivedAt = at
	}
	e.MailboxIDs = trueKeys(m.MailboxIDs, validID)
	e.Keywords = trueKeys(m.Keywords, validKeyword)
	total := 0
	for _, h := range m.Headers {
		if len(e.Headers) == maxHeaders {
			break
		}
		var f struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		if json.Unmarshal(h, &f) != nil || !validFieldName(f.Name) || !utf8.ValidString(f.Value) {
			continue
		}
		if total += len(f.Name) + len(f.Value); total > maxHeaderBytes {
			break
		}
		e.Headers = append(e.Headers, Header{Name: f.Name, Value: f.Value})
	}
	e.Attachments = readParts(m.Attachments)
	e.TextBody = readParts(m.TextBody)
	e.HTMLBody = readParts(m.HTMLBody)
	if len(m.BodyStructure) > 0 {
		e.BodyStructure, e.Types, e.WholeStructure = leaves(m.BodyStructure)
	}
	if len(m.BodyValues) > 0 {
		e.BodyValues = map[string]BodyValue{}
		for id, raw := range m.BodyValues {
			if len(e.BodyValues) == maxPerEmail || clip(id, maxString) == "" {
				continue
			}
			var v struct {
				Value             string `json:"value"`
				IsTruncated       bool   `json:"isTruncated"`
				IsEncodingProblem bool   `json:"isEncodingProblem"`
			}
			if json.Unmarshal(raw, &v) != nil || len(v.Value) > maxValueBytes || !utf8.ValidString(v.Value) {
				continue
			}
			e.BodyValues[id] = BodyValue{Value: v.Value, IsTruncated: v.IsTruncated, EncodingProblem: v.IsEncodingProblem}
		}
	}
	return e, true
}

// trueKeys is the keys set true that are valid, sorted, at most maxPerEmail.
func trueKeys(m map[string]bool, valid func(string) bool) []string {
	out := []string{}
	for k, on := range m {
		if on && valid(k) && len(out) < maxPerEmail {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// validKeyword is a keyword as RFC 8621 §4.1.1 has it: 1 to 255 printable ASCII characters
// without the IMAP atom-specials.
func validKeyword(k string) bool {
	if k == "" || len(k) > 255 {
		return false
	}
	for i := 0; i < len(k); i++ {
		b := k[i]
		if b <= ' ' || b >= 0x7f || strings.IndexByte(`(){]%*"\`, b) >= 0 {
			return false
		}
	}
	return true
}

// validFieldName is a header field's name (RFC 5322 §3.6.8): printable ASCII but the colon.
func validFieldName(n string) bool {
	if n == "" || len(n) > 255 {
		return false
	}
	for i := 0; i < len(n); i++ {
		if b := n[i]; b <= ' ' || b >= 0x7f || b == ':' {
			return false
		}
	}
	return true
}

// readParts is a list of parts, at most maxPerEmail, each with a type.
func readParts(list []json.RawMessage) []BodyPart {
	var out []BodyPart
	for _, raw := range list {
		if len(out) == maxPerEmail {
			break
		}
		if p, ok := readPart(raw); ok {
			out = append(out, p)
		}
	}
	return out
}

func readPart(raw json.RawMessage) (BodyPart, bool) {
	var p struct {
		PartID      *string `json:"partId"`
		BlobID      *string `json:"blobId"`
		Size        int64   `json:"size"`
		Type        string  `json:"type"`
		Charset     *string `json:"charset"`
		Name        *string `json:"name"`
		Disposition *string `json:"disposition"`
		CID         *string `json:"cid"`
	}
	if json.Unmarshal(raw, &p) != nil || clip(p.Type, 255) == "" {
		return BodyPart{}, false
	}
	str := func(s *string) string {
		if s == nil {
			return ""
		}
		return clip(*s, maxString)
	}
	out := BodyPart{PartID: str(p.PartID), Type: strings.ToLower(p.Type), Charset: str(p.Charset), Name: str(p.Name),
		Disposition: strings.ToLower(str(p.Disposition)), CID: str(p.CID)}
	if p.BlobID != nil && validID(*p.BlobID) {
		out.BlobID = *p.BlobID
	}
	if p.Size > 0 && p.Size < 1<<40 {
		out.Size = int(p.Size)
	}
	return out, true
}

// maxDepth bounds how deep a body structure is followed.
const maxDepth = 32

// leaves is a body structure's single parts in order, and every part's type, multiparts too; at
// most maxPerEmail parts, no deeper than maxDepth; and whether it was read whole (none cut or
// unread).
func leaves(raw json.RawMessage) ([]BodyPart, []string, bool) {
	var parts []BodyPart
	var types []string
	whole := len(raw) > 0
	var walk func(raw json.RawMessage, depth int)
	walk = func(raw json.RawMessage, depth int) {
		if depth > maxDepth || len(types) >= maxPerEmail {
			whole = false
			return
		}
		var node struct {
			SubParts []json.RawMessage `json:"subParts"`
		}
		p, ok := readPart(raw)
		if !ok || json.Unmarshal(raw, &node) != nil {
			whole = false
			return
		}
		types = append(types, p.Type)
		if strings.HasPrefix(p.Type, "multipart/") {
			for _, sub := range node.SubParts {
				walk(sub, depth+1)
			}
			return
		}
		parts = append(parts, p)
	}
	walk(raw, 0)
	return parts, types, whole && len(types) > 0
}

// Changes is what changed since a state (RFC 8620 §5.2).
type Changes struct {
	Created, Updated, Destroyed []string
	NewState                    string
	More                        bool
}

// EmailChanges is Email/changes since the state, at most max ids; ErrCannotCalculate when the
// server cannot tell from it.
func (c *Client) EmailChanges(ctx context.Context, since string, max int) (Changes, error) {
	responses, err := c.call(ctx, []invocation{{name: "Email/changes", id: "0",
		args: c.args(map[string]any{"sinceState": since, "maxChanges": max})}})
	if err != nil {
		return Changes{}, err
	}
	raw, err := result(responses, "0", "Email/changes")
	if err != nil {
		return Changes{}, err
	}
	return readChanges(raw)
}

func readChanges(raw json.RawMessage) (Changes, error) {
	var r struct {
		NewState       string   `json:"newState"`
		HasMoreChanges bool     `json:"hasMoreChanges"`
		Created        []string `json:"created"`
		Updated        []string `json:"updated"`
		Destroyed      []string `json:"destroyed"`
	}
	if json.Unmarshal(raw, &r) != nil || clip(r.NewState, maxString) == "" {
		return Changes{}, ErrMalformed
	}
	ids := func(list []string) []string {
		out := []string{}
		for _, id := range list {
			if validID(id) && len(out) < maxListed {
				out = append(out, id)
			}
		}
		return out
	}
	return Changes{Created: ids(r.Created), Updated: ids(r.Updated), Destroyed: ids(r.Destroyed), NewState: r.NewState,
		More: r.HasMoreChanges}, nil
}

// Query is an Email/query (RFC 8621 §4.4), newest first, from Position, at most Limit ids: every
// condition given must hold.
type Query struct {
	// InMailboxes: in any of them; OtherThan: in a mailbox besides these.
	InMailboxes, OtherThan []string
	// After and Before: received at or after, before.
	After, Before time.Time
	// Text and Subject: each found in the email's text (its addresses, subject and body) or its
	// subject.
	Text, Subject []string
	// People: any of them in the fields PeopleIn names ("from", "to", "cc"; all three for none).
	People, PeopleIn []string
	// Seen and Flagged: with or without $seen or $flagged.
	Seen, Flagged *bool
	// Header: a header field (its name) whose value holds the text (RFC 8621 §4.4.1); none when
	// HeaderName is "".
	HeaderName, HeaderValue string
	Position, Limit         int
}

// filter is the query's FilterOperator: AND of its conditions, OR where any of several will do.
func (q Query) filter() map[string]any {
	var all []any
	anyOf := func(key string, values []string) {
		var or []any
		for _, v := range values {
			or = append(or, map[string]any{key: v})
		}
		switch len(or) {
		case 0:
		case 1:
			all = append(all, or[0])
		default:
			all = append(all, map[string]any{"operator": "OR", "conditions": or})
		}
	}
	anyOf("inMailbox", q.InMailboxes)
	if len(q.OtherThan) > 0 {
		all = append(all, map[string]any{"inMailboxOtherThan": q.OtherThan})
	}
	if !q.After.IsZero() {
		all = append(all, map[string]any{"after": q.After.UTC().Format(time.RFC3339)})
	}
	if !q.Before.IsZero() {
		all = append(all, map[string]any{"before": q.Before.UTC().Format(time.RFC3339)})
	}
	for _, w := range q.Text {
		all = append(all, map[string]any{"text": w})
	}
	for _, w := range q.Subject {
		all = append(all, map[string]any{"subject": w})
	}
	if len(q.People) > 0 {
		fields := q.PeopleIn
		if len(fields) == 0 {
			fields = []string{"from", "to", "cc"}
		}
		var or []any
		for _, p := range q.People {
			for _, f := range fields {
				or = append(or, map[string]any{f: p})
			}
		}
		all = append(all, map[string]any{"operator": "OR", "conditions": or})
	}
	keyword := func(on *bool, name string) {
		switch {
		case on == nil:
		case *on:
			all = append(all, map[string]any{"hasKeyword": name})
		default:
			all = append(all, map[string]any{"notKeyword": name})
		}
	}
	keyword(q.Seen, "$seen")
	keyword(q.Flagged, "$flagged")
	if q.HeaderName != "" {
		all = append(all, map[string]any{"header": []string{q.HeaderName, q.HeaderValue}})
	}
	if len(all) == 0 {
		return nil
	}
	return map[string]any{"operator": "AND", "conditions": all}
}

func (q Query) fields() map[string]any {
	f := map[string]any{"sort": []any{map[string]any{"property": "receivedAt", "isAscending": false}},
		"position": max(q.Position, 0), "limit": min(max(q.Limit, 1), maxListed)}
	if filter := q.filter(); filter != nil {
		f["filter"] = filter
	}
	return f
}

// QueryWindow is the ids of what the query finds, newest first, at most most: page after page,
// since a server may answer fewer than asked (its own limit, RFC 8620 §5.5); with the Email state
// taken before the first page (an Email/get of no ids in the same request: changes since it cover
// whatever the pages missed), and whether more was left than came. Each page follows on from the
// last id had (anchor, anchorOffset 1), so an Email that goes or comes between pages moves no
// other out of the window; an anchor gone meanwhile (anchorNotFound) is taken from the ids before
// it, and past anchorTries of them the page is asked by position. At most maxWindowRequests are
// made; what they did not give counts as more left.
func (c *Client) QueryWindow(ctx context.Context, q Query, most int) ([]string, string, bool, error) {
	most = max(most, 1)
	asked := min(most, maxListed)
	first := q.fields()
	first["limit"], first["position"], first["calculateTotal"] = asked, 0, true
	responses, err := c.call(ctx, []invocation{
		{name: "Email/get", id: "0", args: c.args(map[string]any{"ids": []string{}, "properties": []string{"id"}})},
		{name: "Email/query", id: "1", args: c.args(first)},
	})
	if err != nil {
		return nil, "", false, err
	}
	raw, err := result(responses, "0", "Email/get")
	if err != nil {
		return nil, "", false, err
	}
	_, _, state, err := readEmails(raw)
	if err != nil {
		return nil, "", false, err
	}
	raw, err = result(responses, "1", "Email/query")
	if err != nil {
		return nil, "", false, err
	}
	page, err := readQuery(raw)
	if err != nil {
		return nil, "", false, err
	}
	var ids []string
	seen := map[string]bool{}
	for requests := 1; ; requests++ {
		gotten := len(ids)
		for _, id := range page.ids {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if len(ids) >= most {
			return ids[:most], state, len(ids) > most || page.more(asked), nil
		}
		if !page.more(asked) {
			return ids, state, false, nil
		}
		if len(ids) == gotten || requests >= maxWindowRequests {
			// A page that brought nothing new, or the requests spent: the rest is left.
			return ids, state, true, nil
		}
		asked = min(most-len(ids), maxListed)
		if page, err = c.queryAfter(ctx, q, ids, asked); err != nil {
			return nil, "", false, err
		}
	}
}

// anchorTries is how many of the ids had a page may follow on from when the last is gone.
const anchorTries = 4

// queryAfter is the page of the query after the ids had, at most asked: following on from the
// last of them still found (anchor), else by position.
func (c *Client) queryAfter(ctx context.Context, q Query, had []string, asked int) (queryPage, error) {
	for i := len(had) - 1; i >= 0 && i >= len(had)-anchorTries; i-- {
		next := q.fields()
		delete(next, "position")
		next["anchor"], next["anchorOffset"], next["limit"], next["calculateTotal"] = had[i], 1, asked, true
		page, err := c.queryPage(ctx, next)
		var me *MethodError
		if errors.As(err, &me) && me.Type == "anchorNotFound" {
			continue
		}
		return page, err
	}
	next := q.fields()
	next["limit"], next["position"], next["calculateTotal"] = asked, len(had), true
	return c.queryPage(ctx, next)
}

// queryPage is one Email/query of fields.
func (c *Client) queryPage(ctx context.Context, fields map[string]any) (queryPage, error) {
	responses, err := c.call(ctx, []invocation{{name: "Email/query", id: "0", args: c.args(fields)}})
	if err != nil {
		return queryPage{}, err
	}
	raw, err := result(responses, "0", "Email/query")
	if err != nil {
		return queryPage{}, err
	}
	return readQuery(raw)
}

// QueryEmails is Email/query and Email/get of what it found, by back-reference, in one request;
// and whether the query found more than came (the server's limit, or the one asked).
func (c *Client) QueryEmails(ctx context.Context, q Query, o GetOptions) ([]Email, bool, error) {
	get := o.fields(nil)
	delete(get, "ids")
	get["#ids"] = map[string]any{"resultOf": "0", "name": "Email/query", "path": "/ids"}
	query := q.fields()
	query["calculateTotal"] = true
	// The Email/get takes every id the query finds: no more than the server takes in one get, nor
	// than a request's budget brings.
	if asked, ok := query["limit"].(int); ok {
		per := min(c.session.Limits.MaxObjectsInGet, maxGetBatch, requestBudget/max(o.expectedBytes(), 1))
		query["limit"] = max(1, min(asked, per))
	}
	responses, err := c.call(ctx, []invocation{
		{name: "Email/query", id: "0", args: c.args(query)},
		{name: "Email/get", id: "1", args: c.args(get)},
	})
	if err != nil {
		return nil, false, err
	}
	raw, err := result(responses, "0", "Email/query")
	if err != nil {
		return nil, false, err
	}
	page, err := readQuery(raw)
	if err != nil {
		return nil, false, err
	}
	raw, err = result(responses, "1", "Email/get")
	if err != nil {
		return nil, false, err
	}
	list, _, _, err := readEmails(raw)
	asked, _ := query["limit"].(int)
	return list, page.more(asked), err
}

// queryPage is an Email/query answer: its ids, its position, the server's limit when it cut the
// one asked (0 when it did not say), and the total when given (-1 when not).
type queryPage struct {
	ids                    []string
	position, limit, total int
}

// more is whether the query found more past the page's ids, the page asked for asked: by the total
// when given (past the page's position and ids), else by the page being as long as the limit that
// cut it.
func (p queryPage) more(asked int) bool {
	switch {
	case len(p.ids) == 0:
		return false
	case p.total >= 0:
		return p.position+len(p.ids) < p.total
	case p.limit > 0:
		return len(p.ids) >= p.limit
	}
	return len(p.ids) >= asked
}

func readQuery(raw json.RawMessage) (queryPage, error) {
	var r struct {
		IDs      []string `json:"ids"`
		Position int      `json:"position"`
		Limit    *int     `json:"limit"`
		Total    *int     `json:"total"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return queryPage{}, ErrMalformed
	}
	p := queryPage{ids: []string{}, position: max(r.Position, 0), total: -1}
	if r.Limit != nil && *r.Limit > 0 {
		p.limit = *r.Limit
	}
	if r.Total != nil && *r.Total >= 0 {
		p.total = *r.Total
	}
	for _, id := range r.IDs {
		if validID(id) && len(p.ids) < maxListed {
			p.ids = append(p.ids, id)
		}
	}
	return p, nil
}

// EmailUpdate is a change to an Email, as a patch (RFC 8620 §5.3): each keyword set (true) or
// cleared (false), each mailbox it is put in (true) or taken out of (false); the others stay.
type EmailUpdate struct {
	Keywords, Mailboxes map[string]bool
}

func (u EmailUpdate) patch() map[string]any {
	out := map[string]any{}
	for prefix, m := range map[string]map[string]bool{"keywords/": u.Keywords, "mailboxIds/": u.Mailboxes} {
		for name, on := range m {
			if on {
				out[prefix+name] = true
			} else {
				out[prefix+name] = nil
			}
		}
	}
	return out
}

// SetEmails changes Emails and destroys others in one Email/set.
func (c *Client) SetEmails(ctx context.Context, update map[string]EmailUpdate, destroy []string) (SetResult, error) {
	fields := map[string]any{}
	if len(update) > 0 {
		patches := map[string]any{}
		for id, u := range update {
			patches[id] = u.patch()
		}
		fields["update"] = patches
	}
	if len(destroy) > 0 {
		fields["destroy"] = destroy
	}
	return c.setMethod(ctx, "Email/set", fields)
}

// Import makes an email of the blob in the mailboxes with the keywords (Email/import); its id.
func (c *Client) Import(ctx context.Context, blobID string, mailboxes, keywords []string, received time.Time) (string, error) {
	boxes, kws := map[string]bool{}, map[string]bool{}
	for _, m := range mailboxes {
		boxes[m] = true
	}
	for _, k := range keywords {
		kws[k] = true
	}
	one := map[string]any{"blobId": blobID, "mailboxIds": boxes, "keywords": kws}
	if !received.IsZero() {
		one["receivedAt"] = received.UTC().Format(time.RFC3339)
	}
	responses, err := c.call(ctx, []invocation{{name: "Email/import", id: "0",
		args: c.args(map[string]any{"emails": map[string]any{"i": one}})}})
	if err != nil {
		return "", err
	}
	raw, err := result(responses, "0", "Email/import")
	if err != nil {
		return "", err
	}
	r, err := readSetResult(raw)
	if err != nil {
		return "", err
	}
	if id, ok := r.Created["i"]; ok {
		return id, nil
	}
	return "", &MethodError{Type: r.NotCreated["i"]}
}

// MARK: blobs

// Upload keeps data as a blob of the type (RFC 8620 §6.1); its id.
func (c *Client) Upload(ctx context.Context, data []byte, typ string) (string, error) {
	if len(data) > c.session.Limits.MaxSizeUpload {
		return "", ErrTooLarge
	}
	target := expand(c.session.UploadURL, map[string]string{"accountId": c.session.MailAccount})
	if target == "" {
		return "", ErrMalformed
	}
	if err := c.take(ctx, c.uploads); err != nil {
		return "", err
	}
	answer, _, err := c.do(ctx, request{method: "POST", target: target, contentType: typ, body: data, limit: maxResponse,
		wait: blobTimeout, tooLarge: ErrMalformed})
	<-c.uploads
	var h *HTTPError
	if errors.As(err, &h) && h.Status == 404 {
		// The upload url is gone: the session it came from is old, and is read again. No refusal of
		// JMAP, which only the session's own 404 is.
		c.stale.Store(true)
		return "", ErrSessionStale
	}
	if err != nil {
		return "", err
	}
	var r struct {
		BlobID string `json:"blobId"`
	}
	if json.Unmarshal(answer, &r) != nil || !validID(r.BlobID) {
		return "", ErrMalformed
	}
	return r.BlobID, nil
}

// Download is the blob's bytes, at most limit (ErrTooLarge when it is more); a blob the server
// does not have is ErrNotFound.
func (c *Client) Download(ctx context.Context, blobID string, limit int) ([]byte, error) {
	if !validID(blobID) {
		return nil, ErrNotFound
	}
	target := expand(c.session.DownloadURL, map[string]string{"accountId": c.session.MailAccount, "blobId": blobID,
		"name": "message.eml", "type": "message/rfc822"})
	if target == "" {
		return nil, ErrMalformed
	}
	if err := c.take(ctx, c.slots); err != nil {
		return nil, err
	}
	data, _, err := c.do(ctx, request{method: "GET", target: target, limit: max(limit, 1), wait: blobTimeout, tooLarge: ErrTooLarge})
	<-c.slots
	var h *HTTPError
	if errors.As(err, &h) && h.Status == 404 {
		return nil, ErrNotFound
	}
	return data, err
}

// expand fills a url template's variables (RFC 6570 level 1: each value percent-encoded); "" for
// no template.
func expand(template string, values map[string]string) string {
	if template == "" {
		return ""
	}
	var b strings.Builder
	rest := template
	for {
		open := strings.IndexByte(rest, '{')
		if open < 0 {
			b.WriteString(rest)
			return b.String()
		}
		end := strings.IndexByte(rest[open:], '}')
		if end < 0 {
			b.WriteString(rest)
			return b.String()
		}
		b.WriteString(rest[:open])
		b.WriteString(url.PathEscape(values[rest[open+1:open+end]]))
		rest = rest[open+end+1:]
	}
}
