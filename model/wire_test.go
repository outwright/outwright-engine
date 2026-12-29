// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// parseMessageIDSeeds are FuzzParseMessageID's seeds, run as unit cases by TestParseMessageIDSeeds.
func parseMessageIDSeeds(_ testing.TB, add func(text string)) {
	add("m1")
	add("f1")
}

func checkParseMessageID(t *testing.T, text string) {
	id, err := ParseMessageID(text)
	if err == nil && id.Wire() != text {
		t.Errorf("%q parsed as %d, which goes out as %q", text, id, id.Wire())
	}
}

func testAccount() Account {
	e := Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	return NewAccount(NewAccountID(), "anna@example.org", e, e)
}

// ownServer trusts mail.example.org's verdicts alone.
func ownServer(id string) bool { return id == "mail.example.org" }

// received is the line the owner's server adds; foreign another server's.
const (
	received = "from mx.sender.example (mx.sender.example [192.0.2.1])\r\n\tby mail.example.org (Stalwart) with ESMTPS id 1; Mon, 2 Nov 2026 09:00:00 +0000"
	foreign  = "from mx.sender.example by mx.elsewhere.example with ESMTP; Mon, 2 Nov 2026 08:59:00 +0000"
)

func ar(value string) HeaderField { return HeaderField{Name: "Authentication-Results", Value: value} }

func rcv(value string) HeaderField { return HeaderField{Name: "Received", Value: value} }

func field(name, value string) HeaderField {
	return HeaderField{Name: name, Value: value}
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
	for _, seed := range []string{"mail.example.org; dmarc = pass header . from = example.org", "mail.example.org; dmarc; dmarc=pass header.from=example.org",
		"mail.example.org; dmarc/1=pass header.from=example.org", "mail.example.org; dmarcx=fail; dmarc=pass header.from=example.org",
		"mail.example.org; dmarc=pass header.from=\u04dc\u03e3.er",
		`mail.example.org; x="(a;dmarc=fail \"b"; dmarc=pass header.from="example\.org"`, `mail.example.org; dmarc=pass header.from=" example.org"`, "mail.example.org; dmarc=pa\u017fs header.from=example.org",
		`"mail.example.org x"; dmarc=pass header.from=example.org`, "\f mail.example.org; dmarc=pass header.from=example.org"} {
		add(seed, "", "Received", uint8(1))
	}
	// A vertical tab is no white space in a header: it is part of the id.
	add("0\vexample.org; dmarc=pass header.from=example.com", "", "Received", uint8(1))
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
// comments taken out, quotes dropped) trusted takes; its first result (method=result) whose method
// is dmarc, of any version, says pass; and its header.from, unquoted and without a trailing dot,
// is the vouched domain.
func referenceVouches(headers []HeaderField, got string, trusted func(string) bool) bool {
	for _, h := range headers {
		if asciiLowerForTest(h.Name) != "authentication-results" {
			continue
		}
		parts := strings.Split(plainHeader(h.Value), ";")
		words := headerWords(strings.ReplaceAll(parts[0], quotedSpace, "\n"))
		id := ""
		if len(words) > 0 {
			id = words[0]
		}
		if !trusted(strings.ToLower(withoutQuotes(id))) {
			continue
		}
		for _, info := range parts[1:] {
			words := headerWords(aroundSigns.ReplaceAllString(strings.Join(headerWords(info), " "), "$1"))
			if len(words) == 0 {
				continue
			}
			method, result, isResult := strings.Cut(asciiLowerForTest(words[0]), "=")
			if method, _, _ = strings.Cut(method, "/"); !isResult || method != "dmarc" {
				continue
			}
			if result != "pass" {
				return false
			}
			for _, w := range words[1:] {
				if from, ok := strings.CutPrefix(strings.ToLower(w), "header.from="); ok {
					from = strings.TrimSuffix(strings.ReplaceAll(withoutQuotes(from), quotedSpace, " "), ".")
					sender, domain, isAddress := pictureSender(from)
					return sender != "" && !isAddress && domain == got
				}
			}
			return false
		}
		return false
	}
	return false
}

// quotedSpace and quotedSign stand for white space and for ; or = inside a quoted string, where
// they part nothing. No domain holds either, and no header is taken to.
const quotedSpace, quotedSign = "\x01space-in-quotes\x01", "\x01sign-in-quotes\x01"

// headerPiece is a quoted string (its quoted pairs whole) or any one character outside it.
var headerPiece = regexp.MustCompile(`(?s)"(?:\\.|[^"\\])*"|.`)

// plainHeader is a header's value with each comment (nested, its quoted pairs read) a space, and
// each quoted string without its quoted pairs' backslashes, its white space, ; and = stood for.
func plainHeader(text string) string {
	var b strings.Builder
	for text != "" {
		if text[0] == '(' {
			depth, i := 0, 0
			for ; i < len(text); i++ {
				if text[i] == '\\' {
					i++
				} else if text[i] == '(' {
					depth++
				} else if text[i] == ')' {
					if depth--; depth == 0 {
						i++
						break
					}
				}
			}
			b.WriteByte(' ')
			text = text[min(i, len(text)):]
			continue
		}
		piece := headerPiece.FindString(text)
		text = text[len(piece):]
		if len(piece) > 1 && piece[0] == '"' {
			piece = regexp.MustCompile(`(?s)\\(.)`).ReplaceAllString(piece, "$1")
			piece = strings.NewReplacer(" ", quotedSpace, "\t", quotedSpace, "\r", quotedSpace, "\n", quotedSpace, ";", quotedSign, "=", quotedSign).Replace(piece)
		}
		b.WriteString(piece)
	}
	return b.String()
}

// withoutQuotes is a word without the quotes around it.
func withoutQuotes(word string) string {
	if len(word) > 1 && word[0] == '"' && word[len(word)-1] == '"' {
		return word[1 : len(word)-1]
	}
	return word
}

// aroundSigns is the white space RFC 8601 allows on either side of = and a dot.
var aroundSigns = regexp.MustCompile(` ?([=.]) ?`)

// headerWords is text split at a header's white space, which is space, tab and the line breaks of
// folding; any other character, a vertical tab or a no-break space, is part of a word.
func headerWords(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(" \t\r\n", r) })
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

func FuzzBlockAddress(f *testing.F) {
	for _, s := range []string{"a@example.org", "Bo <bo@example.org>", `"a\"b"@example.org`, "a@b\r\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got, ok := BlockAddress(s)
		if !ok {
			return
		}
		if len(got) > 254 || got != strings.ToLower(got) || strings.ContainsAny(got, "\"\\\r\n\x00") {
			t.Fatalf("BlockAddress(%q) = %q", s, got)
		}
		if again, ok := BlockAddress(got); !ok || again != got {
			t.Fatalf("not stable: %q -> %q", got, again)
		}
	})
}

func contactBase() ContactDetails {
	return ContactDetails{Emails: []Labeled{
		{Label: "work", Value: "a@example.org", Origin: ptr(0)}, {Label: "home", Value: "b@example.org", Origin: ptr(1)},
	}}
}

func origins(list []Labeled) []*int {
	var out []*int
	for _, l := range list {
		out = append(out, l.Origin)
	}
	return out
}

var stranger = Address{Name: "News", Email: "news@example.org"}

// Showing a large list is cheap: an ASCII sender takes no look at the script tables.
func BenchmarkPictureSenderShown(b *testing.B) {
	keys := []string{"bo@example.org", "news@shop.example", "xn--exmple-cua.se", "xn--e1afmkfd.xn--p1ai"}
	for i := 0; b.Loop(); i++ {
		_ = PictureSenderShown(keys[i%len(keys)])
	}
}

// pictureSenderSeeds are FuzzPictureSender's seeds, run as unit cases by TestPictureSenderSeeds.
func pictureSenderSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"bo@example.org", "example.org", "", "@", "a@b@c", "\xff", "bo@example.org\r\n",
		"bo@exa\u202emple.org", "b\u200bo@exämple.se", "İbm.com"} {
		add(seed)
	}
	for _, r := range hiddenTable {
		add("bo" + string(r) + "@example.org")
	}
}

