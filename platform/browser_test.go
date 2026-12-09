// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform_test

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/platform"
)

func TestOnlyWebAddressesAreOpened(t *testing.T) {
	for _, ok := range []string{"https://login.example.org/authorize?x=1", "http://127.0.0.1:4711/", "http://localhost/", "http://[::1]:80/"} {
		if err := platform.CheckWebAddress(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, refused := range []string{
		"http://example.org/", "file:///etc/passwd", "javascript:alert(1)", "outwright://x", "https:///nohost",
		"https://user:pw@example.org/", "", "ftp://example.org/", "x-apple.systempreferences:", "%zz",
	} {
		if err := platform.CheckWebAddress(refused); !errors.Is(err, platform.ErrNotWebAddress) {
			t.Errorf("%q opened: %v", refused, err)
		}
	}
}
