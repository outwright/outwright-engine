// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// BlockPath is the way an account's blocked senders reach Junk.
type BlockPath string

const (
	// BlockPathUndecided: no path chosen yet; no definite answer has come.
	BlockPathUndecided BlockPath = ""
	// BlockPathJMAPSieve: a Sieve script kept over JMAP.
	BlockPathJMAPSieve BlockPath = "jmapSieve"
	// BlockPathManageSieve: a Sieve script kept over ManageSieve.
	BlockPathManageSieve BlockPath = "manageSieve"
	// BlockPathGraphRule: a Microsoft Graph inbox rule.
	BlockPathGraphRule BlockPath = "graphRule"
	// BlockPathEngine: the engine moves new mail itself on sync.
	BlockPathEngine BlockPath = "engine"
)

// OnServer is whether the path keeps the list on the server, which then filters the mail.
func (p BlockPath) OnServer() bool {
	return p == BlockPathJMAPSieve || p == BlockPathManageSieve || p == BlockPathGraphRule
}

// BlockedSender is one address an account sends to Junk, and when it was blocked.
type BlockedSender struct {
	Account   string
	Address   string
	BlockedAt time.Time
}

// BlockChange is a change to an account's list not yet on its server: an address added, or one
// taken off (Remove).
type BlockChange struct {
	Address string
	Remove  bool
}

// MaxBlockAddress is the longest blockable address, in bytes (RFC 5321's path limit, less the
// angle brackets).
const MaxBlockAddress = 254

// BlockAddress is s as a blockable address, lowercased, when it is one: one bare addr-spec (no
// display name, angle brackets or comment), at most MaxBlockAddress bytes, with no quote,
// backslash or control character, so it can go into a Sieve script or a rule as it is.
func BlockAddress(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > MaxBlockAddress {
		return "", false
	}
	if !utf8.ValidString(s) {
		return "", false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '"' || r == '\\' {
			return "", false
		}
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s {
		return "", false
	}
	lower := strings.ToLower(s)
	if len(lower) > MaxBlockAddress || !utf8.ValidString(lower) {
		return "", false
	}
	return lower, true
}
