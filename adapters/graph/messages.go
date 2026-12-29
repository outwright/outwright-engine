// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/retry"
)

// One message's content and changes.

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
			c.pauses().BusyIn(c.named(ctx), "graph", server, http.MethodPost, code, asked)
			if tries >= retry.Tries {
				c.pauses().GaveUp(c.named(ctx), "graph", server, http.MethodPost, code)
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

// messagePath is the path of message id, with more segments after it.
func messagePath(id string, more ...string) string {
	return strings.Join(append([]string{"me/messages", segment(id)}, more...), "/")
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
