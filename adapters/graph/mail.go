// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The caps on what is read of mail.
const (
	// maxMailFolders is the folders of one mailbox read; the rest are left out.
	maxMailFolders = 2000
	// maxFolderDepth is how deep child folders are walked.
	maxFolderDepth = 32
	maxFolderName  = 256
	maxSubject     = 4096
	maxPreview     = 1024
	maxMessageID   = 998
	maxName        = 256
	maxAddress     = 320
	maxRecipients  = 500
	// maxLink is a next or delta link's length.
	maxLink = 16 << 10
	// maxHeaders and maxHeaderBytes cap one message's header block.
	maxHeaders     = 1000
	maxHeaderBytes = 256 << 10
	// batchSize is the sub-requests of one $batch, Graph's limit.
	batchSize = 20
	// mailPageSize is the messages or folders Graph is asked to put on one page.
	mailPageSize = 200
	// maxMailTop is the most messages one older-mail or search call asks for.
	maxMailTop = 1000
)

// The Prefer headers of mail calls: every one asks for immutable ids, listings also for pages of
// mailPageSize.
var (
	preferImmutable = `IdType="ImmutableId"`
	preferListing   = preferImmutable + ", odata.maxpagesize=" + strconv.Itoa(mailPageSize)
)

// WellKnownFolders are the names Graph knows mail folders by, besides their ids.
var WellKnownFolders = []string{"inbox", "sentitems", "drafts", "deleteditems", "junkemail", "archive", "outbox"}

// MailFolder is a mail folder; ParentID is the folder it is under ("" for a top-level one, under
// the mailbox's root), WellKnown its well-known name or "".
type MailFolder struct{ ID, ParentID, DisplayName, WellKnown string }

// MailAddress is a person on a message.
type MailAddress struct{ Name, Email string }

// MailMessage is what a message row needs, as Graph's JSON gives it. IsMeeting: Graph keeps it as
// a meeting message (an invitation, an update, a cancellation or an answer), by its type.
type MailMessage struct {
	ID, FolderID, Subject, InternetMessageID, ConversationID, Preview string
	From                                                              *MailAddress
	To, Cc                                                            []MailAddress
	Received                                                          time.Time
	IsRead, Flagged, HasAttachments, IsDraft, IsMeeting               bool
}

// meetingType is the @odata.type every meeting message's type starts with: eventMessage itself,
// eventMessageRequest and eventMessageResponse.
const meetingType = "#microsoft.graph.eventMessage"

// MailDelta is one page of a folder's delta: Next while more pages remain, Delta on the last (the
// link the next sync starts from).
type MailDelta struct {
	Changed     []MailMessage
	Removed     []string
	Next, Delta string
}

// messageSelect is the $select of a message row.
const messageSelect = "id,parentFolderId,subject,from,toRecipients,ccRecipients,receivedDateTime,isRead,flag," +
	"hasAttachments,isDraft,bodyPreview,internetMessageId,conversationId"

// MailDeltaPage is one page of folderID's delta: from link when given (a next or delta link kept
// from before), else the first page of the messages received since since. A link Graph refuses is
// ErrDeltaExpired.
func (c *Client) MailDeltaPage(ctx context.Context, folderID string, since time.Time, link string) (MailDelta, error) {
	var u *url.URL
	if link == "" {
		first, err := c.url("me/mailFolders/"+segment(folderID)+"/messages/delta",
			param{"$filter", "receivedDateTime ge " + queryTime(since)}, param{"$select", messageSelect})
		if err != nil {
			return MailDelta{}, err
		}
		u = first
	} else {
		parsed, err := url.Parse(link)
		if err != nil || len(link) > maxLink {
			return MailDelta{}, fail(KindMalformed)
		}
		u = parsed
	}
	data, err := c.send(ctx, http.MethodGet, u, request{prefer: preferListing})
	var e *Error
	if errors.As(err, &e) && (e.Status == http.StatusGone || e.Code == "SyncStateNotFound") {
		return MailDelta{}, &Error{Kind: KindDeltaExpired, Status: e.Status, Code: e.Code}
	}
	if err != nil {
		return MailDelta{}, err
	}
	return deltaPage(data)
}

