// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

// FeedAnswer is what fetching a published calendar gave: Unchanged (304, what is held stands),
// or its body with the validators to ask with next time (each empty when not given).
type FeedAnswer struct {
	Unchanged          bool
	Body               []byte
	ETag, LastModified string
}

// FeedClient fetches a published calendar: one GET without credentials, conditional when the
// last answer gave an ETag or Last-Modified (RFC 9110 › 13). HTTPS only; redirects only to HTTPS.
type FeedClient struct {
	// HTTP is the client to send with; nil is NewHTTPClient's.
	HTTP *http.Client
}

// Fetch fetches the feed at u.
func (f FeedClient) Fetch(ctx context.Context, u *url.URL, etag, lastModified string) (FeedAnswer, error) {
	header := map[string]string{"Accept": "text/calendar"}
	if etag != "" {
		header["If-None-Match"] = etag
	}
	if lastModified != "" {
		header["If-Modified-Since"] = lastModified
	}
	c := Client{HTTP: f.HTTP}
	reply, err := c.Send(ctx, http.MethodGet, u, header, nil)
	if err != nil {
		return FeedAnswer{}, err
	}
	switch {
	case reply.Status >= 200 && reply.Status <= 299:
		return FeedAnswer{Body: reply.Body, ETag: reply.Header.Get("ETag"), LastModified: reply.Header.Get("Last-Modified")}, nil
	case reply.Status == http.StatusNotModified:
		return FeedAnswer{Unchanged: true}, nil
	case reply.Status == 401 || reply.Status == 403:
		return FeedAnswer{}, fail(KindUnauthorized)
	case reply.Status == 404 || reply.Status == 410:
		return FeedAnswer{}, fail(KindNotFound)
	}
	return FeedAnswer{}, statusError(reply.Status)
}

// FeedAddress is the address the owner typed, without white space (an address has none; a link
// broken across lines in a mail does), with webcal:// read as https://; false unless it is HTTPS
// with a host (plain HTTP to this computer only, for tests).
func FeedAddress(text string) (*url.URL, bool) {
	trimmed := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
	if len(trimmed) >= 9 && strings.EqualFold(trimmed[:9], "webcal://") {
		trimmed = "https://" + trimmed[9:]
	}
	u, err := url.Parse(trimmed)
	if err != nil || !schemeAllowed(u) {
		return nil, false
	}
	return u, true
}
