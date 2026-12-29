// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	return c.callUsing(ctx, mailCapability, calls)
}

// callUsing is call with core and the capability in using.
func (c *Client) callUsing(ctx context.Context, capability string, calls []invocation) (map[string]invocation, error) {
	if c.api == nil {
		return nil, ErrMalformed
	}
	methodCalls := make([]any, 0, len(calls))
	for _, call := range calls {
		methodCalls = append(methodCalls, []any{call.name, call.args, call.id})
	}
	body, err := json.Marshal(map[string]any{"using": []string{coreCapability, capability}, "methodCalls": methodCalls})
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
		limit: c.apiLimit(), wait: apiTimeout, tooLarge: errAnswerTooLarge})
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
