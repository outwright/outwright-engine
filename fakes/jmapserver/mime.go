// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmapserver

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	netmail "net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Bounds on what a message is read into.
const (
	maxDepth   = 10
	maxParts   = 200
	maxFields  = 1000
	maxPreview = 256
)

// field is a header field: its name and its raw value, everything after the colon.
type field struct{ name, value string }

// part is a body part (RFC 8621 §4.1.4's EmailBodyPart); a multipart has subparts and no id.
type part struct {
	partID, blobID                                 string
	header                                         []field
	typ, charset, disposition, name, cid, location string
	language                                       []string
	size                                           int
	body                                           []byte
	sub                                            []*part
	multi                                          bool
}

// message is a message's header and body structure.
type message struct {
	header []field
	root   *part
	parsed *structure
}

// structure is the message's textBody, htmlBody and attachments (RFC 8621 §4.1.4).
type structure struct {
	text, html, attachments []*part
}

// parseMessage reads raw, keeping each leaf part's decoded content as a blob with keep. It never
// fails: what it cannot read is a text/plain part of the bytes.
func parseMessage(raw []byte, keep func([]byte, string) string) *message {
	header, body := splitHeader(raw)
	m := &message{header: header}
	ids, count := 0, 0
	m.root = parsePart(header, body, 0, &ids, &count, keep)
	return m
}

// splitHeader is the header fields before the first empty line, and the body after it.
func splitHeader(raw []byte) ([]field, []byte) {
	fields := []field{}
	rest := raw
	for len(rest) > 0 {
		line := rest
		next := []byte(nil)
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, next = rest[:i+1], rest[i+1:]
		}
		trimmed := bytes.TrimRight(line, "\r\n")
		if len(trimmed) == 0 {
			return fields, next
		}
		rest = next
		if (trimmed[0] == ' ' || trimmed[0] == '\t') && len(fields) > 0 {
			fields[len(fields)-1].value += "\r\n" + string(trimmed)
			continue
		}
		name, value, ok := strings.Cut(string(trimmed), ":")
		if !ok || len(fields) >= maxFields {
			continue
		}
		fields = append(fields, field{name: strings.TrimSpace(name), value: value})
	}
	return fields, nil
}

func first(header []field, name string) string {
	for _, f := range header {
		if strings.EqualFold(f.name, name) {
			return unfold(f.value)
		}
	}
	return ""
}

func unfold(v string) string {
	return strings.TrimSpace(strings.NewReplacer("\r\n", "", "\n", "").Replace(v))
}

var words = &mime.WordDecoder{CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
	data, err := io.ReadAll(io.LimitReader(input, 1<<20))
	if err != nil {
		return nil, err
	}
	return strings.NewReader(toUTF8(data, charset)), nil
}}

func decodeWords(v string) string {
	if out, err := words.DecodeHeader(v); err == nil {
		return out
	}
	return v
}

func parsePart(header []field, body []byte, depth int, ids, count *int, keep func([]byte, string) string) *part {
	*count++
	p := &part{header: header, typ: "text/plain"}
	params := map[string]string{}
	if ct := first(header, "Content-Type"); ct != "" {
		if typ, got, err := mime.ParseMediaType(ct); err == nil {
			p.typ, params = strings.ToLower(typ), got
		}
	}
	if strings.HasPrefix(p.typ, "text/") {
		p.charset = strings.ToLower(params["charset"])
		if p.charset == "" {
			p.charset = "us-ascii"
		}
	}
	if cd := first(header, "Content-Disposition"); cd != "" {
		if disposition, got, err := mime.ParseMediaType(cd); err == nil {
			p.disposition = strings.ToLower(disposition)
			p.name = decodeWords(got["filename"])
		}
	}
	if p.name == "" {
		p.name = decodeWords(params["name"])
	}
	p.cid = strings.Trim(first(header, "Content-ID"), "<>")
	p.location = first(header, "Content-Location")
	for _, l := range strings.Split(first(header, "Content-Language"), ",") {
		if l = strings.TrimSpace(l); l != "" {
			p.language = append(p.language, l)
		}
	}
	if boundary := params["boundary"]; strings.HasPrefix(p.typ, "multipart/") && boundary != "" && depth < maxDepth {
		p.multi = true
		r := multipart.NewReader(bytes.NewReader(body), boundary)
		for *count < maxParts {
			next, err := r.NextRawPart()
			if err != nil {
				break
			}
			content, err := io.ReadAll(io.LimitReader(next, int64(len(body))+1))
			if err != nil {
				break
			}
			sub := []field{}
			for name, values := range next.Header {
				for _, v := range values {
					sub = append(sub, field{name: name, value: " " + v})
				}
			}
			p.sub = append(p.sub, parsePart(sub, content, depth+1, ids, count, keep))
		}
		return p
	}
	*ids++
	p.partID = strconv.Itoa(*ids)
	p.body = decodeTransfer(first(header, "Content-Transfer-Encoding"), body)
	p.size = len(p.body)
	p.blobID = keep(p.body, p.typ)
	return p
}

