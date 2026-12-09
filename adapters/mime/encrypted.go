// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// encryptedShapeBytes is how much of a message is read to judge its shape.
const encryptedShapeBytes = 1 << 20

// IsEncryptedShape is whether a message's top level is multipart/encrypted (RFC 1847) or an
// enveloped application/pkcs7-mime (RFC 8551), seen from its headers.
func IsEncryptedShape(raw []byte) bool {
	m, err := ParseHeaders(raw[:min(len(raw), encryptedShapeBytes)], DefaultLimits())
	return err == nil && HasEncryptedShape(m)
}

// HasEncryptedShape is IsEncryptedShape of headers already read.
func HasEncryptedShape(m Message) bool {
	for _, h := range m.RawHeaders {
		if strings.EqualFold(h.Name, "content-type") {
			if value, params := StructuredField(h.Value); model.IsEncryptedContentType(value, params) {
				return true
			}
		}
	}
	return false
}
