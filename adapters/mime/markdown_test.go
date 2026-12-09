// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"testing"
)

// An HTML body as Markdown keeps what structures it: headings, lists, emphasis, quotes and links.
func TestMarkdownKeepsTheStructure(t *testing.T) {
	md := Markdown(`<h1>Big news</h1><p>We <b>shipped</b> it.</p><ul><li>first</li><li>second</li></ul>` +
		`<blockquote>Said before</blockquote><p><a href="https://example.org/more?utm_source=x">Read more</a></p>`)
	for _, want := range []string{"# Big news", "We **shipped** it.", "- first\n- second", "> Said before",
		"[Read more](https://example.org/more?utm_source=x)"} {
		if !strings.Contains(md, want) {
			t.Errorf("no %q in:\n%s", want, md)
		}
	}
}

// What a reader never sees is left out: the head, styles, scripts, a picture's address (its alt
// text stays) and a link with nothing to click.
func TestMarkdownLeavesOutWhatIsNotRead(t *testing.T) {
	md := Markdown(`<html><head><title>T</title><style>p{color:red}</style></head><body><script>alert(1)</script>` +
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
}

// A table reads as a line a row, its cells apart, and a table in a table (mail's layout) the same.
func TestMarkdownKeepsATablesCellsApart(t *testing.T) {
	md := Markdown(`<table><tr><td><table><tr><td>Severity</td><td>Count</td></tr><tr><td>Critical</td><td>6</td></tr></table></td></tr></table>`)
	lines := strings.Split(md, "\n")
	var kept []string
	for _, l := range lines {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			kept = append(kept, l)
		}
	}
	if strings.Join(kept, "|") != "Severity Count|Critical 6" {
		t.Errorf("read as %q", md)
	}
}

// Markdown prefixes each line at each level of a quote or a list, so deep nesting times many lines
// would grow without bound: past a few levels the body reads as text instead, about its own size.
func TestMarkdownOfDeepNestingStaysSmall(t *testing.T) {
	for _, tag := range []string{"blockquote", "ul><li", "ol><li"} {
		in := strings.Repeat("<"+tag+">", 100) + strings.Repeat("a<br>", 20000)
		if md := Markdown(in); len(md) > len(in) {
			t.Errorf("%s: %d bytes in, %d out", tag, len(in), len(md))
		}
	}
	if md := Markdown("<blockquote><blockquote>Said before</blockquote></blockquote>"); !strings.Contains(md, "> > Said before") {
		t.Errorf("a quote in a quote reads %q", md)
	}
}

// MarkdownText is Markdown for a person reading a text part: a list keeps its markers and the
// rest its Markdown, but nothing is escaped, so an address or a link reads as it is written.
func TestMarkdownTextEscapesNothing(t *testing.T) {
	md := MarkdownText(`<ul><li>one</li><li>två</li></ul><p>first_last@example.org, https://example.org/a_b_c, 5 * 3</p><p>1. not a list</p><p><b>bold</b></p>`)
	for _, want := range []string{"- one\n- två", "first_last@example.org, https://example.org/a_b_c, 5 * 3", "1. not a list", "**bold**"} {
		if !strings.Contains(md, want) {
			t.Errorf("no %q in %q", want, md)
		}
	}
	if strings.Contains(md, `\`) {
		t.Errorf("escaped: %q", md)
	}
	if md := MarkdownText("<p>a &lt;b&gt; c</p>"); md != "a <b> c" {
		t.Errorf("angle brackets read %q", md)
	}
}

// An address in a quoted header reads as written, not as HTML entities (#159).
func TestMarkdownKeepsAngleBrackets(t *testing.T) {
	if md := Markdown("<p>From: Bo Ek &lt;bo@example.org&gt;</p>"); md != "From: Bo Ek <bo@example.org>" {
		t.Errorf("angle brackets read %q", md)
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

func TestTrickyHTMLBecomesMarkdown(t *testing.T) {
	for _, s := range trickyMarkdownHTML() {
		Markdown(s)
		MarkdownText(s)
	}
}
