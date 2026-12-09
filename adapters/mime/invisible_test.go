// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWithoutPaddingDropsRunsAndKeepsAJoinerInAWord(t *testing.T) {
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
	} {
		if got := WithoutPadding(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// Format characters that real text needs are no padding and stay where they are.
func TestWithoutPaddingKeepsTheFormatCharactersTextNeeds(t *testing.T) {
	for name, in := range map[string]string{
		"subdivision flag":     "Go \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F team",
		"bidi marks":           "price \u200f\u05de\u05d7\u05d9\u05e8\u200e 10 \u061c\u0627",
		"bidi embeddings":      "\u202ax\u202c \u202by\u202c \u202dz\u202c \u202ew\u202c",
		"bidi isolates":        "\u2066a\u2069 \u2067b\u2069 \u2068c\u2069",
		"chillu before space":  "\u0d28\u0d4d\u200d \u0d2e",
		"chillu at the end":    "\u0d23\u0d4d\u200d",
		"chillu before a line": "\u0d32\u0d4d\u200d\nnext",
		"arabic number sign":   "\u0600\u0661\u0662 \u06dd\u0663",
		"hieroglyph controls":  "\U00013000\U00013430\U00013001\U00013436",
		"thai word breaks":     "\u0e20\u0e32\u0e29\u0e32\u200b\u0e44\u0e17\u0e22",
		"khmer word breaks":    "\u1781\u17d2\u1798\u17c2\u179a\u200b\u1797\u17b6\u179f\u17b6",
		"soft hyphen in word":  "Donau\u00addampf\u00adschiff",
		"word joiner in word":  "a\u2060b",
	} {
		if got := WithoutPadding(in); got != in {
			t.Errorf("%s: %q became %q", name, in, got)
		}
	}
}

// A tidied text loses its padding runs and the lines that held only them.
func TestTidyPaddingDropsThePaddingLines(t *testing.T) {
	if got := TidyPadding("Hej\n\u200c \u200c \u200c\n\nHopp"); got != "Hej\n\nHopp" {
		t.Errorf("got %q", got)
	}
}

func TestAPreviewHoldsNoPadding(t *testing.T) {
	pad := strings.Repeat("‌ ͏ \ufeff ​ ", 40)
	head := "Content-Type: text/html; charset=utf-8\r\n\r\n"
	if got := preview("<p>Hej vän</p><div>"+pad+"</div>", head); got != "Hej vän" {
		t.Errorf("html: %q", got)
	}
	if got := preview("Hej vän "+pad+" slut", "Content-Type: text/plain; charset=utf-8\r\n\r\n"); got != "Hej vän slut" {
		t.Errorf("plain: %q", got)
	}
	if got := TidyPadding(Text("<p>Hej</p><p>" + pad + "</p><p>Hopp</p>")); got != "Hej\n\nHopp" {
		t.Errorf("text %q", got)
	}
}

// A server's own preview loses its padding and keeps the sender's text as it is, a literal
// character reference included.
func TestAServersPreviewKeepsItsTextAndLosesItsPadding(t *testing.T) {
	in := "use &amp; in URLs, sovst&#228;llningar \u200c \u200c  \u034f x"
	if got, want := PreviewOfServerText(in, 200), "use &amp; in URLs, sovst&#228;llningar x"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// Padding between letters and around invalid UTF-8, and server text with broken character
// references (FuzzWithoutPadding and FuzzPreviewOfServerText fuzz from them).
var paddedTexts = []string{"a\u200db \u200c\u200c c\ufeff", "\xff\u200d\xfe"}

const trickyServerText = "a&#228;&#x;&bogus; \u200c b"

func TestTrickyPaddingAndServerTextAreCleaned(t *testing.T) {
	for _, s := range paddedTexts {
		checkWithoutPadding(t, s)
	}
	checkPreviewOfServerText(t, trickyServerText, 5)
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
