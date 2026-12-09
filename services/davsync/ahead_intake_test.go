// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/services/mail"
)

// deepInvitation is an invitation whose calendar part sits nine multiparts deep: deeper than the
// fake server describes a message's structure, so its sync does not know it for an invitation and
// only its body, fetched ahead, says so. Padded past the sample a sync takes of its text, so it
// does not come whole with its summary.
func deepInvitation(ics, date string) []byte {
	lines := []string{"From: Org <org@example.org>", "To: jk@example.org", "Subject: Invitation: Planning", "Date: " + date,
		"Message-ID: <deep-" + date + "@example.org>", "MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b0"`, ""}
	const depth = 9
	for i := 1; i < depth; i++ {
		lines = append(lines, "--b"+string(rune('0'+i-1)), `Content-Type: multipart/mixed; boundary="b`+string(rune('0'+i))+`"`, "")
	}
	lines = append(lines, "--b"+string(rune('0'+depth-1)), "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b"+string(rune('0'+depth-1)), "Content-Type: text/calendar; charset=utf-8; method=REQUEST", "", ics)
	for i := depth - 1; i >= 0; i-- {
		lines = append(lines, "--b"+string(rune('0'+i))+"--")
	}
	lines = append(lines, "")
	return []byte(strings.Join(lines, "\r\n") + strings.Repeat("\r\n", 2100))
}

// An invitation that only its body, fetched ahead, shows for one reaches the calendar, and the
// account's turn is free again: fetching ahead hands it to the intake outside its own turn.
func TestAnInvitationFetchedAheadReachesTheCalendarWithoutHoldingTheAccount(t *testing.T) {
	h := newHarness(t)
	h.caldav.AddCalendar("Work", davserver.Calendar{})
	// A slow server: fetching ahead's clock moves on a second at every look, so each body comes
	// past a group's time and is written, and the invitation handed on, while the set is still
	// being received.
	var seconds atomic.Int64
	c := h.coordinator(h.service(), func(cfg *mail.CoordinatorConfig) {
		cfg.AheadClock = func() time.Time { return time.Unix(seconds.Add(1), 0) }
	})
	h.imap.Deliver(deepInvitation(invite(0, 24, "20261101T080000Z"), "Thu, 05 Nov 2026 10:00:00 +0000"), "INBOX")
	c.RefreshAll(h.ctx)
	if all := h.all(); len(all) != 0 {
		t.Fatalf("the sync knew the invitation by its structure: %v", all)
	}
	h.start(c)
	wait.Until(t, "the invitation fetched ahead never reached the calendar", func() bool { return len(h.all()) == 1 })
	// The account's turn is free: nothing holds it once fetching ahead is done.
	l := h.locks.For(h.account.ID)
	if err := l.Acquire(wait.Context(t)); err != nil {
		t.Fatalf("the account's turn is still held: %v", err)
	}
	l.Release()
}