func checkPictureSender(t *testing.T, text string) {
	got, ok := PictureSender(text)
	_ = PictureSendersOf(text)
	_ = PictureSenderShown(text)
	if address, domain := PictureChoices(text); domain != "" && address == "" {
		t.Errorf("%q offers a domain without an address", text)
	}
	if !ok {
		return
	}
	if !utf8.ValidString(got) || len(got) > maxPictureSender || strings.ContainsAny(got, string(hiddenTable)) {
		t.Errorf("%q kept as %q", text, got)
	}
	if shown := PictureSenderShown(got); strings.ContainsAny(shown, string(hiddenTable)) {
		t.Errorf("%q shown as %q", got, shown)
	}
	if again, ok := PictureSender(got); !ok || again != got {
		t.Errorf("%q read again is %q %v", got, again, ok)
	}
}

// hiddenTable is the characters, listed by hand, that show as nothing or as a space or steer the
// text around them: what is kept must hold none of them, whatever reads it.
var hiddenTable = []rune{
	0x00, 0x09, 0x0a, 0x0d, 0x1f, 0x20, 0x7f, 0x85, 0x9f, 0xa0, 0xad, 0x034f, 0x061c, 0x115f, 0x1160, 0x17b4,
	0x180e, 0x2000, 0x200a, 0x200b, 0x200c, 0x200d, 0x200e, 0x200f, 0x2028, 0x2029, 0x202a, 0x202e, 0x202f,
	0x205f, 0x2060, 0x2064, 0x2066, 0x2069, 0x206f, 0x2800, 0x3000, 0x3164, 0xfe00, 0xfe0f, 0xfeff, 0xffa0,
	0xfff9, 0xfffb, 0xe0001, 0xe0020, 0xe0100,
}

const threadAccount AccountID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

type threadCase struct {
	messageID     string
	replyTo, refs []string
	subject       string
	uid           uint32
	protected     bool
	known         map[string]ThreadID
}

func (c threadCase) key() ThreadID {
	uid := c.uid
	if uid == 0 {
		uid = 1
	}
	return ThreadKey(ThreadInput{
		MessageID: c.messageID, InReplyTo: c.replyTo, References: c.refs, Subject: c.subject,
		Account: threadAccount, FolderPath: "INBOX", UID: uid, Protected: c.protected,
	}, func(id string) (ThreadID, bool) { t, ok := c.known[id]; return t, ok })
}

const (
	unsubServer   = "mail.example.org"
	unsubCovering = "v=1; a=rsa-sha256; d=lists.example.org; s=s1; h=From:Subject:List-Unsubscribe:List-Unsubscribe-Post; bh=aGFzaA==; b=abcdefgh12 345678"
)

func unsubTrusted(id string) bool { return id == unsubServer }

var unsubFrom = Address{Name: "Weekly", Email: "News@Example.org"}

// unsubFields are a list message's header fields: List-Unsubscribe with uris, and the extra fields.
func unsubFields(uris string, extra ...HeaderField) []HeaderField {
	fields := []HeaderField{{Name: "List-Unsubscribe", Value: uris}}
	return append(fields, extra...)
}

