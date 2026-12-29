// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package lineconn

import (
	"testing"
)

func FuzzReadLine(f *testing.F) {
	readLineSeeds(f, func(data []byte, max int) { f.Add(data, max) })
	f.Fuzz(checkReadLine)
}

// FuzzOAuthBearer builds OAUTHBEARER initial responses from arbitrary parts: refused, or framed
// with exactly its five separators.
func FuzzOAuthBearer(f *testing.F) {
	f.Add("jo", "mail.example.org", uint16(993), "t")
	f.Add("a,b=c", "h\x01", uint16(0), "t\r\n")
	f.Fuzz(checkOAuthBearer)
}
