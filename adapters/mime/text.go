// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"unicode"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"golang.org/x/net/html"
)

// maxTextRunes is the most characters of HTML read as text.
const maxTextRunes = 2 << 20

// Text is an HTML body as text for a reader: read by the same converter as Markdown, its head,
// styles, scripts, comments and pictures left out, its blocks as lines and paragraphs (quotes
// kept), no Markdown marks, white space collapsed and character references read. Nothing in it
// is fetched or run. A panic or a failure in the converter gives no text.
func Text(body string) string { return plainText(body, true, maxTextRunes) }

// previewText is Text without what the HTML quotes.
func previewText(body string) string { return plainText(body, false, maxTextRunes) }

func plainText(body string, quotes bool, maxRunes int) (text string) {
	defer func() {
		if recover() != nil {
			text = ""
		}
	}()
	conv := newConverter(false)
	unescapeAngles(conv)
	for _, tag := range []string{"a", "b", "strong", "i", "em", "code", "tt", "kbd", "samp", "var", "span", "u", "s", "del", "strike"} {
		conv.Register.RendererFor(tag, converter.TagTypeInline, childrenOnly, converter.PriorityEarly)
	}
	for _, tag := range []string{"p", "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "dl", "pre", "table", "hr", "blockquote"} {
		conv.Register.RendererFor(tag, converter.TagTypeBlock, between(paragraphMark), converter.PriorityEarly)
	}
	for _, tag := range []string{"div", "li", "tr", "dt", "dd"} {
		conv.Register.RendererFor(tag, converter.TagTypeBlock, between(lineMark), converter.PriorityEarly)
	}
	if !quotes {
		conv.Register.RendererFor("blockquote", converter.TagTypeBlock, nothing, converter.PriorityEarly-1)
	}
	conv.Register.RendererFor("br", converter.TagTypeInline, lineBreak, converter.PriorityEarly)
	conv.Register.TagType("img", converter.TagTypeRemove, converter.PriorityEarly)
	for _, cell := range []string{"td", "th"} {
		conv.Register.RendererFor(cell, converter.TagTypeInline, cellSpaced, converter.PriorityEarly)
	}
	conv.Register.PostRenderer(resolveBreaks, converter.PriorityEarly)
	doc, err := html.Parse(strings.NewReader(prefixRunes(body, maxRunes)))
	if err != nil {
		return ""
	}
	out, err := conv.ConvertNode(doc)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(string(out), "\u00a0", " "))
}

// TidyPadding is a message text as an agent reads it: without its invisible padding
// (WithoutPadding), the lines that held only padding gone with it, no line ending in white space
// and no more than one line in a row empty. A text with no padding stays as it is.
func TidyPadding(text string) string {
	dropped := WithoutPadding(text)
	if dropped == text {
		return text
	}
	var lines []string
	for _, line := range strings.Split(dropped, "\n") {
		line = strings.TrimRightFunc(line, unicode.IsSpace)
		if line == "" && len(lines) > 0 && lines[len(lines)-1] == "" {
			continue
		}
		lines = append(lines, line)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// newConverter is the converter every reading of HTML starts from: html-to-markdown's base and
// CommonMark plugins, text that would read as Markdown escaped where it is ambiguous or not at all.
func newConverter(escaped bool) *converter.Converter {
	escaping := converter.EscapeModeDisabled
	if escaped {
		escaping = converter.EscapeModeSmart
	}
	return converter.NewConverter(converter.WithEscapeMode(escaping), converter.WithPlugins(
		base.NewBasePlugin(),
		commonmark.NewCommonmarkPlugin(commonmark.WithLinkEmptyContentBehavior(commonmark.LinkBehaviorSkip)),
	))
}

// Marks stand in for < and > and for block edges while the converter works, from Unicode's
// private use area, which no text the owner reads holds: the text's own are dropped first.
const (
	ltMark        = ''
	gtMark        = ''
	lineMark      = ''
	paragraphMark = ''
)

// unescapeAngles keeps < and > as written: the base plugin writes every one in a text as &lt; or
// &gt;, so they are marked before it and put back after.
func unescapeAngles(conv *converter.Converter) {
	marks := strings.NewReplacer(string(ltMark), "", string(gtMark), "", string(lineMark), "", string(paragraphMark), "",
		"<", string(ltMark), ">", string(gtMark))
	back := strings.NewReplacer(string(ltMark), "<", string(gtMark), ">")
	conv.Register.TextTransformer(func(_ converter.Context, content string) string {
		return marks.Replace(content)
	}, converter.PriorityEarly)
	conv.Register.PostRenderer(func(_ converter.Context, out []byte) []byte {
		return []byte(back.Replace(string(out)))
	}, converter.PriorityLate)
}

func childrenOnly(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
	ctx.RenderChildNodes(ctx, w, n)
	return converter.RenderSuccess
}

func nothing(converter.Context, converter.Writer, *html.Node) converter.RenderStatus {
	return converter.RenderSuccess
}

func lineBreak(_ converter.Context, w converter.Writer, _ *html.Node) converter.RenderStatus {
	_, _ = w.WriteString("\n")
	return converter.RenderSuccess
}

// between writes a block's content between two marks of its kind.
func between(mark rune) converter.HandleRenderFunc {
	return func(ctx converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
		_, _ = w.WriteRune(mark)
		ctx.RenderChildNodes(ctx, w, n)
		_, _ = w.WriteRune(mark)
		return converter.RenderSuccess
	}
}

// resolveBreaks turns each run of white space holding block marks into line breaks: as many as
// its own (from <br>), at least one at a line's edge and two at a paragraph's, followed by the
// spaces that ended the run.
func resolveBreaks(_ converter.Context, out []byte) []byte {
	rs := []rune(string(out))
	var b strings.Builder
	for i := 0; i < len(rs); {
		if !unicode.IsSpace(rs[i]) && rs[i] != lineMark && rs[i] != paragraphMark {
			b.WriteRune(rs[i])
			i++
			continue
		}
		j, breaks, want := i, 0, 0
		for j < len(rs) && (unicode.IsSpace(rs[j]) || rs[j] == lineMark || rs[j] == paragraphMark) {
			switch rs[j] {
			case '\n':
				breaks++
			case lineMark:
				want = max(want, 1)
			case paragraphMark:
				want = 2
			}
			j++
		}
		if want == 0 {
			b.WriteString(string(rs[i:j]))
		} else {
			b.WriteString(strings.Repeat("\n", max(breaks, want)))
			// The spaces that open the next line are its own, as a <pre> indents it.
			k := j
			for k > i && (rs[k-1] == ' ' || rs[k-1] == '\t') {
				k--
			}
			b.WriteString(string(rs[k:j]))
		}
		i = j
	}
	return []byte(b.String())
}

// TextWithin is Text reading at most maxRunes characters of body.
func TextWithin(body string, maxRunes int) string { return plainText(body, true, maxRunes) }
