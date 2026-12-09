// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"strings"
	"testing"
)

// ownServer trusts mail.example.org's verdicts alone.
func ownServer(id string) bool { return id == "mail.example.org" }

// received is the line the owner's server adds; foreign another server's.
const (
	received = "from mx.sender.example (mx.sender.example [192.0.2.1])\r\n\tby mail.example.org (Stalwart) with ESMTPS id 1; Mon, 2 Nov 2026 09:00:00 +0000"
	foreign  = "from mx.sender.example by mx.elsewhere.example with ESMTP; Mon, 2 Nov 2026 08:59:00 +0000"
)

func ar(value string) HeaderField  { return HeaderField{Name: "Authentication-Results", Value: value} }
func rcv(value string) HeaderField { return HeaderField{Name: "Received", Value: value} }
func field(name, value string) HeaderField {
	return HeaderField{Name: name, Value: value}
}

// The verdict is the topmost Authentication-Results header whose authserv-id is the owner's
// server's: headers of other ids are other servers' hops and are passed over, and the server
// removes or renames a forged one claiming its own id (RFC 8601 § 5), so the topmost of its own
// is its own. It vouches only with dmarc=pass for the domain it names; nothing below it is read.
func TestDMARCIsVouchedByTheTopmostVerdictOfTheOwnersServer(t *testing.T) {
	pass := "mail.example.org; spf=pass smtp.mailfrom=example.org; dmarc=pass header.from=example.org"
	stalwart := []HeaderField{field("Delivered-To", "jk@example.org"), field("X-Spam-Status", "No, score=0.1"),
		rcv(received), ar(pass), field("Received-SPF", "pass (mail.example.org)"), field("X-Spam-Result", "x"),
		rcv(foreign)}
	for _, c := range []struct {
		name    string
		headers []HeaderField
		want    string
	}{
		{"the owner's server's order", stalwart, "example.org"},
		{"a pass with no Received line", []HeaderField{ar(pass)}, "example.org"},
		{"another server's verdict on top, the owner's below", []HeaderField{
			ar("mx.elsewhere.example; dmarc=fail header.from=example.org"), rcv(received), ar(pass)}, "example.org"},
		{"only another server's verdict", []HeaderField{rcv(received), ar("mx.elsewhere.example; dmarc=pass header.from=example.org")}, ""},
		{"no id at all", []HeaderField{ar("spf=pass smtp.mailfrom=example.org; dmarc=pass header.from=example.org")}, ""},
		{"the owner's fail above a pass of its id", []HeaderField{
			ar("mail.example.org; dmarc=fail header.from=example.org"), ar(pass)}, ""},
		{"the owner's pass above a fail of its id", []HeaderField{ar(pass),
			ar("mail.example.org; dmarc=fail header.from=example.org")}, "example.org"},
		{"case, folding, comments and a version", []HeaderField{rcv(received), ar(
			"MAIL.Example.ORG 1 (the owner's (own) server);\r\n\tDKIM=pass (good) header.d=example.org;\r\n" +
				" DMARC = Pass (p=reject dis=none) Header.From = \"Example.ORG\"")}, "example.org"},
		{"a fail", []HeaderField{ar("mail.example.org; dmarc=fail header.from=example.org")}, ""},
		{"none", []HeaderField{ar("mail.example.org; dmarc=none header.from=example.org")}, ""},
		{"temperror", []HeaderField{ar("mail.example.org; dmarc=temperror header.from=example.org")}, ""},
		{"no result", []HeaderField{ar("mail.example.org; none")}, ""},
		{"no header.from", []HeaderField{ar("mail.example.org; dmarc=pass")}, ""},
		{"a pass in a comment before the fail", []HeaderField{
			ar("mail.example.org (; dmarc=pass header.from=example.org;) ; dmarc=fail header.from=example.org")}, ""},
		{"a semicolon in a comment", []HeaderField{ar("mail.example.org; spf=fail (; dmarc=pass header.from=example.org)")}, ""},
		{"a whole pass in a comment", []HeaderField{ar("mail.example.org; spf=fail (; dmarc=pass header.from=example.org; )")}, ""},
		{"a comment glued to the id", []HeaderField{ar("mail.example.org(the server); dmarc=pass header.from=example.org")}, "example.org"},
		{"a version and a comment", []HeaderField{ar("mail.example.org 1 (v1); dmarc=pass header.from=example.org")}, "example.org"},
		{"a quoted id", []HeaderField{ar(`"mail.example.org"; dmarc=pass header.from=example.org`)}, "example.org"},
		{"a quoted header.from", []HeaderField{ar(`mail.example.org; dmarc=pass header.from="example.org"`)}, "example.org"},
		{"a header.from with a trailing dot", []HeaderField{ar("mail.example.org; dmarc=pass header.from=example.org.")}, "example.org"},
		{"an address as header.from", []HeaderField{ar("mail.example.org; dmarc=pass header.from=bo@example.org")}, ""},
		{"a fail then a pass", []HeaderField{ar("mail.example.org; dmarc=fail header.from=example.org; dmarc=pass header.from=example.org")}, ""},
		{"a pass then a fail", []HeaderField{ar("mail.example.org; dmarc=pass header.from=example.org; dmarc=fail header.from=example.org")}, "example.org"},
		{"the owner's verdict over 8 KiB", []HeaderField{ar("mail.example.org (" + strings.Repeat("x", 8<<10) +
			"); dmarc=pass header.from=example.org")}, ""},
		{"another's verdict over 8 KiB above the owner's", []HeaderField{ar("mx.elsewhere.example (" +
			strings.Repeat("x", 8<<10) + "); dmarc=fail header.from=example.org"), ar(pass)}, "example.org"},
		{"the dmarc result after 64 others", []HeaderField{ar("mail.example.org;" + strings.Repeat(" spf=pass;", 64) +
			" dmarc=pass header.from=example.org")}, ""},
		{"the dmarc result after 63 others", []HeaderField{ar("mail.example.org;" + strings.Repeat(" spf=pass;", 63) +
			" dmarc=pass header.from=example.org")}, "example.org"},
		{"an id only like the owner's", []HeaderField{ar("mail.example.org.evil.example; dmarc=pass header.from=example.org")}, ""},
		{"a quoted semicolon", []HeaderField{ar(`mail.example.org; dmarc=pass header.from="evil.example;x"`)}, ""},
		{"a header of the owner's that does not end its comment", []HeaderField{
			ar("mail.example.org (unended; dmarc=fail header.from=example.org"), ar(pass)}, ""},
		{"no verdict", []HeaderField{rcv(received)}, ""},
		{"ARC and Original verdicts are none", []HeaderField{
			field("ARC-Authentication-Results", "i=1; "+pass), field("Authentication-Results-Original", pass)}, ""},
		// Names compared as ASCII: a long s (U+017F) folds to s in Unicode, but no name is it.
		{"a name with a long s is no verdict", []HeaderField{field("Authentication-Re\u017fults", pass)}, ""},
		{"a verdict in capitals counts", []HeaderField{field("AUTHENTICATION-RESULTS", pass)}, "example.org"},
	} {
		if got := DMARCVouched(c.headers, ownServer); got != c.want {
			t.Errorf("%s: vouched %q, want %q", c.name, got, c.want)
		}
	}
}

