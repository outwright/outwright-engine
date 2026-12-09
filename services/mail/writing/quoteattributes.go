// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Which attributes of a quoted original are kept (QuoteAttributes.swift): those allowed
// (allowedAttributes), each judged by its value as a browser reads it: its character references
// decoded the HTML5 way (any number of digits, the semicolon optional), whitespace and control
// characters gone. A link may only be web, mail, cid: or relative; a picture only one from the web
// (http, https), one of the message's own parts (cid:) or a data:image/ that isn't SVG, and a style
// may fetch nothing else. Anything else loses its attribute.

// maxValue is the longest value read, in characters; a longer one is dropped rather than judged
// in part.
const maxValue = 4_096

// maxFound is the most Content-IDs one style is read for, and the most url(…)s and sets read.
const maxFound = 64

var (
	// allowedAttributes are the attributes kept: those that lay mail out, name a link or show a
	// picture. Any other (handlers, ids, classes, data-, namespaced) goes.
	allowedAttributes = set("abbr", "align", "alt", "axis", "background", "bgcolor", "border", "cellpadding", "cellspacing",
		"char", "charoff", "clear", "color", "colspan", "compact", "datetime", "dir", "face", "frame", "headers", "height",
		"href", "hspace", "lang", "name", "noshade", "nowrap", "reversed", "rowspan", "rules", "scope", "size", "span",
		"src", "srcset", "start", "style", "summary", "title", "type", "valign", "value", "vspace", "width")
	allowedSchemes = set("http", "https", "mailto", "cid")
	// pictureAttributes show a picture, where data:image/ may be one (never SVG, which can run).
	pictureAttributes = set("src", "srcset", "background")
	bannedInValues    = []string{"javascript:", "vbscript:", "livescript:", "expression(", "behavior:", "-moz-binding"}
)

func set(list ...string) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, s := range list {
		m[s] = true
	}
	return m
}

// attribute is one attribute as it is written again; hasValue false for a bare name.
type attribute struct {
	name, value string
	hasValue    bool
}

// keptAttribute is the attribute of a tag (its name lower-case) as it is written again, or false
// when it goes. The one id kept is the signature's marker on a div (signatureMarker), and only in
// the owner's own part (marker).
func keptAttribute(tag, rawName string, value string, hasValue, marker bool) (attribute, bool) {
	name := strings.ToLower(rawName)
	if marker && name == "id" && tag == "div" && hasValue && value == "Signature" {
		return attribute{name: name, value: value, hasValue: true}, true
	}
	if !allowedAttributes[name] {
		return attribute{}, false
	}
	if !hasValue {
		return attribute{name: name}, true
	}
	if utf8.RuneCountInString(value) > maxValue {
		return attribute{}, false
	}
	read := decodedReferences(value)
	switch {
	case name == "href":
		if !isLink(squeeze(read)) {
			return attribute{}, false
		}
	case name == "srcset":
		// Only the candidates that show a picture of the kinds allowed stay, each whole with its
		// descriptor: whitespace inside can't hide a scheme.
		var kept []string
		for _, c := range srcsetCandidates(read) {
			if isPicture(squeeze(c.text)) {
				kept = append(kept, strings.ReplaceAll(c.text, "&", "&amp;"))
			}
		}
		if len(kept) == 0 {
			return attribute{}, false
		}
		value = strings.Join(kept, ", ")
	case pictureAttributes[name]:
		if !isPicture(squeeze(read)) {
			return attribute{}, false
		}
	default:
		// A style is read as CSS reads it too: java\73 cript: is javascript:.
		text := squeeze(read)
		if name == "style" {
			css := cssDecoded(read)
			if text = squeeze(css); !fetchesOnlyPictures(css) {
				return attribute{}, false
			}
		}
		for _, banned := range bannedInValues {
			if strings.Contains(text, banned) {
				return attribute{}, false
			}
		}
	}
	return attribute{name: name, value: value, hasValue: true}, true
}

// srcsetCandidate is one image candidate of a srcset: its address, and its text as written (the
// address and its descriptors).
type srcsetCandidate struct{ address, text string }

