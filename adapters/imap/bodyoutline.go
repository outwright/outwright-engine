// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/mime"
)

const (
	// maxCalendarParts is the most calendar parts kept.
	maxCalendarParts = 16
	// maxOutlineParts and maxOutlineDepth are the reader's bounds (mime.DefaultLimits).
	maxOutlineParts = 1000
	maxOutlineDepth = 32
)

// outline reads a BODYSTRUCTURE for the message's own calendar parts and whether it carries a
// file, by the reader's rule (mime.Attachment.IsFile) and the reader's walk: the first text and
// HTML are the message's text, a multipart/signed's signature and what is encrypted are no part
// the owner reads. A part inside an attached message (message/rfc822) is that message's and left
// out; the attached message is itself a file. preview is the message's HTML text, when it has no
// plain text, as the reader's preview takes it. The tree is the server's, so the walk is bounded
// in depth and in parts, as the reader is.
func outline(structure value) (calendar []CalendarPartOutline, file bool, preview *PreviewPart) {
	w := &outlineWalk{}
	if structure.kind == kindList && len(structure.list) > 1 && structure.list[0].kind != kindList {
		// A message that is one encrypted or opaquely signed S/MIME part shows nothing until opened.
		t0, _ := structure.list[0].text()
		t1, _ := structure.list[1].text()
		if kind := strings.ToLower(t0 + "/" + t1); kind == "application/pkcs7-mime" || kind == "application/x-pkcs7-mime" {
			return nil, false, nil
		}
	}
	w.visit(structure, 0, "")
	if w.text {
		return w.found, w.file, nil
	}
	return w.found, w.file, w.htmlPart
}

type outlineWalk struct {
	found      []CalendarPartOutline
	file       bool
	text, html bool
	htmlPart   *PreviewPart
	looked     int
}

// visit walks a part at its section: "" for the message's own multipart, whose children are 1, 2
// and so on; a single part that is the whole message is 1.
func (w *outlineWalk) visit(body value, depth int, section string) {
	if depth >= maxOutlineDepth || w.looked >= maxOutlineParts || body.kind != kindList || len(body.list) == 0 {
		return
	}
	w.looked++
	items := body.list
	// A multipart's children come first, each a list; its subtype and parameters follow them.
	if items[0].kind == kindList {
		children, subtype, protocol := items, "", ""
		if i := slices.IndexFunc(items, func(v value) bool { return v.kind != kindList }); i >= 0 {
			children = items[:i]
			subtype, _ = items[i].text()
			if i+1 < len(items) {
				protocol = parameter("protocol", items[i+1])
			}
		}
		if strings.EqualFold(subtype, "encrypted") {
			// What is encrypted is not seen into until it is opened: no calendar, no file.
			return
		}
		for i, child := range children {
			if strings.EqualFold(subtype, "signed") && protocol != "" &&
				child.kind == kindList && len(child.list) > 1 && strings.EqualFold(typeOf(child.list), protocol) {
				continue // the signature (RFC 1847 §2.1) is the message's, not a part the owner reads
			}
			w.visit(child, depth+1, childSection(section, i+1))
		}
		return
	}
	if section == "" {
		section = "1"
	}
	if len(items) < 3 {
		return
	}
	kind := typeOf(items)
	hadHTML := w.html
	file := w.isFile(kind, items) // always: it also notes the message's text and HTML
	w.file = w.file || file
	if w.html && !hadHTML {
		w.htmlPart = &PreviewPart{Section: section, Charset: parameter("charset", items[2])}
		if len(items) > 5 {
			w.htmlPart.Encoding, _ = items[5].text()
		}
	}
	if kind != "text/calendar" || len(w.found) >= maxCalendarParts {
		return
	}
	w.found = append(w.found, CalendarPartOutline{Method: parameter("method", items[2])})
}

// childSection is the section of a multipart's child at index (from 1).
func childSection(parent string, index int) string {
	if parent == "" {
		return strconv.Itoa(index)
	}
	return parent + "." + strconv.Itoa(index)
}

// typeOf is a single part's type, "type/subtype" in lower case.
func typeOf(items []value) string {
	t0, _ := items[0].text()
	t1, _ := items[1].text()
	return strings.ToLower(t0) + "/" + strings.ToLower(t1)
}

// isFile is whether a single part of the given type is a file, as mime.Attachment.IsFile judges
// the part the reader makes of it.
func (w *outlineWalk) isFile(kind string, items []value) bool {
	disposition, filename := dispositionOf(kind, items)
	named := filename || parameter("name", items[2]) != ""
	attachment := strings.EqualFold(disposition, "attachment")
	if !attachment && !named {
		// The reader's text: the first text/plain and the first text/html.
		switch {
		case kind == "text/plain" && !w.text:
			w.text = true
			return false
		case kind == "text/html" && !w.html:
			w.html = true
			return false
		}
	}
	contentID := false
	if len(items) > 3 {
		id, ok := items[3].text()
		contentID = ok && id != ""
	}
	inline := !attachment && (strings.EqualFold(disposition, "inline") || contentID)
	switch {
	case kind == "message/rfc822" || kind == "message/global":
		return true
	case inline && (contentID || strings.HasPrefix(kind, "image/") || !named):
		return false
	case kind == "text/calendar" && !named:
		return false
	}
	return true
}

// dispositionOf is a single part's Content-Disposition, and whether it names a file. Where it
// sits depends on the type: after the lines of a text part, after the envelope, body and lines of
// an attached message (RFC 3501 body-type-1part).
func dispositionOf(kind string, items []value) (string, bool) {
	at := 8
	switch {
	case strings.HasPrefix(kind, "text/"):
		at = 9
	case kind == "message/rfc822" || kind == "message/global":
		at = 11
	}
	if at >= len(items) || items[at].kind != kindList || len(items[at].list) == 0 {
		return "", false
	}
	d := items[at].list
	value, _ := d[0].text()
	named := len(d) > 1 && parameter("filename", d[1]) != ""
	return value, named
}

// parameter is a parameter of a ("name" "value" ...) list, by name in any case.
func parameter(name string, v value) string {
	return parameters(v)[name]
}

// parameters is a ("name" "value" ...) list as the MIME reader reads a header's parameters: by
// lowercase name, RFC 2231 continuations and charsets joined (mime.Parameters).
func parameters(v value) map[string]string {
	if v.kind != kindList {
		return map[string]string{}
	}
	pairs := make([][2]string, 0, len(v.list)/2)
	for i := 0; i+1 < len(v.list); i += 2 {
		k, _ := v.list[i].text()
		s, _ := v.list[i+1].text()
		pairs = append(pairs, [2]string{k, s})
	}
	return mime.Parameters(pairs)
}
