// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// The tests of Tests/OutwrightIMAPTests/ScriptedServerTests.swift but for IDLE and QRESYNC
// (idle_test.go, resync_test.go): servers that answer by a script.

const ready = "* OK [CAPABILITY IMAP4rev1] Ready"

func TestLiteralMarkInStatusTextIsNotRead(t *testing.T) {
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1] Ready {5}"}, func(tag, line string) []string {
		if strings.Contains(line, "LOGIN") {
			return []string{tag + " OK [CAPABILITY IMAP4rev1] Welcome {3}"}
		}
		return []string{"* OK [ALERT] mind {9}", tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if folders, err := c.ListFolders(bg); err != nil || len(folders) != 0 {
		t.Fatalf("folders %v, %v", folders, err)
	}
}

// A server that drips its greeting a byte at a time keeps every read alive, and is cut off by the
// budget a whole response has: here it has run out as the greeting starts, and the reads alone
// would wait past the test's limit.
func TestDrippingServerTimesOut(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		for _, b := range []byte("* OK this greeting never ends " + strings.Repeat(".", 200)) {
			if c.Write([]byte{b}) != nil {
				return
			}
		}
		// The greeting never ends: the server waits until the client lets go.
		_, _ = c.ReadLine()
	})
	tm := defaultTiming()
	tm.perRead, tm.response = 2*wait.Limit, time.Nanosecond
	var err error
	wait.Returns(t, "the connect to a dripping server", func() {
		_, err = connectWith(bg, lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{}, tm)
	})
	if kindOf(err) != KindNet || !errors.Is(err, lineconn.ErrTimeout) {
		t.Fatalf("got %v", err)
	}
}

func TestProtocolViolationBreaksTheClient(t *testing.T) {
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		if strings.Contains(line, "SELECT") {
			return []string{")))"}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if _, err := c.Select(bg, "INBOX"); kindOf(err) != KindProtocolViolation {
		t.Fatalf("got %v", err)
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

func TestResponsesForOneCommandAreCappedInTotal(t *testing.T) {
	filler := "* OK " + strings.Repeat("x", 1_000_000)
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		if strings.Contains(line, "SEARCH") {
			return append(slices.Repeat([]string{filler}, 12), tag+" OK done")
		}
		return []string{tag + " OK done"}
	})
	tm := defaultTiming()
	tm.perRead, tm.response, tm.commandTotal = 2*wait.Limit, 2*wait.Limit, 8<<20
	c := scriptedClient(t, e, tm)
	if _, err := c.UIDsSince(bg, time.Time{}); kindOf(err) != KindProtocolViolation {
		t.Fatalf("got %v", err)
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

func TestSelectTellsAMissingFolderFromOtherRefusals(t *testing.T) {
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		switch {
		case strings.Contains(line, `SELECT "Locked"`):
			return []string{tag + " NO Mailbox is locked"}
		case strings.Contains(line, "SELECT"):
			return []string{tag + " NO [NONEXISTENT] Unknown mailbox"}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if _, err := c.Select(bg, "Locked"); !is(err, KindNo, "Mailbox is locked") {
		t.Fatalf("locked: %v", err)
	}
	if _, err := c.Select(bg, "Gone"); !is(err, KindFolderMissing, "Gone") {
		t.Fatalf("gone: %v", err)
	}
}

func TestUnsolicitedVanishedDuringAMoveIsHarmless(t *testing.T) {
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 MOVE UIDPLUS ENABLE QRESYNC CONDSTORE] Ready"}, func(tag, line string) []string {
		switch {
		case strings.Contains(line, "ENABLE"):
			return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
		case strings.Contains(line, "SELECT"):
			return []string{"* 3 EXISTS", "* OK [UIDVALIDITY 1] v", "* OK [HIGHESTMODSEQ 40] m", tag + " OK selected"}
		case strings.Contains(line, "MOVE"):
			return []string{"* OK [COPYUID 2 7 101] moved", "* VANISHED 7", "* 3 FETCH (UID 9 MODSEQ (12))", tag + " OK moved"}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	if moved, err := c.Move(bg, []uint32{7}, "Archive"); err != nil || !maps.Equal(moved, map[uint32]uint32{7: 101}) {
		t.Fatalf("moved %v, %v", moved, err)
	}
}

func TestNoEnableWithoutTheEnableCapability(t *testing.T) {
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 CONDSTORE] Ready"}, func(tag, line string) []string {
		// A server that would take ENABLE if sent: the client must not send it unoffered.
		if strings.Contains(line, "ENABLE") {
			return []string{"* ENABLED CONDSTORE", tag + " OK enabled"}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if c.ResyncMode() != ResyncNone {
		t.Fatalf("resync %v", c.ResyncMode())
	}
	if folders, err := c.ListFolders(bg); err != nil || len(folders) != 0 {
		t.Fatalf("folders %v, %v", folders, err)
	}
}

// A mail can nest its parts deeper than any limit the parser keeps, and name many parts in
// literals: its summary still comes, and so do the others fetched with it.
func TestAMessageWithAHugeBodyStructureDoesNotStopTheList(t *testing.T) {
	leaf := `("text" "plain" NIL NIL NIL "7bit" 1 1)`
	deep := strings.Repeat("(", 60) + leaf + strings.Repeat(` "mixed")`, 60)
	wide := "(" + strings.Repeat("(\"text\" \"plain\" (\"name\" {3}\r\nabc) NIL NIL \"7bit\" 1 1)", 200) + ` "mixed")`
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		if !strings.Contains(line, "UID FETCH") {
			return []string{tag + " OK done"}
		}
		return []string{
			`* 1 FETCH (UID 1 FLAGS () RFC822.SIZE 1 BODYSTRUCTURE ` + deep + ` BODY[HEADER] "Subject: a")`,
			`* 2 FETCH (UID 2 FLAGS () RFC822.SIZE 1 BODYSTRUCTURE ` + wide + ` BODY[HEADER] "Subject: b")`,
			`* 3 FETCH (UID 3 FLAGS () RFC822.SIZE 1 BODYSTRUCTURE ` + leaf + ` BODY[HEADER] "Subject: c")`,
			tag + " OK fetched",
		}
	})
	c := scriptedClient(t, e, quick())
	summaries, err := c.Summaries(bg, []uint32{1, 2, 3})
	if err != nil {
		t.Fatal(err)
	}
	var got []uint32
	for _, s := range summaries {
		got = append(got, s.UID)
	}
	if !slices.Equal(got, []uint32{1, 2, 3}) {
		t.Fatalf("summaries of %v", got)
	}
}