// srcsetCandidates are a srcset's candidates as a browser reads them (HTML › parse a srcset
// attribute): an address runs to whitespace (trailing commas end it and the candidate), so a comma
// inside it (a data: picture's) is its own; after it, a comma outside parentheses ends the
// descriptors and the candidate.
func srcsetCandidates(value string) []srcsetCandidate {
	var out []srcsetCandidate
	n := len(value)
	for i := 0; i < n; {
		for i < n && (isHTMLSpace(value[i]) || value[i] == ',') {
			i++
		}
		if i == n {
			break
		}
		start := i
		for i < n && !isHTMLSpace(value[i]) {
			i++
		}
		address := value[start:i]
		if trimmed := strings.TrimRight(address, ","); trimmed != address {
			out = append(out, srcsetCandidate{address: trimmed, text: trimmed})
			continue
		}
		end, inParens := i, false
	descriptors:
		for ; i < n; i++ {
			switch c := value[i]; {
			case inParens:
				inParens = c != ')'
			case c == ',':
				i++
				break descriptors
			case c == '(':
				inParens = true
			}
			if !isHTMLSpace(value[i]) {
				end = i + 1
			}
		}
		out = append(out, srcsetCandidate{address: address, text: value[start:end]})
	}
	return out
}

// isHTMLSpace is ASCII whitespace as HTML reads it.
func isHTMLSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

// isPicture is whether an address (squeezed) is a picture a mail may show: one from the web
// (http, https), one of the message's own parts (cid:) or one in data:image/ that isn't SVG; never
// one with a script named anywhere in it.
func isPicture(address string) bool {
	for _, banned := range bannedInValues {
		if strings.Contains(address, banned) {
			return false
		}
	}
	return strings.HasPrefix(address, "http://") || strings.HasPrefix(address, "https://") ||
		strings.HasPrefix(address, "cid:") ||
		strings.HasPrefix(address, "data:image/") && !strings.HasPrefix(address, "data:image/svg")
}

// fetchesOnlyPictures is whether a style (read as CSS reads it) fetches nothing but pictures a
// mail may show: every url(…), and every string that is an address (image-set's, image's), is
// isPicture. One with more than maxFound of them fetches too much to read: false.
func fetchesOnlyPictures(css string) bool {
	rest := css
	for i := 0; ; i++ {
		open := indexFoldASCII(rest, "url(")
		if open < 0 {
			break
		}
		if i == maxFound {
			return false
		}
		after := rest[open+len("url("):]
		end := strings.IndexByte(after, ')')
		if end < 0 {
			end = len(after)
		}
		inside := strings.TrimFunc(after[:end], func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '\'' })
		if !isPicture(squeeze(inside)) {
			return false
		}
		rest = after[end:]
	}
	rest = css
	for i := 0; ; i++ {
		at := strings.IndexAny(rest, `"'`)
		if at < 0 {
			return true
		}
		if i == maxFound {
			return false
		}
		body := rest[at+1:]
		closing := strings.IndexByte(body, rest[at])
		if closing < 0 {
			closing = len(body)
		}
		if address := squeeze(body[:closing]); isAddress(address) && !isPicture(address) {
			return false
		}
		rest = body[min(closing+1, len(body)):]
	}
}

// isAddress is whether text (squeezed) reads as an address with a scheme (letters first, then
// letters, digits, +, - or .) or one on another host (//).
func isAddress(text string) bool {
	if strings.HasPrefix(text, "//") {
		return true
	}
	colon := strings.IndexByte(text, ':')
	if colon <= 0 || !isASCIILetter(text[0]) {
		return false
	}
	for i := 1; i < colon; i++ {
		if c := text[i]; !isASCIILetter(c) && !isASCIIDigit(c) && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

// squeeze is the text lower-case, without whitespace and control characters, as a browser reads
// an address.
func squeeze(text string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || isControl(r) {
			return -1
		}
		return r
	}, text))
}

