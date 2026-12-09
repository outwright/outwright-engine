// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

var repeatZone, _ = time.LoadLocation("Europe/Stockholm")

// friday is Friday 27 November 2026 at 10:00 in Stockholm, as an event keeps it.
var friday = model.Zoned(model.CivilTime{Year: 2026, Month: 11, Day: 27, Hour: 10}, "Europe/Stockholm")

func wantRule(t *testing.T, text string, got *model.RecurrenceRule, want string) {
	t.Helper()
	w, ok := model.ParseRule(want)
	if !ok {
		t.Fatalf("%q: bad want %q", text, want)
	}
	if got == nil || got.String() != w.String() {
		t.Errorf("%q: got %v, want %s", text, got, w.String())
	}
}

// The words a person says for a repeat, as the editor offers them, and an RRULE as it is.
func TestRepeatWords(t *testing.T) {
	for text, want := range map[string]string{
		"daily":                         "FREQ=DAILY",
		"every weekday":                 "FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR",
		"weekly":                        "FREQ=WEEKLY;BYDAY=FR",
		"Weekly on Tue":                 "FREQ=WEEKLY;BYDAY=TU",
		"weekly on mon, wed":            "FREQ=WEEKLY;BYDAY=MO,WE",
		"every 2 weeks":                 "FREQ=WEEKLY;INTERVAL=2;BYDAY=FR",
		"every 2 weeks on thursday":     "FREQ=WEEKLY;INTERVAL=2;BYDAY=TH",
		"every 3 days":                  "FREQ=DAILY;INTERVAL=3",
		"monthly":                       "FREQ=MONTHLY",
		"monthly on the weekday":        "FREQ=MONTHLY;BYDAY=4FR",
		"every 2 months on the weekday": "FREQ=MONTHLY;INTERVAL=2;BYDAY=4FR",
		"yearly":                        "FREQ=YEARLY",
		"every 2 years":                 "FREQ=YEARLY;INTERVAL=2",
		"weekly on tuesday, 10 times":   "FREQ=WEEKLY;COUNT=10;BYDAY=TU",
		"weekly then 10 times":          "FREQ=WEEKLY;COUNT=10;BYDAY=FR",
		"daily; then until 2027-01-31":  "FREQ=DAILY;UNTIL=20270131T225959Z",
		"  daily   until 2027-01-31 ":   "FREQ=DAILY;UNTIL=20270131T225959Z",
		"FREQ=WEEKLY;BYDAY=TU":          "FREQ=WEEKLY;BYDAY=TU",
	} {
		rule, clear, err := readRepeat(text, friday, repeatZone)
		if err != nil || clear {
			t.Errorf("%q: %v, clear %v", text, err, clear)
			continue
		}
		wantRule(t, text, rule, want)
	}
	// The fifth Monday of a month is its last.
	monday := model.Zoned(model.CivilTime{Year: 2026, Month: 11, Day: 30, Hour: 9}, "Europe/Stockholm")
	rule, _, err := readRepeat("monthly on the weekday", monday, repeatZone)
	if err != nil {
		t.Fatal(err)
	}
	wantRule(t, "fifth monday", rule, "FREQ=MONTHLY;BYDAY=-1MO")
}

// until is the whole of its day: a date for an all-day event, the day's last second as wall time
// for a floating one, and in UTC for a zoned one, counted in the event's own zone.
func TestUntilEndsTheDay(t *testing.T) {
	day := model.DateOnly(2026, 11, 27)
	rule, _, err := readRepeat("daily until 2027-01-31", day, repeatZone)
	if err != nil {
		t.Fatal(err)
	}
	wantRule(t, "all day", rule, "FREQ=DAILY;UNTIL=20270131")
	floating := model.Floating(model.CivilTime{Year: 2026, Month: 11, Day: 27, Hour: 10})
	if rule, _, err = readRepeat("daily until 2027-01-31", floating, repeatZone); err != nil {
		t.Fatal(err)
	}
	wantRule(t, "floating", rule, "FREQ=DAILY;UNTIL=20270131T235959")
	york := model.Zoned(model.CivilTime{Year: 2026, Month: 11, Day: 27, Hour: 23, Minute: 30}, "America/New_York")
	if rule, _, err = readRepeat("daily until 2026-12-01", york, repeatZone); err != nil {
		t.Fatal(err)
	}
	wantRule(t, "new york", rule, "FREQ=DAILY;UNTIL=20261202T045959Z")
}

