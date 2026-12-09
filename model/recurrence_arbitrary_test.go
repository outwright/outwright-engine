// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Rules and expansion over arbitrary input, and FuzzExpand, which they seed.

var realRules = []string{
	"FREQ=WEEKLY;BYDAY=MO,WE,FR;INTERVAL=2;UNTIL=20271231T235959Z",
	"FREQ=MONTHLY;BYDAY=-1FR;COUNT=12", "FREQ=YEARLY;BYMONTH=3;BYDAY=-1SU",
	"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1", "FREQ=YEARLY;BYWEEKNO=20;BYDAY=MO;WKST=SU",
	"FREQ=DAILY;BYHOUR=9,12,17;BYMINUTE=0,30", "RRULE:FREQ=HOURLY;INTERVAL=3;BYYEARDAY=-1,100",
	"FREQ=MONTHLY;RSCALE=GREGORIAN;SKIP=FORWARD;BYMONTHDAY=31;BYSECOND=0,30",
	"FREQ=YEARLY;RSCALE=HEBREW;BYMONTH=5L;BYMONTHDAY=8;SKIP=BACKWARD;X-OWN=Value",
}

var fuzzRuleParts = []string{
	"FREQ=", "YEARLY", "MONTHLY", "WEEKLY", "DAILY", "HOURLY", "MINUTELY", ";", ",", "=", "INTERVAL=", "COUNT=",
	"UNTIL=", "BYDAY=", "BYMONTHDAY=", "BYMONTH=", "BYSETPOS=", "BYYEARDAY=", "BYWEEKNO=", "BYHOUR=", "BYMINUTE=",
	"WKST=", "MO", "SU", "-1", "+2", "0", "53", "366", "99999999999", "20261231T235959Z", "T", "Z", "\x00", "é",
	"BYSECOND=", "60", "RSCALE=", "GREGORIAN", "HEBREW", "SKIP=", "OMIT", "BACKWARD", "FORWARD", "5L", "X-OWN=",
	"\r\n", "\"",
}

// checkRule holds what a parsed rule always is.
func checkRule(t *testing.T, text string) {
	r, ok := ParseRule(text)
	if !ok {
		return
	}
	if r.Interval < 1 || (r.Count != nil && *r.Count < 1) || len(r.OtherParts) > 16 {
		t.Errorf("%q: %+v", text, r)
	}
	for _, s := range r.BySecond {
		if s < 0 || s > 60 {
			t.Errorf("%q: second %d", text, s)
		}
	}
	for _, p := range r.OtherParts {
		if len(p) > 256 || strings.ContainsAny(p, ";") || strings.ContainsFunc(p, func(c rune) bool { return c < 32 || c == 127 }) {
			t.Errorf("%q: part %q", text, p)
		}
	}
	if back, ok := ParseRule(r.String()); !ok || back.String() != r.String() {
		t.Errorf("%q wrote %q, which reads as %q", text, r.String(), back.String())
	}
}

func randomScalar(rng *rand.Rand) rune {
	tricky := []rune{'\u00DF', '\u0149', '\uFB03', '\u01F0', '\u0390', '\u0301', '\u0308', '\u200D', '\uFEFF', '\u0130', '=', ';', ','}
	switch rng.IntN(4) {
	case 0:
		return tricky[rng.IntN(len(tricky))]
	case 1:
		return rune(32 + rng.IntN(95))
	default:
		r := rune(rng.IntN(0x110000))
		if !utf8.ValidRune(r) {
			return '�'
		}
		return r
	}
}

func TestTheRuleParserNeverFailsOverArbitraryStrings(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5EED0001, 0))
	for round := range 10_000 {
		var text string
		switch round % 4 {
		case 3:
			var b strings.Builder
			for range rng.IntN(60) {
				b.WriteRune(randomScalar(rng))
			}
			text = b.String()
		case 0:
			b := make([]byte, rng.IntN(120))
			for i := range b {
				b[i] = byte(rng.IntN(128))
			}
			text = string(b)
		case 1:
			var b strings.Builder
			for range rng.IntN(16) {
				b.WriteString(fuzzRuleParts[rng.IntN(len(fuzzRuleParts))])
			}
			text = b.String()
		default:
			b := []byte(realRules[rng.IntN(len(realRules))])
			for range 1 + rng.IntN(5) {
				b[rng.IntN(len(b))] = byte(32 + rng.IntN(95))
			}
			text = string(b)
		}
		checkRule(t, text)
	}
}

