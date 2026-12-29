// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"net/netip"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// HeaderField is one header field of a message, unfolded, as it stands among the others.
type HeaderField struct {
	Name, Value string
}

// Bounds on reading an Authentication-Results header: how long it may be (a longer one vouches
// for nothing) and how many results of it are read.
const (
	maxAuthResultsBytes = 8 << 10
	maxAuthResultsInfos = 64
)

// DMARCVouched is the From domain (in IDNA's ASCII form) the owner's server says passed DMARC
// (RFC 7489), read from a message's header fields in their order, the topmost first. The verdict
// is the topmost Authentication-Results header (RFC 8601) whose authserv-id trusted takes (the
// owner's server's); those of other ids are other servers' hops and are passed over. It relies on
// the server removing or renaming an incoming header that claims its own id, as RFC 8601 § 5
// requires, so the topmost of its own is the one it wrote. Only its first dmarc result is read,
// and it vouches only when that is pass with a header.from that is a domain (an address there
// vouches for nothing); nothing below it is read, and one that cannot be read whole (an
// unended comment or quote, over 8 KiB) vouches for nothing.
func DMARCVouched(fields []HeaderField, trusted func(authservID string) bool) string {
	results, ok := trustedResults(fields, trusted)
	if !ok {
		return ""
	}
	return dmarcPass(results)
}

// trustedResults are the results (resinfos) of the topmost Authentication-Results header whose
// authserv-id trusted takes, as DMARCVouched reads it; false when there is none, or it cannot be
// read whole.
func trustedResults(fields []HeaderField, trusted func(authservID string) bool) ([]string, bool) {
	for _, f := range fields {
		// Field names are ASCII (RFC 5322 § 2.2), compared without case in ASCII alone: Unicode
		// folding would take a long s (U+017F) for an s.
		if asciiLower(f.Name) != "authentication-results" {
			continue
		}
		value, cut := f.Value, len(f.Value) > maxAuthResultsBytes
		if cut {
			value = value[:maxAuthResultsBytes]
		}
		clean, whole := withoutComments(value)
		parts := splitOutsideQuotes(clean, ';')
		id, _, _ := strings.Cut(strings.Trim(strings.Map(spaceForFWS, parts[0]), " "), " ")
		if !trusted(strings.ToLower(unquoted(id))) {
			continue
		}
		if cut || !whole {
			return nil, false
		}
		return parts[1:], true
	}
	return nil, false
}

