// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import "testing"

// The tests of Tests/OutwrightIMAPTests/ModifiedUTF7Tests.swift.

func TestDecodesSwedishFolderNames(t *testing.T) {
	for in, want := range map[string]string{"Skr&AOQ-ppost": "Skräppost", "Borttaget": "Borttaget", "A&-B": "A&B"} {
		if got, ok := DecodeUTF7(in); !ok || got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
	if got := EncodeUTF7("Skräppost"); got != "Skr&AOQ-ppost" {
		t.Errorf("encode %q", got)
	}
	for _, name := range []string{"Skräppost", "Ärenden/Över", "日本語", "A&B", "Tom 😀 mapp", "plain"} {
		if got, ok := DecodeUTF7(EncodeUTF7(name)); !ok || got != name {
			t.Errorf("%s round trip: %q", name, got)
		}
	}
}

func TestRejectsMalformedSequences(t *testing.T) {
	for _, in := range []string{"Bad&AOQ", "Bad&!!!-", "Rawä"} {
		if _, ok := DecodeUTF7(in); ok {
			t.Errorf("%q decoded", in)
		}
	}
}