func randomRule(rng *rand.Rand) (RecurrenceRule, bool) {
	pick := func(lo, hi int, signed bool) string {
		var out []string
		for range 1 + rng.IntN(3) {
			v := lo + rng.IntN(hi-lo+1)
			if signed && rng.IntN(2) == 0 && lo > 0 {
				v = -v
			}
			out = append(out, strconv.Itoa(v))
		}
		return strings.Join(out, ",")
	}
	one := func(list ...string) string { return list[rng.IntN(len(list))] }
	parts := []string{"FREQ=" + one("YEARLY", "MONTHLY", "WEEKLY", "DAILY", "HOURLY")}
	optional := []func() string{
		func() string { return "INTERVAL=" + strconv.Itoa(1+rng.IntN(5)) },
		func() string { return "COUNT=" + strconv.Itoa(1+rng.IntN(9999)) },
		func() string { return "UNTIL=20" + strconv.Itoa(20+rng.IntN(16)) + "0615T120000Z" },
		func() string {
			var days []string
			for range 1 + rng.IntN(3) {
				ordinal := ""
				if rng.IntN(2) == 0 {
					if o := rng.IntN(11) - 5; o != 0 {
						ordinal = strconv.Itoa(o)
					}
				}
				days = append(days, ordinal+one("MO", "TU", "WE", "TH", "FR", "SA", "SU"))
			}
			return "BYDAY=" + strings.Join(days, ",")
		},
		func() string { return "BYMONTHDAY=" + pick(1, 31, true) },
		func() string { return "BYMONTH=" + pick(1, 12, false) },
		func() string { return "BYSETPOS=" + pick(1, 10, true) },
		func() string { return "BYYEARDAY=" + pick(1, 366, true) },
		func() string { return "BYWEEKNO=" + pick(1, 53, true) },
		func() string { return "BYHOUR=" + pick(0, 23, false) },
		func() string { return "BYMINUTE=" + pick(0, 59, false) },
		func() string { return "WKST=" + one("MO", "SU", "WE") },
		func() string { return "BYSECOND=" + pick(0, 60, false) },
		func() string { return "RSCALE=" + one("GREGORIAN", "GREGORIAN", "HEBREW", "CHINESE") },
		func() string { return "SKIP=" + one("OMIT", "BACKWARD", "FORWARD") },
		func() string { return "X-OWN=" + strconv.Itoa(rng.IntN(100)) },
	}
	for _, part := range optional {
		if rng.IntN(4) == 0 {
			parts = append(parts, part())
		}
	}
	return ParseRule(strings.Join(parts, ";"))
}

func randomStart(rng *rand.Rand) (EventTime, EventTime) {
	w := calWall(2018+rng.IntN(11), 1+rng.IntN(12), 1+rng.IntN(28), rng.IntN(24), rng.IntN(60))
	end := w
	end.Day += rng.IntN(2)
	switch rng.IntN(4) {
	case 0:
		return Floating(w), Floating(end)
	case 1:
		return DateOnly(w.Year, w.Month, w.Day), DateOnly(end.Year, end.Month, end.Day)
	case 2:
		return Zoned(w, "Custom Central"), Zoned(end, "Custom Central")
	default:
		return Zoned(w, "Pacific Standard Time"), Zoned(end, "Pacific Standard Time")
	}
}

// moved is a time days and minutes from another, of the same kind; a wall time is not
// normalised, so it may name no date.
func moved(at EventTime, days, minutes int) EventTime {
	switch at.Kind {
	case TimeUTC:
		at.UTC += int64(days*86400 + minutes*60)
	default:
		at.Wall.Day += days
		at.Wall.Minute += minutes
	}
	return at
}

// checkOccurrences holds what a layout always is.
func checkOccurrences(t *testing.T, s EventSeries, from, to time.Time) {
	found := Occurrences(s, from, to, calStockholm)
	if len(found) > OccurrenceCap {
		t.Errorf("%d occurrences", len(found))
	}
	for i, o := range found {
		if i > 0 && o.Start.Before(found[i-1].Start) {
			t.Errorf("out of order at %d", i)
		}
		if !o.Start.Before(to) || !(o.End.After(from) || !o.Start.Before(from)) {
			t.Errorf("%v–%v is outside %v–%v (%s)", o.Start, o.End, from, to, s.Rule)
		}
	}
}

