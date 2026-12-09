// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// mappingSeeds are FuzzMapping's seeds, run as unit cases by TestMappingSeeds.
func mappingSeeds(_ testing.TB, add func(data []byte)) {
	for _, lines := range [][]string{weekly, ranged, twoRanges, invitation} {
		add([]byte(icsText(lines)))
	}
	add([]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x\r\nDTSTART:20261109T090000Z\r\nDURATION:-P99999999W\r\nRDATE;VALUE=PERIOD:20261109T090000Z/PT1H,\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
}

func TestMappingSeeds(t *testing.T) {
	mappingSeeds(t, func(data []byte) { checkMapping(t, data) })
}

func checkMapping(t *testing.T, data []byte) {
	c, err := ical.Read(data)
	if err != nil {
		return
	}
	for _, s := range Series(c) {
		at := model.DateOnly(2026, 11, 16)
		if len(s.Overrides) > 0 {
			at = s.Overrides[0].RecurrenceID
		}
		details := model.EventDetails{Title: "t", Start: at, End: at}
		if s.Base != nil {
			details = *s.Base
		}
		five := 5
		for _, edit := range []model.EventEdit{
			update(details, s.Rule, nil), update(details, nil, &at), deleting(&at), deleting(nil),
			{Kind: model.EditRespond, Response: model.ResponseAccepted, Scope: model.EditScope{Occurrence: &at}},
			{Kind: model.EditOwnReminder, Reminder: &five, Scope: model.EditScope{Occurrence: &at}},
			{Kind: model.EditGuestAnswer, Email: "bo@example.org", Response: model.ResponseDeclined},
		} {
			Series(Apply(edit, &c, s.UID, []string{"jk@example.org"}))
		}
	}
}
