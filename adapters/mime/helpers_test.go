// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func parse(t *testing.T, b []byte) Message {
	t.Helper()
	m, err := Parse(b, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func preview(body, headers string) string {
	return PreviewFromPartial([]byte(body), []byte(headers), 200)
}

func withText(n int) Limits {
	l := DefaultLimits()
	l.TextBytes = n
	return l
}

func mustEncode(t *testing.T, f func(string) (string, error), s string) []byte {
	t.Helper()
	out, err := f(s)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(out)
}

// mixed is a multipart/mixed message of a text and the given parts, each its headers and body.
func mixed(parts ...string) []byte {
	var b strings.Builder
	b.WriteString("From: bo@example.org\r\nSubject: x\r\nContent-Type: multipart/mixed; boundary=\"m\"\r\n\r\n" +
		"--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe text.\r\n")
	for _, p := range parts {
		b.WriteString("--m\r\n" + p + "\r\n")
	}
	b.WriteString("--m--\r\n")
	return []byte(b.String())
}

// files is whether a parsed message carries a file.
func files(t *testing.T, raw []byte) bool {
	t.Helper()
	m, err := Parse(raw, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(m.Attachments, Attachment.IsFile)
}

// worstDashMessage is a message within the limits whose body is nested multiparts as deep as
// allowed, around a body of nothing but lines starting with "--": every one a boundary candidate
// for every container.
func worstDashMessage(l Limits) []byte {
	var b bytes.Buffer
	b.WriteString("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b0\r\n\r\n")
	for i := 1; i < l.Depth; i++ {
		fmt.Fprintf(&b, "--b%d\r\nContent-Type: multipart/mixed; boundary=b%d\r\n\r\n", i-1, i)
	}
	fmt.Fprintf(&b, "--b%d\r\nContent-Type: text/plain\r\n\r\n", l.Depth-1)
	line := []byte("--x\n")
	for b.Len()+len(line) < l.MessageBytes-1024 {
		b.Write(line)
	}
	return b.Bytes()
}

// steps is the steps f took, by loop.
func steps(t *testing.T, f func()) map[string]int {
	t.Helper()
	counts := map[string]int{}
	countWork = func(loop string, n int) { counts[loop] += n }
	t.Cleanup(func() { countWork = nil })
	f()
	countWork = nil
	return counts
}

// atMostOnePass checks that a loop took no more than one pass's steps, within the margin, and
// took some.
func atMostOnePass(t *testing.T, counts map[string]int, loop string, linear int) {
	t.Helper()
	if n := counts[loop]; n == 0 || float64(n) > stepMargin*float64(linear) {
		t.Errorf("%s took %d steps, one pass is %d", loop, n, linear)
	}
}

// indexedBytes is how far one pass collecting the first limit lines that start with "--" reads.
func indexedBytes(msg []byte, limit int) int {
	seen := 0
	for at := 0; at < len(msg); {
		line, _, _ := bytes.Cut(msg[at:], []byte("\n"))
		if bytes.HasPrefix(line, []byte("--")) {
			if seen == limit {
				return at
			}
			seen++
		}
		at += len(line) + 1
	}
	return len(msg)
}

// candidateSteps is the steps of looking at n boundary candidates for a delimiter: one for each,
// and one for each byte of the delimiter compared.
func candidateSteps(n int, delimiter string) int {
	return n * (1 + len(delimiter))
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

func checkWithoutPadding(t *testing.T, s string) {
	got := WithoutPadding(s)
	if len(got) > len(s) {
		t.Fatalf("%q: longer", s)
	}
	if utf8.ValidString(s) && !utf8.ValidString(got) {
		t.Fatalf("%q: broke UTF-8", s)
	}
	if WithoutPadding(got) != got {
		t.Fatalf("%q: not idempotent", s)
	}
}

func checkPreviewOfServerText(t *testing.T, s string, n int) {
	if p := PreviewOfServerText(s, n); utf8.RuneCountInString(p) > 10_000 || strings.ContainsAny(p, "\n\r") {
		t.Fatalf("%q: bad preview %q", s, p)
	}
}

// HTML that nests links, lists, quotes and tables, unclosed or deep, as Markdown (FuzzMarkdown
// fuzzes from it).
func trickyMarkdownHTML() []string {
	return []string{"<p>a<b>b</b></p>", "<a href=x><h1>t</h1></a>", "<pre><code>x</code></pre>",
		"<ul><li><ol><li>x", "<b><a href='q'>l</a></b><code></code>", "<img alt='[x]'>", "<!--[if mso]><p>o</p><![endif]-->",
		strings.Repeat("<blockquote>", 9) + strings.Repeat("a<br>", 50), strings.Repeat("<ul><li>", 9) + "x",
		strings.Repeat("<ul><table><td></ul>", 20) + "y"}
}

const stepMargin = 1.5

const (
	trickyHeaderBlock     = "a\r\n b\r\n\tc:\r\n:\r\n\r\n"
	trickyStructuredField = `a/b; x*0*=utf-8''%C3; x*1="y\"; z`
	trickyServerText      = "a&#228;&#x;&bogus; \u200c b"
)

var (
	trickyEncodedWords = []string{"=?UTF-8?B?w4RyZW5kZQ==?= =?ISO-8859-1?Q?G=F6ran?=", "=?=?=??=?Q??="}
	trickyAddressLists = []string{`g: "a\" b" <c@d>, (e (f)) g@h;, <`, `Bob <"a b"@example.org>, "a\"b"@example.org, "ab"@example.org, "x`,
		"\"a \r\n b\\\"@example.org, <\"@\"@ä.example>"}
	trickyDates    = []string{"Fri, 06 Nov 2026 10:00:00 +0100", "1 jan -99999999999 99:99:99 +9999"}
	trickyTextHTML = []string{"<p>a</p><<<b", "<!--[if mso]>96<![endif]--><blockquote>q</blockquote>"}
	paddedTexts    = []string{"a\u200db \u200c\u200c c\ufeff", "\xff\u200d\xfe"}
)

var fixtureSigned = crlf(`From: a@example.org
Content-Type: multipart/signed; boundary="s1"; protocol="application/pgp-signature"; micalg=pgp-sha256

--s1
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

caf=C3=A9
--s1
Content-Type: application/pgp-signature; name="signature.asc"
Content-Transfer-Encoding: base64

c2ln
--s1--`)

// sextetByBit is base64 read a digit at a time, both alphabets, skipping every other byte: what
// lenientBase64 must read, however fast it reads it.
func sextetByBit(in []byte) []byte {
	var out []byte
	var acc, bits uint32
	for _, c := range in {
		v := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/", c)
		switch c {
		case '-':
			v = 62
		case '_':
			v = 63
		}
		if v < 0 {
			continue
		}
		acc = (acc<<6 | uint32(v)) & 0xFFFF
		bits += 6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>bits))
			acc &= 1<<bits - 1
		}
	}
	return out
}

// wrapped is the bytes base64-encoded in lines of 76 ending in CR LF, as a writer sends a file, with
// now and then a stray byte, a line of another length, or a URL-safe digit in it.
func wrapped(data []byte, r *rand.Rand) []byte {
	encoded := []byte(base64.StdEncoding.EncodeToString(data))
	var out []byte
	for len(encoded) > 0 {
		n := min(76, len(encoded))
		if r.IntN(10) == 0 {
			n = min(1+r.IntN(80), len(encoded))
		}
		line := slices.Clone(encoded[:n])
		encoded = encoded[n:]
		if r.IntN(20) == 0 {
			line[r.IntN(len(line))] = "-_ =\r*"[r.IntN(6)]
		}
		out = append(append(out, line...), "\r\n"...)
	}
	return out
}

// step runs one step of a scenario and ends the scenario when it fails: the steps after it build
// on what it checked.
func step(t *testing.T, name string, body func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, body) {
		t.FailNow()
	}
}
