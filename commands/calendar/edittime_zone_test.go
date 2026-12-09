// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// An instant made a time in a zone only the calendar object defines is read on that zone's clock,
// not the phone's.
func TestAnInstantInAnObjectsOwnZoneIsReadOnItsClock(t *testing.T) {
	const odd = "Odd Standard Time"
	zones := map[string]model.ZoneRules{odd: {Observances: []model.Observance{
		{Start: model.CivilTime{Year: 1970, Month: 1, Day: 1}, OffsetFrom: 19_020, OffsetTo: 19_020}}}}
	template := model.Zoned(model.CivilTime{Year: 2026, Month: 11, Day: 20, Hour: 9}, odd)
	at := time.Date(2026, 11, 21, 4, 43, 0, 0, time.UTC) // 10:00 at +05:17
	got := makeAt(template, at, time.UTC, zones)
	if want := model.Zoned(model.CivilTime{Year: 2026, Month: 11, Day: 21, Hour: 10}, odd); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
