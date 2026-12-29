// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"net/url"
	"strings"
	"unicode/utf8"
)

// UnsubscribeKind is how a list message lets its reader leave the list.
type UnsubscribeKind string

// The ways to leave a list, best first: a POST the engine makes (RFC 8058), a mail the engine
// sends (RFC 2369's mailto), a page the owner opens.
const (
	UnsubscribeNone     UnsubscribeKind = ""
	UnsubscribeOneClick UnsubscribeKind = "oneClick"
	UnsubscribeMail     UnsubscribeKind = "mail"
	UnsubscribeLink     UnsubscribeKind = "link"
)

// Unsubscribe is the way a message offers to leave its list, read from its header fields.
type Unsubscribe struct {
	Kind UnsubscribeKind
	// URI is the https address to POST to or to open; empty for the mail kind.
	URI string
	// List is the key the owner's unsubscribing is kept by: List-Id's id, else the From address,
	// lowercased.
	List string
	// ListName is the list as shown: List-Id's phrase, else its id, else From's name or address.
	ListName string
	// MailTo, MailSubject and MailBody are the mail kind's message (RFC 6068).
	MailTo, MailSubject, MailBody string
}

// Bounds on what a list message's headers are read for.
const (
	maxUnsubscribeHeader = 4 << 10
	maxUnsubscribeURIs   = 8
	maxUnsubscribeURI    = 2048
	maxUnsubscribeText   = 1 << 10
	maxListIDHeader      = 1 << 10
	maxDKIMSignatures    = 16
	maxDKIMSignature     = 8 << 10
	// minHeaderB is the shortest header.b that ties a result to one signature (RFC 6008 § 4 asks
	// for at least 8 characters).
	minHeaderB = 8
)

// Offered is whether the message offers a way to leave its list.
func (u Unsubscribe) Offered() bool { return u.Kind != UnsubscribeNone }

// UnsubscribeOf is the best way a message offers to leave its list, from its header fields in
// their order: one-click when trusted's server vouches for a DKIM signature over both headers,
// else a mailto, else an https page. trusted nil: never one-click.
func UnsubscribeOf(fields []HeaderField, from Address, trusted func(authservID string) bool) Unsubscribe {
	listUnsubscribe, post, listID, seen := "", "", "", map[string]int{}
	for _, f := range fields {
		name := asciiLower(f.Name)
		if seen[name] > 0 {
			seen[name]++
			continue
		}
		switch name {
		case "list-unsubscribe":
			listUnsubscribe = f.Value
		case "list-unsubscribe-post":
			post = f.Value
		case "list-id":
			listID = f.Value
		default:
			continue
		}
		seen[name]++
	}
	// DKIM signs the bottom-most of a repeated field (RFC 6376 § 5.4.2), so with two the one read
	// here may be unsigned: no one-click then.
	repeated := seen["list-unsubscribe"] > 1 || seen["list-unsubscribe-post"] > 1
	var page string
	var to Unsubscribe
	for _, uri := range unsubscribeURIs(listUnsubscribe) {
		if page == "" && isHTTPSLink(uri) {
			page = uri
		}
		if to.MailTo == "" {
			to = mailtoOf(uri)
		}
	}
	var u Unsubscribe
	switch {
	case page != "" && trusted != nil && !repeated && strings.EqualFold(strings.TrimSpace(post), "List-Unsubscribe=One-Click") &&
		dkimCovers(fields, trusted):
		u = Unsubscribe{Kind: UnsubscribeOneClick, URI: page}
	case to.MailTo != "":
		u = to
		u.Kind = UnsubscribeMail
	case page != "":
		u = Unsubscribe{Kind: UnsubscribeLink, URI: page}
	default:
		return Unsubscribe{}
	}
	u.List, u.ListName = listOf(listID, from)
	if u.List == "" {
		return Unsubscribe{}
	}
	return u
}

// unsubscribeURIs are the angle-bracketed URIs of a List-Unsubscribe value (RFC 2369 § 2), the
// space in them taken out, at most maxUnsubscribeURIs considered; a longer one is left out.
func unsubscribeURIs(value string) []string {
	if len(value) > maxUnsubscribeHeader {
		value = value[:maxUnsubscribeHeader]
	}
	var out []string
	for i, item := range splitOutsideBrackets(value) {
		if i >= maxUnsubscribeURIs {
			break
		}
		item = strings.TrimSpace(item)
		if len(item) < 2 || item[0] != '<' || item[len(item)-1] != '>' {
			continue
		}
		uri := strings.Map(func(r rune) rune {
			if isFWS(r) {
				return -1
			}
			return r
		}, item[1:len(item)-1])
		if uri != "" && len(uri) <= maxUnsubscribeURI {
			out = append(out, uri)
		}
	}
	return out
}

// splitOutsideBrackets is value split at each comma outside angle brackets: a mailto between them
// may name several addresses.
func splitOutsideBrackets(value string) []string {
	var parts []string
	start, inside := 0, false
	for i, r := range value {
		switch {
		case r == '<':
			inside = true
		case r == '>':
			inside = false
		case r == ',' && !inside:
			parts = append(parts, value[start:i])
			start = i + 1
		}
	}
	return append(parts, value[start:])
}

