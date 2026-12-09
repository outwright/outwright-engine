// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"
)

// Zones: an IANA id, a Windows name (CLDR's table) or a VTIMEZONE, and wall times on their clocks.

// customZone is Europe/Stockholm's rules as a VTIMEZONE would give them.
func customZone() ZoneRules {
	october, _ := ParseRule("FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU")
	march, _ := ParseRule("FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU")
	return ZoneRules{Observances: []Observance{
		{IsDaylight: false, Start: calWall(1970, 10, 25, 3), OffsetFrom: 7200, OffsetTo: 3600, Rule: &october},
		{IsDaylight: true, Start: calWall(1970, 3, 29, 2), OffsetFrom: 3600, OffsetTo: 7200, Rule: &march},
	}}
}

// An instant in a VTIMEZONE-only zone expands the zone's rules around the time's own year only.
func TestInstantsInAnOwnZoneAreQuick(t *testing.T) {
	zones := map[string]ZoneRules{"Own": customZone()}
	var found []time.Time
	linear := 0
	counts := steps(t, func() {
		for i := range 200 {
			year := 2026 + i%20
			if at, ok := Zoned(calWall(year, 7, 1, 12), "Own").Instant(time.UTC, zones); ok {
				found = append(found, at)
			}
			// One pass is each observance's yearly rule over the years around the time's own, from
			// the one before the first it needs, each year costing itself and its days, and the
			// year past them that ends it.
			for range customZone().Observances {
				linear++
				for y := year - 2; y <= year+1; y++ {
					linear += 1 + daysInYear(y)
				}
			}
		}
	})
	atMostOnePass(t, counts, "expand", linear)
	// Summer: two hours ahead of UTC.
	if len(found) != 200 || !found[0].Equal(calInstantIn(time.UTC, 2026, 7, 1, 10)) {
		t.Errorf("found %d, first %v", len(found), found)
	}
}

func TestAnIANAIdIsUsed(t *testing.T) {
	if got := ResolveZone("Europe/Stockholm", nil); got != (ResolvedZone{Kind: ZoneIANA, IANA: "Europe/Stockholm"}) {
		t.Errorf("got %+v", got)
	}
}

func TestAWindowsZoneNameResolves(t *testing.T) {
	if got := ResolveZone("W. Europe Standard Time", nil); got != (ResolvedZone{Kind: ZoneIANA, IANA: "Europe/Berlin"}) {
		t.Errorf("got %+v", got)
	}
}

func TestVTIMEZONERulesAreUsedForAnUnknownID(t *testing.T) {
	custom := customZone()
	got := ResolveZone("Custom Central", map[string]ZoneRules{"Custom Central": custom})
	if got.Kind != ZoneRulesKind || got.Rules == nil || !reflect.DeepEqual(*got.Rules, custom) {
		t.Errorf("got %+v", got)
	}
}

func TestAnUnknownZoneIsFloating(t *testing.T) {
	for _, name := range []string{"Nowhere/Atlantis", "", "Local", "../etc/passwd"} {
		if got := ResolveZone(name, nil); got.Kind != ZoneFloating {
			t.Errorf("%q: %+v", name, got)
		}
	}
}

func TestAZonedTimeUsesTheGivenVTIMEZONE(t *testing.T) {
	at, ok := Zoned(calWall(2026, 7, 1, 9), "Custom Central").Instant(calNewYork, map[string]ZoneRules{"Custom Central": customZone()})
	if !ok || !at.Equal(calInstantIn(time.UTC, 2026, 7, 1, 7)) {
		t.Errorf("got %v", at)
	}
}

func TestHugeObservanceOffsetsAreClamped(t *testing.T) {
	data := fmt.Appendf(nil, `{"observances": [{"isDaylight": false, "start": {"year": 1970, "month": 1, "day": 1},
		"offsetFrom": %d, "offsetTo": %d, "rdates": []}]}`, math.MaxInt, math.MinInt)
	var rules ZoneRules
	if err := json.Unmarshal(data, &rules); err != nil {
		t.Fatal(err)
	}
	zones := map[string]ZoneRules{"Hostile": rules}
	// TZOFFSETTO is clamped to -18 hours.
	at, ok := Zoned(calWall(2026, 6, 1, 9), "Hostile").Instant(calStockholm, zones)
	if !ok || !at.Equal(calInstantIn(time.UTC, 2026, 6, 2, 3)) {
		t.Errorf("got %v", at)
	}
	s := calSeries(ptr(calHour(calWall(2026, 6, 1, 9), "Hostile", "")), "FREQ=DAILY")
	s.Zones = zones
	if found := expandIn(s, calInstant(2026, 6, 1), calInstant(2026, 7, 1)); len(found) == 0 {
		t.Error("nothing found")
	}
}

