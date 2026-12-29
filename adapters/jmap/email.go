// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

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
