// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"strings"
	"testing"
)

// TestAFolderKeepsTheKeywordsItsServerSays: PERMANENTFLAGS with \* keeps any keyword, without it
// only those it lists; a SELECT that says nothing keeps them all (RFC 9051 › 7.1).
func TestAFolderKeepsTheKeywordsItsServerSays(t *testing.T) {
	status := func(lines ...string) FolderStatus {
		t.Helper()
		rs := []response{mustParse(t, "* OK [UIDVALIDITY 7] v")}
		for _, l := range lines {
			rs = append(rs, mustParse(t, l))
		}
		s, err := folderStatus(rs)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := status(`* OK [PERMANENTFLAGS (\Seen \Flagged \*)] Limited`); !s.Keeps("$Junk") || !s.Keeps("$Phishing") {
		t.Fatal(`\* keeps no keyword`)
	}
	if s := status(`* OK [PERMANENTFLAGS (\Seen \Flagged)] Limited`); s.Keeps("$Junk") {
		t.Fatal("a keyword kept that the server does not keep")
	}
	if s := status(`* OK [PERMANENTFLAGS (\Seen $junk)] Limited`); !s.Keeps("$Junk") || s.Keeps("$NotJunk") {
		t.Fatal("a listed keyword, in any case, is kept; another is not")
	}
	if s := status(`* OK [PERMANENTFLAGS ()] None`); s.Keeps("$Junk") {
		t.Fatal("an empty list keeps a keyword")
	}
	if s := status(); !s.Keeps("$Junk") {
		t.Fatal("no PERMANENTFLAGS keeps no keyword")
	}
}

// TestPermanentFlagsAreCapped: a hostile list is read without trouble and kept bounded.
func TestPermanentFlagsAreCapped(t *testing.T) {
	many := strings.Repeat(`$k `, 10000)
	for _, line := range []string{"* OK [PERMANENTFLAGS (" + many + `\*)] x`, `* OK [PERMANENTFLAGS (\Seen] x`, `* OK [PERMANENTFLAGS] x`} {
		s, err := folderStatus([]response{mustParse(t, "* OK [UIDVALIDITY 7] v"), mustParse(t, line)})
		if err != nil {
			t.Fatal(err)
		}
		if len(s.PermanentFlags) > maxPermanentFlags {
			t.Fatalf("%d flags kept", len(s.PermanentFlags))
		}
	}
}