func TestAVTIMEZONEGapMovesForward(t *testing.T) {
	s := calSeries(ptr(calHour(calWall(2026, 3, 29, 2, 30), "Custom Central", "")), "")
	s.Zones = map[string]ZoneRules{"Custom Central": customZone()}
	found := Occurrences(s, calInstant(2026, 3, 1), calInstant(2026, 4, 1), calNewYork)
	if !sameInstants(starts(found), []time.Time{calInstantIn(time.UTC, 2026, 3, 29, 1, 30)}) {
		t.Errorf("got %v", starts(found))
	}
}

func TestVTIMEZONERulesPlaceTheEvent(t *testing.T) {
	zones := map[string]ZoneRules{"Custom Central": customZone()}
	winter := calSeries(ptr(calHour(calWall(2026, 1, 15, 9), "Custom Central", "")), "")
	winter.Zones = zones
	summer := calSeries(ptr(calHour(calWall(2026, 7, 1, 9), "Custom Central", "")), "")
	summer.Zones = zones
	from, to := calInstant(2026, 1, 1), calInstant(2027, 1, 1)
	if got := starts(Occurrences(winter, from, to, calNewYork)); !sameInstants(got, []time.Time{calInstantIn(time.UTC, 2026, 1, 15, 8)}) {
		t.Errorf("winter %v", got)
	}
	if got := starts(Occurrences(summer, from, to, calNewYork)); !sameInstants(got, []time.Time{calInstantIn(time.UTC, 2026, 7, 1, 7)}) {
		t.Errorf("summer %v", got)
	}
}

// A zone goes out under the Windows name CLDR gives its territory, as Outlook names it.
func TestWindowsNamesFollowTheTerritory(t *testing.T) {
	for iana, want := range map[string]string{
		"Europe/Stockholm": "W. Europe Standard Time", "Europe/Budapest": "Central Europe Standard Time",
		"America/Detroit": "Eastern Standard Time", "Europe/Berlin": "W. Europe Standard Time",
	} {
		if got, ok := WindowsName(iana); !ok || got != want {
			t.Errorf("%s: %q", iana, got)
		}
	}
}

// A zone CLDR doesn't list still gets the name of a zone with the same clock, quickly: each
// lookup samples that zone's clock once, the table's clocks sampled once for all of them.
func TestAnUnlistedZoneGetsAMatchingClockQuickly(t *testing.T) {
	windowsClocks()
	weeks := len(sampleOffsets(time.UTC))
	counts := steps(t, func() {
		for range 50 {
			if _, ok := WindowsName("America/Nuuk"); !ok {
				t.Fatal("no name for America/Nuuk")
			}
		}
	})
	atMostOnePass(t, counts, "sample", 50*weeks)
	if _, ok := WindowsName("Not/AZone"); ok {
		t.Error("a name for Not/AZone")
	}
}

// Every Windows name in the table resolves to a zone this build knows, on every system.
func TestEveryWindowsZoneResolves(t *testing.T) {
	for name, iana := range windowsZones {
		if _, ok := loadZone(iana); !ok {
			t.Errorf("%s: %s is unknown", name, iana)
		}
	}
}

// ZoneClockTests: a zone given only by its VTIMEZONE converts instants to wall times as the
// system's zone does.

var (
	ownClock    = zoneClock{table: newRulesTable(customZone(), 2025, 2027)}
	systemClock = zoneClock{loc: calStockholm}
)

// around is the instants every five minutes for three hours either side of an onset, and a
// second either side of it.
func around(onset time.Time) []int64 {
	var out []int64
	for d := int64(-3 * 3600); d <= 3*3600; d += 300 {
		out = append(out, onset.Unix()+d)
	}
	return append(out, onset.Unix()-1, onset.Unix(), onset.Unix()+1)
}

