// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// The tests of Tests/OutwrightIMAPTests/DovecotLimitsTests.swift: the client within Dovecot's
// limits, command lines under 64 kB however many messages a command names, and what the server
// offers only once signed in read after the sign-in.

// scattered is every other UID up to 40 000: as one set, a line far past 64 kB.
func scattered() []uint32 {
	var out []uint32
	for uid := uint32(1); uid <= 40_000; uid += 2 {
		out = append(out, uid)
	}
	return out
}

func TestCommandsOnThousandsOfScatteredMessagesStayUnderTheLineLimit(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Archive", `\Archive`)
	s.KeepDovecotLimits(0, 0)
	c := inbox(t, s)
	uids := scattered()
	if err := c.SetFlags(bg, []string{`\Seen`}, uids, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Flags(bg, uids); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PresentUIDs(bg, uids); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Move(bg, uids, "Archive"); err != nil {
		t.Fatal(err)
	}
	if err := c.Expunge(bg, uids); err != nil {
		t.Fatal(err)
	}
}

func TestALineOverTheLimitIsRefused(t *testing.T) {
	// The fake's own check: what the test above stays under is a real limit.
	s := imapserver.Start(t, imapserver.Options{})
	s.KeepDovecotLimits(0, 1_000)
	c := inbox(t, s)
	if _, err := c.PresentUIDs(bg, scattered()); err == nil {
		t.Fatal("a line over the limit was taken")
	}
}

func TestWhatTheServerOffersOnlyOnceSignedInIsUsed(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Archive", `\Archive`)
	s.KeepDovecotLimits(0, 0)
	c := connected(t, s)
	if c.Capabilities()["MOVE"] {
		t.Fatal("MOVE before signing in")
	}
	if err := c.Login(bg, imapserver.User, secret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	if !c.Capabilities()["MOVE"] {
		t.Fatal("no MOVE once signed in")
	}
	uid := s.Deliver(message("Moved"), "INBOX")
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Move(bg, []uint32{uid}, "Archive"); err != nil {
		t.Fatal(err)
	}
	moved := false
	for _, line := range s.ServedCommands() {
		moved = moved || strings.Contains(strings.ToUpper(line), "UID MOVE")
	}
	if !moved {
		t.Fatalf("served %q", s.ServedCommands())
	}
}

func TestASignInPastTheConnectionLimitIsRefused(t *testing.T) {
	// The fake's own check, for the sync's test that the app stays under it.
	s := imapserver.Start(t, imapserver.Options{})
	s.KeepDovecotLimits(2, 0)
	for range 2 {
		signedIn(t, s)
	}
	third, err := Connect(bg, endpointOf(s, lineconn.PlainLoopbackOnly), lineconn.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer third.Logout(bg)
	if err := third.Login(bg, imapserver.User, secret(imapserver.Password)); err == nil {
		t.Fatal("a third sign-in was taken")
	}
	if s.PeakSignedIn() != 2 || s.LimitRefusals() != 1 {
		t.Fatalf("peak %d, refusals %d", s.PeakSignedIn(), s.LimitRefusals())
	}
}