// isLink is whether an address (squeezed) may be a link: web, mail, cid: or relative (no scheme
// before a /, ? or #); never one with a script named anywhere in it.
func isLink(address string) bool {
	// A script named anywhere in it goes too, relative or not: nothing that reads as one is kept.
	for _, banned := range bannedInValues {
		if strings.Contains(address, banned) {
			return false
		}
	}
	head := address
	if i := strings.IndexAny(address, "/?#"); i >= 0 {
		head = address[:i]
	}
	colon := strings.IndexByte(head, ':')
	if colon < 0 {
		return true
	}
	return allowedSchemes[head[:colon]]
}

// contentID is the Content-ID an address names, as a browser reads it: references read,
// whitespace around it gone, cid: and percent escapes read (RFC 2392), lower-case; false when it
// is no cid: or an escape is broken.
func contentID(value string) (string, bool) {
	address := strings.TrimFunc(decodedReferences(value), unicode.IsSpace)
	if len(address) < 4 || !strings.EqualFold(address[:4], "cid:") {
		return "", false
	}
	rest := address[4:]
	if len(rest) > maxValue {
		rest = rest[:maxValue]
	}
	out := make([]byte, 0, len(rest))
	for i := 0; i < len(rest); i++ {
		if rest[i] != '%' {
			out = append(out, rest[i])
			continue
		}
		if i+2 >= len(rest) {
			return "", false
		}
		hi, ok1 := hexValue(rest[i+1])
		lo, ok2 := hexValue(rest[i+2])
		if !ok1 || !ok2 {
			return "", false
		}
		out = append(out, hi<<4|lo)
		i += 2
	}
	if !utf8.Valid(out) {
		return "", false
	}
	return strings.ToLower(string(out)), true
}

func hexValue(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// styleContentIDs are the Content-IDs a style shows, with url(cid:…) or as a bare string in an
// image-set(…) or -webkit-image-set(…), read as CSS reads it, at most 64.
func styleContentIDs(value string) []string {
	css := cssDecoded(decodedReferences(value))
	found := append(urlContentIDs(css), imageSetContentIDs(css)...)
	return found[:min(len(found), maxFound)]
}

// asciiLower lowers ASCII letters only, so every index in it is the same in the text.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// urlContentIDs are the Content-IDs of a style's url(…)s, at most 64.
func urlContentIDs(css string) []string {
	var found []string
	rest := css
	for range maxFound {
		open := indexFoldASCII(rest, "url(")
		if open < 0 {
			break
		}
		after := rest[open+len("url("):]
		end := strings.IndexByte(after, ')')
		if end < 0 {
			end = len(after)
		}
		inside := strings.TrimFunc(after[:end], func(r rune) bool { return unicode.IsSpace(r) || r == '"' || r == '\'' })
		if id, ok := contentID(inside); ok {
			found = append(found, id)
		}
		rest = after[end:]
	}
	return found
}

// imageSetContentIDs are the Content-IDs image-set(…)s and -webkit-image-set(…)s name as bare
// strings, at most 64.
func imageSetContentIDs(css string) []string {
	var found []string
	rest := css
	for range maxFound {
		open := indexFoldASCII(rest, "image-set(")
		if open < 0 {
			break
		}
		strs, end := bareStrings(rest[open+len("image-set("):])
		for _, s := range strs {
			if id, ok := contentID(s); ok {
				found = append(found, id)
			}
		}
		rest = rest[open+len("image-set(")+end:]
	}
	return found[:min(len(found), maxFound)]
}

// bareStrings are the bare strings of the set that starts text (just after its "("), and where
// the set ends. Each candidate is a string or a function, then its descriptors, up to a comma;
// the set ends at its own ")". Each step moves forward.
func bareStrings(text string) ([]string, int) {
	var strs []string
	depth := 0
	atCandidate := true
	i := 0
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if atCandidate && (r == '"' || r == '\'') {
			body := text[i+1:]
			closing := strings.IndexRune(body, r)
			if closing < 0 {
				strs = append(strs, body)
				i = len(text)
			} else {
				strs = append(strs, body[:closing])
				i += 1 + closing + 1
			}
			atCandidate = false
			continue
		}
		if r == ')' {
			if depth == 0 {
				break
			}
			depth--
		} else if r == '(' {
			depth++
		}
		atCandidate = (r == ',' && depth == 0) || (atCandidate && unicode.IsSpace(r))
		i += size
	}
	return strs, i
}