func TestWallTimesAroundOnsetsMatchTheSystemZone(t *testing.T) {
	// 29 March 2026: 02:00 CET (01:00 UTC) becomes 03:00 CEST. 25 October 2026: 03:00 CEST
	// (01:00 UTC) becomes 02:00 CET, so 02:00 to 03:00 comes twice.
	for _, onset := range []time.Time{calInstantIn(time.UTC, 2026, 3, 29, 1), calInstantIn(time.UTC, 2026, 10, 25, 1)} {
		for _, at := range around(onset) {
			own, ok1 := ownClock.wall(at)
			sys, ok2 := systemClock.wall(at)
			if !ok1 || !ok2 || own != sys {
				t.Errorf("%d: %v %v", at, own, sys)
			}
		}
	}
}

func TestWallTimesRoundTripOutsideTheGapAndTheRepeatedHour(t *testing.T) {
	for _, onset := range []time.Time{calInstantIn(time.UTC, 2026, 3, 29, 1), calInstantIn(time.UTC, 2026, 10, 25, 1)} {
		for _, at := range around(onset) {
			wall, ok := ownClock.wall(at)
			if !ok {
				t.Errorf("no wall time at %d", at)
				continue
			}
			// The first of a repeated hour's two instants is the one a wall time names.
			if back := ownClock.instant(wall); back != at && back != at-3600 {
				t.Errorf("%d came back as %d", at, back)
			}
		}
	}
}

// A daily series at 03:15 whose UTC UNTIL is the 03:15 just after the spring-forward onset.
func TestUntilJustAfterASpringForwardCountsAsInTheSystemZone(t *testing.T) {
	count := func(zone string) int {
		start := calWall(2026, 3, 25, 3, 15)
		end := calWall(2026, 3, 25, 4, 15)
		s := calSeries(ptr(calDetails(Zoned(start, zone), Zoned(end, zone), "Standup")), "FREQ=DAILY;UNTIL=20260329T011500Z")
		s.Zones = map[string]ZoneRules{"Made-up North": customZone()}
		return len(expandIn(s, calInstant(2026, 3, 1), calInstant(2026, 5, 1)))
	}
	if n := count("Europe/Stockholm"); n != 5 {
		t.Errorf("system %d", n)
	}
	if count("Made-up North") != count("Europe/Stockholm") {
		t.Error("the own zone counts differently")
	}
}

// A VTIMEZONE matches the IANA zone that keeps its clock, to the hour of each change; the zone
// its TZID ends with first.
func TestAVTIMEZONEMatchesTheIANAZoneOfItsClock(t *testing.T) {
	if got, ok := MatchZone("/example.org/tzone/Europe/Stockholm", customZone(), 2026); !ok || got != "Europe/Stockholm" {
		t.Errorf("by its TZID: %q %v", got, ok)
	}
	got, ok := MatchZone("Custom", customZone(), 2026)
	loc, err := time.LoadLocation(got)
	if !ok || err != nil {
		t.Fatalf("by its clock: %q %v", got, ok)
	}
	if _, off := time.Date(2026, 7, 1, 12, 0, 0, 0, loc).Zone(); off != 7200 {
		t.Errorf("%s keeps another clock", got)
	}
	late := customZone()
	late.Observances[1].Start = calWall(1970, 3, 29, 4) // springs forward two hours late
	if got, ok := MatchZone("/example.org/tzone/Europe/Stockholm", late, 2026); ok {
		t.Errorf("a clock changed at another hour matched %q", got)
	}
	if got, ok := MatchZone("Custom", ZoneRules{Observances: []Observance{{Start: calWall(1970, 1, 1, 0), OffsetFrom: 19_020, OffsetTo: 19_020}}}, 2026); ok {
		t.Errorf("+05:17 matched %q", got)
	}
}

// An instant is a wall time on a VTIMEZONE's clock, kept by its TZID.
func TestAnInstantIsAWallTimeInAnOwnZone(t *testing.T) {
	zones := map[string]ZoneRules{"Custom": customZone()}
	got, ok := ZonedAt(time.Date(2026, 7, 1, 7, 0, 0, 0, time.UTC), "Custom", zones)
	if !ok || got != Zoned(CivilTime{Year: 2026, Month: 7, Day: 1, Hour: 9}, "Custom") {
		t.Errorf("got %+v", got)
	}
	if _, ok := ZonedAt(time.Now(), "Nowhere", zones); ok {
		t.Error("an unknown zone")
	}
}
