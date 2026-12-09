// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// maxCursor caps a cursor's decoded bytes: no page a list gives needs more.
const maxCursor = 256 << 10

// EncodeCursor is a page's place as a cursor: prefix (which list gave it, and its version), then v
// as JSON in unpadded base64url.
func EncodeCursor(prefix string, v any) string {
	b, _ := json.Marshal(v)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads into v a cursor EncodeCursor gave under prefix: false for any other text, one
// past the cap among them. The caller then checks v's fields are ones its list could have given.
func DecodeCursor(prefix, s string, v any) bool {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok || base64.RawURLEncoding.DecodedLen(len(rest)) > maxCursor {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	return err == nil && json.Unmarshal(b, v) == nil
}
