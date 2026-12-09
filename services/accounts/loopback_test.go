// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"testing"

	"github.com/outwright/outwright-engine/services/accounts"
)

// A DAV address over plain http is taken on this computer, by name or address.
func TestGivenDAVOnLoopbackByName(t *testing.T) {
	for _, text := range []string{"http://localhost:8080/dav/", "http://localhost.:8080/dav/", "http://127.0.0.2/dav/"} {
		if _, err := accounts.GivenDAV(text); err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}
	if _, err := accounts.GivenDAV("http://example.org/dav/"); err == nil {
		t.Error("plain http to another computer taken")
	}
}
