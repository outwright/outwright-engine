// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package sieve

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

func FuzzBlocked(f *testing.F) {
	f.Add(Apply(ownerScript, []string{"a@example.org"}, Target{Junk: "Junk", SpecialUse: true}))
	f.Add(testBegin + "\nif address :is :all \"from\" [\"a\\")
	f.Add(testEnd + "\n" + testBegin)
	f.Fuzz(func(t *testing.T, script string) {
		_ = Blocked(script)
	})
}

func FuzzApply(f *testing.F) {
	f.Add(ownerScript, "a@example.org b@example.org", true)
	f.Add("require \"fileinto\"", "a@example.org", false)
	f.Add("require [\"a\", text:\r\nx\r\n.\r\n]; /* c */ # d\nkeep;", "", true)
	f.Add(testBegin+"\n"+testEnd+"\nrequire \"x\";"+testBegin, "a@example.org", false)
	f.Fuzz(func(t *testing.T, script, list string, specialUse bool) {
		var addrs []string
		for _, a := range strings.Fields(list) {
			if valid(a) {
				addrs = append(addrs, a)
			}
		}
		got := Apply(script, addrs, Target{Junk: "Junk", SpecialUse: specialUse})
		if b := Blocked(got); !slices.Equal(b, addrs) {
			t.Fatalf("Blocked(Apply(%q, %q)) = %q", script, addrs, b)
		}
	})
}

// valid is an address as the engine lets one reach Apply: printable ASCII, no quote, backslash or
// marker text.
func valid(a string) bool {
	if a == "" || len(a) > 254 || !strings.Contains(a, "@") || strings.Contains(a, "Outwright") {
		return false
	}
	for _, r := range a {
		if r <= ' ' || r >= 0x7f || r == '"' || r == '\\' || r == '#' || r == '[' || r == ']' || r == ',' {
			return false
		}
	}
	return true
}

func FuzzApplyVacation(f *testing.F) {
	f.Add(ownerScript, "Away.\nBack Monday", int64(0), int64(0))
	f.Add(Apply(ownerScript, []string{"a@example.org"}, Target{Junk: "Junk"}), "\"\\\r\n.\x00", int64(1798790400), int64(1799827200))
	f.Add(replyBegin+"\nvacation \""+"\n"+replyEnd, "x", int64(-1), int64(5))
	f.Fuzz(func(t *testing.T, script, message string, start, end int64) {
		v := Vacation{Message: message, From: "me@example.org", Addresses: []string{"me@example.org"}}
		if start > 0 && end > start && end < 1<<34 {
			v.Start, v.End = time.Unix(start, 0).UTC(), time.Unix(end, 0).UTC()
		}
		got, ok := ReadVacation(ApplyVacation(script, &v))
		if !ok {
			t.Fatalf("nothing read back from %q", ApplyVacation(script, &v))
		}
		if got.Message != model.AutoReplyMessage(message) || !got.Start.Equal(v.Start) || !got.End.Equal(v.End) {
			t.Fatalf("read %+v from %+v", got, v)
		}
		_ = ApplyVacation(script, nil)
	})
}

func FuzzForeignVacation(f *testing.F) {
	f.Add(ownerScript)
	f.Add("if false { if false { vacation \"x\"; } }")
	f.Add("require \"vacation\"; vacation text:\nx\n")
	f.Fuzz(func(t *testing.T, script string) {
		_ = ForeignVacation(script)
		_, _ = ReadVacation(script)
	})
}
