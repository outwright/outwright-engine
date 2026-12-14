// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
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

// MailFolders is every mail folder, child folders walked (at most maxMailFolders, maxFolderDepth
// deep), each well-known folder named.
func (c *Client) MailFolders(ctx context.Context) ([]MailFolder, error) {
	type level struct {
		path  string
		depth int
	}
	queue := []level{{"me/mailFolders", 0}}
	seen := map[string]bool{}
	var found []MailFolder
	for len(queue) > 0 && len(found) < maxMailFolders {
		next := queue[0]
		queue = queue[1:]
		first, err := c.url(next.path, param{"$select", "id,displayName,parentFolderId,childFolderCount"},
			param{"$top", strconv.Itoa(mailPageSize)})
		if err != nil {
			return nil, err
		}
		pages, err := c.pages(ctx, first, preferListing)
		if err != nil {
			return nil, err
		}
		for _, page := range pages {
			folders, children, err := folderEntries(page)
			if err != nil {
				return nil, err
			}
			for i, f := range folders {
				if seen[f.ID] || len(found) >= maxMailFolders {
					continue
				}
				seen[f.ID] = true
				if next.depth == 0 {
					f.ParentID = ""
				}
				found = append(found, f)
				if children[i] && next.depth+1 <= maxFolderDepth {
					queue = append(queue, level{"me/mailFolders/" + segment(f.ID) + "/childFolders", next.depth + 1})
				}
			}
		}
	}
	for _, name := range WellKnownFolders {
		id, ok, err := c.wellKnown(ctx, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for i := range found {
			if found[i].ID == id {
				found[i].WellKnown = name
			}
		}
	}
	return found, nil
}

// wellKnown is the id of the folder Graph knows by name; false when the account has none.
func (c *Client) wellKnown(ctx context.Context, name string) (string, bool, error) {
	u, err := c.url("me/mailFolders/"+segment(name), param{"$select", "id"})
	if err != nil {
		return "", false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{prefer: preferImmutable})
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	m, ok := objectOf(data)
	if !ok {
		return "", false, fail(KindMalformed)
	}
	id, ok := idString(m["id"])
	return id, ok, nil
}

// folderEntries is the folders of one listing page, and whether each has child folders.
func folderEntries(page []byte) ([]MailFolder, []bool, error) {
	list, err := entries(page)
	if err != nil {
		return nil, nil, err
	}
	var folders []MailFolder
	var children []bool
	for _, e := range list {
		id, ok := idString(e["id"])
		if !ok {
			continue
		}
		parent, _ := idString(e["parentFolderId"])
		name, _ := e["displayName"].(string)
		count, _ := e["childFolderCount"].(float64)
		folders = append(folders, MailFolder{ID: id, ParentID: parent, DisplayName: prefix(name, maxFolderName)})
		children = append(children, count > 0)
	}
	return folders, children, nil
}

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
	for range maxPages {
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

// MailMIME is the message's MIME, KindTooLarge past limit bytes.
func (c *Client) MailMIME(ctx context.Context, id string, limit int) ([]byte, error) {
	u, err := c.url("me/messages/" + segment(id) + "/$value")
	if err != nil {
		return nil, err
	}
	return c.send(ctx, http.MethodGet, u, request{prefer: preferImmutable, accept: "*/*", limit: max(limit, 1)})
}

// MailHeaders is the header block ("Name: value\r\n" lines) of each message Graph has headers
// for, CR, LF and NUL stripped from every name and value; the others are absent.
func (c *Client) MailHeaders(ctx context.Context, ids []string) (map[string][]byte, error) {
	out := map[string][]byte{}
	err := c.batchGet(ctx, ids, "internetMessageHeaders", func(id string, status int, body []byte) {
		if status != http.StatusOK {
			return
		}
		if block := headerBlock(body); len(block) > 0 {
			out[id] = block
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// MailState is the read, flag and folder of each message Graph has, and the ids it has not.
func (c *Client) MailState(ctx context.Context, ids []string) (map[string]MailMessage, []string, error) {
	found := map[string]MailMessage{}
	var missing []string
	err := c.batchGet(ctx, ids, "id,isRead,flag,parentFolderId", func(id string, status int, body []byte) {
		switch status {
		case http.StatusOK:
			if m, ok := mailMessage(body); ok {
				m.ID = id
				found[id] = m
			}
		case http.StatusNotFound:
			missing = append(missing, id)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	return found, missing, nil
}

// subAnswer is one answer in a $batch.
type subAnswer struct {
	id         string
	status     int
	retryAfter string
	body       []byte
}

// batchGet asks GET me/messages/{id}?$select=selection of each id, batchSize per $batch, and
// hands each answer but a throttled one to each. A throttled sub-request is a server's ask to wait
// as a 429 of the whole request is: noted on the server's pause (the longest Retry-After of its
// batch) and asked again once the pause is over, at most retry.Tries times: throttled still, the
// call is KindThrottled. A context that ends during a wait ends the call (KindNet).
func (c *Client) batchGet(ctx context.Context, ids []string, selection string, each func(id string, status int, body []byte)) error {
	var todo []string
	unique := map[string]bool{}
	for _, id := range ids {
		if _, ok := idString(id); ok && !unique[id] {
			unique[id] = true
			todo = append(todo, id)
		}
	}
	for start := 0; start < len(todo); start += batchSize {
		chunk := todo[start:min(len(todo), start+batchSize)]
		for tries := 0; len(chunk) > 0; tries++ {
			answers, err := c.batch(ctx, chunk, selection)
			if err != nil {
				return err
			}
			var throttled []string
			var asked time.Duration
			code := ""
			for _, a := range answers {
				if a.status == http.StatusTooManyRequests || a.status == http.StatusServiceUnavailable {
					throttled = append(throttled, a.id)
					d, _ := httpx.RetryAfter(a.retryAfter, time.Now())
					asked = max(asked, d)
					code = strconv.Itoa(a.status)
					continue
				}
				each(a.id, a.status, a.body)
			}
			if len(throttled) == 0 {
				break
			}
			if asked == 0 {
				// The $batch itself was answered, which starts the server's backoff over: the
				// sub-requests' own asks in a row decide it.
				asked = c.pauses().Backoff(tries)
			}
			server := c.pauseKey(ctx)
			c.pauses().Busy("graph", server, http.MethodPost, code, asked)
			if tries >= retry.Tries {
				return fail(KindThrottled)
			}
			if err := c.pauses().Wait(ctx, server); err != nil {
				return netErr(ctx)
			}
			chunk = throttled
		}
	}
	return nil
}

// pauseKey is the key the HTTP client pauses this account's requests to Graph under
// (httpx.PauseKey): Graph throttles each mailbox apart.
func (c *Client) pauseKey(ctx context.Context) string {
	bearer, err := c.token(ctx)
	if err != nil {
		return httpx.Server(c.base)
	}
	return httpx.PauseKey(c.base, "Bearer "+lineconn.Clean(bearer.Reveal()))
}

// batch posts one $batch of GETs of ids (at most batchSize) and is the answers, each under its id.
func (c *Client) batch(ctx context.Context, ids []string, selection string) ([]subAnswer, error) {
	type sub struct {
		ID      string            `json:"id"`
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	subs := make([]sub, 0, len(ids))
	for i, id := range ids {
		subs = append(subs, sub{ID: strconv.Itoa(i), Method: http.MethodGet,
			URL:     "/me/messages/" + segment(id) + "?$select=" + selection,
			Headers: map[string]string{"Prefer": preferImmutable}})
	}
	body, err := json.Marshal(map[string]any{"requests": subs})
	if err != nil {
		return nil, fail(KindMalformed)
	}
	u, err := c.url("$batch")
	if err != nil {
		return nil, err
	}
	data, err := c.send(ctx, http.MethodPost, u, request{body: body, prefer: preferImmutable})
	if err != nil {
		return nil, err
	}
	answers, err := batchAnswers(data, len(ids))
	if err != nil {
		return nil, err
	}
	for i := range answers {
		n, err := strconv.Atoi(answers[i].id)
		if err != nil || n < 0 || n >= len(ids) {
			continue
		}
		answers[i].id = ids[n]
	}
	return answers, nil
}

// batchAnswers is a $batch answer's sub-answers whose id is an index below n, the first of each.
func batchAnswers(data []byte, n int) ([]subAnswer, error) {
	var root struct {
		Responses []json.RawMessage `json:"responses"`
	}
	if err := json.Unmarshal(data, &root); err != nil {
		return nil, fail(KindMalformed)
	}
	seen := map[int]bool{}
	var out []subAnswer
	for _, raw := range root.Responses {
		var a struct {
			ID      string            `json:"id"`
			Status  int               `json:"status"`
			Headers map[string]string `json:"headers"`
			Body    json.RawMessage   `json:"body"`
		}
		if json.Unmarshal(raw, &a) != nil {
			continue
		}
		index, err := strconv.Atoi(a.ID)
		if err != nil || index < 0 || index >= n || seen[index] {
			continue
		}
		seen[index] = true
		var wait string
		for k, v := range a.Headers {
			if strings.EqualFold(k, "Retry-After") {
				wait = v
			}
		}
		out = append(out, subAnswer{id: a.ID, status: a.Status, retryAfter: wait, body: a.Body})
	}
	return out, nil
}

// headerBlock is a message JSON's internetMessageHeaders as "Name: value\r\n" lines: a name that is
// not a header field name is left out, CR, LF and NUL are stripped from values, and the block
// stops at maxHeaders lines or maxHeaderBytes.
func headerBlock(data []byte) []byte {
	m, ok := objectOf(data)
	if !ok {
		return nil
	}
	list, _ := m["internetMessageHeaders"].([]any)
	var block bytes.Buffer
	lines := 0
	for _, item := range list {
		h, _ := item.(map[string]any)
		name, _ := h["name"].(string)
		value, _ := h["value"].(string)
		if !isFieldName(name) {
			continue
		}
		value = stripLine(value)
		if lines == maxHeaders || block.Len()+len(name)+len(value)+4 > maxHeaderBytes {
			break
		}
		block.WriteString(name)
		block.WriteString(": ")
		block.WriteString(value)
		block.WriteString("\r\n")
		lines++
	}
	return block.Bytes()
}

// isFieldName is whether name is an RFC 5322 field name: printable ASCII but colon, not empty.
func isFieldName(name string) bool {
	if name == "" || len(name) > 256 {
		return false
	}
	for i := range len(name) {
		if b := name[i]; b < 33 || b > 126 || b == ':' {
			return false
		}
	}
	return true
}

// stripLine is s without CR, LF or NUL, its invalid UTF-8 replaced.
func stripLine(s string) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, s)
}

// MARK: writes

// The limits of what is sent to Graph.
const (
	// graphMIMELimit is the request body Graph takes: a MIME send or draft whose base64 is longer
	// goes another way.
	graphMIMELimit = 4_000_000
	// uploadThreshold is the attachment past which it goes by an upload session.
	uploadThreshold = 3 * 1024 * 1024
	// uploadChunk is one PUT of an upload session.
	uploadChunk = 3 * 1024 * 1024
	// maxUploadAnswer is an upload session's answer to one chunk.
	maxUploadAnswer = 64 << 10
)

// uploadHosts are the hosts an upload session's uploadUrl may name.
var uploadHosts = []string{"outlook.office.com", "outlook.office365.com"}

// microsoftUpload is whether u is an https URL on one of uploadHosts, on the default port and
// with no user in it.
func microsoftUpload(u *url.URL) bool {
	return strings.EqualFold(u.Scheme, "https") && u.User == nil && u.Port() == "" &&
		slices.Contains(uploadHosts, strings.ToLower(u.Hostname()))
}

// OutgoingParts is a message to make a draft of as JSON: its headers (X- headers, Message-ID,
// In-Reply-To and References are kept; the others are the fields here), people, body (HTML when
// given, else text) and attachments.
type OutgoingParts struct {
	Headers              map[string]string
	From                 *MailAddress
	Subject              string
	To, Cc, Bcc, ReplyTo []MailAddress
	BodyHTML, BodyText   string
	Attachments          []OutgoingAttachment
}

// OutgoingAttachment is a file attached to an outgoing message; Inline with ContentID for a
// picture the HTML body shows.
type OutgoingAttachment struct {
	Name, ContentType, ContentID string
	Inline                       bool
	Data                         []byte
}

// messagePath is the path of message id, with more segments after it.
func messagePath(id string, more ...string) string {
	return strings.Join(append([]string{"me/messages", segment(id)}, more...), "/")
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

// SetRead marks the message read or unread.
func (c *Client) SetRead(ctx context.Context, id string, read bool) error {
	_, err := c.call(ctx, http.MethodPatch, messagePath(id), map[string]any{"isRead": read})
	return err
}

// SetFlagged flags the message or clears its flag.
func (c *Client) SetFlagged(ctx context.Context, id string, flagged bool) error {
	status := "notFlagged"
	if flagged {
		status = "flagged"
	}
	_, err := c.call(ctx, http.MethodPatch, messagePath(id), map[string]any{"flag": map[string]any{"flagStatus": status}})
	return err
}

// MoveMessage moves the message to the folder toFolderID (an id or a well-known name); the
// message's id after the move.
func (c *Client) MoveMessage(ctx context.Context, id, toFolderID string) (string, error) {
	data, err := c.call(ctx, http.MethodPost, messagePath(id, "move"), map[string]any{"destinationId": toFolderID})
	if err != nil {
		return "", err
	}
	return answerID(data)
}

// ReportMessage reports the message to Microsoft as action (junk, phish or notJunk), without
// asking Graph to move it: the caller moves it as any move.
func (c *Client) ReportMessage(ctx context.Context, id, action string) error {
	_, err := c.call(ctx, http.MethodPost, messagePath(id, "reportMessage"),
		map[string]any{"ReportAction": action, "IsMessageMoveRequested": false})
	return err
}

// DeleteMessage deletes the message for good.
func (c *Client) DeleteMessage(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodDelete, messagePath(id), nil)
	return err
}

// CreateMailFolder makes a folder named name under parentID ("" for the top of the mailbox).
func (c *Client) CreateMailFolder(ctx context.Context, parentID, name string) (MailFolder, error) {
	path := "me/mailFolders"
	if parentID != "" {
		path += "/" + segment(parentID) + "/childFolders"
	}
	data, err := c.call(ctx, http.MethodPost, path, map[string]any{"displayName": stripLine(name)})
	if err != nil {
		return MailFolder{}, err
	}
	return createdFolder(data, parentID)
}

// createdFolder is the folder a create answers, under parentID.
func createdFolder(data []byte, parentID string) (MailFolder, error) {
	m, ok := objectOf(data)
	if !ok {
		return MailFolder{}, fail(KindMalformed)
	}
	id, ok := idString(m["id"])
	if !ok {
		return MailFolder{}, fail(KindMalformed)
	}
	shown, _ := m["displayName"].(string)
	return MailFolder{ID: id, ParentID: parentID, DisplayName: prefix(shown, maxFolderName)}, nil
}

// RenameMailFolder renames the folder.
func (c *Client) RenameMailFolder(ctx context.Context, id, name string) error {
	_, err := c.call(ctx, http.MethodPatch, "me/mailFolders/"+segment(id), map[string]any{"displayName": stripLine(name)})
	return err
}

// MoveMailFolder moves the folder under toParentID ("" for the top of the mailbox).
func (c *Client) MoveMailFolder(ctx context.Context, id, toParentID string) error {
	if toParentID == "" {
		toParentID = "msgfolderroot"
	}
	_, err := c.call(ctx, http.MethodPost, "me/mailFolders/"+segment(id)+"/move", map[string]any{"destinationId": toParentID})
	return err
}

// DeleteMailFolder deletes the folder, and all in it, for good (a plain DELETE would only move it
// to Deleted Items).
func (c *Client) DeleteMailFolder(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodPost, "me/mailFolders/"+segment(id)+"/permanentDelete", nil)
	return err
}

// mimeBody is mime as the base64 body Graph takes, ErrTooLargeForMIME past graphMIMELimit.
func mimeBody(mime []byte) ([]byte, error) {
	if base64.StdEncoding.EncodedLen(len(mime)) > graphMIMELimit {
		return nil, fail(KindTooLargeForMIME)
	}
	out := make([]byte, base64.StdEncoding.EncodedLen(len(mime)))
	base64.StdEncoding.Encode(out, mime)
	return out, nil
}

// postMIME posts mime, base64 as text/plain, to path.
func (c *Client) postMIME(ctx context.Context, path string, mime []byte) ([]byte, error) {
	body, err := mimeBody(mime)
	if err != nil {
		return nil, err
	}
	u, err := c.url(path)
	if err != nil {
		return nil, err
	}
	return c.send(ctx, http.MethodPost, u, request{body: body, contentType: "text/plain", prefer: preferImmutable})
}

// SendMIME sends the MIME message; Graph takes its recipients from its headers (Bcc included) and
// files a copy in Sent Items. ErrTooLargeForMIME, before anything is sent, past Graph's limit.
func (c *Client) SendMIME(ctx context.Context, mime []byte) error {
	_, err := c.postMIME(ctx, "me/sendMail", mime)
	return err
}

// SaveDraftMIME stores the MIME message in Drafts; its id. ErrTooLargeForMIME, before anything
// is sent, past Graph's limit.
func (c *Client) SaveDraftMIME(ctx context.Context, mime []byte) (string, error) {
	data, err := c.postMIME(ctx, "me/mailFolders/drafts/messages", mime)
	if err != nil {
		return "", err
	}
	return answerID(data)
}

// recipientJSON is a recipient list as Graph's JSON, empty (not null) for none.
func recipientJSON(list []MailAddress) []any {
	out := make([]any, 0, len(list))
	for _, a := range list {
		out = append(out, addressJSON(a))
	}
	return out
}

func addressJSON(a MailAddress) map[string]any {
	e := map[string]any{"address": stripLine(a.Email)}
	if a.Name != "" {
		e["name"] = stripLine(a.Name)
	}
	return map[string]any{"emailAddress": e}
}

// SendDraft sends the draft; Graph files it in Sent Items.
func (c *Client) SendDraft(ctx context.Context, id string) error {
	_, err := c.call(ctx, http.MethodPost, messagePath(id, "send"), nil)
	return err
}

// The MAPI properties a draft made as JSON carries its threading headers in.
const (
	propInReplyTo  = "String 0x1042"
	propReferences = "String 0x1039"
)

// draftJSON is p as Graph's message JSON, without attachments.
func draftJSON(p OutgoingParts) map[string]any {
	m := map[string]any{"subject": stripLine(p.Subject)}
	if p.BodyHTML != "" {
		m["body"] = map[string]any{"contentType": "html", "content": p.BodyHTML}
	} else {
		m["body"] = map[string]any{"contentType": "text", "content": p.BodyText}
	}
	if p.From != nil {
		m["from"] = addressJSON(*p.From)
	}
	for key, list := range map[string][]MailAddress{"toRecipients": p.To, "ccRecipients": p.Cc, "bccRecipients": p.Bcc, "replyTo": p.ReplyTo} {
		if len(list) > 0 {
			m[key] = recipientJSON(list)
		}
	}
	names := make([]string, 0, len(p.Headers))
	for name := range p.Headers {
		names = append(names, name)
	}
	slices.Sort(names)
	var custom, props []any
	for _, name := range names {
		value := stripLine(p.Headers[name])
		switch lower := strings.ToLower(name); {
		case lower == "message-id":
			m["internetMessageId"] = value
		case lower == "in-reply-to":
			props = append(props, map[string]any{"id": propInReplyTo, "value": value})
		case lower == "references":
			props = append(props, map[string]any{"id": propReferences, "value": value})
		case strings.HasPrefix(lower, "x-") && isFieldName(name):
			custom = append(custom, map[string]any{"name": name, "value": value})
		}
	}
	if len(custom) > 0 {
		m["internetMessageHeaders"] = custom
	}
	if len(props) > 0 {
		m["singleValueExtendedProperties"] = props
	}
	return m
}

// attachmentJSON is a as a fileAttachment's JSON.
func attachmentJSON(a OutgoingAttachment) map[string]any {
	m := map[string]any{"@odata.type": "#microsoft.graph.fileAttachment", "name": stripLine(a.Name),
		"contentType": stripLine(a.ContentType), "contentBytes": base64.StdEncoding.EncodeToString(a.Data),
		"isInline": a.Inline}
	if a.ContentID != "" {
		m["contentId"] = stripLine(a.ContentID)
	}
	return m
}

// CreateDraftParts makes a draft from p as JSON, for a message past Graph's MIME limit: small
// attachments go in the draft's request while it stays within the limit, the rest each by a
// request of its own, and those past uploadThreshold by an upload session. A draft left half
// made is deleted. Its id.
func (c *Client) CreateDraftParts(ctx context.Context, p OutgoingParts) (string, error) {
	message := draftJSON(p)
	base, err := json.Marshal(message)
	if err != nil {
		return "", fail(KindMalformed)
	}
	size := len(base) + len(`,"attachments":[]`)
	var inline []any
	var later []OutgoingAttachment
	for _, a := range p.Attachments {
		if len(a.Data) > uploadThreshold {
			later = append(later, a)
			continue
		}
		object := attachmentJSON(a)
		data, err := json.Marshal(object)
		if err != nil {
			return "", fail(KindMalformed)
		}
		if size+len(data)+1 > graphMIMELimit {
			later = append(later, a)
			continue
		}
		size += len(data) + 1
		inline = append(inline, object)
	}
	if size > graphMIMELimit {
		return "", fail(KindTooLarge)
	}
	if len(inline) > 0 {
		message["attachments"] = inline
	}
	data, err := c.call(ctx, http.MethodPost, "me/messages", message)
	if err != nil {
		return "", err
	}
	id, err := answerID(data)
	if err != nil {
		return "", err
	}
	for _, a := range later {
		if err := c.attach(ctx, id, a); err != nil {
			cleanup, cancel := ForCleanup(ctx)
			_ = c.DeleteMessage(cleanup, id)
			cancel()
			return "", err
		}
	}
	return id, nil
}

// attach adds a to the draft id: by a request of its own when it fits one, else by an upload
// session.
func (c *Client) attach(ctx context.Context, id string, a OutgoingAttachment) error {
	if len(a.Data) <= uploadThreshold {
		object := attachmentJSON(a)
		if data, err := json.Marshal(object); err == nil && len(data) <= graphMIMELimit {
			_, err := c.call(ctx, http.MethodPost, messagePath(id, "attachments"), object)
			return err
		}
	}
	item := map[string]any{"attachmentType": "file", "name": stripLine(a.Name), "size": len(a.Data),
		"contentType": stripLine(a.ContentType), "isInline": a.Inline}
	if a.ContentID != "" {
		item["contentId"] = stripLine(a.ContentID)
	}
	data, err := c.call(ctx, http.MethodPost, messagePath(id, "attachments", "createUploadSession"),
		map[string]any{"AttachmentItem": item})
	if err != nil {
		return err
	}
	u, err := uploadURL(data)
	if err != nil {
		return err
	}
	return c.upload(ctx, u, a.Data)
}

// uploadURL is an upload session's uploadUrl.
func uploadURL(data []byte) (*url.URL, error) {
	m, ok := objectOf(data)
	if !ok {
		return nil, fail(KindMalformed)
	}
	link, _ := m["uploadUrl"].(string)
	if link == "" || len(link) > maxLink {
		return nil, fail(KindMalformed)
	}
	u, err := url.Parse(link)
	if err != nil {
		return nil, fail(KindMalformed)
	}
	return u, nil
}

// upload puts data to an upload session's URL in chunks of uploadChunk. The URL authorizes the
// upload itself: no bearer token goes with it, and only to a Microsoft upload host.
func (c *Client) upload(ctx context.Context, u *url.URL, data []byte) error {
	allowed := c.uploadAllowed
	if allowed == nil {
		allowed = microsoftUpload
	}
	if !allowed(u) {
		return fail(KindOffHost)
	}
	for start := 0; start < len(data); start += uploadChunk {
		end := min(len(data), start+uploadChunk)
		if err := c.putChunk(ctx, u, data[start:end], start, len(data)); err != nil {
			return err
		}
	}
	return nil
}

// putChunk puts one chunk (a throttle is waited out by the HTTP client).
func (c *Client) putChunk(ctx context.Context, u *url.URL, chunk []byte, start, total int) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(chunk))
	if err != nil {
		return fail(KindMalformed)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Range", lineconn.Clean("bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(start+len(chunk)-1)+"/"+strconv.Itoa(total)))
	answer, err := cappedFetch(ctx, c.http(), req, maxUploadAnswer)
	if err != nil {
		return err
	}
	if answer.status >= 200 && answer.status < 300 {
		return nil
	}
	return failureWith(answer.status, answer.body)
}
