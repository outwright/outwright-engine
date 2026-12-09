// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestDecodesEncodedWordsInSubjectAndNames(t *testing.T) {
	if got := decodeWords("=?UTF-8?B?w4RyZW5kZQ==?="); got != "Ärende" {
		t.Errorf("B word: %q", got)
	}
	if got := decodeWords("=?ISO-8859-1?Q?G=F6ran?="); got != "Göran" {
		t.Errorf("Q word: %q", got)
	}
	if got := decodeWords("=?utf-8*sv?Q?a_b?="); got != "a b" {
		t.Errorf("a language tag and _: %q", got)
	}
}

func TestSpaceBetweenEncodedWordsIsDropped(t *testing.T) {
	if got := decodeWords("=?UTF-8?Q?a?= \t =?UTF-8?Q?b?="); got != "ab" {
		t.Errorf("got %q", got)
	}
	if got := decodeWords("x =?UTF-8?Q?a?= y"); got != "x a y" {
		t.Errorf("got %q", got)
	}
}

func TestAnEncodedWordGluedToTextIsDecoded(t *testing.T) {
	for in, want := range map[string]string{
		"=?utf-8?Q?P=C3=A5minels?=e ang 21-9":       "Påminelse ang 21-9",
		"Kontakt =?utf-8?Q?fr=C3=A5n_?=MillionMind": "Kontakt från MillionMind",
		"=?utf-8?Q?Klubbm=C3=A4s?=taren B163":       "Klubbmästaren B163",
		"Re:=?UTF-8?B?w4RyZW5kZQ==?=":               "Re:Ärende",
		"(=?UTF-8?Q?a?=)":                           "(a)",
		"=?UTF-8?Q?a?==?UTF-8?Q?b?=":                "ab",
		"=?UTF-8?Q?a?=x =?UTF-8?Q?b?=":              "ax b",
		"x=?UTF-8?Q?a?= =?UTF-8?Q?b?=y":             "xaby",
		"=?UTF-8?Q?a=3D?=b":                         "a=b",
	} {
		if got := decodeWords(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestABrokenWordStaysAsText(t *testing.T) {
	for _, s := range []string{"=?UTF-8?X?abc?=", "=?UTF-8?Q?abc", "=??=", "plain =? text", "a=?UTF-8?X?b?=c", "x=?UTF-8?Q?y", "=?UTF-8?Q?a?b?="} {
		if got := decodeWords(s); got != s {
			t.Errorf("%q became %q", s, got)
		}
	}
}

func TestEncodedWordsRoundTrip(t *testing.T) {
	text := strings.Repeat("Räksmörgås 日本 ", 20)
	words := encodeWords(text)
	for _, w := range words {
		if len(w) > 75 {
			t.Errorf("a word of %d characters", len(w))
		}
	}
	if got := decodeWords(strings.Join(words, " ")); got != text {
		t.Errorf("got %q", got)
	}
}

func TestTransferEncodingsAreLenient(t *testing.T) {
	if got := string(quotedPrintable([]byte("a=3Db=\r\nc=\nd =ZZ"), false)); got != "a=bcd =ZZ" {
		t.Errorf("quoted-printable: %q", got)
	}
	if got := string(lenientBase64([]byte("SGVs bG8\r\n=*"))); got != "Hello" {
		t.Errorf("base64: %q", got)
	}
	if got := string(lenientBase64([]byte("-_8"))); len(got) != 2 {
		t.Errorf("URL-safe base64: %q", got)
	}
}

func TestStructuredFieldReadsParameters(t *testing.T) {
	v, p := StructuredField(`multipart/mixed; boundary="a;b\"c"; CHARSET=utf-8`)
	if v != "multipart/mixed" || p["boundary"] != `a;b"c` || p["charset"] != "utf-8" {
		t.Errorf("got %q %v", v, p)
	}
}

func TestRFC2231Parameters(t *testing.T) {
	_, p := StructuredField("attachment; filename*=UTF-8''r%C3%A4kning.pdf")
	if p["filename"] != "räkning.pdf" {
		t.Errorf("charset-tagged: %q", p["filename"])
	}
	_, p = StructuredField(`attachment; name*0="long "; name*1="name.txt"`)
	if p["name"] != "long name.txt" {
		t.Errorf("continued: %q", p["name"])
	}
	_, p = StructuredField(`attachment; name*1*=%C3%A4; name*0*=utf-8''%C3%A5`)
	if p["name"] != "åä" {
		t.Errorf("continued and tagged, out of order: %q", p["name"])
	}
}

func TestAddressLists(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []Address
	}{
		{`a@example.org, "Bo B" <bo@example.org>`, []Address{{Email: "a@example.org"}, {Name: "Bo B", Email: "bo@example.org"}}},
		{`team: a@example.org, B <b@example.org>;`, []Address{{Email: "a@example.org"}, {Name: "B", Email: "b@example.org"}}},
		{`x@example.org (Xavier)`, []Address{{Name: "Xavier", Email: "x@example.org"}}},
		{`=?ISO-8859-1?Q?G=F6ran?= <J@Example.org>`, []Address{{Name: "Göran", Email: "J@Example.org"}}},
		{`"a, b" <ab@example.org>`, []Address{{Name: "a, b", Email: "ab@example.org"}}},
		{`<only@example.org>`, []Address{{Email: "only@example.org"}}},
		{``, nil},
	} {
		got := parseAddressList(c.in, 1000)
		if len(got) != len(c.want) {
			t.Errorf("%q: got %+v", c.in, got)
			continue
		}
		for i := range got {
			if got[i].Name != c.want[i].Name || got[i].Email != c.want[i].Email {
				t.Errorf("%q: got %+v", c.in, got)
			}
		}
	}
}

func TestAddressEmailIsCaseInsensitive(t *testing.T) {
	if !(Address{Name: "A", Email: "X@Example.org"}).Equal(Address{Email: "x@example.org"}) {
		t.Fatal("addresses differing in case are not equal")
	}
}

func TestLongAddressInputIsLinear(t *testing.T) {
	value := strings.Repeat("a", 500_000) + "@" + strings.Repeat(":", 500_000)
	counts := steps(t, func() { parseAddressList(value, 1000) })
	// Each character is written once to the name's text and once to the address's.
	atMostOnePass(t, counts, "address", 2*len(value))
	atMostOnePass(t, counts, "addrspec", len(value))
}

func TestDates(t *testing.T) {
	want := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	for _, s := range []string{
		"Fri, 06 Nov 2026 10:00:00 +0100", "06 Nov 2026 09:00:00 GMT", "Fri, 6 Nov 26 04:00 EST",
		"Fri, 06 Nov 2026 09:00:00 +0000 (UTC)", "Friday,  6 November 2026 09:00:00 Z",
	} {
		if got, ok := parseDate(s); !ok || !got.Equal(want) {
			t.Errorf("%q: %v %v", s, got, ok)
		}
	}
	for _, s := range []string{"", "yesterday", "32 Nov 2026 10:00:00", "06 Nov 1800 10:00:00", "06 Nov 2026 25:00:00"} {
		if _, ok := parseDate(s); ok {
			t.Errorf("%q read as a date", s)
		}
	}
}

func TestFormatDate(t *testing.T) {
	if got := formatDate(time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)); got != "Fri, 06 Nov 2026 10:00:00 +0000" {
		t.Errorf("got %q", got)
	}
	if got := formatDate(time.Date(1960, 1, 1, 0, 0, 0, 0, time.UTC)); got != "Fri, 01 Jan 1960 00:00:00 +0000" {
		t.Errorf("before 1970: %q", got)
	}
}

func TestFoldedHeadersAreUnfolded(t *testing.T) {
	b := crlf("From: a@example.org\nSubject: one\n two\n\nx")
	h, err := parseHeaderBlock(b, 0, len(b), 1<<20)
	if err != nil || h.get("subject") != "one two" || string(b[h.bodyStart:]) != "x" {
		t.Fatalf("got %+v %v", h, err)
	}
}

func TestAHeaderOverItsLimitIsRefused(t *testing.T) {
	b := crlf("From: a@example.org\nSubject: " + strings.Repeat("x", 2000) + "\n\nbody")
	if _, err := parseHeaderBlock(b, 0, len(b), 1000); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
	if _, err := parseHeaderBlock(b, 0, len(b), 4000); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeCharset(t *testing.T) {
	for _, c := range []struct {
		b     []byte
		label string
		want  string
	}{
		{[]byte{0xE5, 0xE4, 0xF6}, "windows-1252", "åäö"},
		{[]byte{0xC5, 0xE4, 0xF6, 0x20, 0xE9}, "ISO-8859-1", "Åäö é"},
		{[]byte{0xE5, 0xE4, 0xF6}, "iso-8859-1", "åäö"},
		{[]byte("Plain words"), "x-nonsense", "Plain words"},
		{[]byte{0xE5}, "x-nonsense", "å"}, // not UTF-8: Latin-1
		{[]byte("åäö"), "", "åäö"},
		{[]byte("hi"), ` "UTF-8" `, "hi"},
		{[]byte("hi"), "us-ascii", "hi"},
		{[]byte{0x93, 0xfa, 0x96, 0x7b}, "shift_jis", "日本"},
	} {
		if got := DecodeCharset(c.b, c.label); got != c.want {
			t.Errorf("%x as %q: %q", c.b, c.label, got)
		}
	}
}

func TestDecodeCharsetNeverFails(t *testing.T) {
	bad := []byte{0xff, 0xfe, 0x80, 0x00, 0xc3}
	for _, label := range []string{"utf-8", "shift_jis", "iso-2022-jp", "utf-16", strings.Repeat("x", 1000), "\x00"} {
		if got := DecodeCharset(bad, label); !utf8.ValidString(got) {
			t.Errorf("%q gave invalid UTF-8 %q", label, got)
		}
	}
}

// A charset is read from the first section only, and a section given twice counts once.
func TestRFC2231SectionsAreReadOnce(t *testing.T) {
	_, p := StructuredField(`attachment; name*1*=utf-8''%C3%A4; name*1*=x; name*0="a"`)
	if p["name"] != "autf-8''ä" {
		t.Errorf("a charset from section 1, or a doubled section: %q", p["name"])
	}
	_, p = StructuredField(`attachment; name*0*=utf-8''%C3%A5; name*0*=zzz; name*1*=%C3%A4`)
	if p["name"] != "åä" {
		t.Errorf("doubled section 0: %q", p["name"])
	}
}

func TestAQuotedLocalPartKeepsItsQuotesAndSpaces(t *testing.T) {
	for in, want := range map[string]string{
		`Bob <"a b"@example.org>`:        `"a b"@example.org`,
		`"a b"@example.org`:              `"a b"@example.org`,
		`Bob <"a\"b"@example.org>`:       `"a\"b"@example.org`,
		`"a\\b"@example.org (Bob)`:       `"a\\b"@example.org`,
		`Bob <"ab"@example.org>`:         `ab@example.org`,
		`"a.b"@example.org`:              `a.b@example.org`,
		`Bob <a @ example.org>`:          `a@example.org`,
		"Bob <\"a \r\n b\"@example.org>": `"a  b"@example.org`,
		`"a b" @ example.org`:            `"a b"@example.org`,
	} {
		got := parseAddressList(in, 1000)
		if len(got) != 1 || got[0].Email != want {
			t.Errorf("%q: got %+v, want %q", in, got, want)
		}
	}
}

func TestAQuotedLocalPartLeavesTheDisplayNameAsItWas(t *testing.T) {
	got := parseAddressList(`"Bo B" <"a b"@example.org>`, 1000)
	if len(got) != 1 || got[0].Name != "Bo B" || got[0].Email != `"a b"@example.org` {
		t.Fatalf("got %+v", got)
	}
}

// A field name is trimmed of ASCII spaces and tabs alone: a name led by a no-break space (U+00A0)
// or a next-line (U+0085) is not the name without it.
func TestAFieldNameIsTrimmedOfASCIISpaceAlone(t *testing.T) {
	raw := []byte(" Authentication-Results: a\r\n\u0085Received: b\r\nSubject : c\r\nFrom: bo@example.org\r\n\r\nHello\r\n")
	m, err := ParseHeaders(raw, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, h := range m.RawHeaders {
		names = append(names, h.Name)
	}
	if got := strings.Join(names, "|"); got != " Authentication-Results|\u0085Received|Subject|From" {
		t.Errorf("names %q", got)
	}
}

// Tricky header text (FuzzHeaderBlock, FuzzEncodedWords, FuzzStructuredField, FuzzAddressList and
// FuzzDate fuzz from it): continuation lines and empty names, broken encoded words, an unclosed
// RFC 2231 continuation, nested comments and quotes with CR LF, a year far out of range.
const (
	trickyHeaderBlock     = "a\r\n b\r\n\tc:\r\n:\r\n\r\n"
	trickyStructuredField = `a/b; x*0*=utf-8''%C3; x*1="y\"; z`
)

var (
	trickyEncodedWords = []string{"=?UTF-8?B?w4RyZW5kZQ==?= =?ISO-8859-1?Q?G=F6ran?=", "=?=?=??=?Q??="}
	trickyAddressLists = []string{`g: "a\" b" <c@d>, (e (f)) g@h;, <`, `Bob <"a b"@example.org>, "a\"b"@example.org, "ab"@example.org, "x`,
		"\"a \r\n b\\\"@example.org, <\"@\"@ä.example>"}
	trickyDates = []string{"Fri, 06 Nov 2026 10:00:00 +0100", "1 jan -99999999999 99:99:99 +9999"}
)

func TestTrickyHeadersReadWithinBounds(t *testing.T) {
	checkHeaderBlock(t, []byte(trickyHeaderBlock), 3)
	for _, s := range trickyEncodedWords {
		checkEncodedWords(t, s)
	}
	StructuredField(trickyStructuredField)
	for _, s := range trickyAddressLists {
		checkAddressList(t, s)
	}
	for _, s := range trickyDates {
		checkDate(t, s)
	}
}

func checkHeaderBlock(t *testing.T, b []byte, limit int) {
	h, err := parseHeaderBlock(b, 0, len(b), limit)
	if err == nil && (h.bodyStart < 0 || h.bodyStart > len(b)) {
		t.Fatalf("body start %d of %d", h.bodyStart, len(b))
	}
}

func checkEncodedWords(t *testing.T, s string) {
	if !utf8.ValidString(decodeWords(s)) && utf8.ValidString(s) {
		t.Fatalf("%q: valid text decoded to invalid UTF-8", s)
	}
}

func checkAddressList(t *testing.T, s string) {
	list := parseAddressList(s, 50)
	if n := len(list); n > 50 {
		t.Fatalf("%d addresses past the cap", n)
	}
	for _, a := range list {
		if strings.ContainsAny(a.Email, "\r\n\x00") {
			t.Fatalf("a line break or NUL in %q", a.Email)
		}
	}
}

func checkDate(t *testing.T, s string) {
	if d, ok := parseDate(s); ok {
		_ = formatDate(d)
	}
}
