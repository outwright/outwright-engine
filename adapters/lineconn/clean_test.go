// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func TestCleanStripsCRLFNUL(t *testing.T) {
	if got := Clean("a\r\nb\x00c\nd\re"); got != "abcde" {
		t.Fatalf("got %q", got)
	}
}

func TestXOAuth2(t *testing.T) {
	got, ok := XOAuth2("a@example.org", model.NewSecret("t"))
	want := base64.StdEncoding.EncodeToString([]byte("user=a@example.org\x01auth=Bearer t\x01\x01"))
	if !ok || got.Reveal() != want || fmt.Sprint(got) == want {
		t.Fatalf("got %q %v", got, ok)
	}
	for _, bad := range []string{"", "t\r", "t\x01x", "t\x7f"} {
		if _, ok := XOAuth2("a@example.org", model.NewSecret(bad)); ok {
			t.Errorf("token %q accepted", bad)
		}
	}
	got, ok = XOAuth2("a@exa\x01mple.org\r", model.NewSecret("t"))
	want = base64.StdEncoding.EncodeToString([]byte("user=a@example.org\x01auth=Bearer t\x01\x01"))
	if !ok || got.Reveal() != want {
		t.Fatalf("controls kept in the user: %q", got)
	}
}