// isHTTPSLink is whether uri is an https address with a host, no credentials and no control
// character.
func isHTTPSLink(uri string) bool {
	if strings.IndexFunc(uri, isControl) >= 0 {
		return false
	}
	u, err := url.Parse(uri)
	return err == nil && strings.EqualFold(u.Scheme, "https") && u.Host != "" && u.User == nil && u.Opaque == ""
}

// mailtoOf is the message a mailto URI asks for (ParseMailto): its first address, its subject and
// body, every other address and header field left out; zero when it is no mailto or names no
// address.
func mailtoOf(uri string) Unsubscribe {
	m, ok := ParseMailto(uri)
	if !ok || len(m.To) == 0 {
		return Unsubscribe{}
	}
	return Unsubscribe{MailTo: m.To[0], MailSubject: m.Subject, MailBody: capText(m.Body)}
}

// listOf is the key and the shown name of a message's list: List-Id's (RFC 2919), else From's.
func listOf(listID string, from Address) (key, name string) {
	if len(listID) > maxListIDHeader {
		listID = listID[:maxListIDHeader]
	}
	clean, _ := withoutComments(listID)
	phrase, id := "", strings.TrimSpace(clean)
	if open := strings.LastIndexByte(clean, '<'); open >= 0 {
		if end := strings.IndexByte(clean[open:], '>'); end > 0 {
			phrase, id = strings.TrimSpace(clean[:open]), strings.TrimSpace(clean[open+1:open+end])
		}
	}
	phrase = strings.Map(dropControl, unquoted(phrase))
	id = strings.ToLower(strings.Map(dropControl, id))
	if id != "" && !strings.ContainsFunc(id, isFWS) {
		if phrase == "" {
			phrase = id
		}
		return id, phrase
	}
	name = strings.Map(dropControl, from.Name)
	if name == "" {
		name = from.Email
	}
	return strings.ToLower(from.Email), name
}

// dkimSignature is what one DKIM-Signature says that ties it to a result: its domain, its
// signature (spaces taken out) and the header fields it signs (lowercased).
type dkimSignature struct {
	domain, signature string
	signed            []string
}

// dkimCovers is whether trusted's server vouches for a DKIM signature (dkim=pass, RFC 8601) that
// signs both List-Unsubscribe and List-Unsubscribe-Post (RFC 8058 § 4). A result is tied to its
// signature by header.b (a prefix of its b=), else by header.d when one signature alone has
// that d=.
func dkimCovers(fields []HeaderField, trusted func(authservID string) bool) bool {
	results, ok := trustedResults(fields, trusted)
	if !ok {
		return false
	}
	signatures := dkimSignatures(fields)
	for i, info := range results {
		if i >= maxAuthResultsInfos {
			return false
		}
		tokens := resultTokens(info)
		if len(tokens) == 0 {
			continue
		}
		method, result, _ := strings.Cut(tokens[0], "=")
		method, _, _ = strings.Cut(method, "/")
		if asciiLower(method) != "dkim" || asciiLower(result) != "pass" {
			continue
		}
		if s, ok := tiedSignature(tokens[1:], signatures); ok && s.signs("list-unsubscribe") && s.signs("list-unsubscribe-post") {
			return true
		}
	}
	return false
}

// tiedSignature is the one signature a dkim result's properties name.
func tiedSignature(properties []string, signatures []dkimSignature) (dkimSignature, bool) {
	var b, d string
	for _, p := range properties {
		name, value, _ := strings.Cut(p, "=")
		switch asciiLower(name) {
		case "header.b":
			b = unquoted(value)
		case "header.d":
			d = strings.TrimSuffix(asciiLower(unquoted(value)), ".")
		}
	}
	var found []dkimSignature
	for _, s := range signatures {
		if b != "" && len(b) >= minHeaderB && strings.HasPrefix(s.signature, b) || b == "" && d != "" && s.domain == d {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		return dkimSignature{}, false
	}
	return found[0], true
}

func (s dkimSignature) signs(field string) bool {
	for _, f := range s.signed {
		if f == field {
			return true
		}
	}
	return false
}

// dkimSignatures are the message's DKIM-Signature fields read for their d=, b= and h= tags (RFC
// 6376 § 3.2's tag-list), at most maxDKIMSignatures; one over maxDKIMSignature is left out.
func dkimSignatures(fields []HeaderField) []dkimSignature {
	var out []dkimSignature
	for _, f := range fields {
		if len(out) >= maxDKIMSignatures {
			break
		}
		if asciiLower(f.Name) != "dkim-signature" || len(f.Value) > maxDKIMSignature {
			continue
		}
		var s dkimSignature
		for _, tag := range strings.Split(f.Value, ";") {
			name, value, _ := strings.Cut(tag, "=")
			value = strings.Map(func(r rune) rune {
				if isFWS(r) {
					return -1
				}
				return r
			}, value)
			switch asciiLower(strings.TrimSpace(name)) {
			case "d":
				s.domain = strings.TrimSuffix(asciiLower(value), ".")
			case "b":
				s.signature = value
			case "h":
				for _, h := range strings.Split(value, ":") {
					s.signed = append(s.signed, asciiLower(h))
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// capText is text cut to maxUnsubscribeText bytes on a rune boundary.
func capText(text string) string {
	if len(text) <= maxUnsubscribeText {
		return text
	}
	cut := maxUnsubscribeText
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

func dropControl(r rune) rune {
	if isControl(r) {
		return -1
	}
	return r
}

func dropControlButLF(r rune) rune {
	if r == '\n' {
		return r
	}
	return dropControl(r)
}