// none ends a repeat, nothing leaves it as it is, and anything else is refused, naming repeat.
func TestRepeatRefusals(t *testing.T) {
	if rule, clear, err := readRepeat("None", friday, repeatZone); rule != nil || !clear || err != nil {
		t.Errorf("none: %v %v %v", rule, clear, err)
	}
	if rule, clear, err := readRepeat(" ", friday, repeatZone); rule != nil || clear || err != nil {
		t.Errorf("empty: %v %v %v", rule, clear, err)
	}
	for _, text := range []string{"weekly on funday", "every 0 days", "every 1000 weeks", "daily 0 times", "daily 1000 times",
		"daily until 2027-02-30", "daily 3 times until 2027-01-01", "hourly", "FREQ=SECONDLY", "sometimes",
		"monthly on tuesday", "daily on monday", "weekly on", "every weeks", strings.Repeat("daily ", 100)} {
		_, _, err := readRepeat(text, friday, repeatZone)
		var fail *commands.Failure
		if !errors.As(err, &fail) || fail.Code != protocol.CodeResolveFailed || fail.Param != "repeat" {
			t.Errorf("%q: %v", text, err)
		}
	}
}

// A weekly repeat on days that do not hold the start moves the start (and the end) to the first
// that does, keeping the clock; any other repeat leaves them.
func TestFirstOn(t *testing.T) {
	end := model.Zoned(model.CivilTime{Year: 2026, Month: 11, Day: 27, Hour: 11}, "Europe/Stockholm")
	tuesday, _ := model.ParseRule("FREQ=WEEKLY;BYDAY=TU")
	start, stop := firstOn(tuesday, friday, end, repeatZone)
	if start != model.Zoned(model.CivilTime{Year: 2026, Month: 12, Day: 1, Hour: 10}, "Europe/Stockholm") ||
		stop != model.Zoned(model.CivilTime{Year: 2026, Month: 12, Day: 1, Hour: 11}, "Europe/Stockholm") {
		t.Errorf("tuesday: %v %v", start, stop)
	}
	both, _ := model.ParseRule("FREQ=WEEKLY;BYDAY=FR,TU")
	if start, _ := firstOn(both, friday, end, repeatZone); start != friday {
		t.Errorf("friday and tuesday: %v", start)
	}
	weekdays, _ := model.ParseRule("FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR")
	saturday := model.DateOnly(2026, 11, 28)
	if start, stop := firstOn(weekdays, saturday, model.DateOnly(2026, 11, 29), repeatZone); start != model.DateOnly(2026, 11, 30) ||
		stop != model.DateOnly(2026, 12, 1) {
		t.Errorf("weekdays from saturday: %v %v", start, stop)
	}
	daily, _ := model.ParseRule("FREQ=DAILY")
	if start, _ := firstOn(daily, friday, end, repeatZone); start != friday {
		t.Errorf("daily: %v", start)
	}
}

// readRepeatSeeds are FuzzReadRepeat's seeds, run as unit cases by TestReadRepeatSeeds.
func readRepeatSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"daily", "every weekday", "weekly on mon, wed", "every 2 weeks on thursday", "monthly on the weekday",
		"yearly, 10 times", "daily until 2027-01-31", "none", "FREQ=WEEKLY;BYDAY=TU", "every 999 years until 9999-12-31", "weekly on ,,,"} {
		add(seed)
	}
}

func TestReadRepeatSeeds(t *testing.T) {
	readRepeatSeeds(t, func(text string) { checkReadRepeat(t, text) })
}

func checkReadRepeat(t *testing.T, text string) {
	for _, start := range []model.EventTime{friday, model.DateOnly(2026, 11, 27), model.UTCTime(time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC))} {
		rule, _, err := readRepeat(text, start, repeatZone)
		if err != nil || rule == nil {
			continue
		}
		if _, ok := model.ParseRule(rule.String()); !ok {
			t.Errorf("%q gave %q, which does not read back", text, rule.String())
		}
	}
}
