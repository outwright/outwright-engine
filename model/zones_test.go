// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

// customZone is Europe/Stockholm's rules as a VTIMEZONE would give them.
func customZone() ZoneRules {
	october, _ := ParseRule("FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU")
	march, _ := ParseRule("FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU")
	return ZoneRules{Observances: []Observance{
		{IsDaylight: false, Start: calWall(1970, 10, 25, 3), OffsetFrom: 7200, OffsetTo: 3600, Rule: &october},
		{IsDaylight: true, Start: calWall(1970, 3, 29, 2), OffsetFrom: 3600, OffsetTo: 7200, Rule: &march},
	}}
}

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

const me = "me@example.org"

func ownedEvent(organizer string, status EventStatus, attendees ...Attendee) EventDetails {
	d := calHour(calWall(2026, 11, 9, 9), "", "")
	d.Organizer = organizer
	d.Attendees = attendees
	d.Status = status
	return d
}

// TestZones is event times placed in zones: IANA and Windows names, VTIMEZONE rules, floating
// times and the hours a clock skips, and what the owner's own part of an event is.
func TestZones(t *testing.T) {
	custom := map[string]ZoneRules{"Custom Central": customZone()}
	scenario(t,
		step{"an IANA id is used, a Windows name resolves to its territory's zone, VTIMEZONE rules serve an unknown id and anything else is floating", func(t *testing.T) {
			if got := ResolveZone("Europe/Stockholm", nil); got != (ResolvedZone{Kind: ZoneIANA, IANA: "Europe/Stockholm"}) {
				t.Errorf("IANA %+v", got)
			}
			if got := ResolveZone("W. Europe Standard Time", nil); got != (ResolvedZone{Kind: ZoneIANA, IANA: "Europe/Berlin"}) {
				t.Errorf("Windows %+v", got)
			}
			if got := ResolveZone("Custom Central", custom); got.Kind != ZoneRulesKind || got.Rules == nil || !reflect.DeepEqual(*got.Rules, customZone()) {
				t.Errorf("VTIMEZONE %+v", got)
			}
			for _, name := range []string{"Nowhere/Atlantis", "", "Local", "../etc/passwd"} {
				if got := ResolveZone(name, nil); got.Kind != ZoneFloating {
					t.Errorf("%q: %+v", name, got)
				}
			}
			for name, iana := range windowsZones {
				if _, ok := loadZone(iana); !ok {
					t.Errorf("%s: %s is unknown on this system", name, iana)
				}
			}
			for iana, want := range map[string]string{"Europe/Stockholm": "W. Europe Standard Time", "Europe/Budapest": "Central Europe Standard Time",
				"America/Detroit": "Eastern Standard Time", "Europe/Berlin": "W. Europe Standard Time"} {
				if got, ok := WindowsName(iana); !ok || got != want {
					t.Errorf("%s goes out as %q", iana, got)
				}
			}
			windowsClocks()
			counts := steps(t, func() {
				for range 5 {
					if _, ok := WindowsName("America/Nuuk"); !ok {
						t.Fatal("no name for America/Nuuk")
					}
				}
			})
			atMostOnePass(t, counts, "sample", 5*len(sampleOffsets(time.UTC)))
			if _, ok := WindowsName("Not/AZone"); ok {
				t.Error("a name for Not/AZone")
			}
		}},
		step{"VTIMEZONE rules place the event in summer and winter, a gap moves forward, a zone matches the IANA zone with its clock, and huge offsets are clamped", func(t *testing.T) {
			place := func(c CivilTime) []time.Time {
				s := calSeries(ptr(calHour(c, "Custom Central", "")), "")
				s.Zones = custom
				return starts(Occurrences(s, calInstant(2026, 1, 1), calInstant(2027, 1, 1), calNewYork))
			}
			for c, want := range map[CivilTime]time.Time{
				calWall(2026, 1, 15, 9): calInstantIn(time.UTC, 2026, 1, 15, 8), calWall(2026, 7, 1, 9): calInstantIn(time.UTC, 2026, 7, 1, 7),
				calWall(2026, 3, 29, 2, 30): calInstantIn(time.UTC, 2026, 3, 29, 1, 30),
			} {
				if got := place(c); !sameInstants(got, []time.Time{want}) {
					t.Errorf("%+v placed at %v, want %v", c, got, want)
				}
			}
			if got, ok := ZonedAt(time.Date(2026, 7, 1, 7, 0, 0, 0, time.UTC), "Custom", map[string]ZoneRules{"Custom": customZone()}); !ok || got != Zoned(calWall(2026, 7, 1, 9), "Custom") {
				t.Errorf("ZonedAt %+v %v", got, ok)
			}
			if _, ok := ZonedAt(time.Now(), "Nowhere", custom); ok {
				t.Error("an unknown zone")
			}
			if got, ok := MatchZone("/example.org/tzone/Europe/Stockholm", customZone(), 2026); !ok || got != "Europe/Stockholm" {
				t.Errorf("by its TZID: %q %v", got, ok)
			}
			got, ok := MatchZone("Custom", customZone(), 2026)
			if loc, err := time.LoadLocation(got); !ok || err != nil {
				t.Errorf("by its clock: %q %v", got, ok)
			} else if _, off := time.Date(2026, 7, 1, 12, 0, 0, 0, loc).Zone(); off != 7200 {
				t.Errorf("%s keeps another clock", got)
			}
			late := customZone()
			late.Observances[1].Start = calWall(1970, 3, 29, 4) // springs forward two hours late
			odd := ZoneRules{Observances: []Observance{{Start: calWall(1970, 1, 1, 0), OffsetFrom: 19_020, OffsetTo: 19_020}}}
			if got, ok := MatchZone("/example.org/tzone/Europe/Stockholm", late, 2026); ok {
				t.Errorf("a clock changed at another hour matched %q", got)
			}
			if got, ok := MatchZone("Custom", odd, 2026); ok {
				t.Errorf("+05:17 matched %q", got)
			}
			data := fmt.Appendf(nil, `{"observances": [{"isDaylight": false, "start": {"year": 1970, "month": 1, "day": 1}, "offsetFrom": %d, "offsetTo": %d, "rdates": []}]}`, math.MaxInt, math.MinInt)
			var hostile ZoneRules
			if err := json.Unmarshal(data, &hostile); err != nil {
				t.Fatal(err)
			}
			zones := map[string]ZoneRules{"Hostile": hostile}
			if at, ok := Zoned(calWall(2026, 6, 1, 9), "Hostile").Instant(calStockholm, zones); !ok || !at.Equal(calInstantIn(time.UTC, 2026, 6, 2, 3)) {
				t.Errorf("clamped to -18 hours: %v", at)
			}
			s := calSeries(ptr(calHour(calWall(2026, 6, 1, 9), "Hostile", "")), "FREQ=DAILY")
			s.Zones = zones
			if len(expandIn(s, calInstant(2026, 6, 1), calInstant(2026, 7, 1))) == 0 {
				t.Error("nothing found in a hostile zone")
			}
		}},
		step{"wall times around the onsets match the system zone and round trip outside the gap; a daily series ends at the same onset in either clock", func(t *testing.T) {
			for _, onset := range []time.Time{calInstantIn(time.UTC, 2026, 3, 29, 1), calInstantIn(time.UTC, 2026, 10, 25, 1)} {
				for _, at := range around(onset) {
					own, ok1 := ownClock.wall(at)
					sys, ok2 := systemClock.wall(at)
					if !ok1 || !ok2 || own != sys {
						t.Errorf("%d: %v %v", at, own, sys)
					}
					// The first of a repeated hour's two instants is the one a wall time names.
					if back := ownClock.instant(own); back != at && back != at-3600 {
						t.Errorf("%d came back as %d", at, back)
					}
				}
			}
			count := func(zone string) int {
				start, end := calWall(2026, 3, 25, 3, 15), calWall(2026, 3, 25, 4, 15)
				s := calSeries(ptr(calDetails(Zoned(start, zone), Zoned(end, zone), "Standup")), "FREQ=DAILY;UNTIL=20260329T011500Z")
				s.Zones = map[string]ZoneRules{"Made-up North": customZone()}
				return len(expandIn(s, calInstant(2026, 3, 1), calInstant(2026, 5, 1)))
			}
			if n := count("Europe/Stockholm"); n != 5 || count("Made-up North") != n {
				t.Errorf("until just after spring forward: %d and %d", n, count("Made-up North"))
			}
		}},
		step{"an instant in a VTIMEZONE-only zone expands the zone's rules around its own year only", func(t *testing.T) {
			zones := map[string]ZoneRules{"Own": customZone()}
			var found []time.Time
			linear := 0
			counts := steps(t, func() {
				for i := range 5 {
					year := 2026 + i
					if at, ok := Zoned(calWall(year, 7, 1, 12), "Own").Instant(time.UTC, zones); ok {
						found = append(found, at)
					}
					// One pass is each observance's yearly rule over the years around the time's own, each
					// year costing itself and its days, and the year past them that ends it.
					for range customZone().Observances {
						linear++
						for y := year - 2; y <= year+1; y++ {
							linear += 1 + daysInYear(y)
						}
					}
				}
			})
			atMostOnePass(t, counts, "expand", linear)
			if len(found) != 5 || !found[0].Equal(calInstantIn(time.UTC, 2026, 7, 1, 10)) {
				t.Errorf("found %d, first %v", len(found), found)
			}
		}},
		step{"an event is the owner's by its organizer, an invitation draws tentative until answered, and answering sets the own line only", func(t *testing.T) {
			own := []string{me}
			boss := "boss@example.org"
			if !IsOrganizer(ownedEvent("", StatusConfirmed), own) || !IsOrganizer(ownedEvent("Me@Example.org", StatusConfirmed), own) || IsOrganizer(ownedEvent(boss, StatusConfirmed), own) {
				t.Error("organizer")
			}
			d := ownedEvent(boss, StatusConfirmed, Attendee{Email: "colleague@example.org", Response: ResponseAccepted}, Attendee{Email: "ME@EXAMPLE.ORG", Response: ResponseDeclined})
			if a, ok := OwnAttendee(d, own); !ok || a.Response != ResponseDeclined {
				t.Errorf("own attendee %+v", a)
			}
			if _, ok := OwnAttendee(ownedEvent("", StatusConfirmed), own); ok {
				t.Error("an attendee where there is none")
			}
			for name, c := range map[string]struct {
				d    EventDetails
				want bool
			}{
				"status":               {ownedEvent("", StatusTentative), true},
				"own answer":           {ownedEvent(boss, StatusConfirmed, Attendee{Email: me, Response: ResponseTentative}), true},
				"unanswered":           {ownedEvent(boss, StatusConfirmed, Attendee{Email: me, Response: ResponseNeedsAction}), true},
				"someone else's":       {ownedEvent(boss, StatusConfirmed, Attendee{Email: "other@example.org", Response: ResponseTentative}, Attendee{Email: me, Response: ResponseAccepted}), false},
				"accepted":             {ownedEvent(boss, StatusConfirmed, Attendee{Email: me, Response: ResponseAccepted}), false},
				"own event":            {ownedEvent("", StatusConfirmed), false},
				"own, organized":       {ownedEvent(me, StatusConfirmed), false},
				"organiser's own line": {ownedEvent(me, StatusConfirmed, Attendee{Email: me, Response: ResponseNeedsAction}), false},
			} {
				if IsTentative(c.d, own) != c.want {
					t.Errorf("tentative (%s) should be %v", name, c.want)
				}
			}
			inv := ownedEvent(boss, StatusConfirmed, Attendee{Email: "ME@example.org", RSVP: true}, Attendee{Email: "other@example.org", RSVP: true})
			got := Answering(inv, ResponseAccepted, own)
			if got.Attendees[0].Response != ResponseAccepted || got.Attendees[0].RSVP || got.Attendees[1].Response != ResponseNeedsAction || !got.Attendees[1].RSVP || inv.Attendees[0].Response != ResponseNeedsAction {
				t.Errorf("answered %+v (given %+v)", got.Attendees, inv.Attendees)
			}
			if !IsInvitation(inv, own) || IsInvitation(ownedEvent(me, StatusConfirmed, Attendee{Email: me}), own) {
				t.Error("invitation")
			}
			old := calHour(calWall(2026, 1, 1, 9), "", "Standup")
			old.Place = "Room 1"
			next, rng := old, old
			next.Title, next.Place = "Daily", "Room 2"
			rng.Place = "Room 9"
			if f := rng.Following(old, next); f.Title != "Daily" || f.Place != "Room 9" {
				t.Errorf("following %+v", f)
			}
			a := PaletteColor("7c9e6679-7425-40de-944b-e07fc1f90ae7", "/cal/home/")
			if a != PaletteColor("7c9e6679-7425-40de-944b-e07fc1f90ae7", "/cal/home/") || !slices.Contains(CalendarPalette[:], a) {
				t.Errorf("palette colour %x", a)
			}
		}},
	)
}
