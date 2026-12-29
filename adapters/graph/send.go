// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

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

// PostMIME stores the MIME message in the folder; its id. ErrTooLargeForMIME, before anything is
// sent, past Graph's limit.
func (c *Client) PostMIME(ctx context.Context, folderID string, mime []byte) (string, error) {
	data, err := c.postMIME(ctx, "me/mailFolders/"+segment(folderID)+"/messages", mime)
	if err != nil {
		return "", err
	}
	return answerID(data)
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
		if len(a.Data) > c.limits().UploadThreshold {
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
	if len(a.Data) <= c.limits().UploadThreshold {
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
	chunk := c.limits().UploadChunk
	for start := 0; start < len(data); start += chunk {
		end := min(len(data), start+chunk)
		if err := c.putChunk(ctx, u, data[start:end], start, len(data)); err != nil {
			return err
		}
	}
	return nil
}

// putChunk puts one chunk (a throttle is waited out by the HTTP client).
func (c *Client) putChunk(ctx context.Context, u *url.URL, chunk []byte, start, total int) error {
	req, err := http.NewRequestWithContext(c.named(ctx), http.MethodPut, u.String(), bytes.NewReader(chunk))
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

// PostFile makes a message in the folder carrying data as its one file, named name: for what is
// past PostMIME's limit, the file going by an upload session. Its id; a message whose file did not
// go up is deleted again.
func (c *Client) PostFile(ctx context.Context, folderID, name string, data []byte) (string, error) {
	answer, err := c.call(ctx, http.MethodPost, "me/mailFolders/"+segment(folderID)+"/messages",
		map[string]any{"subject": stripLine(name)})
	if err != nil {
		return "", err
	}
	id, err := answerID(answer)
	if err != nil {
		return "", err
	}
	if err := c.attach(ctx, id, OutgoingAttachment{Name: name, ContentType: "application/octet-stream", Data: data}); err != nil {
		cleanup, done := ForCleanup(ctx)
		defer done()
		// Left behind it is a message with no file, which reads as no message of the caller's.
		_ = c.DeleteMessage(cleanup, id)
		return "", err
	}
	return id, nil
}

// MessageFile is the content of the message's file named name, at most limit bytes (KindTooLarge
// past it), read as it is (/$value, no base64); false when the message has no such file.
func (c *Client) MessageFile(ctx context.Context, id, name string, limit int) ([]byte, bool, error) {
	u, err := c.url(messagePath(id, "attachments"), param{"$select", "id,name"})
	if err != nil {
		return nil, false, err
	}
	listed, err := c.send(ctx, http.MethodGet, u, request{prefer: preferImmutable})
	if err != nil {
		return nil, false, err
	}
	file, ok, err := fileNamed(listed, name)
	if err != nil || !ok {
		return nil, false, err
	}
	u, err = c.url(messagePath(id, "attachments", file, "$value"))
	if err != nil {
		return nil, false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{prefer: preferImmutable, accept: "*/*", limit: max(limit, 1)})
	if err != nil {
		return nil, false, err
	}
	if len(data) > limit {
		return nil, false, fail(KindTooLarge)
	}
	return data, true, nil
}

// fileNamed is the id of the file named name in a listing of a message's attachments.
func fileNamed(listing []byte, name string) (string, bool, error) {
	list, err := entries(listing)
	if err != nil {
		return "", false, err
	}
	for _, e := range list {
		if n, _ := e["name"].(string); n != name {
			continue
		}
		if id, ok := idString(e["id"]); ok {
			return id, true, nil
		}
	}
	return "", false, nil
}