func decodeTransfer(encoding string, body []byte) []byte {
	switch strings.ToLower(encoding) {
	case "base64":
		clean := bytes.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, body)
		out := make([]byte, base64.StdEncoding.DecodedLen(len(clean)))
		n, err := base64.StdEncoding.Decode(out, clean)
		if err != nil {
			return body
		}
		return out[:n]
	case "quoted-printable":
		out, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body)))
		if err != nil && len(out) == 0 {
			return body
		}
		return out
	}
	return body
}

// toUTF8 is text in the charset as UTF-8: Latin-1 and Windows-1252 mapped byte by byte,
// anything else taken as UTF-8 with what is not replaced.
func toUTF8(data []byte, charset string) string {
	switch strings.ToLower(charset) {
	case "iso-8859-1", "latin1", "windows-1252", "cp1252":
		var b strings.Builder
		for _, c := range data {
			b.WriteRune(rune(c))
		}
		return b.String()
	}
	return strings.ToValidUTF8(string(data), "�")
}

func (p *part) text() string { return toUTF8(p.body, p.charset) }

func isInlineMedia(typ string) bool {
	return strings.HasPrefix(typ, "image/") || strings.HasPrefix(typ, "audio/") || strings.HasPrefix(typ, "video/")
}

// structure is the message's text, html and attachment parts, by RFC 8621 §4.1.4's algorithm.
func (m *message) structure() *structure {
	if m.parsed != nil {
		return m.parsed
	}
	text, html, attachments := []*part{}, []*part{}, []*part{}
	walk([]*part{m.root}, "mixed", false, &html, &text, &attachments, 0)
	m.parsed = &structure{text: text, html: html, attachments: attachments}
	return m.parsed
}

func walk(parts []*part, multipartType string, inAlternative bool, htmlBody, textBody, attachments *[]*part, depth int) {
	if depth > maxDepth {
		return
	}
	textLength, htmlLength := -1, -1
	if textBody != nil {
		textLength = len(*textBody)
	}
	if htmlBody != nil {
		htmlLength = len(*htmlBody)
	}
	for i, p := range parts {
		isInline := p.disposition != "attachment" &&
			(p.typ == "text/plain" || p.typ == "text/html" || isInlineMedia(p.typ)) &&
			(i == 0 || (multipartType != "related" && (isInlineMedia(p.typ) || p.name == "")))
		switch {
		case p.multi:
			sub := strings.TrimPrefix(p.typ, "multipart/")
			walk(p.sub, sub, inAlternative || sub == "alternative", htmlBody, textBody, attachments, depth+1)
		case isInline:
			if multipartType == "alternative" {
				switch {
				case p.typ == "text/plain" && textBody != nil:
					*textBody = append(*textBody, p)
				case p.typ == "text/html" && htmlBody != nil:
					*htmlBody = append(*htmlBody, p)
				case p.typ != "text/plain" && p.typ != "text/html":
					*attachments = append(*attachments, p)
				}
				continue
			}
			if inAlternative {
				if p.typ == "text/plain" {
					htmlBody = nil
				}
				if p.typ == "text/html" {
					textBody = nil
				}
			}
			if textBody != nil {
				*textBody = append(*textBody, p)
			}
			if htmlBody != nil {
				*htmlBody = append(*htmlBody, p)
			}
			if (textBody == nil || htmlBody == nil) && isInlineMedia(p.typ) {
				*attachments = append(*attachments, p)
			}
		default:
			*attachments = append(*attachments, p)
		}
	}
	if multipartType == "alternative" && textBody != nil && htmlBody != nil {
		if textLength == len(*textBody) && htmlLength != len(*htmlBody) {
			*textBody = append(*textBody, (*htmlBody)[htmlLength:]...)
		}
		if htmlLength == len(*htmlBody) && textLength != len(*textBody) {
			*htmlBody = append(*htmlBody, (*textBody)[textLength:]...)
		}
	}
}

// text is a header field's value, its encoded words decoded; "" when absent.
func (m *message) text(name string) string { return decodeWords(first(m.header, name)) }