// A verdict names its From domain as IDNA's ASCII form, so a domain in Unicode is vouched as the
// list keeps it.
func TestAVouchedDomainIsInASCII(t *testing.T) {
	if got := DMARCVouched([]HeaderField{ar("mail.example.org; dmarc=pass header.from=exämple.se")}, ownServer); got != "xn--exmple-cua.se" {
		t.Errorf("vouched %q", got)
	}
}

// The owner's server is the account's IMAP host, or one of its registered domain.
func TestTheOwnersServerIsTheIMAPHostsDomain(t *testing.T) {
	own := OwnAuthServ("imap.selfhost.example.org")
	for id, want := range map[string]bool{
		"imap.selfhost.example.org":     true,
		"mail.example.org":              true,
		"MAIL.Example.org.":             true,
		"example.org":                   true,
		"mail.example.org.evil.example": false,
		"evilexample.org":               false,
		"":                              false,
		"spf.protection.outlook.com":    false,
		"mx.google.com":                 false,
	} {
		if got := own(id); got != want {
			t.Errorf("%q: %v", id, got)
		}
	}
	if !OwnAuthServ("127.0.0.1")("127.0.0.1") || OwnAuthServ("127.0.0.1")("127.0.0.2") {
		t.Error("an address host is itself alone")
	}
	if OwnAuthServ("")("") || OwnAuthServ("")("mail.example.org") {
		t.Error("no host trusts nothing")
	}
}

