// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/mime"
)

// span is a piece of the owner's text, a link when link is set (RichText.swift's runs, of which
// the engine writes links: bold, italic and underline come only in HTML a client sends).
type span struct {
	text, link string
}

var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

func escapeHTML(text string) string { return htmlEscaper.Replace(text) }

// linkable is whether a link of this address is written: web and mail only.
func linkable(link string) bool {
	l := strings.ToLower(link)
	return strings.HasPrefix(l, "http:") || strings.HasPrefix(l, "https:") || strings.HasPrefix(l, "mailto:")
}

// listMark is a line's list mark: bulleted ("• ") or numbered ("1. ") with its number and its
// length in characters (ListEditing.marker).
type listMark struct {
	numbered bool
	number   int
	length   int
}

const bullet = "• "

func markOf(line string) (listMark, bool) {
	if strings.HasPrefix(line, bullet) {
		return listMark{length: 2}, true
	}
	digits := 0
	for digits < len(line) && isASCIIDigit(line[digits]) {
		digits++
	}
	if digits < 1 || digits > 3 || !strings.HasPrefix(line[digits:], ". ") {
		return listMark{}, false
	}
	n, err := strconv.Atoi(line[:digits])
	if err != nil {
		return listMark{}, false
	}
	return listMark{numbered: true, number: n, length: digits + 2}, true
}

// lines are the spans cut at line breaks: at least one line, maybe empty.
func lines(spans []span) [][]span {
	out := [][]span{nil}
	for _, s := range spans {
		parts := strings.Split(s.text, "\n")
		for i, p := range parts {
			if i > 0 {
				out = append(out, nil)
			}
			if p != "" {
				out[len(out)-1] = append(out[len(out)-1], span{text: p, link: s.link})
			}
		}
	}
	return out
}

func lineText(line []span) string {
	var b strings.Builder
	for _, s := range line {
		b.WriteString(s.text)
	}
	return b.String()
}

// dropRunes is the line without its first n characters.
func dropRunes(line []span, n int) []span {
	var out []span
	for _, s := range line {
		if n > 0 {
			rs := []rune(s.text)
			cut := min(n, len(rs))
			n -= cut
			s.text = string(rs[cut:])
		}
		if s.text != "" {
			out = append(out, s)
		}
	}
	return out
}

// richHTML is HTML for text with links or lists (bulleted and numbered lines as <ul> and <ol>);
// false for plain text, which is sent as text alone, unless always.
func richHTML(spans []span, always bool) (string, bool) {
	ls := lines(spans)
	formatted := false
	for _, s := range spans {
		formatted = formatted || (s.link != "" && linkable(s.link))
	}
	for _, l := range ls {
		_, isItem := markOf(lineText(l))
		formatted = formatted || isItem
	}
	if !formatted && !always {
		return "", false
	}
	var b strings.Builder
	b.WriteString("<div>")
	list := ""
	afterLine := false
	closeList := func() {
		if list != "" {
			b.WriteString("</" + list + ">")
			list = ""
		}
	}
	for _, l := range ls {
		mark, isItem := markOf(lineText(l))
		if !isItem {
			if list != "" {
				closeList()
			} else if afterLine {
				b.WriteString("<br>")
			}
			b.WriteString(inline(l))
			afterLine = true
			continue
		}
		kind := "ul"
		if mark.numbered {
			kind = "ol"
		}
		if list != kind {
			closeList()
			switch {
			case !mark.numbered:
				b.WriteString("<ul>")
			case mark.number == 1:
				b.WriteString("<ol>")
			default:
				b.WriteString(`<ol start="` + strconv.Itoa(mark.number) + `">`)
			}
			list = kind
		}
		b.WriteString("<li>" + inline(dropRunes(l, mark.length)) + "</li>")
		afterLine = false
	}
	closeList()
	b.WriteString("</div>")
	return b.String(), true
}

// inline is one line's spans as HTML. Repeated spaces would be collapsed by a reader: every
// second one is a no-break space.
func inline(line []span) string {
	var b strings.Builder
	for _, s := range line {
		piece := strings.ReplaceAll(escapeHTML(s.text), "  ", " &nbsp;")
		if s.link != "" && linkable(s.link) {
			piece = `<a href="` + escapeHTML(s.link) + `">` + piece + "</a>"
		}
		b.WriteString(piece)
	}
	return b.String()
}

// textFromHTML is HTML as a text part carries it: Markdown, nothing escaped, so a reader of the
// text alone still sees its lists, headings, emphasis and links. Bounded.
func textFromHTML(html string) string {
	return strings.Trim(mime.MarkdownText(validUTF8(html)), "\n")
}
