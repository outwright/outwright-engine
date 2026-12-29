// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Any list headers are read without a panic, and what is offered keeps the bounds: an https page
// or a mailto with one clean address, texts within 1 KiB and valid where they came valid, and
// one-click only with a covering signature's header present.
func FuzzUnsubscribeOf(f *testing.F) {
	f.Add("<https://lists.example.org/u/1>, <mailto:leave@example.org?subject=x>", "List-Unsubscribe=One-Click",
		unsubServer+"; dkim=pass header.d=lists.example.org", unsubCovering, `"Weekly" <news.example.org>`)
	f.Add("<mailto:a@example.org,b@example.org?body=%0D%0A>", "", "", "", "")
	f.Add("<http://x>,<", "x", "(", "h=:", "<")
	f.Fuzz(func(t *testing.T, unsubscribe, post, results, signature, listID string) {
		fields := []HeaderField{{"List-Unsubscribe", unsubscribe}, {"List-Unsubscribe-Post", post},
			{"Authentication-Results", results}, {"DKIM-Signature", signature}, {"List-Id", listID}}
		u := UnsubscribeOf(fields, Address{Email: "news@example.org"}, unsubTrusted)
		switch u.Kind {
		case UnsubscribeNone:
			if u != (Unsubscribe{}) {
				t.Fatalf("nothing offered but %+v", u)
			}
			return
		case UnsubscribeOneClick, UnsubscribeLink:
			if !isHTTPSLink(u.URI) || len(u.URI) > maxUnsubscribeURI {
				t.Fatalf("page %q", u.URI)
			}
		case UnsubscribeMail:
			if u.MailTo == "" || strings.ContainsAny(u.MailTo, "\r\n\x00,") {
				t.Fatalf("mailto %q", u.MailTo)
			}
		default:
			t.Fatalf("kind %q", u.Kind)
		}
		if u.Kind == UnsubscribeOneClick && !strings.Contains(strings.ToLower(signature), "list-unsubscribe-post") {
			t.Fatalf("one-click without a covering signature: %q", signature)
		}
		if len(u.MailSubject) > maxUnsubscribeText || len(u.MailBody) > maxUnsubscribeText || strings.ContainsAny(u.MailSubject, "\r\n\x00") {
			t.Fatalf("texts %q %q", u.MailSubject, u.MailBody)
		}
		if utf8.ValidString(unsubscribe) && (!utf8.ValidString(u.MailSubject) || !utf8.ValidString(u.MailBody)) {
			t.Fatalf("texts made invalid: %q %q", u.MailSubject, u.MailBody)
		}
	})
}
