// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/mime"
)

// The quote cleaner (QuoteCleaner.swift) makes an original's HTML safe to quote in a reply or
// forward: the inner HTML of its body, keeping only what is allowed. An element it knows keeps its
// tag (allowedElements); one that runs or holds no text for a reader (script, styles, the head,
// frames, svg, math) goes with all it holds; any other loses its tag and keeps what it holds. An
// attribute it knows stays (allowedAttributes, keptAttribute), with addresses only of the kinds a
// mail may hold: pictures only from the web (http, https), of the message's own parts or in data,
// which the recipient's client decides to fetch, as Outlook quotes them. Every tag is written again
// here and closed where it was opened, so the original never closes the quote it is put in. The
// HTML was written by anyone: it is data, and it is read in one pass, bounded, with no recursion.
// The owner's own HTML is cleaned the same way (cleanOwn), keeping the signature's marker.

// Bounds on what is cleaned.
const (
	// maxCleanedCharacters is the most of an original that is read.
	maxCleanedCharacters = 2_000_000
	// maxDepth is the most elements open at once; a deeper one loses its tag (what it holds stays).
	maxDepth = 256
	// maxAttributes is the most attributes read of one tag.
	maxAttributes = 64
)

var (
	// droppedWithContent are elements dropped with all they hold.
	droppedWithContent = set("script", "style", "head", "title", "iframe", "frameset", "object", "applet", "noscript",
		"template", "svg", "math", "noembed", "noframes")
	// allowedElements keep their tags: the text and layout elements of mail. Any other element not
	// droppedWithContent loses its tag while what it holds stays (read on as HTML, so plaintext,
	// xmp and listing never turn the rest of the message into their text).
	allowedElements = set("a", "abbr", "acronym", "address", "article", "aside", "b", "bdi", "bdo", "big", "blockquote",
		"br", "caption", "center", "cite", "code", "col", "colgroup", "dd", "del", "details", "dfn", "div", "dl", "dt",
		"em", "figcaption", "figure", "font", "footer", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hr", "i", "img",
		"ins", "kbd", "li", "main", "mark", "nav", "ol", "p", "pre", "q", "rp", "rt", "ruby", "s", "samp", "section",
		"small", "span", "strike", "strong", "sub", "summary", "sup", "table", "tbody", "td", "tfoot", "th", "thead",
		"time", "tr", "tt", "u", "ul", "var", "wbr")
	// selfClosingForeign are the foreign elements a slash really closes.
	selfClosingForeign = set("svg", "math")
	// voidElements hold nothing and are never closed.
	voidElements = set("br", "img", "hr", "wbr", "area", "col", "source", "track", "param", "keygen")
)

// clean is the original's HTML, cleaned for a quote. An <img> showing cid: one of dropped
// (Content-IDs, exactly, ignoring case) goes too, and so does every other place that shows one.
// A quote never keeps the signature's marker: the owner's own part is the one place it is.
func clean(html string, dropped map[string]bool) string {
	return cleaned(html, dropped, false)
}

// cleanOwn is the owner's own part, cleaned as a quote is, its signature's marker kept.
func cleanOwn(html string) string {
	return cleaned(html, nil, true)
}

// cleaned is clean, the signature's marker kept when marker is set.
func cleaned(html string, dropped map[string]bool, marker bool) string {
	lowered := make(map[string]bool, len(dropped))
	for id := range dropped {
		lowered[strings.ToLower(id)] = true
	}
	text := strings.ReplaceAll(validUTF8(prefixRunes(html, maxCleanedCharacters)), "\x00", "")
	rest := bodyContent(text)
	var out strings.Builder
	var open []string
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			out.WriteString(escapeText(rest))
			break
		}
		out.WriteString(escapeText(rest[:start]))
		after := rest[start+1:]
		if strings.HasPrefix(after, "!--") {
			rest = ""
			if end := strings.Index(after, "-->"); end >= 0 {
				rest = after[end+3:]
			}
			continue
		}
		first := byte(0)
		if after != "" {
			first = after[0]
		}
		if !isASCIILetter(first) && first != '/' && first != '!' && first != '?' {
			out.WriteString("&lt;")
			rest = after
			continue
		}
		// A tag that never closes takes what follows with it.
		closing := strings.IndexByte(after, '>')
		if closing < 0 {
			break
		}
		inside := after[:closing]
		rest = after[closing+1:]
		if first == '!' || first == '?' {
			continue
		}
		if tag, ok := readTag(inside, marker); ok {
			rest, open = take(tag, &out, rest, open, lowered)
		}
	}
	// What the original left open is closed here, inside the quote.
	for i := len(open) - 1; i >= 0; i-- {
		out.WriteString("</" + open[i] + ">")
	}
	return out.String()
}

