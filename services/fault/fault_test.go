// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fault_test

import (
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/services/fault"
)

func TestReporterTellsEachKindOncePerHour(t *testing.T) {
	type told1 struct{ Kind, Detail string }
	var told []told1
	appHere := true
	now := time.Unix(1_000_000, 0)
	r := fault.New(fault.Config{Told: func(k, d string) bool { told = append(told, told1{k, d}); return appHere }, Now: func() time.Time { return now }})

	r.Report("a.b", "status 503")
	r.Report("a.b", "status 502")
	if len(told) != 1 || told[0].Kind != "a.b" || told[0].Detail != "status 503" {
		t.Fatalf("the first of a kind is told, its repeat is not: %+v", told)
	}
	r.Report("c.d", "x")
	if len(told) != 2 {
		t.Fatalf("another kind is told: %+v", told)
	}
	now = now.Add(fault.Every - time.Second)
	r.Report("a.b", "again")
	if len(told) != 2 {
		t.Fatalf("a kind inside the hour is quiet: %+v", told)
	}
	now = now.Add(time.Second)
	r.Report("a.b", "after the hour")
	if len(told) != 3 || told[2].Detail != "after the hour" {
		t.Fatalf("a kind after the hour is told again: %+v", told)
	}
	r.Report("e.f", strings.Repeat("å", 2000)+"\nline")
	if got := told[3].Detail; len(got) > fault.MaxDetail || strings.ContainsAny(got, "\n") {
		t.Fatalf("detail is capped and on one line: %d", len(got))
	}
	r.Report("", "no kind")
	if len(told) != 4 {
		t.Fatalf("a fault without a kind is not told: %+v", told)
	}

	// A fault no app received is not told in the hour's name: it is held, the latest of its kind,
	// and goes to the next app that connects, whose receiving it starts the hour.
	told, appHere = nil, false
	now = now.Add(fault.Every)
	r.Report("g.h", "night, first")
	r.Report("g.h", "night, second")
	r.Report("i.j", "night")
	appHere = true
	told = nil
	r.Connected()
	if len(told) != 2 {
		t.Fatalf("each held kind is told to the app that connects, once: %+v", told)
	}
	for _, f := range told {
		if f.Kind == "g.h" && f.Detail != "night, second" {
			t.Fatalf("the latest of a held kind is the one told: %+v", f)
		}
	}
	told = nil
	r.Connected()
	r.Report("g.h", "again")
	if len(told) != 0 {
		t.Fatalf("a held fault told is not held again, and its hour has begun: %+v", told)
	}
	appHere = false
	now = now.Add(fault.Every)
	r.Report("k.l", "held")
	r.Connected() // an app that opted in too late to receive it, say
	told = nil
	appHere = true
	r.Connected()
	if len(told) != 1 || told[0].Kind != "k.l" {
		t.Fatalf("a fault still unreceived stays held: %+v", told)
	}

	var none *fault.Reporter
	none.Report("a.b", "nobody") // a nil Reporter does nothing
}
