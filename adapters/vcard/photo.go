// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/base64"
	_ "image/gif"  // a contact photo may be a GIF
	_ "image/jpeg" // or a JPEG
	_ "image/png"  // or a PNG
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// PHOTO: read only when inline, never fetched from an address; written inline.

// MaxPhotoSide is the most pixels a contact photo may have on either side.
const MaxPhotoSide = 8_000

// SafePhoto reports whether a contact photo may be decoded: it reads as an image (PNG, JPEG, GIF,
// HEIC or TIFF) no larger than MaxPhotoSide either way. Only the header is read, so a photo
// claiming more pixels than a picture of a person needs (a decompression bomb) is refused before
// memory follows the claim.
func SafePhoto(data []byte) bool {
	return SafePhotoWithin(data, DefaultLimits())
}

// inlinePhoto is the photo a PHOTO property holds inline (a base64 data: URI, or ENCODING=b);
// false for one at an address or past the cap.
func inlinePhoto(p Property, maxBytes int) ([]byte, bool) {
	value := p.Value
	var payload string
	switch {
	case len(value) >= 5 && strings.EqualFold(value[:5], "data:"):
		comma := strings.IndexByte(value, ',')
		if comma < 0 || !strings.Contains(strings.ToLower(value[:comma]), ";base64") {
			return nil, false
		}
		payload = value[comma+1:]
	case slices.ContainsFunc(p.Params, func(q ical.Parameter) bool {
		return q.Name == "ENCODING" && slices.ContainsFunc(q.Values, func(v string) bool {
			v = strings.ToLower(v)
			return v == "b" || v == "base64"
		})
	}):
		payload = value
	default:
		return nil, false
	}
	if len(payload) > maxBytes/3*4+16 {
		return nil, false
	}
	// Characters outside the base64 alphabet are ignored, as line breaks and spaces in it are.
	payload = strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '+' || r == '/' || r == '=' {
			return r
		}
		return -1
	}, payload)
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) > maxBytes {
		return nil, false
	}
	return data, true
}

// withPhoto writes photo inline in the card's own form (RFC 6350 data: URI in 4.0, ENCODING=b
// before it) over the inline photo read, else over any other PHOTO; none removes the inline one.
func (c Card) withPhoto(photo []byte, props []Property) []Property {
	inline := slices.IndexFunc(props, func(p Property) bool {
		_, ok := inlinePhoto(p, MaxPhotoBytes)
		return p.Name == "PHOTO" && ok
	})
	if len(photo) == 0 {
		if inline >= 0 {
			return slices.Delete(props, inline, inline+1)
		}
		return props
	}
	kind := "jpeg"
	if bytes.HasPrefix(photo, []byte{0x89, 0x50, 0x4E, 0x47}) {
		kind = "png"
	}
	encoded := base64.StdEncoding.EncodeToString(photo)
	p := Property{Name: "PHOTO", Value: encoded}
	if strings.HasPrefix(c.Version, "4") {
		p.Value = "data:image/" + kind + ";base64," + encoded
	} else {
		p.Params = []ical.Parameter{{Name: "ENCODING", Values: []string{"b"}}, {Name: "TYPE", Values: []string{strings.ToUpper(kind)}}}
	}
	place := inline
	if place < 0 {
		place = slices.IndexFunc(props, func(p Property) bool { return p.Name == "PHOTO" })
	}
	if place < 0 {
		return append(props, p)
	}
	p.Group = props[place].Group
	props[place] = p
	return props
}

// SafePhotoWithin is SafePhoto under limits.
func SafePhotoWithin(data []byte, limits Limits) bool {
	width, height, ok := photoSize(data)
	return ok && width <= limits.MaxPhotoSide && height <= limits.MaxPhotoSide
}