// ids is a header field's message ids, without their brackets.
func (m *message) ids(name string) []string {
	out := []string{}
	for _, f := range strings.Fields(first(m.header, name)) {
		if id := strings.Trim(f, "<>,"); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// bodyText is the text of the message's text body parts.
func (m *message) bodyText() string {
	var b strings.Builder
	for _, p := range m.structure().text {
		b.WriteString(p.text())
		b.WriteString("\n")
	}
	return b.String()
}

func addresses(v string) any {
	if v == "" {
		return nil
	}
	list, err := netmail.ParseAddressList(v)
	if err != nil {
		return nil
	}
	out := []map[string]any{}
	for _, a := range list {
		out = append(out, map[string]any{"name": nullable(a.Name), "email": a.Address})
	}
	return out
}

func idList(ids []string) any {
	if len(ids) == 0 {
		return nil
	}
	return ids
}

// isHeaderProperty is whether p is a "header:Name" property this server answers: as raw or as
// text, the last field or all of them.
func isHeaderProperty(p string) bool {
	_, _, _, ok := headerProperty(p)
	return ok
}

func headerProperty(p string) (name string, asText, all, ok bool) {
	rest, found := strings.CutPrefix(p, "header:")
	if !found {
		return "", false, false, false
	}
	parts := strings.Split(rest, ":")
	if parts[0] == "" || len(parts) > 3 {
		return "", false, false, false
	}
	for _, o := range parts[1:] {
		switch o {
		case "asRaw":
		case "asText":
			asText = true
		case "all":
			all = true
		default:
			return "", false, false, false
		}
	}
	return parts[0], asText, all, true
}

func partObject(p *part, withSub bool) map[string]any {
	out := map[string]any{"partId": nullable(p.partID), "blobId": nullable(p.blobID), "size": p.size,
		"name": nullable(p.name), "type": p.typ, "charset": nullable(p.charset), "disposition": nullable(p.disposition),
		"cid": nullable(p.cid), "language": nil, "location": nullable(p.location)}
	if len(p.language) > 0 {
		out["language"] = p.language
	}
	if withSub && p.multi {
		subs := []any{}
		for _, s := range p.sub {
			subs = append(subs, partObject(s, true))
		}
		out["subParts"] = subs
	}
	return out
}

func partList(parts []*part) []any {
	out := []any{}
	for _, p := range parts {
		out = append(out, partObject(p, false))
	}
	return out
}

// bodyValue is a part's text, cut at max bytes (0: whole) on a character's boundary.
func bodyValue(p *part, max int) map[string]any {
	text := p.text()
	truncated := false
	if max > 0 && len(text) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text, truncated = text[:cut], true
	}
	return map[string]any{"value": text, "isEncodingProblem": false, "isTruncated": truncated}
}

func preview(m *message) string {
	text := strings.Join(strings.Fields(m.bodyText()), " ")
	if utf8.RuneCountInString(text) <= maxPreview {
		return text
	}
	return string([]rune(text)[:maxPreview])
}

// emailObject is the email's properties asked for (RFC 8621 §4.1).
func emailObject(e *email, props []string, opts bodyValueOptions) map[string]any {
	m := e.msg
	out := map[string]any{"id": e.id}
	for _, p := range props {
		switch p {
		case "id":
		case "blobId":
			out[p] = e.blobID
		case "threadId":
			out[p] = e.threadID
		case "mailboxIds":
			out[p] = trueSet(e.mailboxes)
		case "keywords":
			out[p] = trueSet(e.keywords)
		case "size":
			out[p] = e.size
		case "receivedAt":
			out[p] = e.received.UTC().Format(time.RFC3339)
		case "messageId":
			out[p] = idList(m.ids("Message-ID"))
		case "inReplyTo":
			out[p] = idList(m.ids("In-Reply-To"))
		case "references":
			out[p] = idList(m.ids("References"))
		case "sender", "from", "to", "cc", "bcc", "replyTo":
			name := map[string]string{"sender": "Sender", "from": "From", "to": "To", "cc": "Cc", "bcc": "Bcc", "replyTo": "Reply-To"}[p]
			out[p] = addresses(first(m.header, name))
		case "subject":
			out[p] = nullable(m.text("Subject"))
		case "sentAt":
			out[p] = nil
			if at, err := netmail.ParseDate(first(m.header, "Date")); err == nil {
				out[p] = at.Format(time.RFC3339)
			}
		case "hasAttachment":
			out[p] = len(m.structure().attachments) > 0
		case "preview":
			out[p] = preview(m)
		case "bodyStructure":
			out[p] = partObject(m.root, true)
		case "textBody":
			out[p] = partList(m.structure().text)
		case "htmlBody":
			out[p] = partList(m.structure().html)
		case "attachments":
			out[p] = partList(m.structure().attachments)
		case "bodyValues":
			values := map[string]any{}
			add := func(parts []*part) {
				for _, part := range parts {
					if strings.HasPrefix(part.typ, "text/") {
						values[part.partID] = bodyValue(part, opts.MaxBodyValueBytes)
					}
				}
			}
			if opts.FetchTextBodyValues || opts.FetchAllBodyValues {
				add(m.structure().text)
			}
			if opts.FetchHTMLBodyValues || opts.FetchAllBodyValues {
				add(m.structure().html)
			}
			if opts.FetchAllBodyValues {
				add(m.structure().attachments)
			}
			out[p] = values
		case "headers":
			list := []any{}
			for _, f := range m.header {
				list = append(list, map[string]string{"name": f.name, "value": f.value})
			}
			out[p] = list
		default:
			name, asText, all, ok := headerProperty(p)
			if !ok {
				continue
			}
			values := []any{}
			for _, f := range m.header {
				if strings.EqualFold(f.name, name) {
					if asText {
						values = append(values, decodeWords(unfold(f.value)))
					} else {
						values = append(values, f.value)
					}
				}
			}
			switch {
			case all:
				out[p] = values
			case len(values) == 0:
				out[p] = nil
			default:
				out[p] = values[len(values)-1]
			}
		}
	}
	return out
}

func trueSet(m map[string]bool) map[string]bool {
	out := map[string]bool{}
	for k, on := range m {
		if on {
			out[k] = true
		}
	}
	return out
}
