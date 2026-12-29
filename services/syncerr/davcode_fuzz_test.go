// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package syncerr

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/dav"
)

// FuzzDAVCode: whatever status and condition a DAV server answers with, the code is one of sync's,
// never a panic.
func FuzzDAVCode(f *testing.F) {
	f.Add(int(dav.KindStatus), 403, "need-privileges")
	f.Add(int(dav.KindPreconditionFailed), 412, "valid-calendar-data")
	f.Add(int(dav.KindNet), 0, "")
	f.Fuzz(func(t *testing.T, kind, status int, condition string) {
		code := DAVCode(&dav.Error{Kind: dav.Kind(kind), Status: status, Condition: condition})
		if !strings.HasPrefix(code, "dav.") {
			t.Fatalf("code %q", code)
		}
	})
}