func TestExpansionStaysWithinCapsForRandomRules(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5EED0002, 0))
	zones := map[string]ZoneRules{"Custom Central": customZone()}
	for expanded := 0; expanded < 1_000; {
		rule, ok := randomRule(rng)
		if !ok {
			continue
		}
		expanded++
		start, end := randomStart(rng)
		base := calDetails(start, end, "Fuzz")
		s := EventSeries{UID: "fuzz@example.org", Base: &base, Rule: &rule, Zones: zones}
		from := calInstant(2018+rng.IntN(13), 1+rng.IntN(12), 1)
		checkOccurrences(t, s, from, from.Add(time.Duration(1+rng.IntN(800))*24*time.Hour))
	}
}

func TestExpansionWithRandomRangedOverridesStaysWithinCaps(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5EED0003, 0))
	zones := map[string]ZoneRules{"Custom Central": customZone()}
	for expanded := 0; expanded < 1_000; {
		rule, ok := randomRule(rng)
		if !ok {
			continue
		}
		expanded++
		start, end := randomStart(rng)
		var overrides []EventOverride
		for range rng.IntN(5) {
			id := moved(start, rng.IntN(431)-30, 0)
			var from, to EventTime
			if rng.IntN(2) == 0 {
				from, to = randomStart(rng)
			} else {
				from, to = moved(id, rng.IntN(40001)-20000, rng.IntN(1201)-600), moved(id, rng.IntN(11)-5, 0)
			}
			d := calDetails(from, to, "Moved")
			if rng.IntN(5) == 0 {
				d.Status = StatusCancelled
			}
			d.Sequence = rng.IntN(3)
			overrides = append(overrides, EventOverride{RecurrenceID: id, Details: d, ThisAndFuture: rng.IntN(2) == 0})
		}
		var exdates []EventTime
		for range rng.IntN(4) {
			exdates = append(exdates, moved(start, rng.IntN(201), 0))
		}
		base := calDetails(start, end, "Fuzz")
		s := EventSeries{UID: "fuzz@example.org", Base: &base, Rule: &rule, ExDates: exdates, Overrides: overrides, Zones: zones}
		from := calInstant(2018+rng.IntN(13), 1+rng.IntN(12), 1)
		checkOccurrences(t, s, from, from.Add(time.Duration(1+rng.IntN(800))*24*time.Hour))
		for _, o := range overrides {
			RangeHolding(o.RecurrenceID, s, calStockholm)
			OwnOverride(o.RecurrenceID, s, calStockholm)
			if carried, ok := RangeAfter(o.RecurrenceID, s, calStockholm); ok && !carried.ThisAndFuture {
				t.Error("a carried range is not a range")
			}
		}
	}
}

// expandSeeds are FuzzExpand's seeds, run as unit cases by TestExpandSeeds.
func expandSeeds(_ testing.TB, add func(text string, startSeed int64, windowDays uint16, kind uint8)) {
	for i, r := range realRules {
		add(r, int64(i), uint16(30*(i+1)), uint8(i))
	}
	add("FREQ=HOURLY;BYMINUTE=0,15,30,45;BYSECOND=0,10,20,30,40,50", int64(5), uint16(800), uint8(2))
}

func TestExpandSeeds(t *testing.T) {
	expandSeeds(t, func(text string, startSeed int64, windowDays uint16, kind uint8) {
		checkExpand(t, text, startSeed, windowDays, kind)
	})
}

func checkExpand(t *testing.T, text string, startSeed int64, windowDays uint16, kind uint8) {
	checkRule(t, text)
	rule, ok := ParseRule(text)
	if !ok {
		return
	}
	rng := rand.New(rand.NewPCG(uint64(startSeed), uint64(kind)))
	start, end := randomStart(rng)
	base := calDetails(start, end, "Fuzz")
	s := EventSeries{UID: "fuzz@example.org", Base: &base, Rule: &rule, Zones: map[string]ZoneRules{"Custom Central": customZone()}}
	if kind%3 == 0 {
		s.Overrides = []EventOverride{{RecurrenceID: moved(start, int(kind), 0), Details: calDetails(moved(start, int(kind)+3, 30), moved(end, int(kind)+3, 30), "R"), ThisAndFuture: true}}
	}
	from := calInstant(2018+rng.IntN(13), 1+rng.IntN(12), 1)
	checkOccurrences(t, s, from, from.Add(time.Duration(1+int(windowDays)%2000)*24*time.Hour))
}