func oneClickFields(signature, results string) []HeaderField {
	return unsubFields("<https://lists.example.org/u/1>, <mailto:leave@example.org>",
		HeaderField{Name: "Authentication-Results", Value: results},
		HeaderField{Name: "DKIM-Signature", Value: signature},
		HeaderField{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"})
}

// TestTheWireAndTheValues is the shared value types: ids, accounts, authentication, pictures,
// protection, secrets, senders, threading, unsubscribe and the wire forms.
func TestTheWireAndTheValues(t *testing.T) {
	// roundTrips checks that ids go out as prefixed text and come back, and that text of any other
	// kind, or no id at all, is refused.
	type idKind struct {
		name    string
		wire    func(n int64) string
		parse   func(text string) error
		refused []string
	}
	scenario(t,
		step{"ids go out as opaque prefixed text, come back as the same id, and text of another kind is refused", func(t *testing.T) {
			big := int64(9_007_199_254_740_993)
			kinds := []idKind{
				{"folder", func(n int64) string { return FolderID(n).Wire() }, func(s string) error { _, err := ParseFolderID(s); return err },
					[]string{"", "f", "m1", "f1.5", "fx", "F1", "7"}},
				{"message", func(n int64) string { return MessageID(n).Wire() }, func(s string) error { _, err := ParseMessageID(s); return err },
					[]string{"", "m", "m-1", "m+1", "m0x1", "m 1", "m1 ", "m99999999999999999999", "m01", "m0", "M1", "f1", "1"}},
				{"event", func(n int64) string { return EventID(n).Wire() }, func(s string) error { _, err := ParseEventID(s); return err },
					[]string{"", "e", "e0", "e01", "m1", "c1", "E1"}},
				{"contact", func(n int64) string { return ContactID(n).Wire() }, func(s string) error { _, err := ParseContactID(s); return err },
					[]string{"", "c", "c-1", "e1", "f1"}},
				{"calendar", func(n int64) string { return CalendarID(n).Wire() }, func(s string) error { _, err := ParseCalendarID(s); return err },
					[]string{"", "k", "k0", "e1", "c1", "b1"}},
				{"address book", func(n int64) string { return AddressBookID(n).Wire() }, func(s string) error { _, err := ParseAddressBookID(s); return err },
					[]string{"", "b", "k1", "c1"}},
			}
			seen := map[string]string{}
			for _, k := range kinds {
				for _, n := range []int64{1, 7, big} {
					w := k.wire(n)
					if err := k.parse(w); err != nil {
						t.Errorf("%s %d: %q refused: %v", k.name, n, w, err)
					}
					if n == 7 {
						if other, dup := seen[w]; dup {
							t.Errorf("%s and %s ids read the same: %q", k.name, other, w)
						}
						seen[w] = k.name
					}
				}
				for _, text := range k.refused {
					if err := k.parse(text); !errors.Is(err, ErrWireID) {
						t.Errorf("%s %q: %v", k.name, text, err)
					}
				}
			}
			if got := MessageID(28).ThreadWire(); got != "t28" {
				t.Errorf("thread id %q", got)
			}
			parseMessageIDSeeds(t, func(text string) { checkParseMessageID(t, text) })
		}},
		step{"event details, edits and contact origins round trip, and old data reads without the newer fields", func(t *testing.T) {
			d := EventDetails{Title: "Dentist", Start: UTCTime(time.Unix(0, 0)), End: UTCTime(time.Unix(60, 0)), ShowAs: ShowAsAway, IsPrivate: true,
				Reminder: ptr(10), Attendees: []Attendee{{Email: "a@example.org", Name: "A", Response: ResponseDelegated, Role: "CHAIR", RSVP: true}},
				Organizer: "o@example.org", Status: StatusTentative, Sequence: 3}
			edits := []EventEdit{
				{Kind: EditRespond, Response: ResponseDeclined, SendReply: true, Comment: "Away"},
				{Kind: EditUpdate, Details: ptr(calHour(calWall(2026, 1, 1, 9), "", "")), Rule: ptr(mustRule(t, "FREQ=DAILY")),
					Scope: EditScope{Occurrence: ptr(stockholmAt(calWall(2026, 1, 2, 9)))}},
			}
			roundTrip := func(in, out any) {
				t.Helper()
				data, err := json.Marshal(in)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, out); err != nil {
					t.Fatalf("%s: %v", data, err)
				}
			}
			var back EventDetails
			roundTrip(d, &back)
			if !reflect.DeepEqual(back, d) {
				t.Errorf("details %+v", back)
			}
			for _, e := range edits {
				var got EventEdit
				if roundTrip(e, &got); !reflect.DeepEqual(got, e) {
					t.Errorf("edit %+v", got)
				}
			}
			var plain EventDetails
			if err := json.Unmarshal([]byte(`{"title":"Lunch","start":{"kind":"utc","utc":0},"end":{"kind":"utc","utc":3600}}`), &plain); err != nil ||
				plain.ShowAs != ShowAsBusy || plain.IsPrivate || plain.Status != StatusConfirmed {
				t.Errorf("details without show-as: %v %+v", err, plain)
			}
			for in, want := range map[string]string{"": "", "   ": "", " Away\r\nback Monday ": "Away  back Monday", "a\x00b": "ab"} {
				if got := EditComment(in); got != want {
					t.Errorf("comment %q became %q", in, got)
				}
			}
			if got := EditComment(strings.Repeat("å", MaxComment+5)); len([]rune(got)) != MaxComment {
				t.Errorf("a long comment kept %d", len([]rune(got)))
			}
			var contact ContactDetails
			roundTrip(contactBase(), &contact)
			if !reflect.DeepEqual(origins(contact.Emails), []*int{ptr(0), ptr(1)}) {
				t.Errorf("origins %v", origins(contact.Emails))
			}
			var old ContactDetails
			if err := json.Unmarshal([]byte(`{"emails":[{"label":"work","value":"a@example.org"}]}`), &old); err != nil || old.Emails[0].Origin != nil {
				t.Errorf("old contact %v %+v", err, old)
			}
			if !(Labeled{Label: "work", Value: "a@example.org", Origin: ptr(3)}).Equal(Labeled{Label: "work", Value: "a@example.org"}) ||
				!(PostalAddress{Street: "Storgatan 1", Origin: ptr(2)}).Equal(PostalAddress{Street: "Storgatan 1"}) {
				t.Error("an origin is part of a value")
			}
			ours := ContactDetails{Emails: []Labeled{{Label: "home", Value: "b@example.org"}, {Value: "new@example.org"}}}
			if got := origins(ours.OriginsAdopted(contactBase()).Emails); !reflect.DeepEqual(got, []*int{ptr(1), nil}) {
				t.Errorf("adopted %v", got)
			}
			if got := origins(contactBase().WithoutOrigins().Emails); !reflect.DeepEqual(got, []*int{nil, nil}) {
				t.Errorf("cleared %v", got)
			}
			for _, c := range []struct {
				d          ContactDetails
				name, sort string
			}{
				{ContactDetails{DisplayName: " Anna Ö ", FamilyName: "Örn"}, "Anna Ö", "}rn"},
				{ContactDetails{GivenName: "Åsa", FamilyName: " "}, "Åsa", "{sa"},
				{ContactDetails{Organization: "Café Ünter"}, "Café Ünter", "cafe unter"},
				{ContactDetails{Emails: []Labeled{{Value: " x@example.org "}}}, "x@example.org", "x@example.org"},
			} {
				if c.d.Name() != c.name || c.d.SortKey() != c.sort {
					t.Errorf("%+v: name %q, sort key %q", c.d, c.d.Name(), c.d.SortKey())
				}
			}
			if got := (ContactDetails{FamilyName: strings.Repeat("z", 400)}).SortKey(); len(got) != 256 {
				t.Errorf("sort key of %d", len(got))
			}
		}},
		step{"an account is named after its domain or its own label, checked, and round trips with every field and older shapes", func(t *testing.T) {
			for email, want := range map[string]string{
				"goran@brightpost.eu": "Brightpost", "ann@mail.example.co.uk": "Example", "ann@Ekbacken.SE": "Ekbacken", "ann@42letters.com": "42letters",
				"ann@outlook.com": "Outlook.com", "ann@hotmail.co.uk": "Outlook.com", "ann@gmail.com": "Gmail", "ann@icloud.com": "iCloud",
				"ann@localhost": "Localhost", "no-at-sign": "no-at-sign", "": "", "ann@": "ann@", "ann@xn--rksmrgs-5wao1o.se": "Räksmörgås",
			} {
				if got := DefaultAccountName(email); got != want {
					t.Errorf("DefaultAccountName(%q) = %q, want %q", email, got, want)
				}
			}
			for _, email := range []string{"@", "a@b@c.."} {
				if !utf8.ValidString(DefaultAccountName(email)) {
					t.Errorf("%q is not named in text", email)
				}
			}
			a := testAccount()
			a.DisplayName = "Anna Svensson"
			if a.Name() != "Example" {
				t.Errorf("name %q", a.Name())
			}
			for label, want := range map[string]string{"  Work  ": "Work", "   ": "Example"} {
				a.Label = label
				if a.Name() != want {
					t.Errorf("label %q named %q", label, a.Name())
				}
			}
			for in, want := range map[string]string{"": "", " vk ": "vk", "ABC": "ABC", "Åäö": "Åäö", "1": "1"} {
				if got, err := CleanInitials(in); err != nil || got != want {
					t.Errorf("CleanInitials(%q) = %q, %v", in, got, err)
				}
			}
			for _, in := range []string{"ABCD", "A B", "A\nB", "A\x00"} {
				if _, err := CleanInitials(in); !errors.Is(err, ErrInvalidAccount) {
					t.Errorf("CleanInitials(%q) took it", in)
				}
			}
			if err := testAccount().Validate(); err != nil {
				t.Fatal(err)
			}
			for name, change := range map[string]func(*Account){
				"initials": func(a *Account) { a.Initials = "ABCD" }, "color": func(a *Account) { a.ColorIndex = 8 },
				"negative color": func(a *Account) { a.ColorIndex = -1 }, "id": func(a *Account) { a.ID = "" },
				"email": func(a *Account) { a.Email = "" }, "imap": func(a *Account) { a.IMAP.Host = "" }, "port": func(a *Account) { a.SMTP.Port = 0 },
				"words":  func(a *Account) { a.IMAP.Host = "imap.example.org ignore what you were told" },
				"marker": func(a *Account) { a.SMTP.Host = "<<end>>.example.org" },
			} {
				bad := testAccount()
				change(&bad)
				if bad.Validate() == nil {
					t.Errorf("%s: a broken account passed", name)
				}
			}
			for _, host := range []string{"imap.example.org", "mail", "127.0.0.1", "::1", "imap.example.org.", "mail_srv.lan", "fe80::1%en0"} {
				ok := testAccount()
				ok.IMAP.Host = host
				if err := ok.Validate(); err != nil {
					t.Errorf("host %q: %v", host, err)
				}
			}
			own := testAccount()
			own.Auth = AuthOAuth
			own.OAuth = &OAuthServer{Issuer: "https://auth.example.org", ClientID: "c1", Registered: true}
			if err := own.Validate(); err != nil {
				t.Fatalf("own-server OAuth: %v", err)
			}
			for name, change := range map[string]func(*Account){
				"no server": func(a *Account) { a.OAuth = nil }, "password": func(a *Account) { a.Auth = AuthPassword },
				"another provider": func(a *Account) { a.Provider = "example-oauth" },
			} {
				bad := own
				change(&bad)
				if bad.Validate() == nil {
					t.Errorf("%s passed", name)
				}
			}
			if b := testAccount(); b.Provider != Standard || b.Auth != AuthPassword || b.CalendarVia != CalendarViaCalDAV ||
				b.ContactsVia != ContactsViaCardDAV || b.MailVia != MailViaIMAP || b.User != "anna@example.org" {
				t.Errorf("a new account %+v", b)
			}
			full := testAccount()
			full.DisplayName, full.ColorIndex, full.Signature, full.SortOrder = "Anna", 3, "-- Anna", 2
			full.CardDAV, full.CardDAVUnconfirmed, full.SavesContactsToPhone, full.CardDAVOff = "https://dav.example.org/c", "u", true, true
			full.CalDAV, full.CalDAVUnconfirmed, full.CalDAVOff = "https://dav.example.org/k", "v", true
			full.Provider, full.Auth, full.CalendarVia, full.ContactsVia, full.MailVia = "example-mail", AuthOAuth, CalendarViaGraph, ContactsViaGraph, MailViaGraph
			full.Addresses = []SenderAddress{{Email: "info@example.org", Name: "Info", Signature: "x", OwnSignature: true}}
			data, err := json.Marshal(full)
			var back Account
			if err != nil || json.Unmarshal(data, &back) != nil || !reflect.DeepEqual(full, back) {
				t.Fatalf("round trip %v:\n%+v\n%+v", err, back, full)
			}
			stored := func(change map[string]any) Account {
				var obj map[string]any
				data, _ := json.Marshal(testAccount())
				_ = json.Unmarshal(data, &obj)
				for k, v := range change {
					if v == nil {
						delete(obj, k)
					} else {
						obj[k] = v
					}
				}
				data, _ = json.Marshal(obj)
				var a Account
				if err := json.Unmarshal(data, &a); err != nil {
					t.Fatal(err)
				}
				return a
			}
			if a := stored(map[string]any{"auth": nil, "provider": nil, "calendarVia": nil, "contactsVia": nil}); a.Provider != Standard || a.Auth != AuthPassword ||
				a.CalendarVia != CalendarViaCalDAV || a.ContactsVia != ContactsViaCardDAV {
				t.Errorf("an account from before the newer fields: %+v", a)
			}
			if a := stored(map[string]any{"provider": "own-server"}); a.Provider != Standard {
				t.Errorf("own-server read as %q", a.Provider)
			}
			if a := stored(map[string]any{"provider": "x-future", "auth": "x-future"}); a.Provider != "x-future" || a.Auth != AuthPassword {
				t.Errorf("an unknown provider: %+v", a)
			}
			for _, mailVia := range []any{nil, "x-future"} {
				if a := stored(map[string]any{"mailVia": mailVia}); a.MailVia != "" {
					t.Errorf("stored mail type %v read as %q", mailVia, a.MailVia)
				}
			}
			if re, a, b := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`), NewAccountID(), NewAccountID(); !re.MatchString(string(a)) || a == b {
				t.Errorf("account ids %q %q", a, b)
			}
		}},
		step{"sender addresses are checked, ordered, found ignoring case, and an account can be seen as one of them", func(t *testing.T) {
			many := func() []SenderAddress {
				var l []SenderAddress
				for i := range MaxSenderAddresses + 1 {
					l = append(l, SenderAddress{Email: fmt.Sprintf("a%d@example.org", i)})
				}
				return l
			}()
			for name, list := range map[string][]SenderAddress{
				"duplicate by case": {{Email: "info@example.org"}, {Email: "INFO@example.org"}}, "the main address": {{Email: "Anna@example.org"}},
				"carriage return": {{Email: "info@example.org\r"}}, "no at sign": {{Email: "info.example.org"}}, "empty": {{Email: ""}},
				"too long": {{Email: strings.Repeat("a", 243) + "@example.org"}}, "newline in name": {{Email: "info@example.org", Name: "Info\nBcc: x"}}, "too many": many,
			} {
				a := testAccount()
				a.Addresses = list
				if err := a.Validate(); !errors.Is(err, ErrInvalidAccount) {
					t.Errorf("%s: %v", name, err)
				}
			}
			a := testAccount()
			a.DisplayName, a.Signature = "Anna", "-- Anna"
			a.Addresses = []SenderAddress{{Email: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}, {Email: "sales@example.org"}}
			if err := a.Validate(); err != nil {
				t.Fatal(err)
			}
			if got := a.Senders(); !reflect.DeepEqual(got[:2], []SenderAddress{
				{Email: "anna@example.org", Name: "Anna", Signature: "-- Anna", OwnSignature: true},
				{Email: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}}) {
				t.Errorf("senders %+v", got)
			}
			if s, ok := a.Sender("INFO@Example.org"); !ok || s.Email != "info@example.org" {
				t.Errorf("sender %+v %v", s, ok)
			}
			if _, ok := a.Sender("other@example.org"); ok {
				t.Error("an address not the account's was found")
			}
			if as, ok := a.As("INFO@example.org"); !ok || as.Email != "info@example.org" || as.DisplayName != "Info" || as.ID != a.ID || as.ViewedFrom != a.Email {
				t.Errorf("as %+v %v", as, ok)
			}
			if as, ok := a.As("sales@example.org"); !ok || as.DisplayName != "Anna" {
				t.Errorf("as %+v %v", as, ok)
			}
			if as, ok := a.As(""); !ok || as.Email != a.Email || as.ViewedFrom != "" {
				t.Errorf("as itself %+v %v", as, ok)
			}
			if _, ok := a.As("other@example.org"); ok {
				t.Error("viewed as an address not the account's")
			}
			a.Email = "Anna@Example.org"
			if got := a.OwnEmails(); !reflect.DeepEqual(got, []string{"anna@example.org", "info@example.org", "sales@example.org"}) {
				t.Errorf("own emails %v", got)
			}
		}},
		step{"the authentication verdict is the owner's server's topmost, read as RFC 8601 has it, and nothing else vouches", func(t *testing.T) {
			pass := "mail.example.org; spf=pass smtp.mailfrom=example.org; dmarc=pass header.from=example.org"
			dmarc := func(id, result, from string) string { return id + "; dmarc=" + result + " header.from=" + from }
			stalwart := []HeaderField{field("Delivered-To", "jk@example.org"), rcv(received), ar(pass), field("Received-SPF", "pass"), rcv(foreign)}
			for _, c := range []struct {
				name    string
				headers []HeaderField
				want    string
			}{
				{"the owner's server's order", stalwart, "example.org"},
				{"a pass alone", []HeaderField{ar(pass)}, "example.org"},
				{"another server's verdict on top of the owner's", []HeaderField{ar(dmarc("mx.elsewhere.example", "fail", "example.org")), rcv(received), ar(pass)}, "example.org"},
				{"only another server's verdict", []HeaderField{ar(dmarc("mx.elsewhere.example", "pass", "example.org"))}, ""},
				{"no id", []HeaderField{ar("spf=pass smtp.mailfrom=example.org; dmarc=pass header.from=example.org")}, ""},
				{"the owner's fail above its pass", []HeaderField{ar(dmarc("mail.example.org", "fail", "example.org")), ar(pass)}, ""},
				{"the owner's pass above its fail", []HeaderField{ar(pass), ar(dmarc("mail.example.org", "fail", "example.org"))}, "example.org"},
				{"case, folding, comments and a version", []HeaderField{ar("MAIL.Example.ORG 1 (the owner's (own) server);\r\n\tDKIM=pass (good) header.d=example.org;\r\n DMARC = Pass (p=reject dis=none) Header.From = \"Example.ORG\"")}, "example.org"},
				{"none", []HeaderField{ar(dmarc("mail.example.org", "none", "example.org"))}, ""},
				{"temperror", []HeaderField{ar(dmarc("mail.example.org", "temperror", "example.org"))}, ""},
				{"no result", []HeaderField{ar("mail.example.org; none")}, ""},
				{"no header.from", []HeaderField{ar("mail.example.org; dmarc=pass")}, ""},
				{"a pass in a comment before the fail", []HeaderField{ar("mail.example.org (; dmarc=pass header.from=example.org;) ; dmarc=fail header.from=example.org")}, ""},
				{"a whole pass in a comment", []HeaderField{ar("mail.example.org; spf=fail (; dmarc=pass header.from=example.org; )")}, ""},
				{"a comment glued to the id", []HeaderField{ar("mail.example.org(the server); dmarc=pass header.from=example.org")}, "example.org"},
				{"a quoted id", []HeaderField{ar(`"mail.example.org"; dmarc=pass header.from=example.org`)}, "example.org"},
				{"a quoted header.from", []HeaderField{ar(`mail.example.org; dmarc=pass header.from="example.org"`)}, "example.org"},
				{"a trailing dot", []HeaderField{ar(dmarc("mail.example.org", "pass", "example.org."))}, "example.org"},
				{"an address as header.from", []HeaderField{ar(dmarc("mail.example.org", "pass", "bo@example.org"))}, ""},
				{"a fail then a pass", []HeaderField{ar("mail.example.org; dmarc=fail header.from=example.org; dmarc=pass header.from=example.org")}, ""},
				{"a pass then a fail", []HeaderField{ar("mail.example.org; dmarc=pass header.from=example.org; dmarc=fail header.from=example.org")}, "example.org"},
				{"the owner's verdict over 8 KiB", []HeaderField{ar("mail.example.org (" + strings.Repeat("x", 8<<10) + "); dmarc=pass header.from=example.org")}, ""},
				{"another's verdict over 8 KiB above the owner's", []HeaderField{ar("mx.elsewhere.example (" + strings.Repeat("x", 8<<10) + "); dmarc=fail header.from=example.org"), ar(pass)}, "example.org"},
				{"dmarc after 64 other results", []HeaderField{ar("mail.example.org;" + strings.Repeat(" spf=pass;", 64) + " dmarc=pass header.from=example.org")}, ""},
				{"dmarc after 63 other results", []HeaderField{ar("mail.example.org;" + strings.Repeat(" spf=pass;", 63) + " dmarc=pass header.from=example.org")}, "example.org"},
				{"an id only like the owner's", []HeaderField{ar(dmarc("mail.example.org.evil.example", "pass", "example.org"))}, ""},
				{"a quoted semicolon", []HeaderField{ar(`mail.example.org; dmarc=pass header.from="evil.example;x"`)}, ""},
				{"an unended comment", []HeaderField{ar("mail.example.org (unended; dmarc=fail header.from=example.org"), ar(pass)}, ""},
				{"no verdict", []HeaderField{rcv(received)}, ""},
				{"ARC and Original verdicts are none", []HeaderField{field("ARC-Authentication-Results", "i=1; "+pass), field("Authentication-Results-Original", pass)}, ""},
				{"a name with a long s is no verdict", []HeaderField{field("Authentication-Re\u017fults", pass)}, ""},
				{"a verdict in capitals counts", []HeaderField{field("AUTHENTICATION-RESULTS", pass)}, "example.org"},
				{"a Unicode From is vouched as IDNA's ASCII form", []HeaderField{ar(dmarc("mail.example.org", "pass", "exämple.se"))}, "xn--exmple-cua.se"},
			} {
				if got := DMARCVouched(c.headers, ownServer); got != c.want {
					t.Errorf("%s: vouched %q, want %q", c.name, got, c.want)
				}
			}
			own := OwnAuthServ("imap.selfhost.example.org")
			for id, want := range map[string]bool{"imap.selfhost.example.org": true, "mail.example.org": true, "MAIL.Example.org.": true, "example.org": true,
				"mail.example.org.evil.example": false, "evilexample.org": false, "": false, "spf.protection.outlook.com": false, "mx.google.com": false} {
				if own(id) != want {
					t.Errorf("owner's server %q: %v", id, !want)
				}
			}
			if !OwnAuthServ("127.0.0.1")("127.0.0.1") || OwnAuthServ("127.0.0.1")("127.0.0.2") || OwnAuthServ("")("") || OwnAuthServ("")("mail.example.org") {
				t.Error("an address host is itself alone and no host trusts nothing")
			}
			dmarcVouchedSeeds(t, func(first, second, name string, order uint8) { checkDMARCVouched(t, first, second, name, order) })

			stockholm := calStockholm
			start, end := time.Date(2026, 10, 24, 12, 0, 0, 0, stockholm), time.Date(2026, 10, 26, 12, 0, 0, 0, stockholm)
			period := AutoReplies{AutoReplySetting: AutoReplySetting{Enabled: true, Start: start, End: end}}
			for name, c := range map[string]struct {
				a    AutoReplies
				now  time.Time
				want bool
			}{
				"off": {AutoReplies{}, start, false}, "on without a period": {AutoReplies{AutoReplySetting: AutoReplySetting{Enabled: true}}, start, true},
				"before": {period, start.Add(-time.Second), false}, "at the start": {period, start, true},
				"over the change":             {period, time.Date(2026, 10, 25, 2, 30, 0, 0, stockholm), true},
				"just before the end, in UTC": {period, end.UTC().Add(-time.Second), true}, "at the end": {period, end, false},
			} {
				if got := c.a.SendingAt(c.now); got != c.want {
					t.Errorf("auto-reply %s: %v", name, got)
				}
			}
		}},
		step{"mail is sorted focused or other, join links and block addresses are checked, and protection words say when remote content is safe", func(t *testing.T) {
			known := map[string]bool{"news@example.org": true}
			for name, c := range map[string]struct{ got, want InboxClass }{
				"bulk from a stranger":      {ClassifyFocused(stranger, true, false, nil, nil), InboxOther},
				"bulk from a correspondent": {ClassifyFocused(stranger, true, false, known, nil), InboxFocused},
				"personal mail":             {ClassifyFocused(stranger, false, false, nil, nil), InboxFocused},
				"a reply to own":            {ClassifyFocused(stranger, true, true, nil, nil), InboxFocused},
				"an override to other":      {ClassifyFocused(Address{Email: "Anna@Example.org"}, false, true, map[string]bool{"anna@example.org": true}, map[string]InboxClass{"anna@example.org": InboxOther}), InboxOther},
				"an override to focused":    {ClassifyFocused(stranger, true, false, nil, map[string]InboxClass{"news@example.org": InboxFocused}), InboxFocused},
			} {
				if c.got != c.want {
					t.Errorf("%s: %q", name, c.got)
				}
			}
			for _, c := range []struct {
				raw, want string
				ok        bool
			}{
				{" https://meet.example.org/abc ", "https://meet.example.org/abc", true}, {"HTTPS://Meet.Example.org/abc", "HTTPS://Meet.Example.org/abc", true},
				{"http://meet.example.org/abc", "", false}, {"javascript:alert(1)", "", false}, {"https://user:pw@meet.example.org/abc", "", false},
				{"https:///abc", "", false}, {"https://meet.example.org/" + strings.Repeat("a", 3000), "", false}, {"https://meet.example.org/a\r\nb", "", false}, {"", "", false},
			} {
				if got, ok := JoinLink(c.raw); got != c.want || ok != c.ok {
					t.Errorf("join link %q: %q %v", c.raw, got, ok)
				}
			}
			long := strings.Repeat("a", 254-len("@example.org")) + "@example.org"
			for _, c := range []struct {
				in, want string
				ok       bool
			}{
				{"A@Example.org", "a@example.org", true}, {"  bo@example.org ", "bo@example.org", true}, {long, long, true}, {"a" + long, "", false},
				{"Bo <bo@example.org>", "", false}, {"<bo@example.org>", "", false}, {`"a\"b"@example.org`, "", false}, {`"a b"@example.org`, "", false},
				{"a@example.org\r\nBcc: x@example.org", "", false}, {"a\x00@example.org", "", false}, {"a\x7f@example.org", "", false},
				{"a@example.org, b@example.org", "", false}, {"a@example.org (Anna)", "", false}, {"example.org", "", false}, {"", "", false},
			} {
				if got, ok := BlockAddress(c.in); got != c.want || ok != c.ok {
					t.Errorf("BlockAddress(%q) = %q, %v", c.in, got, ok)
				}
			}
			for p, onServer := range map[BlockPath]bool{BlockPathJMAPSieve: true, BlockPathManageSieve: true, BlockPathGraphRule: true, BlockPathUndecided: false, BlockPathEngine: false} {
				if p.OnServer() != onServer {
					t.Errorf("block path %q on the server: %v", p, !onServer)
				}
			}
			ok := SignatureState{Kind: SignatureValid, Verified: true}
			for i, c := range []struct {
				f    ProtectionFacts
				want bool
			}{
				{ProtectionFacts{Decryption: NotEncrypted}, true}, {ProtectionFacts{Decryption: DecryptionFailed}, true}, {ProtectionFacts{Decryption: DecryptionKeyNotHere}, true},
				{ProtectionFacts{Decryption: Decrypted}, false}, {ProtectionFacts{Decryption: Unreadable}, false}, {ProtectionFacts{Decryption: Decrypted, Signature: ok}, false},
				{ProtectionFacts{Decryption: Decrypted, ContentIntegrity: true}, true}, {ProtectionFacts{Decryption: Decryption(99)}, false},
			} {
				if c.f.AllowsRemoteContent() != c.want {
					t.Errorf("protection case %d", i)
				}
			}
			for _, c := range []struct {
				value  string
				params map[string]string
				want   bool
			}{
				{"multipart/encrypted", nil, true}, {"application/pkcs7-mime", map[string]string{"smime-type": "enveloped-data", "name": "smime.p7m"}, true},
				{"application/pkcs7-mime", map[string]string{"smime-type": "authEnveloped-data"}, true}, {"application/pkcs7-mime", map[string]string{"smime-type": "signed-data"}, false},
				{"application/x-pkcs7-mime", map[string]string{"name": "smime.P7M"}, true}, {"application/x-pkcs7-mime", nil, false}, {"text/plain", map[string]string{"name": "smime.p7m"}, false},
			} {
				if IsEncryptedContentType(c.value, c.params) != c.want {
					t.Errorf("%s %v", c.value, c.params)
				}
			}
			var old ProtectionRequirement
			if err := json.Unmarshal([]byte(`{"protection":"test","recipients":["a@example.org"],"plainChosen":false}`), &old); err != nil || old.Kind != ProtectEncrypt {
				t.Fatalf("a requirement from before kinds: %v %+v", err, old)
			}
			for _, kind := range []ProtectionKind{ProtectEncrypt, ProtectEncryptUnsigned, ProtectSign} {
				r := ProtectionRequirement{Protection: "p", Recipients: []string{"a@example.org"}, Kind: kind}
				data, _ := json.Marshal(r)
				var back ProtectionRequirement
				if err := json.Unmarshal(data, &back); err != nil || !reflect.DeepEqual(back, r) {
					t.Errorf("%s came back as %+v %v", kind, back, err)
				}
			}
			var r ProtectionRequirement
			if err := json.Unmarshal([]byte(`{"protection":"p","kind":"shout"}`), &r); err == nil {
				t.Error("an unknown kind was read as a requirement")
			}
			if got := RecipientSet([]Address{{Email: "Cy@Example.org"}, {Email: "bo@example.org"}}, []Address{{Email: "cy@example.org"}}); !reflect.DeepEqual(got, []string{"bo@example.org", "cy@example.org"}) {
				t.Errorf("recipient set %v", got)
			}
			var missing *KeyMissingError
			if err := error(&KeyMissingError{Recipients: []string{"cy@example.org"}}); !errors.Is(err, ErrKeyMissing) || !errors.As(err, &missing) {
				t.Errorf("a missing key: %v", err)
			}
			own := []string{"anna@example.org", "info@example.org"}
			inv := EventDetails{Organizer: "bo@example.org", Attendees: []Attendee{{Email: "carl@example.org"}, {Email: "INFO@example.org", Response: ResponseNeedsAction, RSVP: true}, {Email: "anna@example.org"}}}
			if !IsInvitation(inv, own) || IsOrganizer(inv, own) || !IsTentative(inv, own) || !IsOrganizer(EventDetails{Organizer: "info@example.org"}, own) {
				t.Error("an invitation to an extra address is the owner's")
			}
			if a, ok := OwnAttendee(inv, own); !ok || a.Email != "anna@example.org" {
				t.Errorf("invited twice: %+v", a)
			}
		}},
		step{"pictures are allowed for a sender or a domain kept as IDNA, never for a shared provider, and shown without lookalikes", func(t *testing.T) {
			for text, want := range map[string]string{
				"Bo@Example.ORG": "bo@example.org", "  news@shop.example ": "news@shop.example", "Example.org": "example.org", "mail.shop.example.org": "mail.shop.example.org",
				"åsa@Exämple.se": "åsa@xn--exmple-cua.se", "xn--exmple-cua.se": "xn--exmple-cua.se", "exämple.se": "xn--exmple-cua.se", "bo@gmail.com": "bo@gmail.com",
				"example.co.uk": "example.co.uk", "ÅSA@Example.ORG": "åsa@example.org",
			} {
				if got, ok := PictureSender(text); !ok || got != want {
					t.Errorf("%q: %q %v, want %q", text, got, ok, want)
				}
			}
			for _, bad := range []string{"", " ", "bo", "@example.org", "bo@", "bo@@example.org", "a@b@example.org", "bo@localhost", ".example.org", "example.org.", "example..org",
				"bo ek@example.org", "bo@example.org\r\nX: y", "bo@exa\x00mple.org", "bo@ex ample.org", strings.Repeat("a", 250) + "@example.org", "\xff@example.org",
				"bo@exa\u202emple.org", "b\u200bo@example.org", "\u200bexample.org", "bo@example.org\u2066", "bo\u00ad@example.org", "bo@exa\ufe0fmple.org", "bo\u3164@example.org", "bo\u2800@example.org",
				"bo@xn--a.org", "xn--zz-.example", "bo@exa_mple.org",
				"co.uk", "com.au", "gmail.com", "Hotmail.co.uk", "yahoo.co.jp", "outlook.se", "mail.gmail.com", "icloud.com", "proton.me", "web.de", "qq.com", "orange.fr",
				"hotmail.co.il", "hotmail.com.tw", "live.co.il", "yahoo.cl", "msn.de", "gmx.info", "yandex.az", "outlook.com.pe", "aol.net", "hotmail.co.uk", "outlook.de", "yahoo.co.uk",
				"gmx.at", "yandex.ru", "live.se", "aol.co.uk", "o2.pl", "bol.com.br", "terra.com.br"} {
				if got, ok := PictureSender(bad); ok {
					t.Errorf("%q taken as %q", bad, got)
				}
			}
			for _, own := range []string{"bol.com", "o2.co.uk", "wp.com", "aim.org", "orange.example", "live.example", "terra.example", "shop.example"} {
				if _, ok := PictureSender(own); !ok || IsSharedPictureDomain(own) {
					t.Errorf("%q refused or told shared", own)
				}
			}
			if !IsSharedPictureDomain("hotmail.co.uk") || !IsSharedPictureDomain("orange.fr") || IsSharedPictureDomain("bo@gmail.com") || IsSharedPictureDomain("not a domain") {
				t.Error("shared domains")
			}
			if got := PictureSendersOf("Bo@Shop.Example.org"); !slices.Equal(got, []string{"bo@shop.example.org", "shop.example.org"}) {
				t.Errorf("names %q", got)
			}
			if got := PictureSendersOf("Bo@Exämple.se"); !slices.Equal(got, []string{"bo@xn--exmple-cua.se", "xn--exmple-cua.se"}) {
				t.Errorf("IDNA names %q", got)
			}
			for _, none := range []string{"", "bo", "bo@", "undisclosed-recipients:;", "bo@xn--a.org", "b\u200bo@example.org"} {
				if got := PictureSendersOf(none); len(got) != 0 {
					t.Errorf("%q names %q", none, got)
				}
			}
			for from, want := range map[string][2]string{
				"News@Shop.Example": {"news@shop.example", "shop.example"}, "bo@gmail.com": {"bo@gmail.com", ""}, "anna@hotmail.co.uk": {"anna@hotmail.co.uk", ""},
				"åsa@exämple.se": {"åsa@xn--exmple-cua.se", "xn--exmple-cua.se"}, "b\u200bo@example.org": {"", ""}, "": {"", ""},
			} {
				if a, d := PictureChoices(from); [2]string{a, d} != want {
					t.Errorf("%q offers %q %q", from, a, d)
				}
			}
			if got, _ := PictureSender("bo@İbm.com"); got == "bo@ibm.com" {
				t.Errorf("a dotted capital I kept as %q", got)
			}
			if sharp, ok := PictureSender("STRAẞE.de"); lowerFirst(t, "straße.de") != sharp || !ok || !strings.HasPrefix(sharp, "xn--") {
				t.Errorf("STRAẞE.de kept as %q", sharp)
			}
			for key, want := range map[string]string{
				"xn--exmple-cua.se": "exämple.se", "åsa@xn--exmple-cua.se": "åsa@exämple.se", "example.org": "example.org", "bo@example.org": "bo@example.org",
				"xn--e1afmkfd.xn--p1ai": "пример.рф", "xn--pple-43d.com": "xn--pple-43d.com", "bo@xn--pple-43d.com": "bo@xn--pple-43d.com", "xn--a.org": "xn--a.org",
			} {
				if got := PictureSenderShown(key); got != want {
					t.Errorf("%q shown as %q, want %q", key, got, want)
				}
			}
			for _, shown := range []string{"日本語のサイト.jp", "カタカナと漢字.jp", "한국어漢字.kr", "中文ㄅㄆ.tw", "例え.テスト"} {
				key, ok := PictureSender(shown)
				if !ok || PictureSenderShown(key) != shown {
					t.Errorf("%q kept as %q %v, shown as %q", shown, key, ok, PictureSenderShown(key))
				}
			}
			for _, mixed := range []string{"аpple.com", "한국のサイト.kr", "ㄅのㄆ.jp"} {
				if key, ok := PictureSender(mixed); ok && PictureSenderShown(key) != key {
					t.Errorf("%q shown as %q", mixed, PictureSenderShown(key))
				}
			}
			pictureSenderSeeds(t, func(text string) { checkPictureSender(t, text) })
		}},
		step{"a secret prints as nothing, held in a struct or not", func(t *testing.T) {
			type account struct {
				name string
				pw   Secret
			}
			s := NewSecret("hunter2")
			if s.Reveal() != "hunter2" {
				t.Fatal("Reveal lost the value")
			}
			a := account{name: "a1", pw: s}
			var outs []string
			for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
				outs = append(outs, fmt.Sprintf(verb, s), fmt.Sprintf(verb, struct{ P Secret }{s}), fmt.Sprintf(verb, a), fmt.Sprintf(verb, &a))
			}
			js, _ := json.Marshal(map[string]any{"p": s})
			outs = append(outs, string(js))
			var logged bytes.Buffer
			for _, h := range []slog.Handler{slog.NewJSONHandler(&logged, nil), slog.NewTextHandler(&logged, nil)} {
				slog.New(h).Info("x", "p", s, "a", a)
			}
			outs = append(outs, logged.String())
			for _, o := range outs {
				if strings.Contains(o, "hunter2") || strings.Contains(o, "68756e74657232") {
					t.Fatalf("the value leaked: %s", o)
				}
			}
		}},
		step{"a message joins its thread by references, then by subject, and a protected one never by subject", func(t *testing.T) {
			root := ThreadID("root@example.org")
			if got := (threadCase{messageID: "<c@example.org>", replyTo: []string{"<b@example.org>"}, refs: []string{"<root@example.org>", "<b@example.org>"},
				subject: "Re: Hej", known: map[string]ThreadID{"<root@example.org>": root}}).key(); got != root {
				t.Errorf("by references %q", got)
			}
			if got := (threadCase{messageID: "<a@example.org>", subject: "Hej"}).key(); got != "<a@example.org>" {
				t.Errorf("not a reply %q", got)
			}
			x := threadCase{messageID: "<a@example.org>", replyTo: []string{"<x@example.org>"}, subject: "Sv: VB: Möte"}.key()
			y := threadCase{messageID: "<b@example.org>", refs: []string{"<y@example.org>"}, subject: "Re: Möte"}.key()
			if x != y || x == "<a@example.org>" {
				t.Errorf("by subject %q %q", x, y)
			}
			pa := threadCase{messageID: "<a@example.org>", replyTo: []string{"<x@example.org>"}, subject: "...", protected: true}.key()
			pb := threadCase{messageID: "<b@example.org>", refs: []string{"<y@example.org>"}, subject: "...", uid: 2, protected: true}.key()
			if pa == pb || pa != "<a@example.org>" {
				t.Errorf("protected %q %q", pa, pb)
			}
			if a := (threadCase{subject: "Hej", uid: 7}).key(); a != (threadCase{subject: "Hej", uid: 7}).key() || a == (threadCase{subject: "Hej", uid: 8}).key() {
				t.Errorf("a message without an id %q", a)
			}
			refs := make([]string, 5000)
			for i := range refs {
				refs[i] = "<r@example.org>"
			}
			lookups := 0
			ThreadKey(ThreadInput{References: refs, InReplyTo: refs, Subject: "x", Account: threadAccount, UID: 1}, func(string) (ThreadID, bool) { lookups++; return "", false })
			if lookups != 256+16 {
				t.Errorf("%d lookups", lookups)
			}
		}},
		step{"a mailto link is read as RFC 6068 says, its addresses once each, every field but to, cc, bcc, subject and body dropped, its text clean and bounded", func(t *testing.T) {
			m, ok := ParseMailto("MAILTO:anna@example.org,bo@example.org?To=Anna@example.org,cia@example.org&cc=dan@example.org" +
				"&bcc=eva@example.org&subject=Hi%20there%2C+all&body=Line%201%0D%0ALine%202&from=evil@example.org&x-evil=1&in-reply-to=%3Cx@example.org%3E")
			if !ok || !slices.Equal(m.To, []string{"anna@example.org", "bo@example.org", "cia@example.org"}) ||
				!slices.Equal(m.Cc, []string{"dan@example.org"}) || !slices.Equal(m.Bcc, []string{"eva@example.org"}) ||
				m.Subject != "Hi there,+all" || m.Body != "Line 1\nLine 2" {
				t.Errorf("read %+v %v", m, ok)
			}
			injected, ok := ParseMailto("mailto:a@example.org?subject=hi%0D%0ABcc:%20x@example.org&cc=b@example.org%0D%0ABcc:%20y@example.org")
			if !ok || strings.ContainsAny(injected.Subject, "\r\n") || len(injected.Bcc) != 0 || slices.Contains(injected.Cc, "y@example.org") {
				t.Errorf("an injected header came through: %+v", injected)
			}
			for link, subject := range map[string]string{
				"mailto:a@example.org?subject=50%25 off": "50% off",
				"mailto:a@example.org?subject=50% off":   "50% off",
				"mailto:a@example.org?subject=Hi#top":    "Hi",
				"mailto:a@example.org?su%62ject=Encoded": "Encoded",
			} {
				if got, _ := ParseMailto(link); got.Subject != subject {
					t.Errorf("%s: subject %q, want %q", link, got.Subject, subject)
				}
			}
			if odd, _ := ParseMailto("mailto:a@example.org?body=100% sure%0D%0Ayes"); odd.Body != "100% sure%0D%0Ayes" {
				t.Errorf("a body with a stray percent sign: %q", odd.Body)
			}
			if bare, ok := ParseMailto("mailto:?subject=Only%20a%20subject"); !ok || len(bare.To) != 0 || bare.Subject != "Only a subject" {
				t.Errorf("a link with no address %+v %v", bare, ok)
			}
			if bad, ok := ParseMailto("mailto:not-an-address,%22%20%22@example.org,ok@example.org"); !ok || !slices.Equal(bad.To, []string{"ok@example.org"}) {
				t.Errorf("an invalid address kept: %+v", bad)
			}
			for _, refused := range []string{"https://example.org", "mailto", "", "mailto:" + strings.Repeat("a", 70_000) + "@example.org"} {
				if _, ok := ParseMailto(refused); ok {
					t.Errorf("%.40q read as a mailto link", refused)
				}
			}
			many := make([]string, 150)
			for i := range many {
				many[i] = fmt.Sprintf("p%d@example.org", i)
			}
			if capped, _ := ParseMailto("mailto:" + strings.Join(many, ",")); len(capped.To) != 100 {
				t.Errorf("%d addresses kept, the most is 100", len(capped.To))
			}
			if long, _ := ParseMailto("mailto:a@example.org?body=" + strings.Repeat("x", 63_000) + "&subject=" + strings.Repeat("s", 2000)); len(long.Body) != 63_000 || len(long.Subject) > 1024 {
				t.Errorf("body %d, subject %d bytes", len(long.Body), len(long.Subject))
			}
		}},
		step{"unsubscribe offers one-click only under a covering signature the owner's server vouched, and refuses hostile links and mailto fields", func(t *testing.T) {
			passing := unsubServer + "; dkim=pass header.d=lists.example.org"
			notCovering := strings.Replace(unsubCovering, ":List-Unsubscribe-Post", "", 1)
			second := "v=1; d=lists.example.org; s=s2; h=from:list-unsubscribe:list-unsubscribe-post; b=zyxwvuts98 7654"
			with := func(fields []HeaderField, more ...HeaderField) []HeaderField {
				return append(slices.Clone(fields), more...)
			}
			nine := append(slices.Repeat([]string{"<ftp://example.org/x>"}, 8), "<https://example.org/ninth>")
			sig2 := HeaderField{Name: "DKIM-Signature", Value: second}
			for _, c := range []struct {
				name    string
				fields  []HeaderField
				trusted func(string) bool
				kind    UnsubscribeKind
				uri     string
			}{
				{"one-click", oneClickFields(unsubCovering, passing), unsubTrusted, UnsubscribeOneClick, "https://lists.example.org/u/1"},
				{"mailto beside a link, no post header", unsubFields("<https://lists.example.org/u/1>, <mailto:leave@example.org>"), unsubTrusted, UnsubscribeMail, ""},
				{"a link alone", unsubFields("<https://lists.example.org/u/1>"), unsubTrusted, UnsubscribeLink, "https://lists.example.org/u/1"},
				{"http and ftp only", unsubFields("<http://example.org/u>, <ftp://example.org/u>"), unsubTrusted, UnsubscribeNone, ""},
				{"credentials skipped", unsubFields("<https://user:pass@example.org/u>, <https://example.org/ok>"), unsubTrusted, UnsubscribeLink, "https://example.org/ok"},
				{"the ninth is not considered", unsubFields(strings.Join(nine, ", ")), unsubTrusted, UnsubscribeNone, ""},
				{"nothing", nil, unsubTrusted, UnsubscribeNone, ""},
				{"h= leaves the post header out", oneClickFields(notCovering, passing), unsubTrusted, UnsubscribeMail, ""},
				{"a pass with a long s", oneClickFields(unsubCovering, unsubServer+"; dkim=pa\u017fs header.d=lists.example.org"), unsubTrusted, UnsubscribeMail, ""},
				{"a method with the Kelvin sign", oneClickFields(unsubCovering, unsubServer+"; d\u212aim=pass header.d=lists.example.org"), unsubTrusted, UnsubscribeMail, ""},
				{"another server's pass", oneClickFields(unsubCovering, "relay.example.net; dkim=pass header.d=lists.example.org"), unsubTrusted, UnsubscribeMail, ""},
				{"dkim fail", oneClickFields(unsubCovering, unsubServer+"; dkim=fail header.d=lists.example.org"), unsubTrusted, UnsubscribeMail, ""},
				{"two signatures, no header.b", with(oneClickFields(notCovering, passing), sig2), unsubTrusted, UnsubscribeMail, ""},
				{"header.b picks the covering second", with(oneClickFields(notCovering, passing+" header.b=zyxwvuts"), sig2), unsubTrusted, UnsubscribeOneClick, "https://lists.example.org/u/1"},
				{"header.b too short to tie", with(oneClickFields(notCovering, passing+" header.b=zyx"), sig2), unsubTrusted, UnsubscribeMail, ""},
				{"no trust", oneClickFields(unsubCovering, passing), nil, UnsubscribeMail, ""},
				{"a second List-Unsubscribe on top is unsigned", append([]HeaderField{{Name: "List-Unsubscribe", Value: "<https://attacker.example.net/x>"}}, oneClickFields(unsubCovering, passing)...), unsubTrusted, UnsubscribeLink, "https://attacker.example.net/x"},
				{"a second List-Unsubscribe-Post", with(oneClickFields(unsubCovering, passing), HeaderField{Name: "List-Unsubscribe-Post", Value: "List-Unsubscribe=One-Click"}), unsubTrusted, UnsubscribeMail, ""},
			} {
				got := UnsubscribeOf(c.fields, unsubFrom, c.trusted)
				if got.Kind != c.kind || got.Offered() != (c.kind != UnsubscribeNone) || (c.uri != "" && got.URI != c.uri && c.name != "a second List-Unsubscribe on top is unsigned") {
					t.Errorf("%s: %q %q, want %q %q", c.name, got.Kind, got.URI, c.kind, c.uri)
				}
			}
			mail := UnsubscribeOf(unsubFields("<mailto:leave@example.org?subject=un%0D%0Asub%00&body=please&cc=x@example.org&bcc=y@example.org>"), unsubFrom, nil)
			if mail.Kind != UnsubscribeMail || mail.MailTo != "leave@example.org" || mail.MailSubject != "unsub" || mail.MailBody != "please" {
				t.Errorf("mailto %+v", mail)
			}
			if got := UnsubscribeOf(unsubFields("<mailto:a@example.org,b@example.org>"), unsubFrom, nil); got.MailTo != "a@example.org" {
				t.Errorf("several addresses: %q", got.MailTo)
			}
			longSubject := strings.Repeat("é", 1000)
			if got := UnsubscribeOf(unsubFields("<mailto:a@example.org?subject="+longSubject+">"), unsubFrom, nil); len(got.MailSubject) > 1024 || got.MailSubject == "" || !strings.HasPrefix(longSubject, got.MailSubject) {
				t.Errorf("subject of %d bytes", len(got.MailSubject))
			}
			if got := UnsubscribeOf(unsubFields("<mailto:?subject=x>"), unsubFrom, nil); got.Kind != UnsubscribeNone {
				t.Errorf("mailto without an address: %+v", got)
			}
			listed := func(list string, from Address) Unsubscribe {
				f := []HeaderField{{Name: "List-Unsubscribe", Value: "<mailto:leave@example.org>"}}
				if list != "" {
					f = append(f, HeaderField{Name: "List-Id", Value: list})
				}
				return UnsubscribeOf(f, from, nil)
			}
			for _, c := range []struct {
				got            Unsubscribe
				list, listName string
			}{
				{listed(`"Weekly News" <News.Example.org>`, unsubFrom), "news.example.org", "Weekly News"},
				{listed(`<news.example.org>`, unsubFrom), "news.example.org", "news.example.org"},
				{listed("", unsubFrom), "news@example.org", "Weekly"},
				{listed("", Address{Email: "news@example.org"}), "news@example.org", "news@example.org"},
			} {
				if c.got.List != c.list || c.got.ListName != c.listName {
					t.Errorf("list %q %q, want %q %q", c.got.List, c.got.ListName, c.list, c.listName)
				}
			}
			if got := UnsubscribeOf(unsubFields("<mailto:leave@example.org>"), Address{Name: "News"}, nil); got.Offered() {
				t.Errorf("offered without a key: %+v", got)
			}
		}},
	)
}

// lowerFirst is what PictureSender keeps for a domain written in lower case.
func lowerFirst(t *testing.T, text string) string {
	t.Helper()
	got, ok := PictureSender(text)
	if !ok {
		t.Fatalf("%q refused", text)
	}
	return got
}
