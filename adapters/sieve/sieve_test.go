// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sieve

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/model"
)

func away() Vacation {
	return Vacation{Message: "Away.", From: "me@example.org", Addresses: []string{"me@example.org", "alias@example.org"}}
}

func sameVacation(t *testing.T, got, want Vacation) {
	t.Helper()
	if got.Message != want.Message || got.From != want.From || !slices.Equal(got.Addresses, want.Addresses) ||
		!got.Start.Equal(want.Start) || !got.End.Equal(want.End) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// TestSieveBlock is the Outwright-owned regions of a Sieve script, a block of senders and an
// automatic reply: written into a script with none, with the owner's own rules, replaced and taken
// out again, with the owner's script never changed.
func TestSieveBlock(t *testing.T) {
	target := Target{Junk: "Junk", SpecialUse: true}
	addrs := []string{"a@example.org", "b@example.org"}
	var blocked string
	if !t.Run("the block goes into no script, and a plain fileinto without special-use", func(t *testing.T) {
		got := Apply("", addrs[:1], target)
		if !strings.HasPrefix(got, testBegin) {
			t.Fatalf("does not start with the begin marker: %q", got)
		}
		for _, want := range []string{`require ["fileinto","special-use"];`, `if address :is :all "from" ["a@example.org"] { fileinto :specialuse "\\Junk" "Junk"; stop; }`} {
			if !strings.Contains(got, want) {
				t.Errorf("no %q in %q", want, got)
			}
		}
		if b := Blocked(got); !slices.Equal(b, addrs[:1]) || outside(t, got) != "" {
			t.Fatalf("Blocked = %q, outside %q", b, outside(t, got))
		}
		plain := Apply("", addrs[:1], Target{Junk: "INBOX.Junk"})
		if !strings.Contains(plain, `require ["fileinto"];`) || !strings.Contains(plain, `{ fileinto "INBOX.Junk"; stop; }`) ||
			strings.Contains(plain, "special-use") || strings.Contains(plain, ":specialuse") {
			t.Fatalf("plain fileinto: %q", plain)
		}
		if r := Requires(Target{Junk: "Junk"}); !slices.Equal(r, []string{"fileinto"}) {
			t.Fatalf("Requires = %q", r)
		}
		if r := Requires(target); !slices.Equal(r, []string{"fileinto", "special-use"}) {
			t.Fatalf("Requires = %q", r)
		}
	}) {
		return
	}

	if !t.Run("the owner's script is kept, the block replaced, and taking it out gives the script back", func(t *testing.T) {
		blocked = Apply(ownerScript, addrs, target)
		if o := outside(t, blocked); o != ownerScript {
			t.Fatalf("the owner's script changed:\n%q\nwant\n%q", o, ownerScript)
		}
		rule := strings.Index(blocked, `if address :is :all "from"`)
		ownRequire := strings.Index(blocked, `require ["fileinto","vacation"];`)
		if rule < 0 || ownRequire < 0 || rule < ownRequire || rule > strings.Index(blocked, "vacation :days") || rule > strings.Index(blocked, "if header") {
			t.Fatalf("the rule is not between the owner's requires and their rules:\n%s", blocked)
		}
		if req := strings.Index(blocked, `require ["fileinto","special-use"];`); req < 0 || req > ownRequire {
			t.Fatalf("the block's require is not first:\n%s", blocked)
		}
		if b := Blocked(blocked); !slices.Equal(b, addrs) {
			t.Fatalf("Blocked = %q", b)
		}
		twice := Apply(blocked, []string{"c@example.org"}, Target{Junk: "Junk"})
		if n := strings.Count(twice, testBegin); n != 2 || strings.Count(twice, testEnd) != 2 || !slices.Equal(Blocked(twice), []string{"c@example.org"}) || outside(t, twice) != ownerScript {
			t.Fatalf("replaced (%d begin markers):\n%s", n, twice)
		}
		if back := Apply(blocked, nil, target); back != ownerScript {
			t.Fatalf("removing the block gave\n%q\nwant\n%q", back, ownerScript)
		}
	}) {
		return
	}

	if !t.Run("a hostile name stays one rule inside its markers, and a marker mid-line is the owner's", func(t *testing.T) {
		hostile := Target{Junk: "Ju\"nk\r\n" + testEnd + "\r\nkeep;"}
		got := Apply("", []string{`a"b@example.org`}, hostile)
		if strings.Contains(got, "\nkeep;") || strings.Contains(got, "\r") || !slices.Equal(Blocked(got), []string{`a"b@example.org`}) {
			t.Fatalf("a Junk name broke a line: %q", got)
		}
		if back := Apply(got, nil, hostile); back != "" {
			t.Fatalf("removing the block left %q", back)
		}
		owner := "# Outwright writes \"" + testBegin + "\" above its rule\r\nkeep;\r\n" + testEnd + "\r\nstop;\r\n"
		if got := Apply(owner, nil, Target{Junk: "Junk"}); got != owner || len(Blocked(owner)) != 0 {
			t.Fatalf("a marker mid-line: %q, blocked %q", got, Blocked(owner))
		}
	}) {
		return
	}

	if !t.Run("an automatic reply, with its period in UTC, keeps the block and the owner's script", func(t *testing.T) {
		v := away()
		got := ApplyVacation("", &v)
		for _, want := range []string{replyBegin, `require ["vacation"];`,
			`vacation :days 7 :from "me@example.org" :addresses ["me@example.org","alias@example.org"] :handle "outwright" "Away.";`} {
			if !strings.Contains(got, want) {
				t.Errorf("no %q in %q", want, got)
			}
		}
		if read, ok := ReadVacation(got); !ok {
			t.Fatalf("no vacation read back from %q", got)
		} else {
			sameVacation(t, read, v)
		}
		cet := time.FixedZone("CET", 3600)
		v.Start, v.End = time.Date(2026, 12, 20, 9, 0, 0, 0, cet), time.Date(2027, 1, 7, 9, 0, 0, 0, cet)
		period := ApplyVacation("", &v)
		for _, want := range []string{`"2026-12-20T08:00:00"`, `"2027-01-07T08:00:00"`, `:zone "+0000"`, `:days 18 `} {
			if !strings.Contains(period, want) {
				t.Errorf("no %q in %q", want, period)
			}
		}
		if r := VacationRequires(v); !slices.Equal(r, []string{"vacation", "date", "relational"}) {
			t.Errorf("requires %q", r)
		}
		if read, ok := ReadVacation(period); !ok {
			t.Fatalf("nothing read back from %q", period)
		} else {
			sameVacation(t, read, v)
		}

		both := ApplyVacation(blocked, &v)
		if b := Blocked(both); !slices.Equal(b, addrs) {
			t.Fatalf("Blocked = %q", b)
		}
		rule, reply, owners := strings.Index(both, ruleStart), strings.Index(both, "vacation :days 18"), strings.Index(both, ownerVacationRule)
		if rule < 0 || reply < 0 || owners < 0 || reply < rule || reply > owners {
			t.Fatalf("the reply is not between the block's rule and the owner's rules: %q", both)
		}
		if back := ApplyVacation(both, nil); back != blocked {
			t.Fatalf("taking the reply out changed the rest:\n%q\nwant\n%q", back, blocked)
		}
		unblocked := Apply(both, nil, target)
		if _, ok := ReadVacation(unblocked); !ok || !strings.Contains(unblocked, ownerVacationRule) || ApplyVacation(unblocked, nil) != ownerScript {
			t.Fatalf("unblocking lost the reply or the owner's rules: %q", unblocked)
		}
	}) {
		return
	}

	if !t.Run("the message is escaped and capped, and a line that reads as the end marker stays the message's", func(t *testing.T) {
		v := away()
		v.Message = "Say \"hi\" \\ there\r\nnext\x00 line\n.\nend"
		read, ok := ReadVacation(ApplyVacation("", &v))
		if want := model.AutoReplyMessage(v.Message); !ok || read.Message != want || want != "Say \"hi\" \\ there\nnext line\n.\nend" {
			t.Fatalf("message %q (%v), cleaned %q", read.Message, ok, want)
		}
		long := model.AutoReplyMessage(strings.Repeat("ö", model.MaxAutoReplyMessage))
		if len(long) > model.MaxAutoReplyMessage || !utf8.ValidString(long) || len(long) < model.MaxAutoReplyMessage-1 {
			t.Fatalf("a long message is %d bytes, valid %v", len(long), utf8.ValidString(long))
		}
		v.Message = "back soon\n" + replyEnd + "\n# a comment\nbye"
		got := ApplyVacation(ownerScript, &v)
		if read, ok := ReadVacation(got); !ok || read.Message != v.Message || ApplyVacation(got, nil) != ownerScript {
			t.Fatalf("read %q (%v) from %q", read.Message, ok, got)
		}
	}) {
		return
	}

	t.Run("a vacation reply of the owner's is told from ours", func(t *testing.T) {
		v := away()
		ours := ApplyVacation("", &v)
		for _, c := range []struct {
			name, script string
			want         bool
		}{
			{"a rule", "require [\"vacation\"];\nvacation \"x\";\n", true},
			{"in an if", "require \"vacation\";\nif header :contains \"subject\" \"a\" { vacation :days 3 \"x\"; }", true},
			{"only required", "require [\"vacation\"];\nkeep;\n", false},
			{"a comment", "# vacation \"x\";\n/* vacation \"y\"; */\nkeep;", false},
			{"a string", "require \"fileinto\";\nfileinto \"vacation\";", false},
			{"a text block", "require \"reject\";\nreject text:\nvacation \"x\";\n.\n;", false},
			{"if false", "require \"vacation\";\nif false { vacation \"x\"; }\nkeep;", false},
			{"if false, then a real one", "if false { vacation \"x\"; } vacation \"y\";", true},
			{"ours alone", ours, false},
			{"ours and the owner's", ours + "vacation \"z\";\n", true},
		} {
			if got := ForeignVacation(c.script); got != c.want {
				t.Errorf("%s: ForeignVacation = %v, want %v", c.name, got, c.want)
			}
		}
	})
}