// asciiLower is text with its ASCII capitals made small, every other byte as it is.
func asciiLower(text string) string {
	b := []byte(text)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func spaceForFWS(r rune) rune {
	if isFWS(r) {
		return ' '
	}
	return r
}

// dmarcPass is the header.from domain of a header's first dmarc result when it is pass; "" for
// any other result, none, or a header.from that is no domain.
func dmarcPass(results []string) string {
	for i, info := range results {
		if i >= maxAuthResultsInfos {
			return ""
		}
		tokens := resultTokens(info)
		if len(tokens) == 0 {
			continue
		}
		method, result, ok := strings.Cut(tokens[0], "=")
		method, _, _ = strings.Cut(method, "/")
		if !ok || !strings.EqualFold(method, "dmarc") {
			continue
		}
		if asciiLower(result) != "pass" {
			return ""
		}
		for _, token := range tokens[1:] {
			name, value, ok := strings.Cut(token, "=")
			if !ok || !strings.EqualFold(name, "header.from") {
				continue
			}
			// A domain written with its root's dot is the same domain.
			sender, domain, isAddress := pictureSender(strings.TrimSuffix(unquoted(value), "."))
			if sender == "" || isAddress {
				return ""
			}
			return domain
		}
		return ""
	}
	return ""
}

// resultTokens are a resinfo's words (method=result, then each ptype.property=value), the CFWS
// RFC 8601 allows around = and . taken out; a quoted value stays whole.
func resultTokens(info string) []string {
	var tokens []string
	var b strings.Builder
	quoted, escaped := false, false
	flush := func() {
		if b.Len() > 0 {
			tokens = append(tokens, b.String())
			b.Reset()
		}
	}
	runes := []rune(info)
	for i, r := range runes {
		switch {
		case escaped:
			escaped = false
			b.WriteRune(r)
		case quoted && r == '\\':
			escaped = true
			b.WriteRune(r)
		case r == '"':
			quoted = !quoted
			b.WriteRune(r)
		case !quoted && isFWS(r):
			// A space next to = or . joins its words; any other ends one.
			prev, next := lastByte(b.String()), nextWordRune(runes, i)
			if prev == '=' || prev == '.' || next == '=' || next == '.' {
				continue
			}
			flush()
		default:
			b.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// withoutComments is text with each comment (RFC 5322's, nested, with its quoted pairs) made a
// space; whole is false when a comment or a quoted string does not end.
func withoutComments(text string) (string, bool) {
	var b strings.Builder
	depth, quoted, escaped := 0, false, false
	for _, r := range text {
		switch {
		case escaped:
			escaped = false
			if depth == 0 {
				b.WriteRune(r)
			}
		case r == '\\' && (quoted || depth > 0):
			escaped = true
			if depth == 0 {
				b.WriteRune(r)
			}
		case depth == 0 && r == '"':
			quoted = !quoted
			b.WriteRune(r)
		case !quoted && r == '(':
			if depth == 0 {
				b.WriteRune(' ')
			}
			depth++
		case depth > 0 && r == ')':
			depth--
		case depth > 0:
		default:
			b.WriteRune(r)
		}
	}
	return b.String(), depth == 0 && !quoted && !escaped
}

// splitOutsideQuotes is text split at each sep not inside a quoted string; one part at least.
func splitOutsideQuotes(text string, sep rune) []string {
	var parts []string
	start, quoted, escaped := 0, false, false
	for i, r := range text {
		switch {
		case escaped:
			escaped = false
		case quoted && r == '\\':
			escaped = true
		case r == '"':
			quoted = !quoted
		case !quoted && r == sep:
			parts = append(parts, text[start:i])
			start = i + 1
		}
	}
	return append(parts, text[start:])
}

// unquoted is a value without its quotes and quoted pairs.
func unquoted(value string) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return value
	}
	var b strings.Builder
	escaped := false
	for _, r := range value[1 : len(value)-1] {
		if !escaped && r == '\\' {
			escaped = true
			continue
		}
		escaped = false
		b.WriteRune(r)
	}
	return b.String()
}

func isFWS(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }

func lastByte(text string) byte {
	if text == "" {
		return 0
	}
	return text[len(text)-1]
}

func nextWordRune(runes []rune, i int) rune {
	for _, r := range runes[i+1:] {
		if !isFWS(r) {
			return r
		}
	}
	return 0
}

// OwnAuthServ is which authserv-ids are the owner's own server's, whose verdicts are believed:
// the account's IMAP host, or a host of the same registered domain (by the public suffix list; a
// host that is an address is itself alone). An id is matched lowercased, a trailing dot dropped.
// Only an account over IMAP has one: a Microsoft account's mail (Graph) is vouched for by none.
func OwnAuthServ(imapHost string) func(authservID string) bool {
	host := normalHost(imapHost)
	registered, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil || isAddressHost(host) {
		registered = ""
	}
	return func(authservID string) bool {
		id := normalHost(authservID)
		if id == "" || host == "" {
			return false
		}
		if id == host {
			return true
		}
		if registered == "" || isAddressHost(id) {
			return false
		}
		other, err := publicsuffix.EffectiveTLDPlusOne(id)
		return err == nil && other == registered
	}
}

// normalHost is a host lowercased, its trailing dot dropped; "" for text that is no host name or
// address.
func normalHost(text string) string {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(text)), ".")
	if isAddressHost(host) || isDomain(host) {
		return host
	}
	return ""
}

func isAddressHost(host string) bool {
	_, err := netip.ParseAddr(host)
	return err == nil
}
