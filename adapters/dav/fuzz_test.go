// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package dav

import (
	"strings"
	"testing"
)

func FuzzParseMultistatus(f *testing.F) {
	f.Add([]byte(fixture))
	f.Add([]byte(laughs))
	f.Add(utf16LE(laughs))
	f.Add([]byte(`<d:multistatus xmlns:d="DAV:"><d:response>` + strings.Repeat("<d:prop>", 100)))
	f.Fuzz(checkParse)
}
