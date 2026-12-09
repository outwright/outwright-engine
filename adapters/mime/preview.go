// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"
	"unicode"
)

const previewSample = 256 << 10

// PreviewFromPartial is a one-line summary of the start of a body for a message list: data is the
// start of the raw body as the server sends it (still transfer-encoded, possibly cut anywhere,
// possibly a multipart), headers the message's header block. It never fails.
func PreviewFromPartial(data, headerBytes []byte, maxChars int) string {
	limit := max(0, min(maxChars, 10_000))
	if limit == 0 {
		return ""
	}
	head := headerBytes[:min(len(headerBytes), previewSample)]
	var fields headers
	if block, err := parseHeaderBlock(head, 0, len(head), previewSample); err == nil {
		fields = block.headers
	} else {
		fields = newHeaders(nil)
	}
	part, ok := findPreviewPart(data[:min(len(data), previewSample)], fields)
	if !ok {
		return ""
	}
	text := part.decoded()
	if part.html {
		text = previewText(text)
	}
	return squeezed(text, limit)
}

// PreviewFromPart is the preview of the start of one part, cut anywhere: data as the server sends
// it, still transfer-encoded with encoding, its text in charset, HTML or not. It never fails.
func PreviewFromPart(data []byte, html bool, charset, encoding string, maxChars int) string {
	limit := max(0, min(maxChars, 10_000))
	if limit == 0 {
		return ""
	}
	part := previewPart{bytes: data[:min(len(data), previewSample)], html: html, charset: charset, encoding: encoding}
	text := part.decoded()
	if html {
		text = previewText(text)
	}
	return squeezed(text, limit)
}

// Preview is the preview of a message already read (a decrypted one): its text, else its HTML's.
func Preview(m Message, maxChars int) string {
	limit := max(0, min(maxChars, 10_000))
	switch {
	case limit == 0:
		return ""
	case m.HasText || m.TextBody != "":
		return squeezed(prefixRunes(m.TextBody, 1<<16), limit)
	case m.HasHTML || m.HTMLBody != "":
		return squeezed(previewText(prefixRunes(m.HTMLBody, 1<<16)), limit)
	}
	return ""
}

func prefixRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// squeezed is text on one line: quoted lines left out, white space runs one space, at most limit
// characters.
func squeezed(text string, limit int) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		if line != "" && !strings.HasPrefix(strings.TrimLeft(line, " \t"), ">") {
			kept = append(kept, line)
		}
	}
	return prefixRunes(strings.Join(strings.FieldsFunc(WithoutPadding(strings.Join(kept, " ")), unicode.IsSpace), " "), limit)
}

// previewPart is the text part a preview is made from.
type previewPart struct {
	bytes    []byte
	html     bool
	charset  string
	encoding string
}

// decoded is the part's text, its transfer encoding undone and an incomplete end left out.
func (p previewPart) decoded() string {
	in := p.bytes
	kind := strings.ToLower(strings.Trim(p.encoding, " \t"))
	if kind == "quoted-printable" {
		if eq := strings.LastIndexByte(string(in), '='); eq >= 0 && len(in)-eq <= 2 {
			in = in[:eq]
		}
	}
	raw := decodeTransfer(in, kind)
	if label := strings.ToLower(strings.Trim(p.charset, " \t\"'")); label == "" || label == "utf-8" || label == "utf8" {
		raw = trimIncompleteUTF8(raw)
	}
	return DecodeCharset(raw, p.charset)
}

func findPreviewPart(body []byte, h headers) (previewPart, bool) {
	f := &partFinder{w: newWalker(body, DefaultLimits())}
	f.visit(h, [2]int{0, len(body)}, 0)
	if f.plain != nil {
		return *f.plain, true
	}
	if f.html != nil {
		return *f.html, true
	}
	return previewPart{}, false
}

type partFinder struct {
	w           *walker
	plain, html *previewPart
	visited     int
}

func (f *partFinder) visit(h headers, r [2]int, depth int) {
	if depth > 8 || f.visited >= 200 || f.plain != nil {
		return
	}
	f.visited++
	ct := h.get("content-type")
	if !h.has("content-type") {
		ct = "text/plain"
	}
	value, params := structured(ct)
	mime := strings.ToLower(value)
	if b := params["boundary"]; strings.HasPrefix(mime, "multipart/") && b != "" {
		children, err := f.w.split(r, b)
		if err != nil {
			return
		}
		for _, c := range children {
			block, err := parseHeaderBlock(f.w.buf, c[0], c[1], 1<<16)
			if err != nil {
				continue
			}
			f.visit(block.headers, [2]int{min(block.bodyStart, c[1]), c[1]}, depth+1)
		}
		return
	}
	dispValue, dispParams := structured(h.get("content-disposition"))
	if !isTextBody(mime, dispValue, dispParams, params) {
		return // a text file attached, by disposition or by name, is no part of what the message says
	}
	start, end := max(min(r[0], len(f.w.buf)), 0), max(min(r[1], len(f.w.buf)), 0)
	if start > end {
		start = end
	}
	p := &previewPart{bytes: f.w.buf[start:end], html: mime == "text/html", charset: params["charset"],
		encoding: h.get("content-transfer-encoding")}
	if p.html {
		if f.html == nil {
			f.html = p
		}
	} else {
		f.plain = p
	}
}
