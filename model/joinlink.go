// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"net/url"
	"strings"
)

// maxJoinLink is the longest meeting link kept.
const maxJoinLink = 2048

// JoinLink is raw as a meeting link to keep: trimmed, https with a host and no credentials, at most
// 2048 bytes; false for anything else.
func JoinLink(raw string) (string, bool) {
	link := strings.TrimSpace(raw)
	if link == "" || len(link) > maxJoinLink || strings.IndexFunc(link, isControl) >= 0 {
		return "", false
	}
	u, err := url.Parse(link)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.Opaque != "" {
		return "", false
	}
	return link, true
}
