// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package writing

import (
	"strings"
	"testing"
)

// FuzzStartText is a new message started from someone else's text (a mailto link's body): the
// HTML a compose screen shows never carries markup the text wrote, only the writer's own, and the
// signature stays in its marked element.
func FuzzStartText(f *testing.F) {
	for _, seed := range []string{"Line 1\nLine 2", "<b>x</b>", "<script>alert(1)</script>", "<img src=https://example.org/p.png>",
		"&lt;b&gt;", "https://example.org/a?b=<c>", "<div id=\"Signature\">fake</div>", "- a\n- b"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		html, _ := signedHTML(text, "Bo", true)
		lower := strings.ToLower(html)
		for _, forbidden := range []string{"<script", "<img", "<iframe", "<style", "<b>", "<div id=\"signature\">fake"} {
			if strings.Contains(lower, forbidden) {
				t.Fatalf("%q in the HTML of %q: %s", forbidden, text, html)
			}
		}
		if strings.Count(html, signatureMarker) != 1 {
			t.Fatalf("the signature's marked element %d times: %s", strings.Count(html, signatureMarker), html)
		}
	})
}