// take writes a tag again, or drops it (with what it holds, for droppedWithContent; alone, for an
// element not allowed). A closing
// tag is written only for an element open here, closing those opened inside it too. A slash
// closes only a void element: a browser opens any other (<b/>), so it is opened here and closed
// later.
func take(tag quoteTag, out *strings.Builder, rest string, open []string, dropped map[string]bool) (string, []string) {
	switch {
	case tag.closing:
		at := -1
		for i := len(open) - 1; i >= 0; i-- {
			if open[i] == tag.name {
				at = i
				break
			}
		}
		if at < 0 {
			break
		}
		for i := len(open) - 1; i >= at; i-- {
			out.WriteString("</" + open[i] + ">")
		}
		open = open[:at]
	case droppedWithContent[tag.name]:
		// A self-closed foreign element (<svg/>) holds nothing; any other runs to its end tag.
		if !tag.closesItself || !selfClosingForeign[tag.name] {
			rest = skipping(tag.name, rest)
		}
	case !allowedElements[tag.name]:
		// Its tag goes; what it holds is read on.
	case voidElements[tag.name]:
		if shown, ok := tag.without(dropped); ok {
			out.WriteString(shown.written(true))
		}
	case len(open) < maxDepth:
		open = append(open, tag.name)
		shown, ok := tag.without(dropped)
		if !ok {
			shown = tag
		}
		out.WriteString(shown.written(false))
	}
	return rest, open
}

// bodyContent is what is inside <body>, or the whole when there is none.
func bodyContent(html string) string {
	low := asciiLower(html)
	start := strings.Index(low, "<body")
	if start < 0 {
		return html
	}
	open := strings.IndexByte(html[start+len("<body"):], '>')
	if open < 0 {
		return html
	}
	from := start + len("<body") + open + 1
	end := strings.LastIndex(low[from:], "</body")
	if end < 0 {
		return html[from:]
	}
	return html[from : from+end]
}

// skipping is what follows an element's closing tag; nothing when it never closes.
func skipping(name, text string) string {
	end := indexFoldASCII(text, "</"+name)
	if end < 0 {
		return ""
	}
	closing := strings.IndexByte(text[end:], '>')
	if closing < 0 {
		return ""
	}
	return text[end+closing+1:]
}

// indexFoldASCII is the first index of word (lower-case ASCII) in text ignoring ASCII case, found
// without copying the text; -1 when none.
func indexFoldASCII(text, word string) int {
	if word == "" {
		return 0
	}
	first, upper := word[0], word[0]
	if first >= 'a' && first <= 'z' {
		upper = first - 'a' + 'A'
	}
	for i := 0; i+len(word) <= len(text); i++ {
		if c := text[i]; c != first && c != upper {
			continue
		}
		if strings.EqualFold(text[i:i+len(word)], word) {
			return i
		}
	}
	return -1
}

func escapeText(text string) string {
	return strings.NewReplacer(">", "&gt;", `"`, "&quot;").Replace(text)
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// prefixRunes is s cut to at most n characters.
func prefixRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// quoteTag is a tag as read: its name (lower-case), whether it closes an element, and the
// attributes kept.
type quoteTag struct {
	name                  string
	closing, closesItself bool
	attributes            []attribute
}

// readTag reads what is between a tag's < and >; false when it is no tag. marker keeps the
// signature's marker.
func readTag(inside string, marker bool) (quoteTag, bool) {
	text := inside
	tag := quoteTag{closing: strings.HasPrefix(text, "/")}
	if tag.closing {
		text = text[1:]
	}
	n := 0
	for n < len(text) && (isASCIILetter(text[n]) || isASCIIDigit(text[n]) || text[n] == '-' || text[n] == ':') {
		n++
	}
	if n == 0 || !isASCIILetter(text[0]) || n > 32 {
		return quoteTag{}, false
	}
	tag.name = asciiLower(text[:n])
	tag.closesItself = strings.HasSuffix(inside, "/")
	if !tag.closing {
		tag.attributes = readAttributes(tag.name, text[n:], marker)
	}
	return tag, true
}

// readAttributes are the attributes of a tag (its name lower-case) worth keeping, at most 64 read;
// marker keeps the signature's marker.
func readAttributes(tag, source string, marker bool) []attribute {
	var kept []attribute
	text := source
	for range maxAttributes {
		text = strings.TrimLeftFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == '/' })
		if text == "" {
			break
		}
		end := strings.IndexFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r == '=' || r == '/' })
		if end < 0 {
			end = len(text)
		}
		name := text[:end]
		text = strings.TrimLeftFunc(text[end:], unicode.IsSpace)
		value, hasValue := "", false
		if strings.HasPrefix(text, "=") {
			hasValue = true
			text = strings.TrimLeftFunc(text[1:], unicode.IsSpace)
			if text != "" && (text[0] == '"' || text[0] == '\'') {
				quoted := text[1:]
				if closing := strings.IndexByte(quoted, text[0]); closing >= 0 {
					value, text = quoted[:closing], quoted[closing+1:]
				} else {
					value, text = quoted, ""
				}
			} else {
				bare := strings.IndexFunc(text, unicode.IsSpace)
				if bare < 0 {
					bare = len(text)
				}
				value, text = text[:bare], text[bare:]
			}
		}
		if a, ok := keptAttribute(tag, name, value, hasValue, marker); ok {
			kept = append(kept, a)
		}
	}
	return kept
}