// deltaPage is a delta answer's changes, removals and link.
func deltaPage(data []byte) (MailDelta, error) {
	root, err := rootObject(data)
	if err != nil {
		return MailDelta{}, err
	}
	var delta MailDelta
	for _, raw := range rawEntries(root) {
		m, ok := objectOf(raw)
		if !ok {
			continue
		}
		if _, removed := m["@removed"]; removed {
			if id, ok := idString(m["id"]); ok {
				delta.Removed = append(delta.Removed, id)
			}
			continue
		}
		if msg, ok := messageOf(m); ok {
			delta.Changed = append(delta.Changed, msg)
		}
	}
	delta.Next, err = linkText(root, "@odata.nextLink")
	if err != nil {
		return MailDelta{}, err
	}
	delta.Delta, err = linkText(root, "@odata.deltaLink")
	if err != nil {
		return MailDelta{}, err
	}
	if (delta.Next == "") == (delta.Delta == "") {
		return MailDelta{}, fail(KindMalformed)
	}
	return delta, nil
}

// linkText is the link under key, "" when there is none.
func linkText(root map[string]json.RawMessage, key string) (string, error) {
	raw, ok := root[key]
	if !ok {
		return "", nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil || text == "" || len(text) > maxLink {
		return "", fail(KindMalformed)
	}
	if _, err := url.Parse(text); err != nil {
		return "", fail(KindMalformed)
	}
	return text, nil
}

// mailMessage is a message's JSON read as a row; false without an id.
func mailMessage(data []byte) (MailMessage, bool) {
	m, ok := objectOf(data)
	if !ok {
		return MailMessage{}, false
	}
	return messageOf(m)
}

func messageOf(m map[string]any) (MailMessage, bool) {
	id, ok := idString(m["id"])
	if !ok {
		return MailMessage{}, false
	}
	folder, _ := idString(m["parentFolderId"])
	conversation, _ := idString(m["conversationId"])
	subject, _ := m["subject"].(string)
	preview, _ := m["bodyPreview"].(string)
	messageID, _ := m["internetMessageId"].(string)
	received, _ := Instant(m["receivedDateTime"])
	isRead, _ := m["isRead"].(bool)
	hasAttachments, _ := m["hasAttachments"].(bool)
	isDraft, _ := m["isDraft"].(bool)
	flag, _ := m["flag"].(map[string]any)
	status, _ := flag["flagStatus"].(string)
	kind, _ := m["@odata.type"].(string)
	msg := MailMessage{IsMeeting: strings.HasPrefix(kind, meetingType), ID: id, FolderID: folder, Subject: prefix(subject, maxSubject), Preview: prefix(preview, maxPreview),
		InternetMessageID: prefix(messageID, maxMessageID), ConversationID: conversation, Received: received,
		IsRead: isRead, Flagged: status == "flagged", HasAttachments: hasAttachments, IsDraft: isDraft,
		To: recipients(m["toRecipients"]), Cc: recipients(m["ccRecipients"])}
	if from, ok := mailAddress(m["from"]); ok {
		msg.From = &from
	}
	return msg, true
}

// mailAddress is a Graph recipient ({"emailAddress":{"name","address"}}); false when it names no one.
func mailAddress(v any) (MailAddress, bool) {
	r, _ := v.(map[string]any)
	e, _ := r["emailAddress"].(map[string]any)
	name, _ := e["name"].(string)
	email, _ := e["address"].(string)
	if name == "" && email == "" {
		return MailAddress{}, false
	}
	return MailAddress{Name: prefix(name, maxName), Email: prefix(email, maxAddress)}, true
}

// recipients is a recipient list, at most maxRecipients.
func recipients(v any) []MailAddress {
	list, _ := v.([]any)
	var out []MailAddress
	for _, item := range list {
		if len(out) == maxRecipients {
			break
		}
		if a, ok := mailAddress(item); ok {
			out = append(out, a)
		}
	}
	return out
}

// messagePage is a listing page's messages and next link ("" on the last).
func messagePage(data []byte) ([]MailMessage, string, error) {
	root, err := rootObject(data)
	if err != nil {
		return nil, "", err
	}
	var found []MailMessage
	for _, raw := range rawEntries(root) {
		if m, ok := objectOf(raw); ok {
			if msg, ok := messageOf(m); ok {
				found = append(found, msg)
			}
		}
	}
	next, err := linkText(root, "@odata.nextLink")
	if err != nil {
		return nil, "", err
	}
	return found, next, nil
}

// MailOlder lists folderID's messages received before before (at or before it when inclusive),
// newest first, in pages of up to size, handing each page to page until it answers false; whether
// the listing ended. Graph's next links carry the listing past $top, at most maxPages pages.
func (c *Client) MailOlder(ctx context.Context, folderID string, before time.Time, inclusive bool, size int,
	page func([]MailMessage) (bool, error)) (bool, error) {
	op := "lt"
	if inclusive {
		op = "le"
	}
	first, err := c.url("me/mailFolders/"+segment(folderID)+"/messages",
		param{"$filter", "receivedDateTime " + op + " " + queryTime(before)}, param{"$orderby", "receivedDateTime desc"},
		param{"$top", strconv.Itoa(min(max(size, 1), maxMailTop))}, param{"$select", messageSelect})
	if err != nil {
		return false, err
	}
	return c.messagePages(ctx, first, page)
}

// MailSearch is at most n of folderID's messages Graph finds for the KQL query kql.
func (c *Client) MailSearch(ctx context.Context, folderID, kql string, n int) ([]MailMessage, error) {
	n = min(max(n, 1), maxMailTop)
	quoted := `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", " ", "\n", " ", "\x00", "").Replace(kql) + `"`
	first, err := c.url("me/mailFolders/"+segment(folderID)+"/messages",
		param{"$search", quoted}, param{"$top", strconv.Itoa(n)}, param{"$select", messageSelect})
	if err != nil {
		return nil, err
	}
	found, err := c.messages(ctx, first, n)
	if err != nil {
		return nil, err
	}
	return c.immutable(ctx, found)
}

// immutable is the messages with their immutable ids (ImmutableIDs); one Graph no longer has is
// left out.
func (c *Client) immutable(ctx context.Context, messages []MailMessage) ([]MailMessage, error) {
	ids := make([]string, 0, len(messages))
	for _, m := range messages {
		ids = append(ids, m.ID)
	}
	to, err := c.ImmutableIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]MailMessage, 0, len(messages))
	for _, m := range messages {
		if id, ok := to[m.ID]; ok {
			m.ID = id
			out = append(out, m)
		}
	}
	return out, nil
}

