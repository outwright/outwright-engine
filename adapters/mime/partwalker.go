// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// walker walks a message's parts, filling in its bodies and attachments within the limits.
type walker struct {
	buf    []byte
	limits Limits

	partCount     int
	text, html    string
	hasText       bool
	hasHTML       bool
	textShortened bool
	attachments   []Attachment
	calendar      *CalendarPart

	// dashLines are where each line that starts with "--" starts, found once for the message,
	// so a nested multipart looks only at these instead of reading its parent's bytes again. At
	// most maxDashLines are kept; dashCut is whether there were more.
	dashLines []int
	haveDash  bool
	dashCut   bool
	// candidates counts the boundary candidates every multipart has looked at, up to
	// maxCandidates for the message.
	candidates int
}

// The boundary candidates a message may have: lines starting with "--" in all (maxDashLines), and
// looks at them by all its multiparts together (maxCandidates), so the worst case is linear in
// the message and small. A message past either has too many parts.
const (
	maxDashLines  = 1 << 20
	maxCandidates = 4 << 20
)

// dashLimit is the most lines starting with "--" the walker indexes: the limits' own, else maxDashLines.
func (w *walker) dashLimit() int {
	if w.limits.DashLines > 0 {
		return w.limits.DashLines
	}
	return maxDashLines
}

// candidateLimit is the most boundary candidates the walker looks at: the limits' own, else maxCandidates.
func (w *walker) candidateLimit() int {
	if w.limits.Candidates > 0 {
		return w.limits.Candidates
	}
	return maxCandidates
}

func newWalker(buf []byte, l Limits) *walker { return &walker{buf: buf, limits: l, partCount: 1} }

// dashLineStarts are where the lines starting with "--" start, at most limit of them; cut is
// whether there were more.
func dashLineStarts(buf []byte, limit int) (starts []int, cut bool) {
	for i := 0; i+1 < len(buf); {
		if buf[i] == '-' && buf[i+1] == '-' {
			if len(starts) == limit {
				return starts, true
			}
			starts = append(starts, i)
		}
		next := bytes.IndexByte(buf[i:], '\n')
		if next < 0 {
			counted("dash", len(buf)-i)
			break
		}
		counted("dash", next+1)
		i += next + 1
	}
	return starts, false
}

// maxMethod is the longest iTIP method kept; theirs are a word.
const maxMethod = 64