// cssDecoded is CSS text with its escapes read: a backslash and 1 to 6 hex digits (and one
// whitespace after) is that character; a backslash and any other character is that character.
func cssDecoded(text string) string {
	var out strings.Builder
	rest := text
	for {
		slash := strings.IndexByte(rest, '\\')
		if slash < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:slash])
		after := rest[slash+1:]
		hex := 0
		for hex < len(after) && hex < 6 {
			if _, ok := hexValue(after[hex]); !ok {
				break
			}
			hex++
		}
		if hex > 0 {
			n, err := strconv.ParseUint(after[:hex], 16, 32)
			out.WriteRune(scalar(n, err == nil))
			next := after[hex:]
			if r, size := utf8.DecodeRuneInString(next); size > 0 && unicode.IsSpace(r) {
				next = next[size:]
			}
			rest = next
			continue
		}
		r, size := utf8.DecodeRuneInString(after)
		if size == 0 {
			break
		}
		if !isNewline(r) {
			out.WriteString(after[:size])
		}
		rest = after[size:]
	}
	return out.String()
}

func isNewline(r rune) bool {
	return r == '\n' || r == '\r' || r == '\v' || r == '\f' || r == 0x85 || r == 0x2028 || r == 0x2029
}

// scalar is n as a character: U+FFFD for zero, a surrogate, past Unicode or unread.
func scalar(n uint64, ok bool) rune {
	if !ok || n == 0 || n > unicode.MaxRune || (n >= 0xD800 && n <= 0xDFFF) {
		return utf8.RuneError
	}
	return rune(n)
}

var namedReferences = []struct {
	name string
	r    rune
}{
	{"colon", ':'}, {"tab", '\t'}, {"newline", '\n'}, {"nbsp", ' '}, {"lpar", '('}, {"rpar", ')'},
	{"sol", '/'}, {"period", '.'}, {"amp", '&'}, {"quot", '"'}, {"lt", '<'}, {"gt", '>'}, {"apos", '\''},
}

// decodedReferences is a value with its character references read: &#106;, &#106, &#x6A,
// &#0000106;, &colon;. A number past Unicode, or a surrogate, reads as U+FFFD.
func decodedReferences(value string) string {
	if !strings.Contains(value, "&") {
		return value
	}
	var out strings.Builder
	rest := value
	for {
		amp := strings.IndexByte(rest, '&')
		if amp < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:amp])
		after := rest[amp+1:]
		if r, remaining, ok := reference(after); ok {
			out.WriteRune(r)
			rest = remaining
		} else {
			out.WriteByte('&')
			rest = after
		}
	}
	return out.String()
}

// reference is the reference at the start of text (just after "&") and what follows it.
func reference(text string) (rune, string, bool) {
	if strings.HasPrefix(text, "#") {
		digits := text[1:]
		isHex := strings.HasPrefix(digits, "x") || strings.HasPrefix(digits, "X")
		if isHex {
			digits = digits[1:]
		}
		n := 0
		for n < len(digits) {
			c := digits[n]
			if _, ok := hexValue(c); (isHex && !ok) || (!isHex && (c < '0' || c > '9')) {
				break
			}
			n++
		}
		if n == 0 {
			return 0, "", false
		}
		after := strings.TrimPrefix(digits[n:], ";")
		// Leading zeros count for nothing; past Unicode is clamped to U+FFFD.
		significant := strings.TrimLeft(digits[:n], "0")
		base := 10
		if isHex {
			base = 16
		}
		if len(significant) > 8 {
			return utf8.RuneError, after, true
		}
		if significant == "" {
			return utf8.RuneError, after, true
		}
		v, err := strconv.ParseUint(significant, base, 64)
		return scalar(v, err == nil), after, true
	}
	word := 0
	for word < len(text) && word < 8 && ((text[word] >= 'a' && text[word] <= 'z') || (text[word] >= 'A' && text[word] <= 'Z')) {
		word++
	}
	lower := strings.ToLower(text[:word])
	for _, ref := range namedReferences {
		if strings.HasPrefix(lower, ref.name) {
			return ref.r, strings.TrimPrefix(text[len(ref.name):], ";"), true
		}
	}
	return 0, "", false
}
