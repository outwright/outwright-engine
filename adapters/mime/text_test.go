// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"errors"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/textcodec"
)

// Headers, addresses, text and HTML: the pure readers of the package, a step to each.
func TestHeadersAndText(t *testing.T) {
	step(t, "encoded words in a subject or a name are decoded, glued to text or not, and a broken one stays text", func(t *testing.T) {
		for in, want := range map[string]string{
			"=?UTF-8?B?w4RyZW5kZQ==?=":                  "Ärende",
			"=?ISO-8859-1?Q?G=F6ran?=":                  "Göran",
			"=?utf-8*sv?Q?a_b?=":                        "a b",
			"=?UTF-8?Q?a?= \t =?UTF-8?Q?b?=":            "ab",
			"x =?UTF-8?Q?a?= y":                         "x a y",
			"=?utf-8?Q?P=C3=A5minels?=e ang 21-9":       "Påminelse ang 21-9",
			"Kontakt =?utf-8?Q?fr=C3=A5n_?=MillionMind": "Kontakt från MillionMind",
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
		for _, s := range []string{"=?UTF-8?X?abc?=", "=?UTF-8?Q?abc", "=??=", "plain =? text", "a=?UTF-8?X?b?=c", "x=?UTF-8?Q?y", "=?UTF-8?Q?a?b?="} {
			if got := decodeWords(s); got != s {
				t.Errorf("%q became %q", s, got)
			}
		}
		text := strings.Repeat("Räksmörgås 日本 ", 20)
		words := encodeWords(text)
		for _, w := range words {
			if len(w) > 75 {
				t.Errorf("a word of %d characters", len(w))
			}
		}
		if got := decodeWords(strings.Join(words, " ")); got != text {
			t.Errorf("round trip %q", got)
		}
	})

	step(t, "transfer encodings and charsets are read leniently", func(t *testing.T) {
		if got := string(textcodec.QuotedPrintable([]byte("a=3Db=\r\nc=\nd =ZZ"), false)); got != "a=bcd =ZZ" {
			t.Errorf("quoted-printable: %q", got)
		}
		if got := string(lenientBase64([]byte("SGVs bG8\r\n=*"))); got != "Hello" {
			t.Errorf("base64: %q", got)
		}
		if got := string(lenientBase64([]byte("-_8"))); len(got) != 2 {
			t.Errorf("URL-safe base64: %q", got)
		}
		r := rand.New(rand.NewPCG(1, 2))
		const digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/-_"
		for i := range 60 {
			size := r.IntN(300)
			if i == 0 {
				size = base64Chunk + r.IntN(5000)
			}
			in := make([]byte, size)
			for j := range in {
				switch k := r.IntN(100); {
				case k < 85:
					in[j] = digits[r.IntN(len(digits))]
				case k < 92:
					in[j] = "\r\n \t"[r.IntN(4)]
				case k < 95:
					in[j] = '='
				default:
					in[j] = byte(r.IntN(256))
				}
			}
			if i%10 == 5 {
				in = wrapped(in, r)
			}
			if got, want := lenientBase64(in), sextetByBit(in); string(got) != string(want) {
				t.Fatalf("%d bytes: %d read, %d wanted", len(in), len(got), len(want))
			}
		}
		for _, c := range []struct {
			b     []byte
			label string
			want  string
		}{
			{[]byte{0xE5, 0xE4, 0xF6}, "windows-1252", "åäö"}, {[]byte{0xC5, 0xE4, 0xF6, 0x20, 0xE9}, "ISO-8859-1", "Åäö é"},
			{[]byte("Plain words"), "x-nonsense", "Plain words"}, {[]byte{0xE5}, "x-nonsense", "å"}, {[]byte("åäö"), "", "åäö"},
			{[]byte("hi"), ` "UTF-8" `, "hi"}, {[]byte("hi"), "us-ascii", "hi"}, {[]byte{0x93, 0xfa, 0x96, 0x7b}, "shift_jis", "日本"},
		} {
			if got := DecodeCharset(c.b, c.label); got != c.want {
				t.Errorf("%x as %q: %q", c.b, c.label, got)
			}
		}
		bad := []byte{0xff, 0xfe, 0x80, 0x00, 0xc3}
		for _, label := range []string{"utf-8", "shift_jis", "iso-2022-jp", "utf-16", strings.Repeat("x", 100), "\x00"} {
			if got := DecodeCharset(bad, label); !utf8.ValidString(got) {
				t.Errorf("%q gave invalid UTF-8", label)
			}
		}
	})

	step(t, "structured fields and RFC 2231 parameters are read, a section once", func(t *testing.T) {
		v, p := StructuredField(`multipart/mixed; boundary="a;b\"c"; CHARSET=utf-8`)
		if v != "multipart/mixed" || p["boundary"] != `a;b"c` || p["charset"] != "utf-8" {
			t.Errorf("got %q %v", v, p)
		}
		for field, want := range map[string]string{
			"attachment; filename*=UTF-8''r%C3%A4kning.pdf":                  "räkning.pdf",
			`attachment; name*0="long "; name*1="name.txt"`:                  "long name.txt",
			`attachment; name*1*=%C3%A4; name*0*=utf-8''%C3%A5`:              "åä",
			`attachment; name*1*=utf-8''%C3%A4; name*1*=x; name*0="a"`:       "autf-8''ä",
			`attachment; name*0*=utf-8''%C3%A5; name*0*=zzz; name*1*=%C3%A4`: "åä",
		} {
			_, p := StructuredField(field)
			key := "filename"
			if !strings.Contains(field, "filename") {
				key = "name"
			}
			if p[key] != want {
				t.Errorf("%q: %q", field, p[key])
			}
		}
	})

	step(t, "address lists keep names, groups, comments and quoted local parts, and equal is case-insensitive", func(t *testing.T) {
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
			{`Bob <"a b"@example.org>`, []Address{{Name: "Bob", Email: `"a b"@example.org`}}},
			{`"Bo B" <"a b"@example.org>`, []Address{{Name: "Bo B", Email: `"a b"@example.org`}}},
			{`"a b"@example.org`, []Address{{Email: `"a b"@example.org`}}},
			{`Bob <"a\"b"@example.org>`, []Address{{Name: "Bob", Email: `"a\"b"@example.org`}}},
			{`"a\\b"@example.org (Bob)`, []Address{{Name: "Bob", Email: `"a\\b"@example.org`}}},
			{`Bob <"ab"@example.org>`, []Address{{Name: "Bob", Email: `ab@example.org`}}},
			{`"a.b"@example.org`, []Address{{Email: `a.b@example.org`}}},
			{`Bob <a @ example.org>`, []Address{{Name: "Bob", Email: `a@example.org`}}},
			{"Bob <\"a \r\n b\"@example.org>", []Address{{Name: "Bob", Email: `"a  b"@example.org`}}},
			{`"a b" @ example.org`, []Address{{Email: `"a b"@example.org`}}},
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
		if !(Address{Name: "A", Email: "X@Example.org"}).Equal(Address{Email: "x@example.org"}) {
			t.Error("addresses differing in case are not equal")
		}
		raw := []byte("\u00a0Authentication-Results: a\r\n\u0085Received: b\r\nSubject : c\r\nFrom: bo@example.org\r\n\r\nHello\r\n")
		m, err := ParseHeaders(raw, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, h := range m.RawHeaders {
			names = append(names, h.Name)
		}
		if got := strings.Join(names, "|"); got != "\u00a0Authentication-Results|\u0085Received|Subject|From" {
			t.Errorf("a field name is trimmed of ASCII spaces alone: %q", got)
		}
		b := crlf("From: a@example.org\nSubject: one\n two\n\nx")
		if h, err := parseHeaderBlock(b, 0, len(b), 1<<10); err != nil || h.get("subject") != "one two" || string(b[h.bodyStart:]) != "x" {
			t.Errorf("folded headers: %+v %v", h, err)
		}
	})

	step(t, "a header over its limit is refused, and a long address is read in one pass", func(t *testing.T) {
		b := crlf("From: a@example.org\nSubject: " + strings.Repeat("x", 300) + "\n\nbody")
		if _, err := parseHeaderBlock(b, 0, len(b), 100); !errors.Is(err, ErrTooLarge) {
			t.Errorf("got %v", err)
		}
		if _, err := parseHeaderBlock(b, 0, len(b), 1000); err != nil {
			t.Error(err)
		}
		value := strings.Repeat("a", 5_000) + "@" + strings.Repeat(":", 5_000)
		counts := steps(t, func() { parseAddressList(value, 1000) })
		atMostOnePass(t, counts, "address", 2*len(value))
		atMostOnePass(t, counts, "addrspec", len(value))
		raw := []byte("From: " + value + "\r\n\r\n")
		counts = steps(t, func() { _, _ = ParseHeaders(raw, DefaultLimits()) })
		atMostOnePass(t, counts, "header", len(raw))
	})

	step(t, "dates are read in their forms and written in one, before 1970 too", func(t *testing.T) {
		want := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
		for _, s := range []string{"Fri, 06 Nov 2026 10:00:00 +0100", "06 Nov 2026 09:00:00 GMT", "Fri, 6 Nov 26 04:00 EST",
			"Fri, 06 Nov 2026 09:00:00 +0000 (UTC)", "Friday,  6 November 2026 09:00:00 Z"} {
			if got, ok := parseDate(s); !ok || !got.Equal(want) {
				t.Errorf("%q: %v %v", s, got, ok)
			}
		}
		for _, s := range []string{"", "yesterday", "32 Nov 2026 10:00:00", "06 Nov 1800 10:00:00", "06 Nov 2026 25:00:00"} {
			if _, ok := parseDate(s); ok {
				t.Errorf("%q read as a date", s)
			}
		}
		for in, out := range map[time.Time]string{
			time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC): "Fri, 06 Nov 2026 10:00:00 +0000",
			time.Unix(-1, 0):             "Wed, 31 Dec 1969 23:59:59 +0000",
			time.Unix(-3_000_000_000, 0): "Mon, 01 Jan 1900 00:00:00 +0000",
		} {
			if got := formatDate(in); got != out {
				t.Errorf("%v: %q", in, got)
			}
		}
		for _, s := range []int64{-1, -86_400, -86_401, -1_000_000_000, -2_208_988_800} {
			if back, ok := parseDate(formatDate(time.Unix(s, 0))); !ok || !back.Equal(time.Unix(s, 0)) {
				t.Errorf("%d does not round trip", s)
			}
		}
		if d, _ := parseDate("Sun, 20 Jul 1969 20:17:40 +0000"); d.Unix() != -14_182_940 {
			t.Errorf("got %v", d)
		}
	})

	step(t, "domains become their A-labels, local parts stay, and message ids are new and writable", func(t *testing.T) {
		for in, want := range map[string]string{"bücher.example": "xn--bcher-kva.example", "münchen.de": "xn--mnchen-3ya.de",
			"räksmörgås.se": "xn--rksmrgs-5wao1o.se", "例え.テスト": "xn--r8jz45g.xn--zckzah", "BÜCHER.example": "xn--bcher-kva.example",
			"Mail.Example.org": "Mail.Example.org"} {
			if got, ok := ASCIIDomain(in); !ok || got != want {
				t.Errorf("%s: %q %v", in, got, ok)
			}
		}
		if _, ok := ASCIIDomain(strings.Repeat("ö", 70) + ".example"); ok {
			t.Error("a 70-letter label has an ASCII form")
		}
		for in, want := range map[string]string{"göran@räksmörgås.se": "göran@xn--rksmrgs-5wao1o.se", "bo@example.org": "bo@example.org", "no-domain": "no-domain",
			`"a b"@räksmörgås.se`: `"a b"@xn--rksmrgs-5wao1o.se`, `"a@ö"@example.org`: `"a@ö"@example.org`, `"a@ö"`: `"a@ö"`} {
			if got, ok := ASCIIAddress(in); !ok || got != want {
				t.Errorf("%s: %q %v", in, got, ok)
			}
		}
		rng := rand.New(rand.NewPCG(5, 0))
		for range 300 {
			var b strings.Builder
			for range rng.IntN(80) {
				b.WriteRune(rune(rng.IntN(0x110000)))
			}
			ASCIIAddress("a@" + b.String())
			ASCIIDomain(b.String())
		}
		a, b := NewMessageID("jk@example.org"), NewMessageID("jk@example.org")
		if a == b || !strings.HasSuffix(a, "@example.org") || !CanWriteMessageID(a) {
			t.Errorf("%q, %q", a, b)
		}
		for _, from := range []string{"", "no address", "jk@", "jk@exämple.org", "jk@" + strings.Repeat("x", 1_000) + ".example.org"} {
			if id := NewMessageID(from); !CanWriteMessageID(id) || !strings.Contains(id, "@") {
				t.Errorf("%q: %q", from, id)
			}
		}
		if !CanWriteMessageID("a@example.org") || CanWriteMessageID(" ") || CanWriteMessageID(strings.Repeat("x", 1000)+"@example.org") || CanWriteMessageID("café@example.org") {
			t.Error("which ids can be written")
		}
	})

	step(t, "HTML is text with its blocks as lines and its quotes, and nothing never shown", func(t *testing.T) {
		for _, c := range []struct{ name, html, want string }{
			{"blocks", "<p>Hej Bo,</p><p>Ses  på\n fredag?<br>Anna</p>", "Hej Bo,\n\nSes på fredag?\nAnna"},
			{"hidden", "<head><title>x</title></head><style>p{}</style><script>alert(1)</script><div>Text</div>", "Text"},
			{"comments", "<p>a<!-- hid --> b</p><!--[if mso]><xml><o:PixelsPerInch>96</o:PixelsPerInch></xml><![endif]-->", "a b"},
			{"quote kept", "Svar<blockquote>Fråga</blockquote>", "Svar\n\nFråga"},
			{"references", "A &amp; B &lt;c&gt; &#229; &amp;lt;", "A & B <c> å &lt;"},
			{"inline tags", "en <b>fet</b> <a href=\"https://example.org\">länk</a>", "en fet länk"},
			{"no markdown", "<h1>Rubrik</h1><p>*x* _y_ # z</p>", "Rubrik\n\n*x* _y_ # z"},
			{"no code marks", "<tt>x</tt> <kbd>k</kbd> <samp>s</samp> <var>v</var> <code>c</code>", "x k s v c"},
			{"pre as written", "<p>a</p><pre>  one\n    two</pre>", "a\n\n  one\n    two"},
			{"list", "<ul><li>ett</li><li>två</li></ul>", "ett\ntvå"},
			{"lines", "<div>a</div><div>b</div>x<br/>y<br><br>z", "a\nb\nx\ny\n\nz"},
			{"table", "<table><tr><td>a</td><td>b</td></tr><tr><td>c</td></tr></table>", "a b\nc"},
			{"pictures", "<p>a <img alt=\"Logo\" src=\"https://example.org/l.png\"> b</p>", "a b"},
			{"spaces kept", "<div>Se &nbsp;sidan<a href=\"https://example.org/a\">här</a></div>", "Se  sidanhär"},
			{"unclosed", "text <b", "text"},
			{"a lone angle", "a < b", "a < b"},
			{"cut in the head", "<html><head><title>T</title><!--[if mso]><o:PixelsPerInch>96</o:Pixels", ""},
			{"cut in a comment", "<html><head><style>p{x:1}</style></head><body><!-- 96", ""},
			{"cut text", "<p>cut <i>of", "cut of"},
		} {
			if got := Text(c.html); got != c.want {
				t.Errorf("%s: got %q, want %q", c.name, got, c.want)
			}
		}
		for _, s := range trickyTextHTML {
			_ = Text(s)
			_ = previewText(s)
		}
	})

	step(t, "a body past the character cap is read only as far as it", func(t *testing.T) {
		in := strings.Repeat("<p>plain text</p>", 12)
		whole := Text(in)
		got := TextWithin(in, 100)
		if !strings.HasPrefix(got, "plain text\n\nplain text") || len(got) >= len(whole) || len(got) > 100 {
			t.Errorf("%d bytes of %d: %q", len(got), len(whole), got)
		}
	})

	step(t, "Markdown keeps structure, leaves out what is not read, keeps table cells apart and tells an indent from a quote", func(t *testing.T) {
		md := Markdown(`<h1>Big news</h1><p>We <b>shipped</b> it.</p><ul><li>first</li><li>second</li></ul>` +
			`<blockquote>Said before</blockquote><p><a href="https://example.org/more?utm_source=x">Read more</a></p>`)
		for _, want := range []string{"# Big news", "We **shipped** it.", "- first\n- second", "> Said before", "[Read more](https://example.org/more?utm_source=x)"} {
			if !strings.Contains(md, want) {
				t.Errorf("no %q in:\n%s", want, md)
			}
		}
		md = Markdown(`<html><head><title>T</title><style>p{color:red}</style></head><body><script>alert(1)</script>` +
			`<p>Hello <img src="https://track.example.org/p.gif" alt="logo"><img src="https://track.example.org/q.gif" width="1"></p>` +
			`<p><a href="https://track.example.org/c"></a>Bye</p></body></html>`)
		for _, gone := range []string{"color:red", "alert", "track.example.org", "<", "](", "T\n"} {
			if strings.Contains(md, gone) {
				t.Errorf("%q is in:\n%s", gone, md)
			}
		}
		for _, kept := range []string{"Hello", "logo", "Bye"} {
			if !strings.Contains(md, kept) {
				t.Errorf("no %q in:\n%s", kept, md)
			}
		}
		var rows []string
		for _, l := range strings.Split(Markdown(`<table><tr><td><table><tr><td>Severity</td><td>Count</td></tr><tr><td>Critical</td><td>6</td></tr></table></td></tr></table>`), "\n") {
			if l = strings.Join(strings.Fields(l), " "); l != "" {
				rows = append(rows, l)
			}
		}
		if strings.Join(rows, "|") != "Severity Count|Critical 6" {
			t.Errorf("table read as %q", rows)
		}
		if got := MarkdownText("<p>a &lt;b&gt; c</p>"); got != "a <b> c" {
			t.Errorf("angle brackets read %q", got)
		}
		if got := Markdown("<p>From: Bo Ek &lt;bo@example.org&gt;</p>"); got != "From: Bo Ek <bo@example.org>" {
			t.Errorf("angle brackets read %q", got)
		}
		text := MarkdownText(`<ul><li>one</li><li>två</li></ul><p>first_last@example.org, https://example.org/a_b_c, 5 * 3</p><p>1. not a list</p><p><b>bold</b></p>`)
		for _, want := range []string{"- one\n- två", "first_last@example.org, https://example.org/a_b_c, 5 * 3", "1. not a list", "**bold**"} {
			if !strings.Contains(text, want) {
				t.Errorf("no %q in %q", want, text)
			}
		}
		if strings.Contains(text, `\`) {
			t.Errorf("escaped: %q", text)
		}
		text = MarkdownText(`<div>Hej</div><blockquote style="margin: 0 0 0 40px; border: none; padding: 0px;"><div>indrag</div></blockquote>` +
			`<blockquote type="cite"><div>citat</div></blockquote>`)
		if strings.Contains(text, "> indrag") || !strings.Contains(text, "indrag") || !strings.Contains(text, "> citat") {
			t.Errorf("an indent is no quote, a quote is: %q", text)
		}
		if md := Markdown("<blockquote><blockquote>Said before</blockquote></blockquote>"); !strings.Contains(md, "> > Said before") {
			t.Errorf("a quote in a quote reads %q", md)
		}
		for _, tag := range []string{"blockquote", "ul><li", "ol><li"} {
			in := strings.Repeat("<"+tag+">", maxMarkdownNesting+4) + strings.Repeat("a<br>", 40)
			if md := Markdown(in); len(md) > len(in) {
				t.Errorf("%s nested past the cap: %d bytes in, %d out", tag, len(in), len(md))
			}
		}
		for _, s := range trickyMarkdownHTML() {
			Markdown(s)
			MarkdownText(s)
		}
	})

	step(t, "padding is dropped, the format characters text needs stay, and a preview holds no padding", func(t *testing.T) {
		pad := strings.Repeat("\u200c ", 50) + "\u034f\ufeff\u200b\u00ad"
		for in, want := range map[string]string{
			"Hello " + pad + " world":       "Hello " + strings.Repeat(" ", 50) + " world",
			"a\u200c\u200c\u200cb":          "ab",
			"a\u200cb":                      "a\u200cb",
			"\U0001F468\u200d\U0001F469":    "\U0001F468\u200d\U0001F469",
			"x \u200d y":                    "x  y",
			"\ufeffstart":                   "start",
			"end\u200b":                     "end",
			"a \u2060\u3164 \uffa0\u180e b": "a   b",
			"a \u115f\u1160 b":              "a  b",
			// Stray bytes of broken UTF-8 never join to a new padding character.
			"a\xc2\u00ad\u00ad\xadb": "ab",
		} {
			if got := WithoutPadding(in); got != want {
				t.Errorf("%q: got %q, want %q", in, got, want)
			}
		}
		for name, in := range map[string]string{
			"subdivision flag":     "Go \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F team",
			"bidi marks":           "price \u200fמחיר\u200e 10 ؜ا",
			"bidi embeddings":      "\u202ax\u202c \u202by\u202c \u202dz\u202c \u202ew\u202c",
			"bidi isolates":        "\u2066a\u2069 \u2067b\u2069 \u2068c\u2069",
			"chillu before space":  "ന്\u200d മ",
			"chillu before a line": "ല്\u200d\nnext",
			"arabic number sign":   "؀١٢ ۝٣",
			"hieroglyph controls":  "\U00013000\U00013430\U00013001\U00013436",
			"thai word breaks":     "ภาษา\u200bไทย",
			"soft hyphen in word":  "Donau\u00addampf\u00adschiff",
			"word joiner in word":  "a\u2060b",
		} {
			if got := WithoutPadding(in); got != in {
				t.Errorf("%s: %q became %q", name, in, got)
			}
		}
		if got := TidyPadding("Hej\n\u200c \u200c \u200c\n\nHopp"); got != "Hej\n\nHopp" {
			t.Errorf("tidy %q", got)
		}
		spaced := strings.Repeat("\u200c \u034f \ufeff \u200b ", 40)
		html := "Content-Type: text/html; charset=utf-8\r\n\r\n"
		if got := preview("<p>Hej vän</p><div>"+spaced+"</div>", html); got != "Hej vän" {
			t.Errorf("html: %q", got)
		}
		if got := preview("Hej vän "+spaced+" slut", "Content-Type: text/plain; charset=utf-8\r\n\r\n"); got != "Hej vän slut" {
			t.Errorf("plain: %q", got)
		}
		if got := TidyPadding(Text("<p>Hej</p><p>" + spaced + "</p><p>Hopp</p>")); got != "Hej\n\nHopp" {
			t.Errorf("text %q", got)
		}
		in := "use &amp; in URLs, sovst&#228;llningar \u200c \u200c  \u034f x"
		if got, want := PreviewOfServerText(in, 200), "use &amp; in URLs, sovst&#228;llningar x"; got != want {
			t.Errorf("a server's preview: %q, want %q", got, want)
		}
		for _, s := range paddedTexts {
			checkWithoutPadding(t, s)
		}
		checkPreviewOfServerText(t, trickyServerText, 5)
		checkHeaderBlock(t, []byte(trickyHeaderBlock), 3)
		for _, s := range trickyEncodedWords {
			checkEncodedWords(t, s)
		}
		for _, s := range trickyAddressLists {
			checkAddressList(t, s)
		}
		for _, s := range trickyDates {
			checkDate(t, s)
		}
		StructuredField(trickyStructuredField)
	})
}
