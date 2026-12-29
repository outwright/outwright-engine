// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package ical

import (
	"testing"
)

// FuzzITIP reads an invitation, applies it over another, answers it and replies: never a
// failure, and every step within its bounds.
func FuzzITIP(f *testing.F) {
	seeds := itipSeeds(f)
	for i, s := range seeds {
		f.Add(s, seeds[(i+1)%len(seeds)], uint8(i))
	}
	f.Fuzz(func(t *testing.T, incoming, stored []byte, choice uint8) {
		for _, method := range itipMethods {
			if m, ok := ReadITIP(incoming, method); ok {
				SenderMayApply(m, organizerAt)
				Stamp(m)
				ProposalOf(m)
				if IsForward(m, "bo@example.org") {
					if _, ok := ReadITIP(Write(Inviting(m, "cy@example.org").Calendar), method); !ok {
						t.Error("an invited forward does not read")
					}
				}
			}
		}
		var recurrence *Property
		if choice&1 != 0 {
			recurrence = ptrTo(NewProperty("RECURRENCE-ID", "20261117T080000Z"))
		}
		answers := []string{"ACCEPTED", "DECLINED", "", "x\r\ny"}
		checkApplying(t, incoming, stored, choice&2 != 0, recurrence, answers[int(choice>>2)%len(answers)])
		if c, err := Read(incoming); err == nil {
			guests := MailedAttendees(c, Own{me}, choice&16 != 0)
			Requests(c, guests, itipNow)
			var before *Component
			if b, err := Read(stored); err == nil && choice&64 != 0 {
				before = &b
			}
			OccurrenceCancels(c, before, guests, itipNow)
			Cancel(c, guests, choice&32 != 0, itipNow)
			checkCounters(t, c, recurrence)
		}
	})
}

// checkCounters builds a COUNTER, a DECLINECOUNTER and a forward from calendar: each that is built
// reads back as its method.
func checkCounters(t *testing.T, calendar Component, recurrence *Property) {
	start, end := NewProperty("DTSTART", "20261110T130000Z"), NewProperty("DTEND", "20261110T140000Z")
	if c, ok := Counter(calendar, me, "TENTATIVE", recurrence, start, end, "note\r\n", itipNow); ok {
		if m, ok := ReadITIP(Write(c), ""); ok && m.Method != MethodCounter {
			t.Errorf("counter read as %s", m.Method)
		}
	}
	if c, ok := DeclineCounter(calendar, "bo@example.org", recurrence, itipNow); ok {
		if m, ok := ReadITIP(Write(c), ""); ok && m.Method != MethodDeclineCounter {
			t.Errorf("decline read as %s", m.Method)
		}
	}
	if c, ok := Forwarded(calendar); ok {
		if m, ok := ReadITIP(Write(c), ""); ok && m.Method != MethodRequest {
			t.Errorf("forward read as %s", m.Method)
		}
	}
}
