// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/mime"
)

// StructurePart is one single part of a message as its BODYSTRUCTURE (RFC 9051 §7.5.2) gives it:
// its section, type and subtype in lower case, its name (the disposition's filename, else the
// type's name), disposition, transfer encoding and size in bytes as sent. Protected is a part
// under multipart/encrypted or multipart/signed, or an S/MIME application/pkcs7-mime part: such a
// message is read only by opening it whole. Signature is a multipart/signed's signature (RFC 1847
// §2.1, its protocol's type after the content): the message's, not a part the owner reads.
type StructurePart struct {
	Section, Type, Subtype, Name, Disposition, Encoding string
	Size                                                int
	Protected, Signature                                bool
}

// structureOf is every single part of the tree, in order; bounded in depth and parts as the
// reader is (the tree is the server's).
func structureOf(body value) []StructurePart {
	w := &structureWalk{}
	w.visit(body, 0, "", false, false)
	return w.parts
}

type structureWalk struct {
	parts  []StructurePart
	looked int
}

func (w *structureWalk) visit(body value, depth int, section string, protected, signature bool) {
	if depth >= maxOutlineDepth || w.looked >= maxOutlineParts || body.kind != kindList || len(body.list) == 0 {
		return
	}
	w.looked++
	items := body.list
	if items[0].kind == kindList {
		children, subtype, protocol := items, "", ""
		if i := slices.IndexFunc(items, func(v value) bool { return v.kind != kindList }); i >= 0 {
			children = items[:i]
			subtype, _ = items[i].text()
			if i+1 < len(items) {
				protocol = parameter("protocol", items[i+1])
			}
		}
		signed := strings.EqualFold(subtype, "signed")
		under := protected || strings.EqualFold(subtype, "encrypted") || signed
		for i, child := range children {
			sig := signed && i > 0 && protocol != "" && child.kind == kindList && len(child.list) > 1 &&
				child.list[0].kind != kindList && strings.EqualFold(typeOf(child.list), protocol)
			w.visit(child, depth+1, childSection(section, i+1), under, sig)
		}
		return
	}
	if section == "" {
		section = "1"
	}
	if len(items) < 7 {
		return
	}
	t0, _ := items[0].text()
	t1, _ := items[1].text()
	kind := strings.ToLower(t0) + "/" + strings.ToLower(t1)
	p := StructurePart{Section: section, Type: strings.ToLower(t0), Subtype: strings.ToLower(t1), Signature: signature,
		Protected: protected || kind == "application/pkcs7-mime" || kind == "application/x-pkcs7-mime"}
	p.Encoding, _ = items[5].text()
	if n, ok := items[6].number(); ok {
		p.Size = int(n)
	}
	disposition, _ := dispositionOf(kind, items)
	p.Disposition = strings.ToLower(disposition)
	p.Name = mime.FileName(dispositionParameters(kind, items), parameters(items[2]))
	w.parts = append(w.parts, p)
}

// dispositionParameters is the parameters of a single part's Content-Disposition, as
// parameters reads them; none when it has none.
func dispositionParameters(kind string, items []value) map[string]string {
	at := 8
	switch {
	case strings.HasPrefix(kind, "text/"):
		at = 9
	case kind == "message/rfc822" || kind == "message/global":
		at = 11
	}
	if at >= len(items) || items[at].kind != kindList || len(items[at].list) < 2 {
		return map[string]string{}
	}
	return parameters(items[at].list[1])
}

// keywordsOf is a message's flags that are keywords: every one but the system flags (\Seen and
// the rest, RFC 9051 §2.3.2), once each.
func keywordsOf(flags []string) []string {
	var out []string
	for _, f := range flags {
		if f == "" || strings.HasPrefix(f, `\`) || slices.Contains(out, f) {
			continue
		}
		out = append(out, f)
	}
	return out
}
