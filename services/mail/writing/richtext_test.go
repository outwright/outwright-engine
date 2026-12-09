// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
)

// RichTextTests.listsAreSentAsHTMLLists
func TestListsAreSentAsHTMLLists(t *testing.T) {
	html, ok := richHTML([]span{{text: "Att köpa:\n• Mjölk\n• Bröd\nSedan:\n1. Ett\n2. Två\n7. Sju"}}, false)
	if !ok {
		t.Fatal("a list went as plain text")
	}
	for _, want := range []string{"<ul><li>Mjölk</li><li>Bröd</li></ul>", "<ol><li>Ett</li><li>Två</li><li>Sju</li></ol>", "<div>Att köpa:"} {
		if !strings.Contains(html, want) {
			t.Errorf("no %q in %q", want, html)
		}
	}
	if html, _ := richHTML([]span{{text: "3. Tre\n4. Fyra"}}, false); !strings.Contains(html, `<ol start="3"><li>Tre</li>`) {
		t.Errorf("a list from 3: %q", html)
	}
}

// ComposeModelTests.reopenedDraftKeepsLinksAndSpaces, the writing half: repeated spaces and a
// link are kept in the HTML.
func TestLinksAndSpacesAreWritten(t *testing.T) {
	html, ok := richHTML([]span{{text: "Se  sidan"}, {text: "här", link: "https://example.org/a"}}, false)
	if !ok || html != `<div>Se &nbsp;sidan<a href="https://example.org/a">här</a></div>` {
		t.Errorf("got %q", html)
	}
	if got := mime.Text(html); got != "Se  sidanhär" {
		t.Errorf("back %q", got)
	}
}

// Text with no formatting goes as text alone, unless HTML is wanted all the same.
func TestPlainTextIsNoHTML(t *testing.T) {
	if html, ok := richHTML([]span{{text: "Hej <Bo>\n\nVi ses"}}, false); ok {
		t.Errorf("plain text went as %q", html)
	}
	html, ok := richHTML([]span{{text: "Hej <Bo> & \"Cy\"\n\nVi ses"}}, true)
	if !ok || html != "<div>Hej &lt;Bo&gt; &amp; &quot;Cy&quot;<br><br>Vi ses</div>" {
		t.Errorf("got %q", html)
	}
	// A link of another scheme is no link.
	if html, ok := richHTML([]span{{text: "x", link: "javascript:alert(1)"}}, false); ok {
		t.Errorf("got %q", html)
	}
}