// ImmutableIDs is each message's immutable id, under the id it was asked by: $search answers with
// Graph's regular ids whatever Prefer asks (Outlook.com, 2026-11-25), and a message known by its
// immutable id would be taken for another. translateExchangeIds turns the ids; one it does not
// turn (already immutable, or gone) is looked up, which answers with the immutable id where
// Prefer is honoured. An id Graph no longer has is left out.
func (c *Client) ImmutableIDs(ctx context.Context, ids []string) (map[string]string, error) {
	var todo []string
	asked := map[string]bool{}
	for _, id := range ids {
		if _, ok := idString(id); ok && !asked[id] {
			asked[id] = true
			todo = append(todo, id)
		}
	}
	to := map[string]string{}
	for start := 0; start < len(todo); start += maxTranslate {
		if err := c.translate(ctx, todo[start:min(len(todo), start+maxTranslate)], to); err != nil {
			return nil, err
		}
	}
	var rest []string
	for _, id := range todo {
		if _, ok := to[id]; !ok {
			rest = append(rest, id)
		}
	}
	err := c.batchGet(ctx, rest, "id", func(id string, status int, body []byte) {
		if status != http.StatusOK {
			return
		}
		if m, ok := mailMessage(body); ok && m.ID != "" {
			to[id] = m.ID
		}
	})
	if err != nil {
		return nil, err
	}
	return to, nil
}

// maxTranslate is the most ids one translateExchangeIds takes.
const maxTranslate = 1000

// translate adds to to the immutable id translateExchangeIds gives each of ids (at most
// maxTranslate), under the id asked by; one it gives none for is left out. Graph wants every id
// of a call of one type: a call it refuses (400) is asked again in halves, so an id it takes is
// not held back by one it does not, at most twice as many calls as ids. A call Graph forbids
// (403, 404) turns no id; any other failure is the error.
func (c *Client) translate(ctx context.Context, ids []string, to map[string]string) error {
	if len(ids) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{"inputIds": ids,
		"sourceIdType": "restId", "targetIdType": "restImmutableEntryId"})
	if err != nil {
		return fail(KindMalformed)
	}
	u, err := c.url("me/translateExchangeIds")
	if err != nil {
		return err
	}
	data, err := c.send(ctx, http.MethodPost, u, request{body: body, prefer: preferImmutable})
	switch {
	case errors.Is(err, ErrForbidden) || errors.Is(err, ErrNotFound):
		return nil
	case errors.Is(err, &Error{Kind: KindStatus, Status: http.StatusBadRequest}):
		if len(ids) == 1 {
			return nil
		}
		half := len(ids) / 2
		if err := c.translate(ctx, ids[:half], to); err != nil {
			return err
		}
		return c.translate(ctx, ids[half:], to)
	case err != nil:
		return err
	}
	root, err := rootObject(data)
	if err != nil {
		return err
	}
	asked := map[string]bool{}
	for _, id := range ids {
		asked[id] = true
	}
	for _, raw := range rawEntries(root) {
		m, ok := objectOf(raw)
		if !ok {
			continue
		}
		source, okSource := idString(m["sourceId"])
		target, okTarget := idString(m["targetId"])
		if okSource && okTarget && asked[source] {
			to[source] = target
		}
	}
	return nil
}