// methodToken is a METHOD as a token: uppercased letters, digits and - only, at most maxMethod.
func methodToken(v string) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.ToUpper(strings.Trim(v, " \t")) {
		if n == maxMethod {
			break
		}
		n++
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// isInvitationType is whether a message's own Content-Type is a calendar whose method makes it
// an invitation message.
func isInvitationType(value string, params map[string]string) bool {
	return strings.ToLower(value) == "text/calendar" && (CalendarPart{Method: methodToken(params["method"])}).IsInvitation()
}

// calendarMethod is a calendar part's method: the Content-Type's, else the body's METHOD: line.
func calendarMethod(params map[string]string, body []byte) string {
	if m := methodToken(params["method"]); m != "" {
		return m
	}
	for _, line := range strings.FieldsFunc(DecodeCharset(body, params["charset"]), func(r rune) bool { return r == '\n' || r == '\r' }) {
		if strings.HasPrefix(strings.ToUpper(line), "METHOD:") {
			return methodToken(line[len("METHOD:"):])
		}
	}
	return ""
}

// walkBody reads a body; depth counts the multipart containers around it, and section is its part
// number as IMAP numbers parts (RFC 9051 §6.4.5: "" for the message's own body).
func (w *walker) walkBody(h headers, body [2]int, depth int, section string) error {
	ct := h.get("content-type")
	if !h.has("content-type") {
		ct = "text/plain"
	}
	value, params := structured(ct)
	if b := params["boundary"]; strings.HasPrefix(strings.ToLower(value), "multipart/") && b != "" {
		if depth+1 > w.limits.Depth {
			return ErrTooDeep
		}
		children, err := w.split(body, b)
		if err != nil {
			return err
		}
		signed := strings.EqualFold(value, "multipart/signed")
		for i, child := range children {
			w.partCount++
			if w.partCount > w.limits.Parts {
				return ErrTooManyParts
			}
			block, err := parseHeaderBlock(w.buf, child[0], child[1], w.limits.HeaderBytes)
			if err != nil {
				return err
			}
			// A signed message's signature (RFC 1847 §2.1, its protocol's type after the content) is
			// the message's, not a part the owner reads.
			if kind, _ := structured(block.headers.get("content-type")); signed && i > 0 && params["protocol"] != "" &&
				strings.EqualFold(kind, params["protocol"]) {
				continue
			}
			if err := w.walkBody(block.headers, [2]int{min(block.bodyStart, child[1]), child[1]}, depth+1, childSection(section, i+1)); err != nil {
				return err
			}
		}
		return nil
	}
	if section == "" {
		section = "1"
	}
	w.leaf(h, value, params, body, section)
	return nil
}

// childSection is the part number of a multipart's index-th part (from 1).
func childSection(parent string, index int) string {
	if parent == "" {
		return strconv.Itoa(index)
	}
	return parent + "." + strconv.Itoa(index)
}

// split is the byte ranges between the delimiter lines of a multipart body. Only the body's
// first line and the lines starting with "--" within it can be delimiters.
func (w *walker) split(body [2]int, boundary string) ([][2]int, error) {
	delim := []byte("--" + boundary)
	stop := min(body[1], len(w.buf))
	begin := max(body[0], 0)
	if !w.haveDash {
		w.dashLines, w.dashCut = dashLineStarts(w.buf, w.dashLimit())
		w.haveDash = true
	}
	after := sort.SearchInts(w.dashLines, begin+1)
	var ranges [][2]int
	partStart := -1
	visit := func(cursor int) (bool, error) {
		if w.candidates++; w.candidates > w.candidateLimit() {
			return false, ErrTooManyParts
		}
		counted("candidate", 1+min(len(delim), stop-cursor))
		if !bytes.HasPrefix(w.buf[cursor:stop], delim) {
			return false, nil
		}
		contentEnd, next := nextLine(w.buf, cursor, stop)
		switch w.delimiterKind(cursor, contentEnd, delim) {
		case delimClose:
			if partStart >= 0 {
				ranges = append(ranges, [2]int{partStart, w.trimmedEnd(cursor, partStart)})
			}
			return true, nil
		case delimOpen:
			if partStart >= 0 {
				ranges = append(ranges, [2]int{partStart, w.trimmedEnd(cursor, partStart)})
			}
			partStart = next
			if len(ranges) >= w.limits.Parts {
				return false, ErrTooManyParts
			}
		}
		return false, nil
	}
	if begin < stop {
		if done, err := visit(begin); err != nil || done {
			return ranges, err
		}
	}
	reachedStop := false
	for _, cursor := range w.dashLines[after:] {
		if cursor >= stop {
			reachedStop = true
			break
		}
		if done, err := visit(cursor); err != nil || done {
			return ranges, err
		}
	}
	if w.dashCut && !reachedStop {
		// The index ends before this body does: its delimiters past the index are unknown.
		return ranges, ErrTooManyParts
	}
	if partStart >= 0 {
		ranges = append(ranges, [2]int{partStart, max(stop, partStart)})
	}
	return ranges, nil
}

type delimKind int

const (
	delimNone delimKind = iota
	delimOpen
	delimClose
)

func (w *walker) delimiterKind(start, lineEnd int, delim []byte) delimKind {
	if lineEnd-start < len(delim) || !bytes.Equal(w.buf[start:start+len(delim)], delim) {
		return delimNone
	}
	rest := w.buf[start+len(delim) : lineEnd]
	closing := false
	if bytes.HasPrefix(rest, []byte("--")) {
		closing, rest = true, rest[2:]
	}
	for _, c := range rest {
		if c != ' ' && c != '\t' {
			return delimNone
		}
	}
	if closing {
		return delimClose
	}
	return delimOpen
}

// trimmedEnd is the end of a part: the line break before its delimiter belongs to the delimiter.
func (w *walker) trimmedEnd(delimStart, floor int) int {
	end := delimStart
	if end > floor && w.buf[end-1] == '\n' {
		end--
	}
	if end > floor && w.buf[end-1] == '\r' {
		end--
	}
	return end
}

func (w *walker) leaf(h headers, value string, params map[string]string, body [2]int, section string) {
	mime := strings.ToLower(value)
	dispValue, dispParams := structured(h.get("content-disposition"))
	start, end := max(min(body[0], len(w.buf)), 0), max(min(body[1], len(w.buf)), 0)
	if start > end {
		start = end
	}
	filename := attachmentName(dispParams, params)
	isAttachment := strings.ToLower(dispValue) == "attachment"
	textBody := isTextBody(mime, dispValue, dispParams, params)
	data := decodeTransfer(bytes.Clone(w.buf[start:end]), h.get("content-transfer-encoding"))
	// The plain text is cut once decoded, on a whole character of its charset.
	if mime == "text/plain" && textBody && !w.hasText && w.limits.TextBytes > 0 && len(data) > w.limits.TextBytes {
		data = wholeCharacters(data[:w.limits.TextBytes], params["charset"])
		w.textShortened = true
	}
	if textBody {
		decoded := decodeText(data, params["charset"])
		if mime == "text/html" && !w.hasHTML {
			w.html, w.hasHTML = decoded, true
			return
		}
		if mime == "text/plain" && !w.hasText {
			w.text, w.hasText = decoded, true
			return
		}
	}
	// A calendar part too large is never read as one: it stays only an attachment.
	if mime == "text/calendar" && w.calendar == nil && len(data) <= w.limits.CalendarPartBytes {
		w.calendar = &CalendarPart{Method: calendarMethod(params, data), Data: data}
	}
	contentID := strings.Trim(h.get("content-id"), "<> \t")
	named := filename != ""
	if filename == "" {
		filename = defaultName(mime)
	}
	if mime == "" {
		mime = "application/octet-stream"
	}
	w.attachments = append(w.attachments, Attachment{
		Filename: filename, MIMEType: mime, ContentID: contentID, Named: named, Section: section,
		Inline: !isAttachment && (strings.ToLower(dispValue) == "inline" || contentID != ""), Data: data,
	})
}

func defaultName(mime string) string {
	switch mime {
	case "text/plain":
		return "attachment.txt"
	case "text/html":
		return "attachment.html"
	case "text/calendar":
		return "invite.ics"
	case "message/rfc822":
		return "message.eml"
	}
	return "attachment"
}

// decodeText is a text part's text, line breaks as \n and its closing line break removed.
func decodeText(b []byte, charset string) string {
	s := strings.ReplaceAll(DecodeCharset(b, charset), "\r\n", "\n")
	return strings.TrimSuffix(s, "\n")
}

// isTextBody is whether a part is the message's own text: text/plain or text/html, not an
// attachment and without a file name (as the preview judges it too).
func isTextBody(mime, dispValue string, dispParams, params map[string]string) bool {
	return (mime == "text/plain" || mime == "text/html") && strings.ToLower(dispValue) != "attachment" &&
		attachmentName(dispParams, params) == ""
}

// wholeCharacters is b without an incomplete character at its end: by UTF-8's rules for UTF-8 or
// no label, else by dropping up to three bytes until the charset reads them whole.
func wholeCharacters(b []byte, charset string) []byte {
	label := strings.ToLower(strings.Trim(charset, " \t\"'"))
	enc := charsetFor(label)
	if enc == nil || label == "utf-8" || label == "utf8" {
		return trimIncompleteUTF8(b)
	}
	for drop := 0; drop <= min(3, len(b)); drop++ {
		out, err := enc.NewDecoder().Bytes(b[:len(b)-drop])
		if err == nil && utf8.Valid(out) && !bytes.ContainsRune(out, utf8.RuneError) {
			return b[:len(b)-drop]
		}
	}
	return b
}

// trimIncompleteUTF8 is b without a UTF-8 sequence cut short at its end.
func trimIncompleteUTF8(b []byte) []byte {
	for back := 1; back <= min(3, len(b)); back++ {
		start := len(b) - back
		lead := b[start]
		if lead < 0x80 {
			return b
		}
		if lead < 0xC0 {
			continue
		}
		needed := 2
		if lead >= 0xF0 {
			needed = 4
		} else if lead >= 0xE0 {
			needed = 3
		}
		if back < needed {
			return b[:start]
		}
		return b
	}
	return b
}

// attachmentName is a part's file name: the disposition's filename, else (none, or an empty one)
// the type's name, its path and control characters taken out; "" when there is none.
func attachmentName(dispParams, params map[string]string) string {
	raw := dispParams["filename"]
	if strings.TrimSpace(raw) == "" {
		raw = params["name"]
	}
	parts := strings.FieldsFunc(decodeWords(raw), func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, parts[len(parts)-1])
}
