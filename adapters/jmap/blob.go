// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

// MARK: blobs

// Upload keeps data as a blob of the type (RFC 8620 §6.1); its id.
func (c *Client) Upload(ctx context.Context, data []byte, typ string) (string, error) {
	return c.upload(ctx, c.session.MailAccount, data, typ)
}

// upload is Upload to the account.
func (c *Client) upload(ctx context.Context, account string, data []byte, typ string) (string, error) {
	if len(data) > c.session.Limits.MaxSizeUpload {
		return "", ErrTooLarge
	}
	target := expand(c.session.UploadURL, map[string]string{"accountId": account})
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
	return c.download(ctx, c.session.MailAccount, blobID, "message.eml", "message/rfc822", limit)
}

// download is Download from the account, named and typed so.
func (c *Client) download(ctx context.Context, account, blobID, name, typ string, limit int) ([]byte, error) {
	if !validID(blobID) {
		return nil, ErrNotFound
	}
	target := expand(c.session.DownloadURL, map[string]string{"accountId": account, "blobId": blobID,
		"name": name, "type": typ})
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