// dmarcVouchedSeeds are FuzzDMARCVouched's seeds, run as unit cases by TestDMARCVouchedSeeds.
func dmarcVouchedSeeds(_ testing.TB, add func(first string, second string, name string, order uint8)) {
	for _, seed := range []string{"mail.example.org; dmarc=pass header.from=example.org", "", ";", "(((", "\"",
		"mail.example.org (a (b) c; dmarc=pass header.from=example.org", strings.Repeat("(", 1000),
		"(x) mail.example.org; dmarc=pass header.from=example.org", "mail.example.org; spf=pass; dmarc=pass header.from=example.org"} {
		add(seed, "mail.example.org; dmarc=fail header.from=example.org", "Received-SPF", uint8(0))
		add(seed, "", "Received", uint8(1))
		add(seed, received, "Received", uint8(1))
		add(seed, foreign, "received", uint8(1))
		add(seed, seed, "X-Spam-Status", uint8(2))
		add("Authentication-Results", seed, "Delivered-To", uint8(3))
	}
}

func TestDMARCVouchedSeeds(t *testing.T) {
	dmarcVouchedSeeds(t, func(first string, second string, name string, order uint8) {
		checkDMARCVouched(t, first, second, name, order)
	})
}

func checkDMARCVouched(t *testing.T, first string, second string, name string, order uint8) {
	var headers []HeaderField
	switch order % 4 {
	case 0:
		headers = []HeaderField{ar(first), rcv(received), ar(second)}
	case 1:
		// A field of any name above the verdict: passed over unless it is a verdict.
		headers = []HeaderField{{Name: name, Value: second}, ar(first), rcv(received)}
	case 2:
		headers = []HeaderField{ar(first), ar(second)}
	default:
		headers = []HeaderField{{Name: first, Value: second}, ar(second), rcv(first)}
	}
	for _, trusted := range []func(string) bool{ownServer, func(id string) bool { return strings.HasSuffix(id, "example.org") }} {
		got := DMARCVouched(headers, trusted)
		if got != "" && !referenceVouches(headers, got, trusted) {
			t.Errorf("%q vouches %q", headers, got)
		}
	}
}

// referenceVouches is a plain reading of what a vouch needs, written apart from the parser: among
// the fields named Authentication-Results (ASCII case only), the first whose id (its first word,
// comments taken out, quotes dropped) trusted takes; its first resinfo whose method is dmarc says
// pass; and its header.from, unquoted and without a trailing dot, is the vouched domain.
func referenceVouches(headers []HeaderField, got string, trusted func(string) bool) bool {
	for _, h := range headers {
		if asciiLowerForTest(h.Name) != "authentication-results" {
			continue
		}
		value := dropComments(h.Value)
		parts := strings.Split(value, ";")
		words := strings.Fields(parts[0])
		if len(words) == 0 || !trusted(strings.ToLower(strings.Trim(words[0], `"`))) {
			continue
		}
		for _, info := range parts[1:] {
			words := strings.Fields(strings.NewReplacer(" =", "=", "= ", "=", " .", ".", ". ", ".").Replace(strings.Join(strings.Fields(info), " ")))
			if len(words) == 0 || !strings.HasPrefix(strings.ToLower(words[0]), "dmarc") {
				continue
			}
			if strings.ToLower(words[0]) != "dmarc=pass" {
				return false
			}
			for _, w := range words[1:] {
				if from, ok := strings.CutPrefix(strings.ToLower(w), "header.from="); ok {
					from = strings.TrimSuffix(strings.Trim(from, `"`), ".")
					want, ok := PictureSender(from)
					return (ok || IsSharedPictureDomain(from)) && !strings.Contains(from, "@") &&
						(want == got || strings.EqualFold(from, got) || strings.EqualFold(PictureSenderShown(got), from))
				}
			}
			return false
		}
		return false
	}
	return false
}

// dropComments is text with what lies between ( and its ) taken out, nested; quotes not looked at.
func dropComments(text string) string {
	var b strings.Builder
	depth := 0
	for _, r := range text {
		switch {
		case r == '(':
			depth++
			b.WriteByte(' ')
		case r == ')' && depth > 0:
			depth--
		case depth == 0:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func asciiLowerForTest(text string) string {
	b := []byte(text)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