// MailByState is at most n of folderID's messages, newest first, whose read state is read and
// whose flag is flagged, each only when set: what KQL cannot ask. Neither set asks nothing.
// receivedDateTime leads the filter, as Graph wants of a property it is ordered by.
func (c *Client) MailByState(ctx context.Context, folderID string, read, flagged *bool, n int) ([]MailMessage, error) {
	if read == nil && flagged == nil {
		return nil, nil
	}
	n = min(max(n, 1), maxMailTop)
	filter := "receivedDateTime ge 1900-01-01T00:00:00Z"
	if read != nil {
		filter += " and isRead eq " + strconv.FormatBool(*read)
	}
	if flagged != nil {
		op := "eq"
		if !*flagged {
			op = "ne"
		}
		filter += " and flag/flagStatus " + op + " 'flagged'"
	}
	first, err := c.url("me/mailFolders/"+segment(folderID)+"/messages",
		param{"$filter", filter}, param{"$orderby", "receivedDateTime desc"},
		param{"$top", strconv.Itoa(n)}, param{"$select", messageSelect})
	if err != nil {
		return nil, err
	}
	return c.messages(ctx, first, n)
}

// maxSameMessageID is the most messages one look for a Message-ID gives.
const maxSameMessageID = 50

// MailWithMessageID is the ids of folderID's messages whose internetMessageId is messageID (at
// most maxSameMessageID): what a create whose answer was lost may have made.
func (c *Client) MailWithMessageID(ctx context.Context, folderID, messageID string) ([]string, error) {
	messageID = stripLine(messageID)
	quoted := "'" + strings.ReplaceAll(messageID, "'", "''") + "'"
	first, err := c.url("me/mailFolders/"+segment(folderID)+"/messages",
		param{"$filter", "internetMessageId eq " + quoted}, param{"$top", strconv.Itoa(maxSameMessageID)},
		param{"$select", "id,internetMessageId"})
	if err != nil {
		return nil, err
	}
	found, err := c.messages(ctx, first, maxSameMessageID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(found))
	for _, m := range found {
		if m.InternetMessageID == messageID {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// messages is at most n messages of a listing, its pages followed on the Graph host.
func (c *Client) messages(ctx context.Context, first *url.URL, n int) ([]MailMessage, error) {
	var found []MailMessage
	_, err := c.messagePages(ctx, first, func(page []MailMessage) (bool, error) {
		found = append(found, page[:min(len(page), n-len(found))]...)
		return len(found) < n, nil
	})
	if err != nil {
		return nil, err
	}
	return found, nil
}

// messagePages hands a listing's pages, from first on, to page until it answers false; whether the
// listing ended (no next link), at most maxPages pages.
func (c *Client) messagePages(ctx context.Context, first *url.URL, page func([]MailMessage) (bool, error)) (bool, error) {
	next := first
	seen := map[string]bool{first.String(): true}
	for range c.pageLimit() {
		data, err := c.send(ctx, http.MethodGet, next, request{prefer: preferListing})
		if err != nil {
			return false, err
		}
		found, link, err := messagePage(data)
		if err != nil {
			return false, err
		}
		goOn, err := page(found)
		if err != nil {
			return false, err
		}
		if link == "" {
			return true, nil
		}
		if !goOn {
			return false, nil
		}
		u, err := url.Parse(link)
		if err != nil {
			return false, fail(KindMalformed)
		}
		if seen[u.String()] {
			return false, fail(KindLoop)
		}
		seen[u.String()] = true
		next = u
	}
	return false, nil
}

// call sends a JSON body (nil for none) to path with immutable ids asked, and is the answer.
func (c *Client) call(ctx context.Context, method, path string, body any) ([]byte, error) {
	u, err := c.url(path)
	if err != nil {
		return nil, err
	}
	r := request{prefer: preferImmutable}
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, fail(KindMalformed)
		}
		r.body = data
	}
	return c.send(ctx, method, u, r)
}

// answerID is the id of the object an answer gives.
func answerID(data []byte) (string, error) {
	m, ok := objectOf(data)
	if !ok {
		return "", fail(KindMalformed)
	}
	id, ok := idString(m["id"])
	if !ok {
		return "", fail(KindMalformed)
	}
	return id, nil
}
