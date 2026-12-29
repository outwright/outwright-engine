// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

// bodyStructure is the BODYSTRUCTURE (RFC 9051 §7.5.2) of a stored message: its MIME parts by
// type, parameters, encoding and size. An attached message (message/rfc822) is given as a basic
// part, without its envelope and own structure; enough for what the app reads.
func bodyStructure(message []byte) string {
	return structurePart(message, 0, -1)
}

type parameter struct{ name, value string }

// structurePart is the BODYSTRUCTURE of data at depth, every part's size given as sizeAs when it
// is not negative.
func structurePart(data []byte, depth, sizeAs int) string {
	head, body := split(data)
	fields := headerFields(head)
	contentTypeValue, ok := fields["content-type"]
	if !ok {
		contentTypeValue = "text/plain"
	}
	kind, subtype, parameters := contentType(contentTypeValue)
	encoding, ok := fields["content-transfer-encoding"]
	if ok {
		encoding = strings.Trim(encoding, " \t")
	} else {
		encoding = "7BIT"
	}
	if kind == "multipart" && depth < 8 {
		for _, p := range parameters {
			if p.name != "boundary" {
				continue
			}
			var children strings.Builder
			for _, child := range multipartParts(body, p.value) {
				children.WriteString(structurePart(child, depth+1, sizeAs))
			}
			inner := children.String()
			if inner == "" {
				inner = structurePart(nil, depth+1, sizeAs)
			}
			// The extension data: parameters, disposition, language and location.
			return "(" + inner + " " + quoted(strings.ToUpper(subtype)) + " " + parameterList(parameters) + " NIL NIL NIL)"
		}
	}
	size := len(body)
	if sizeAs >= 0 {
		size = sizeAs
	}
	list := parameterList(parameters)
	id := "NIL"
	if cid, ok := fields["content-id"]; ok && cid != "" {
		id = quoted(cid)
	}
	out := quoted(strings.ToUpper(kind)) + " " + quoted(strings.ToUpper(subtype)) + " " + list + " " + id + " NIL " +
		quoted(strings.ToUpper(encoding)) + " " + strconv.Itoa(size)
	if kind == "text" {
		out += " " + strconv.Itoa(strings.Count(string(body), "\n"))
	}
	if kind != "message" {
		// The extension data: MD5, disposition, language and location.
		out += " NIL " + disposition(fields["content-disposition"]) + " NIL NIL"
	}
	return "(" + out + ")"
}

// parameterList is parameters as BODYSTRUCTURE gives them, NIL for none.
func parameterList(parameters []parameter) string {
	if len(parameters) == 0 {
		return "NIL"
	}
	pairs := make([]string, 0, len(parameters))
	for _, p := range parameters {
		pairs = append(pairs, quoted(p.name)+" "+quoted(p.value))
	}
	return "(" + strings.Join(pairs, " ") + ")"
}

// disposition is a Content-Disposition as BODYSTRUCTURE gives it: its value and parameters, NIL
// for none.
func disposition(value string) string {
	if value == "" {
		return "NIL"
	}
	kind, _, parameters := contentType(value)
	params := "NIL"
	if len(parameters) > 0 {
		pairs := make([]string, 0, len(parameters))
		for _, p := range parameters {
			pairs = append(pairs, quoted(strings.ToUpper(p.name))+" "+quoted(p.value))
		}
		params = "(" + strings.Join(pairs, " ") + ")"
	}
	return "(" + quoted(strings.ToUpper(kind)) + " " + params + ")"
}

// utf8Text is the bytes as text, or "" when they are not UTF-8.
func utf8Text(b []byte) string {
	if !utf8.Valid(b) {
		return ""
	}
	return string(b)
}

func headerFields(head []byte) map[string]string {
	text := strings.ReplaceAll(utf8Text(head), "\r\n", "\n")
	fields := map[string]string{}
	name := ""
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		if (line[0] == ' ' || line[0] == '\t') && name != "" {
			fields[name] += " " + strings.Trim(line, " \t")
			continue
		}
		k, value, found := strings.Cut(line, ":")
		if !found || k == "" || value == "" {
			continue
		}
		name = strings.ToLower(k)
		fields[name] = strings.Trim(value, " \t")
	}
	return fields
}

func contentType(value string) (string, string, []parameter) {
	var pieces []string
	for _, piece := range strings.Split(value, ";") {
		if piece != "" {
			pieces = append(pieces, strings.Trim(piece, " \t"))
		}
	}
	first := "text/plain"
	if len(pieces) > 0 {
		first = pieces[0]
	}
	var kind []string
	for _, k := range strings.Split(strings.ToLower(first), "/") {
		if k != "" {
			kind = append(kind, k)
		}
	}
	var parameters []parameter
	for _, piece := range pieces[min(1, len(pieces)):] {
		name, v, found := strings.Cut(piece, "=")
		if !found || name == "" || v == "" {
			continue
		}
		parameters = append(parameters, parameter{strings.ToLower(name), strings.Trim(v, `" `)})
	}
	t, sub := "text", "plain"
	if len(kind) > 0 {
		t = kind[0]
	}
	if len(kind) > 1 {
		sub = kind[1]
	}
	return t, sub, parameters
}

// multipartParts is the parts between `--boundary` lines, each without the line break before the
// next delimiter.
func multipartParts(body []byte, boundary string) [][]byte {
	text := utf8Text(body)
	var found [][]byte
	for index, chunk := range strings.Split(text, "--"+boundary) {
		if index == 0 {
			continue
		}
		if strings.HasPrefix(chunk, "--") {
			break
		}
		part := chunk
		if strings.HasPrefix(part, "\r\n") {
			part = part[2:]
		} else if strings.HasPrefix(part, "\n") {
			part = part[1:]
		}
		if strings.HasSuffix(part, "\r\n") {
			part = part[:len(part)-2]
		} else if strings.HasSuffix(part, "\n") {
			part = part[:len(part)-1]
		}
		found = append(found, []byte(part))
	}
	return found
}
