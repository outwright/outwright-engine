// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// ruleTextSeeds are FuzzRuleText's seeds, run as unit cases by TestRuleTextSeeds.
func ruleTextSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"FREQ=DAILY", "FREQ=WEEKLY;BYDAY=MO,FR;COUNT=3", "FREQ=HOURLY;INTERVAL=4", "", "FREQ", "RRULE:FREQ=YEARLY;X-A=b"} {
		add(seed)
	}
}

func TestRuleTextSeeds(t *testing.T) {
	ruleTextSeeds(t, func(text string) { checkRuleText(t, text) })
}

func checkRuleText(t *testing.T, text string) {
	if r, err := parseRuleText(text); err == nil && r != nil {
		_ = r.String()
	}
}

// rulePartsSeeds are FuzzRuleParts's seeds, run as unit cases by TestRulePartsSeeds.
func rulePartsSeeds(_ testing.TB, add func(parts string)) {
	for _, seed := range []string{`{"freq":"WEEKLY","interval":2,"byDay":[{"weekday":5,"ordinal":-1}],"weekStart":7}`,
		`{"freq":"DAILY","until":{"kind":"utc","utc":1798757999},"count":-4}`, `{"freq":"YEARLY","rscale":"hebrew","otherParts":["BYMONTH=5L"]}`,
		`{"freq":"MONTHLY","byMonthDay":[99,-1,0],"skip":7}`, `{"freq":"MINUTELY"}`, `null`, `[]`, `{"freq":`,
		`{"freq":"DAILY","until":{"kind":"date","wall":{"year":2026,"month":2,"day":30}}}`} {
		add(seed)
	}
}

func TestRulePartsSeeds(t *testing.T) {
	rulePartsSeeds(t, func(parts string) { checkRuleParts(t, parts) })
}

func checkRuleParts(t *testing.T, parts string) {
	r, err := ruleParam(map[string]string{"rule_parts": parts})
	if err != nil || r == nil {
		return
	}
	if _, ok := model.ParseRule(r.String()); !ok {
		t.Errorf("%q wrote %q, which does not read back", parts, r.String())
	}
}

// colorSeeds are FuzzColor's seeds, run as unit cases by TestColorSeeds.
func colorSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"#12AB34", "#GGGGGG", "red", "#-12345", "#+12345"} {
		add(seed)
	}
}

func TestColorSeeds(t *testing.T) {
	colorSeeds(t, func(text string) { checkColor(t, text) })
}

func checkColor(t *testing.T, text string) {
	if c, err := colorOf(text); err == nil && (c < 0 || c > 0xFFFFFF) {
		t.Errorf("%q is %d", text, c)
	}
}

// editTimeRig sets up what FuzzEditTime reads against, hands its seeds to add and gives back its
// check; TestEditTimeSeeds runs the seeds as unit cases.
func editTimeRig(f testing.TB, add func(text string, end bool)) func(*testing.T, string, bool) {
	for _, seed := range []string{"2026-11-20", "2026-11-20T09:00:00", "2026-11-20T08:00:00Z", "2026-11-20T09:00:00[Europe/Stockholm]",
		"2026-11-20T09:00:00[W. Europe Standard Time]", "2026-11-20T09:00:00[", "[]", "9999-12-31", "0000-01-01T00:00:00Z",
		"2026-02-30T09:00:00", "2026-11-20T09:00:00[Example Zone]"} {
		add(seed, false)
	}
	zones := map[string]model.ZoneRules{"Example Zone": {Observances: []model.Observance{{Start: model.CivilTime{Year: 1970, Month: 1, Day: 1},
		OffsetFrom: 3600, OffsetTo: 3600}}}}
	return func(t *testing.T, text string, end bool) {
		got, err := parseEditTime(text, zones, end)
		if err != nil {
			return
		}
		again, err := parseEditTime(editTimeText(got, end && got.IsDate()), zones, end)
		if err != nil || again != got {
			t.Errorf("%q read as %+v, written back as %+v (%v)", text, got, again, err)
		}
		if moved, ok := moved(got, 3600, got); ok {
			_ = editTimeText(moved, false)
		}
		_, _ = distance(got, got)
	}
}

func TestEditTimeSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, string, bool)
	check = editTimeRig(t, func(text string, end bool) { cases = append(cases, func() { check(t, text, end) }) })
	for _, c := range cases {
		c()
	}
}
