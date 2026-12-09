// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"testing"
)

// An HTML body read as text keeps its blocks as lines and its quotes, and leaves out what is
// never shown: the head, styles, scripts, comments and pictures.
func TestTextKeepsLinesAndQuotes(t *testing.T) {
	cases := []struct{ name, html, want string }{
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
	}
	for _, c := range cases {
		if got := Text(c.html); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// Text cut anywhere, inside the head or a comment, gives the text before the cut and nothing of
// what is never shown.
func TestTextOfACutBody(t *testing.T) {
	for _, in := range []string{
		"<html><head><title>T</title><!--[if mso]><o:PixelsPerInch>96</o:Pixels",
		"<html><head><style>p{x:1}</style></head><body><!-- 96",
	} {
		if got := Text(in); got != "" {
			t.Errorf("%q: got %q", in, got)
		}
	}
	if got := Text("<p>cut <i>of"); got != "cut of" {
		t.Errorf("got %q", got)
	}
}

// A long body is read in time and to a bounded length.
func TestTextOfALongBody(t *testing.T) {
	in := strings.Repeat("<p>plain text</p>", 200_000)
	if got := Text(in); !strings.HasPrefix(got, "plain text\n\nplain text") || len(got) > len(in) {
		t.Fatalf("got %d bytes", len(got))
	}
}

// Stray angle brackets and an Outlook conditional comment (FuzzText fuzzes from them).
var trickyTextHTML = []string{"<p>a</p><<<b", "<!--[if mso]>96<![endif]--><blockquote>q</blockquote>"}

func TestTrickyHTMLBecomesText(t *testing.T) {
	for _, s := range trickyTextHTML {
		_ = Text(s)
		_ = previewText(s)
	}
}
