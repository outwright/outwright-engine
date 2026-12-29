// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The bounds on what a mailto link gives.
const (
	// maxMailtoLink is the longest link read; a longer one is refused.
	maxMailtoLink = 64 << 10
	// maxMailtoAddresses is the most addresses kept, to, cc and bcc together.
	maxMailtoAddresses = 100
	// maxMailtoBody is the longest body kept, in bytes.
	maxMailtoBody = 64 << 10
)

// Mailto is the message a mailto link asks for (RFC 6068): its addresses, each once, its subject
// and its body. Every other header field the link names is dropped (RFC 6068 §5), and its text is
// someone else's.
type Mailto struct {
	To, Cc, Bcc []string
	// Subject has no control character; Body's lines end in LF.
	Subject, Body string
}

// ParseMailto reads a mailto link: the addresses of its path and of its to, cc and bcc fields, its
// subject and its body, the field names in any case and the values percent-decoded. An address that
// does not read as one is left out, and at most maxMailtoAddresses are kept. False for a link that
// is not a mailto link, or longer than maxMailtoLink.
func ParseMailto(uri string) (Mailto, bool) {
	const scheme = "mailto:"
	if len(uri) < len(scheme) || len(uri) > maxMailtoLink || !strings.EqualFold(uri[:len(scheme)], scheme) {
		return Mailto{}, false
	}
	rest := uri[len(scheme):]
	// A fragment (RFC 3986) is no part of the message.
	if i := strings.IndexByte(rest, '#'); i >= 0 {
		rest = rest[:i]
	}
	path, query, _ := strings.Cut(rest, "?")
	var m Mailto
	seen := map[string]bool{}
	add := func(list *[]string, text string) {
		for _, part := range strings.Split(text, ",") {
			if len(seen) >= maxMailtoAddresses {
				return
			}
			decoded, err := url.PathUnescape(part)
			if err != nil || strings.IndexFunc(decoded, isControl) >= 0 {
				continue
			}
			addr, err := mail.ParseAddress(strings.TrimSpace(decoded))
			if err != nil || addr.Address == "" || seen[strings.ToLower(addr.Address)] || !plainAddress(addr.Address) {
				continue
			}
			seen[strings.ToLower(addr.Address)] = true
			*list = append(*list, addr.Address)
		}
	}
	add(&m.To, path)
	for _, field := range strings.Split(query, "&") {
		name, value, _ := strings.Cut(field, "=")
		switch asciiLower(decodedOrRaw(name)) {
		case "to":
			add(&m.To, value)
		case "cc":
			add(&m.Cc, value)
		case "bcc":
			add(&m.Bcc, value)
		case "subject":
			// A line break goes as a header's unfolding removes it (RFC 5322 §2.2.3), as the
			// unsubscribe reading always took it.
			m.Subject = capText(strings.Map(dropControl, decodedOrRaw(value)))
		case "body":
			m.Body = capBytes(strings.Map(dropControlButLF, strings.ReplaceAll(decodedOrRaw(value), "\r\n", "\n")), maxMailtoBody)
		}
	}
	m.To, m.Cc, m.Bcc = slices.Clip(m.To), slices.Clip(m.Cc), slices.Clip(m.Bcc)
	return m, true
}

// capBytes is text cut to at most limit bytes on a rune boundary.
func capBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

// plainAddress is whether an address reads back as itself: no space and nothing a quoted local
// part would need, so it goes into a recipient field as it is.
func plainAddress(address string) bool {
	if strings.ContainsFunc(address, unicode.IsSpace) {
		return false
	}
	again, err := mail.ParseAddress(address)
	return err == nil && again.Address == address
}

// decodedOrRaw is text percent-decoded; text with a stray percent sign ("50% off") is taken as it
// is, since an app writes such links.
func decodedOrRaw(text string) string {
	if decoded, err := url.PathUnescape(text); err == nil {
		return decoded
	}
	return text
}
