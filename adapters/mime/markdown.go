// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"regexp"
	"strings"

	"github.com/JohannesKaufmann/dom"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"golang.org/x/net/html"
)

// Markdown is an HTML body as Markdown for a reader such as an agent: its headings, lists,
// emphasis, quotes and links kept, its head, styles, scripts and comments left out, a picture as
// its alt text alone (its address is no one's to read) and a link with nothing to click dropped. A
// table reads as a line a row, its cells' text spaced: in mail tables are mostly layout. Nothing in
// it is fetched or run. Nesting deeper than maxMarkdownNesting gives the body as Text instead:
// Markdown prefixes every line at every level of a quote or a list, so deep nesting over many
// lines would grow without bound. The converter is a library's, so a panic in it, or a failure,
// gives no text. Text that would read as Markdown is escaped where it is ambiguous; < and > are
// kept as written, since the Markdown is read and never rendered.
func Markdown(body string) string { return markdown(body, true) }

// MarkdownText is Markdown for a person reading a text part: as Markdown, but nothing escaped, so
// an address, a link, "1. x" or "<b>" reads as the sender wrote it.
func MarkdownText(body string) string { return markdown(body, false) }

func markdown(body string, escaped bool) (md string) {
	defer func() {
		if recover() != nil {
			md = ""
		}
	}()
	conv := newConverter(escaped)
	unescapeAngles(conv)
	conv.Register.RendererFor("img", converter.TagTypeInline, pictureAsAltText, converter.PriorityEarly)
	conv.Register.RendererFor("tr", converter.TagTypeBlock, rowAsLine, converter.PriorityEarly)
	conv.Register.RendererFor("blockquote", converter.TagTypeBlock, indentAsBlock, converter.PriorityEarly)
	for _, cell := range []string{"td", "th"} {
		conv.Register.RendererFor(cell, converter.TagTypeInline, cellSpaced, converter.PriorityEarly)
	}
	doc, err := html.Parse(strings.NewReader(prefixRunes(body, maxMarkdownRunes)))
	if err != nil {
		return ""
	}
	if nesting(doc, 0) > maxMarkdownNesting {
		return Text(body)
	}
	out, err := conv.ConvertNode(doc)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// maxMarkdownRunes is the most of an HTML body given as Markdown, in characters: a quarter of what
// is read as text, as Markdown's prefixes can make it several times longer.
const maxMarkdownRunes = maxTextRunes / 4

// maxMarkdownNesting is the deepest a quote or a list may nest for a body to be given as Markdown.
const maxMarkdownNesting = 8

// prefixing are the elements whose every line Markdown prefixes.
var prefixing = map[string]bool{"blockquote": true, "ul": true, "ol": true, "dl": true}

// nesting is how deep quotes and lists nest under n, depth counting those above it. The tree is
// the parser's, at most 512 elements deep, so the walk is bounded.
func nesting(n *html.Node, depth int) int {
	if n.Type == html.ElementNode && prefixing[n.Data] {
		depth++
	}
	deepest := depth
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		deepest = max(deepest, nesting(c, depth))
	}
	return deepest
}

// pictureAsAltText writes a picture as its alt text, and nothing for one without.
func pictureAsAltText(_ converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
	if alt := strings.Join(strings.Fields(dom.GetAttributeOr(n, "alt", "")), " "); alt != "" {
		_, _ = w.WriteString(alt)
	}
	return converter.RenderSuccess
}

// indentBorder is the border an indent written by a compose editor (WebKit's indent) has: none.
var indentBorder = regexp.MustCompile(`border:\s*none`)

// indentAsBlock writes an indent as its lines, with no quote's marker: an indent is a blockquote
// with a margin and no border, as WebKit's indent writes it. Any other blockquote is a quote.
func indentAsBlock(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
	style := strings.ToLower(dom.GetAttributeOr(n, "style", ""))
	if dom.GetAttributeOr(n, "type", "") == "cite" || !indentBorder.MatchString(style) || !strings.Contains(style, "margin") {
		return converter.RenderTryNext
	}
	_, _ = w.WriteString("\n\n")
	ctx.RenderChildNodes(ctx, w, n)
	_, _ = w.WriteString("\n\n")
	return converter.RenderSuccess
}

// rowAsLine writes a table row's cells as a block of its own.
func rowAsLine(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
	_, _ = w.WriteString("\n\n")
	ctx.RenderChildNodes(ctx, w, n)
	_, _ = w.WriteString("\n\n")
	return converter.RenderSuccess
}

// cellSpaced writes a table cell's content with a space after it, so cells never run together.
func cellSpaced(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
	ctx.RenderChildNodes(ctx, w, n)
	_, _ = w.WriteString(" ")
	return converter.RenderSuccess
}
