// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"context"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/platform"
)

// Opening a real page would show it on the owner's screen: only the refusals are tried here.
func TestTheMacsBrowserOpensOnlyWebAddresses(t *testing.T) {
	var b platform.Browser = NewBrowser()
	for _, refused := range []string{"file:///etc/passwd", "javascript:alert(1)", "http://example.org/", "outwright://x"} {
		if err := b.Open(context.Background(), refused); !errors.Is(err, platform.ErrNotWebAddress) {
			t.Errorf("%q: %v", refused, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.Open(ctx, "https://login.example.org/"); !errors.Is(err, context.Canceled) {
		t.Errorf("an ended context: %v", err)
	}
}
