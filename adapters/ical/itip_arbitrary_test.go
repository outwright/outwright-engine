// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// The tests of Tests/OutwrightDAVTests/ITIPFuzzTests.swift, and the fuzz target FuzzITIP, which
// they seed.

func itipSeeds(t testing.TB) [][]byte {
	return [][]byte{
		outlook(t, nil), outlook(t, map[string]string{"METHOD": "CANCEL", "SEQUENCE": "3"}), google(t, "REQUEST"),
		google(t, "ADD"), stalwart(t), replyFrom(t, "bo@example.org", false), googleCancel(t, "20261117T080000Z"),
	}
}

var itipMethods = []string{"", "REQUEST", "ADD", "CANCEL", "REPLY", "COUNTER", "DECLINECOUNTER", "PUBLISH", "request"}

func mutateITIP(rng *rand.Rand, seed []byte) []byte {
	b := bytes.Clone(seed)
	switch rng.IntN(4) {
	case 0:
		for range 1 + rng.IntN(16) {
			if len(b) > 0 {
				b[rng.IntN(len(b))] = byte(rng.IntN(256))
			}
		}
	case 1:
		b = b[:rng.IntN(len(b)+1)]
	case 2:
		// A line dropped or doubled.
		lines := bytes.Split(b, []byte("\r\n"))
		i := rng.IntN(len(lines))
		if rng.IntN(2) == 0 {
			lines = slices.Delete(lines, i, i+1)
		} else {
			lines = slices.Insert(lines, i, lines[i])
		}
		b = bytes.Join(lines, []byte("\r\n"))
	default:
		// Random bytes spliced in.
		at := rng.IntN(len(b) + 1)
		extra := make([]byte, 1+rng.IntN(40))
		for i := range extra {
			extra[i] = byte(rng.IntN(256))
		}
		b = slices.Insert(b, at, extra...)
	}
	return b
}

func TestReadingITIPNeverFailsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(5546, 0))
	seeds := itipSeeds(t)
	for round := range 10_000 {
		var data []byte
		if round%2 == 0 {
			data = make([]byte, rng.IntN(2049))
			for i := range data {
				data[i] = byte(rng.IntN(256))
			}
		} else {
			data = mutateITIP(rng, seeds[round%len(seeds)])
		}
		m, ok := ReadITIP(data, itipMethods[round%len(itipMethods)])
		if !ok {
			continue
		}
		if m.UID == "" || m.Sequence < 0 {
			t.Errorf("read %+v", m)
		}
		SenderMayApply(m, organizerAt)
	}
}

var itipNow = time.Unix(1_793_000_000, 0)

// checkApplying applies a message to a stored copy, answers it and replies, and holds what each
// step always is.
func checkApplying(t *testing.T, incoming, stored []byte, asWritten bool, recurrence *Property, answer string) bool {
	m, ok := ReadITIP(incoming, "REQUEST")
	if !ok {
		return false
	}
	// The stored copy: as the app writes one, or any calendar that reads.
	var base *Component
	if asWritten {
		if s, ok := ReadITIP(stored, "REQUEST"); ok {
			base = ptrTo(Applying(s, nil, Own{me}))
		}
	} else if c, err := Read(stored); err == nil {
		base = &c
	}
	result := Applying(m, base, Own{me})
	if has(result, "METHOD") {
		t.Error("a stored copy with METHOD")
	}
	IsNewer(m, result)
	answered := SettingPartstat(answer, result, Own{me}, recurrence)
	SettingScheduleAgentClient(answered)
	KeepingOwn(answered, result, Own{me})
	if reply, ok := Reply(answered, me, answer, recurrence, itipNow, answer); ok {
		// One VEVENT for an occurrence; for the series, one more per override.
		overrides := 0
		for _, e := range vevents(answered) {
			if has(e, "RECURRENCE-ID") {
				overrides++
			}
		}
		count := len(vevents(reply))
		if (recurrence == nil && (count < 1 || count > 1+overrides)) || (recurrence != nil && count != 1) {
			t.Errorf("%d events in the reply", count)
		}
		for _, e := range vevents(reply) {
			if len(e.All("ATTENDEE")) != 1 {
				t.Error("a reply with other attendees")
			}
		}
		Write(reply)
	}
	Write(answered)
	return true
}

func TestApplyingThenSettingThePartstatNeverFails(t *testing.T) {
	rng := rand.New(rand.NewPCG(6638, 0))
	seeds := itipSeeds(t)
	answers := []string{"ACCEPTED", "TENTATIVE", "DECLINED", "", "x\r\ny"}
	applied := 0
	for round := range 2_000 {
		incoming := mutateITIP(rng, seeds[round%len(seeds)])
		stored := mutateITIP(rng, seeds[rng.IntN(len(seeds))])
		var recurrence *Property
		if rng.IntN(2) == 0 {
			v := "20261117T080000Z"
			if rng.IntN(2) == 0 {
				v = "junk"
			}
			recurrence = ptrTo(NewProperty("RECURRENCE-ID", v))
		}
		if checkApplying(t, incoming, stored, round%2 == 0, recurrence, answers[round%len(answers)]) {
			applied++
		}
	}
	if applied <= 100 {
		t.Errorf("only %d applied", applied)
	}
}
