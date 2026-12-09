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
			OccurrenceCancels(c, guests, itipNow)
			Cancel(c, guests, choice&32 != 0, itipNow)
		}
	})
}