// without is the tag without the pictures dropped (Content-IDs, lower-case): false for an <img>
// whose src is one of them; else a picture attribute showing one is emptied, a srcset loses
// that candidate, and a style showing one goes.
func (t quoteTag) without(dropped map[string]bool) (quoteTag, bool) {
	if len(dropped) == 0 {
		return t, true
	}
	isDropped := func(v string) bool {
		id, ok := contentID(v)
		return ok && dropped[id]
	}
	if t.name == "img" {
		for _, a := range t.attributes {
			if a.name == "src" {
				if a.hasValue && isDropped(a.value) {
					return quoteTag{}, false
				}
				break
			}
		}
	}
	out := t
	out.attributes = nil
	for _, a := range t.attributes {
		switch {
		case a.name == "style" && a.hasValue:
			// A style showing a dropped picture goes whole: its declarations are not taken apart.
			if !anyDropped(styleContentIDs(a.value), dropped) {
				out.attributes = append(out.attributes, a)
			}
		case !a.hasValue || !pictureAttributes[a.name]:
			out.attributes = append(out.attributes, a)
		case a.name != "srcset":
			if isDropped(a.value) {
				a.value = ""
			}
			out.attributes = append(out.attributes, a)
		default:
			var candidates []string
			for _, c := range srcsetCandidates(a.value) {
				if !isDropped(c.address) {
					candidates = append(candidates, c.text)
				}
			}
			if len(candidates) > 0 {
				a.value = strings.Join(candidates, ", ")
				out.attributes = append(out.attributes, a)
			}
		}
	}
	return out, true
}

func anyDropped(ids []string, dropped map[string]bool) bool {
	for _, id := range ids {
		if dropped[id] {
			return true
		}
	}
	return false
}

var attributeEscaper = strings.NewReplacer(`"`, "&quot;", "<", "&lt;", ">", "&gt;")

func (t quoteTag) written(closingItself bool) string {
	var b strings.Builder
	b.WriteString("<" + t.name)
	for _, a := range t.attributes {
		b.WriteString(" " + a.name)
		if a.hasValue {
			b.WriteString(`="` + attributeEscaper.Replace(a.value) + `"`)
		}
	}
	if closingItself {
		b.WriteString(" />")
	} else {
		b.WriteString(">")
	}
	return b.String()
}

// writtenAttribute is an attribute as the cleaner writes it again.
var writtenAttribute = regexp.MustCompile(` ([a-z0-9:_-]+)="([^"]*)"`)

// shownBy are the parts whose Content-ID, exactly (ignoring case), a picture attribute of the
// cleaned HTML (src, srcset, background) shows as cid:, or a style shows.
// A cid: in any other attribute (an alt text) shows nothing, so its part is not sent.
func shownBy(html string, parts []mime.Attachment) []mime.Attachment {
	shown := map[string]bool{}
	for _, m := range writtenAttribute.FindAllStringSubmatch(html, -1) {
		name, value := m[1], m[2]
		if name == "style" {
			for _, id := range styleContentIDs(value) {
				shown[id] = true
			}
			continue
		}
		if !pictureAttributes[name] {
			continue
		}
		addresses := []srcsetCandidate{{address: strings.TrimSpace(value)}}
		if name == "srcset" {
			addresses = srcsetCandidates(value)
		}
		for _, c := range addresses {
			if id, ok := contentID(c.address); ok {
				shown[id] = true
			}
		}
	}
	var out []mime.Attachment
	for _, p := range parts {
		if p.ContentID != "" && shown[strings.ToLower(p.ContentID)] {
			out = append(out, p)
		}
	}
	return out
}

// validUTF8 is s with what is not UTF-8 read as U+FFFD.
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}
