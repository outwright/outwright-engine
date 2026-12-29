// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// TestGraphMapping is the mapping between Graph's JSON and the model's series, both ways, over pure
// functions: no setup, each step a table of what Graph says or what the owner changed.
func TestGraphMapping(t *testing.T) {
	boss := map[string]any{"emailAddress": map[string]any{"address": "boss@example.org", "name": "Boss"}}

	if !t.Run("times: UTC becomes wall time in the event's zone, all-day keeps its day, an unknown zone stays UTC", func(t *testing.T) {
		s := mustSeries(t, gWeekly(nil, nil, nil))
		found := graphOccurrences(s)
		// 2026-03-29 moves the clocks: every Monday stays at nine.
		if len(found) != 10 || !slices.Equal(localHours(found), slices.Repeat([]int{9}, 10)) || s.Base.Start != model.Zoned(wall(2026, 3, 2, 9), "Europe/Berlin") {
			t.Errorf("hours %v, start %+v", localHours(found), s.Base.Start)
		}
		allDay := mustSeries(t, gSingle(map[string]any{"isAllDay": true, "start": gTime("2026-03-03T23:00:00.0000000"), "end": gTime("2026-03-04T23:00:00.0000000")}))
		if allDay.Base.Start != model.DateOnly(2026, 3, 4) || allDay.Base.End != model.DateOnly(2026, 3, 5) {
			t.Errorf("%+v %+v", allDay.Base.Start, allDay.Base.End)
		}
		for _, start := range []string{"2026-03-03T23:00:00.0000000", "2026-03-04T05:00:00.0000000", "2026-03-04T00:00:00.0000000"} {
			s := mustSeries(t, gSingle(map[string]any{"isAllDay": true, "originalStartTimeZone": "tzone://Microsoft/Custom", "start": gTime(start), "end": gTime(start)}))
			if s.Base.Start != model.DateOnly(2026, 3, 4) {
				t.Errorf("all-day in an unknown zone, %s: %+v", start, s.Base.Start)
			}
		}
		if s := mustSeries(t, gSingle(map[string]any{"originalStartTimeZone": "tzone://Microsoft/Custom"})); s.Base.Start != model.UTCTime(time.Unix(1_772_622_000, 0)) {
			t.Errorf("unknown zone: %+v", s.Base.Start)
		}
		other := mustSeries(t, gSingle(map[string]any{"start": gTime("2026-03-04T12:00:00", "W. Europe Standard Time"), "end": gTime("2026-03-04T13:00:00", "W. Europe Standard Time")}))
		if found := graphOccurrences(other); len(found) == 0 || !found[0].Start.Equal(time.Unix(1_772_622_000, 0)) {
			t.Errorf("another zone: %v", found)
		}
	}) {
		return
	}

	if !t.Run("details: people and their answers, the invitee's own answer, reminders, show-as, privacy and the organiser", func(t *testing.T) {
		s := mustSeries(t, gSingle(map[string]any{
			"isReminderOn": true, "reminderMinutesBeforeStart": 15, "showAs": "tentative", "organizer": boss,
			"attendees": []any{
				map[string]any{"emailAddress": map[string]any{"address": "a@example.org", "name": "A"}, "type": "required", "status": map[string]any{"response": "accepted"}},
				map[string]any{"emailAddress": map[string]any{"address": "b@example.org"}, "type": "optional", "status": map[string]any{"response": "tentativelyAccepted"}},
				map[string]any{"emailAddress": map[string]any{"address": "c@example.org"}, "type": "required", "status": map[string]any{"response": "declined"}},
				map[string]any{"emailAddress": map[string]any{"address": "d@example.org"}, "type": "resource", "status": map[string]any{"response": "none"}},
				map[string]any{"emailAddress": map[string]any{"address": "boss@example.org"}, "status": map[string]any{"response": "organizer"}},
			},
		}))
		b := s.Base
		if s.Rule != nil || s.UID != "single-1" || b.Title != "Lunch" || b.Place != "Café" || b.Notes != "At noon" ||
			b.Reminder == nil || *b.Reminder != 15 || b.Organizer != "boss@example.org" || b.Status != model.StatusTentative {
			t.Errorf("series %+v", s)
		}
		var responses []model.Response
		var roles []string
		for _, a := range b.Attendees {
			responses, roles = append(responses, a.Response), append(roles, a.Role)
		}
		if !slices.Equal(responses, []model.Response{model.ResponseAccepted, model.ResponseTentative, model.ResponseDeclined, model.ResponseNeedsAction, model.ResponseAccepted}) ||
			!slices.Equal(roles[:4], []string{"REQ-PARTICIPANT", "OPT-PARTICIPANT", "REQ-PARTICIPANT", "NON-PARTICIPANT"}) || b.Attendees[0].Name != "A" {
			t.Errorf("attendees %+v", b.Attendees)
		}

		// The invitee's own answer is its response status, listed or added; someone else's event in a shared calendar names no invitee.
		listed := mustSeries(t, gSingle(map[string]any{"isOrganizer": false, "organizer": boss,
			"attendees":      []any{map[string]any{"emailAddress": map[string]any{"address": "Me@Example.org"}, "status": map[string]any{"response": "none"}}},
			"responseStatus": map[string]any{"response": "tentativelyAccepted"}}), "me@example.org")
		added := mustSeries(t, gSingle(map[string]any{"isOrganizer": false, "organizer": boss, "responseStatus": map[string]any{"response": "accepted"}}), "me@example.org")
		shared := mustSeries(t, gSingle(map[string]any{"isOrganizer": false, "organizer": boss, "responseStatus": map[string]any{"response": "none"}}), "me@example.org")
		own := mustSeries(t, gSingle(map[string]any{"isOrganizer": true, "responseStatus": map[string]any{"response": "accepted"},
			"organizer": map[string]any{"emailAddress": map[string]any{"address": "alias@example.org"}}}), "me@example.org")
		if len(listed.Base.Attendees) != 1 || listed.Base.Attendees[0].Response != model.ResponseTentative ||
			len(added.Base.Attendees) != 1 || added.Base.Attendees[0].Email != "me@example.org" || added.Base.Attendees[0].Response != model.ResponseAccepted ||
			len(shared.Base.Attendees) != 0 || len(own.Base.Attendees) != 0 || own.Base.Organizer != "" {
			t.Errorf("listed %+v, added %+v, shared %+v, own %+v", listed.Base.Attendees, added.Base.Attendees, shared.Base.Attendees, own.Base)
		}

		for minutes, want := range map[int]int{50_000: 40_320, -5: 0} {
			if s := mustSeries(t, gSingle(map[string]any{"isReminderOn": true, "reminderMinutesBeforeStart": minutes})); s.Base.Reminder == nil || *s.Base.Reminder != want {
				t.Errorf("%d read as %v", minutes, s.Base.Reminder)
			}
		}
		if s := mustSeries(t, gSingle(map[string]any{"isReminderOn": false, "reminderMinutesBeforeStart": 15})); s.Base.Reminder != nil {
			t.Error("a reminder that is off")
		}
		free := mustSeries(t, gSingle(map[string]any{"showAs": "free"}))
		cancelled := mustSeries(t, gSingle(map[string]any{"isCancelled": true}))
		if free.Base.ShowAs != model.ShowAsFree || free.Base.Status != model.StatusConfirmed || cancelled.Base.Status != model.StatusCancelled ||
			!mustSeries(t, gSingle(map[string]any{"sensitivity": "confidential"})).Base.IsPrivate {
			t.Errorf("free %+v, cancelled %+v", free.Base, cancelled.Base)
		}
	}) {
		return
	}

	if !t.Run("a meeting's identity: the UID its invitation named, Exchange's clean global object id, anything else as it is", func(t *testing.T) {
		data := append(append([]byte("vCal-Uid"), 1, 0, 0, 0), append([]byte("meeting1@example.org"), 0)...)
		if s := mustSeries(t, gSingle(map[string]any{"iCalUId": goid(nil, data)})); s.UID != "meeting1@example.org" {
			t.Errorf("uid %q", s.UID)
		}
		plain := []byte{0xAA, 0xBB, 0xCC}
		if s := mustSeries(t, gSingle(map[string]any{"iCalUId": goid([]byte{0x07, 0xEA, 0x03, 0x04}, plain)})); s.UID != goid(nil, plain) {
			t.Errorf("uid %q", s.UID)
		}
		classID := "040000008200E00074C5B7101A82E008"
		for _, uid := range []string{"plain@example.org", classID, classID + "00", classID + "0000000007070707070707070000000000000000FFFFFFFF"} {
			if s := mustSeries(t, gSingle(map[string]any{"iCalUId": uid})); s.UID != uid {
				t.Errorf("%q became %q", uid, s.UID)
			}
		}
	}) {
		return
	}

	if !t.Run("patterns: every kind of repeat, an inclusive end date, no end, exceptions and cancelled occurrences", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			pattern map[string]any
			want    model.RecurrenceRule
		}{
			{"daily", map[string]any{"type": "daily", "interval": 2}, model.RecurrenceRule{Freq: model.Daily, Interval: 2, Count: count(10)}},
			{"weekly on several days", map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday", "thursday"}, "firstDayOfWeek": "sunday"},
				model.RecurrenceRule{Freq: model.Weekly, Count: count(10), ByDay: []model.WeekdayNum{{Weekday: 1}, {Weekday: 4}}, WeekStart: 7}},
			{"absolute monthly", map[string]any{"type": "absoluteMonthly", "interval": 1, "dayOfMonth": 2},
				model.RecurrenceRule{Freq: model.Monthly, Count: count(10), ByMonthDay: []int{2}}},
			{"relative monthly, last Friday", map[string]any{"type": "relativeMonthly", "interval": 1, "daysOfWeek": []any{"friday"}, "index": "last"},
				model.RecurrenceRule{Freq: model.Monthly, Count: count(10), ByDay: []model.WeekdayNum{{Weekday: 5, Ordinal: -1}}}},
			{"relative monthly, several days", map[string]any{"type": "relativeMonthly", "interval": 1, "daysOfWeek": []any{"saturday", "sunday"}, "index": "first"},
				model.RecurrenceRule{Freq: model.Monthly, Count: count(10), ByDay: []model.WeekdayNum{{Weekday: 6}, {Weekday: 7}}, BySetPos: []int{1}}},
			{"absolute yearly", map[string]any{"type": "absoluteYearly", "interval": 1, "month": 3, "dayOfMonth": 2},
				model.RecurrenceRule{Freq: model.Yearly, Count: count(10), ByMonthDay: []int{2}, ByMonth: []int{3}}},
			{"relative yearly", map[string]any{"type": "relativeYearly", "interval": 1, "month": 11, "daysOfWeek": []any{"thursday"}, "index": "fourth"},
				model.RecurrenceRule{Freq: model.Yearly, Count: count(10), ByDay: []model.WeekdayNum{{Weekday: 4, Ordinal: 4}}, ByMonth: []int{11}}},
		} {
			if s := mustSeries(t, gWeekly(nil, c.pattern, nil)); !reflect.DeepEqual(s.Rule, rule(c.want)) {
				t.Errorf("%s: %+v", c.name, s.Rule)
			}
		}
		ends := mustSeries(t, gWeekly(nil, nil, map[string]any{"type": "endDate", "startDate": "2026-03-02", "endDate": "2026-03-16"}))
		if got := localDays(graphOccurrences(ends)); !slices.Equal(got, []string{"2026-03-02", "2026-03-09", "2026-03-16"}) {
			t.Errorf("days %v", got)
		}
		if s := mustSeries(t, gWeekly(nil, nil, map[string]any{"type": "noEnd", "startDate": "2026-03-02"})); s.Rule == nil || s.Rule.Count != nil || s.Rule.Until != nil {
			t.Errorf("rule %+v", s.Rule)
		}
		for name, series := range map[string]map[string]any{
			"an unknown pattern": gWeekly(nil, map[string]any{"type": "lunar", "interval": 1}, nil),
			"a count of none":    gWeekly(nil, nil, map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 0}),
		} {
			if _, ok := GraphSeries(gJSON(series), []string{""}); ok {
				t.Errorf("%s was read", name)
			}
		}

		// An exception becomes an override at its original start, a cancelled occurrence an exdate.
		exception := map[string]any{"id": "exception-1", "type": "exception", "subject": "Standup later",
			"originalStart": "2026-03-16T08:00:00Z", "start": gTime("2026-03-16T10:00:00.0000000"), "end": gTime("2026-03-16T10:15:00.0000000")}
		found := graphOccurrences(mustSeries(t, gWeekly(map[string]any{"exceptionOccurrences": []any{exception},
			"cancelledOccurrences": []any{"OID.series-1.2026-03-09", "OID.series-1.2026-04-06", "nonsense"}}, nil, nil)))
		var moved []model.Occurrence
		for _, o := range found {
			if o.Details.Title == "Standup later" {
				moved = append(moved, o)
			}
		}
		days := localDays(found)
		if len(found) != 8 || len(moved) != 1 || !slices.Equal(localHours(moved), []int{11}) || slices.Contains(days, "2026-03-09") || slices.Contains(days, "2026-04-06") {
			t.Errorf("%d occurrences, moved %v, days %v", len(found), moved, days)
		}
		// A UTC series a day east of UTC names its occurrences by the next date: the cancelled one is the nearest.
		utc := mustSeries(t, gWeekly(map[string]any{
			"originalStartTimeZone": "tzone://Microsoft/Custom", "originalEndTimeZone": "tzone://Microsoft/Custom",
			"start": gTime("2026-03-01T23:30:00"), "end": gTime("2026-03-01T23:45:00"), "cancelledOccurrences": []any{"OID.series-1.2026-03-09"},
		}, map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"sunday"}}, nil))
		cancelled := time.Unix(1_773_012_600, 0)
		if got := graphOccurrences(utc); len(got) != 9 || slices.ContainsFunc(got, func(o model.Occurrence) bool { return o.Start.Equal(cancelled) }) {
			t.Errorf("%d occurrences", len(got))
		}
	}) {
		return
	}

	if !t.Run("writing: a create carries everything, an update only what changed, and the repeat, all-day and show-as are written as Graph holds them", func(t *testing.T) {
		body := asJSON(t, GraphBody(plan(), rule(model.RecurrenceRule{Freq: model.Weekly}), nil, graphStockholm))
		start, _ := body["start"].(map[string]any)
		name, _ := start["timeZone"].(string)
		zone := model.ResolveZone(name, nil)
		attendees, _ := body["attendees"].([]any)
		first, _ := attendees[0].(map[string]any)
		recurrence, _ := body["recurrence"].(map[string]any)
		pattern, _ := recurrence["pattern"].(map[string]any)
		if body["subject"] != "Plan" || !reflect.DeepEqual(body["body"], map[string]any{"contentType": "text", "content": "Agenda"}) ||
			!reflect.DeepEqual(body["location"], map[string]any{"displayName": "Room 1"}) || start["dateTime"] != "2026-03-05T10:00:00" ||
			zone.Kind != model.ZoneIANA || !strings.HasSuffix(name, "Standard Time") ||
			body["isAllDay"] != false || body["isReminderOn"] != true || body["reminderMinutesBeforeStart"] != float64(15) ||
			!reflect.DeepEqual(first["emailAddress"], map[string]any{"address": "a@example.org", "name": "A"}) ||
			pattern["type"] != "weekly" || !reflect.DeepEqual(pattern["daysOfWeek"], []any{"thursday"}) {
			t.Errorf("create body %v", body)
		}
		// The Windows zone name has Stockholm's clock winter and summer.
		named := mustZone(zone.IANA)
		for _, at := range []int64{1_767_225_600, 1_783_000_000} {
			if _, a := time.Unix(at, 0).In(named).Zone(); a != func() int { _, b := time.Unix(at, 0).In(graphStockholm).Zone(); return b }() {
				t.Errorf("%q is not Stockholm's clock", name)
			}
		}

		// An update carries only what changed; surrounding whitespace and an untouched long note are no change.
		held := mustSeries(t, gSingle(map[string]any{"subject": " Lunch", "body": map[string]any{"contentType": "text", "content": "At noon\r\n"},
			"location": map[string]any{"displayName": "Café\n"}}))
		edited := *held.Base
		edited.Title, edited.Notes, edited.Place = "Dinner", "At noon", "Café"
		if got := bodyKeys(GraphBody(edited, nil, heldOf(held), graphStockholm)); !slices.Equal(got, []string{"subject"}) {
			t.Errorf("whitespace made a change: %v", got)
		}
		long := mustSeries(t, gSingle(map[string]any{"body": map[string]any{"contentType": "text", "content": strings.Repeat("Agenda ", 20_000)}}))
		renamed := *long.Base
		renamed.Title = "Dinner"
		if got := bodyKeys(GraphBody(renamed, nil, heldOf(long), graphStockholm)); !slices.Equal(got, []string{"subject"}) {
			t.Errorf("a long note was sent: %v", got)
		}
		plain := plan()
		plain.Attendees = nil
		later := plain
		later.End = stockholm(2026, 3, 5, 12)
		away := plain
		away.ShowAs = model.ShowAsAway
		if GraphBody(later, nil, &GraphHeld{Base: &plain}, graphStockholm)["end"] == nil || GraphBody(away, nil, &GraphHeld{Base: &plain}, graphStockholm)["showAs"] != "oof" {
			t.Error("a new end or show-as was not sent")
		}
		if _, sent := GraphBody(plain, nil, nil, graphStockholm)["attendees"]; sent {
			t.Error("a create named attendees it has none of")
		}
		weekly := rule(model.RecurrenceRule{Freq: model.Weekly})
		moved := plain
		moved.Start, moved.End = stockholm(2026, 3, 6, 10), stockholm(2026, 3, 6, 11)
		if GraphBody(moved, weekly, &GraphHeld{Base: &plain, Rule: weekly}, graphStockholm)["recurrence"] == nil {
			t.Error("a moved series did not send its pattern")
		}
		room := plain
		room.Attendees = []model.Attendee{{Email: "room@example.org", Role: "NON-PARTICIPANT"}}
		roomBody, _ := asJSON(t, GraphBody(room, nil, nil, graphStockholm))["attendees"].([]any)
		if first, _ := roomBody[0].(map[string]any); first["type"] != "resource" {
			t.Errorf("attendees %v", roomBody)
		}

		// Removing the repeat sends null; all-day is midnights; show-as and privacy round trip.
		series := mustSeries(t, gWeekly(nil, nil, nil))
		removed := GraphBody(*series.Base, nil, heldOf(series), graphStockholm)
		if b, _ := json.Marshal(removed); !slices.Equal(bodyKeys(removed), []string{"recurrence"}) || !strings.Contains(string(b), `"recurrence":null`) {
			t.Errorf("body %s", b)
		}
		day := asJSON(t, GraphBody(model.EventDetails{Title: "Off", Start: model.DateOnly(2026, 3, 5), End: model.DateOnly(2026, 3, 6)}, nil, nil, graphStockholm))
		dayStart, _ := day["start"].(map[string]any)
		dayEnd, _ := day["end"].(map[string]any)
		if day["isAllDay"] != true || dayStart["dateTime"] != "2026-03-05T00:00:00" || dayEnd["dateTime"] != "2026-03-06T00:00:00" {
			t.Errorf("all-day %v", day)
		}
		details := func(showAs model.ShowAs, private bool) model.EventDetails {
			return model.EventDetails{Title: "Planning", Start: stockholm(2026, 11, 12, 9), End: stockholm(2026, 11, 12, 10), ShowAs: showAs, IsPrivate: private}
		}
		for showAs, text := range map[model.ShowAs]string{model.ShowAsBusy: "busy", model.ShowAsFree: "free", model.ShowAsTentative: "tentative", model.ShowAsAway: "oof"} {
			read := mustSeries(t, map[string]any{"id": "e1", "type": "singleInstance", "subject": "Planning", "showAs": text,
				"start": gTime("2026-11-12T08:00:00.0000000"), "end": gTime("2026-11-12T09:00:00.0000000")})
			if GraphBody(details(showAs, false), nil, nil, time.UTC)["showAs"] != text || read.Base.ShowAs != showAs {
				t.Errorf("%v is %s", showAs, text)
			}
		}
		unchanged := details(model.ShowAsAway, false)
		again := unchanged
		again.Title = "Planning again"
		if _, sent := GraphBody(again, nil, &GraphHeld{Base: &unchanged}, time.UTC)["showAs"]; sent {
			t.Error("show-as sent again")
		}
		private := mustSeries(t, map[string]any{"id": "e1", "type": "singleInstance", "subject": "Planning", "sensitivity": "private",
			"start": gTime("2026-11-12T08:00:00.0000000"), "end": gTime("2026-11-12T09:00:00.0000000")})
		if GraphBody(details(model.ShowAsBusy, true), nil, nil, time.UTC)["sensitivity"] != "private" || !private.Base.IsPrivate {
			t.Error("privacy did not round trip")
		}
	}) {
		return
	}

	t.Run("every repeat the editor offers round trips through Graph's pattern, and what Graph cannot hold is said so", func(t *testing.T) {
		until := model.DateOnly(2026, 12, 31)
		start, end := stockholm(2026, 3, 5, 10), stockholm(2026, 3, 5, 11)
		for _, r := range []model.RecurrenceRule{
			{Freq: model.Daily}, {Freq: model.Weekly}, {Freq: model.Weekly, Interval: 2}, {Freq: model.Monthly}, {Freq: model.Yearly},
			{Freq: model.Weekly, Count: count(5)}, {Freq: model.Monthly, Until: &until},
		} {
			r := rule(r)
			recurrence, ok := graphRecurrence(*r, start, "W. Europe Standard Time")
			if !ok {
				t.Fatalf("%+v not written", r)
			}
			back, ok := graphRule(asJSON(t, recurrence))
			if !ok {
				t.Fatalf("%+v not read back", r)
			}
			d := model.EventDetails{Title: "R", Start: start, End: end}
			starts := func(r *model.RecurrenceRule) []time.Time {
				var out []time.Time
				for _, o := range graphOccurrences(model.EventSeries{UID: "u", Base: &d, Rule: r}) {
					out = append(out, o.Start)
				}
				return out
			}
			if original, tripped := starts(r), starts(back); len(original) == 0 || !slices.Equal(original, tripped) {
				t.Errorf("%+v: %d against %d", r, len(original), len(tripped))
			}
		}
		// A UTC UNTIL ends the series on its date in the start's zone.
		utcUntil := model.UTCTime(time.Date(2026, 5, 11, 3, 59, 59, 0, time.UTC))
		recurrence, ok := graphRecurrence(*rule(model.RecurrenceRule{Freq: model.Daily, Until: &utcUntil}),
			model.Zoned(wall(2026, 5, 1, 20), "America/New_York"), "Eastern Standard Time")
		if rng, _ := recurrence["range"].(map[string]any); !ok || rng["endDate"] != "2026-05-10" {
			t.Errorf("range %v", rng)
		}
		day := model.DateOnly(2026, 3, 5)
		for _, c := range []struct {
			rule model.RecurrenceRule
			can  bool
		}{
			{model.RecurrenceRule{Freq: model.Hourly}, false},
			{model.RecurrenceRule{Freq: model.Yearly, ByMonth: []int{3, 6}}, false},
			{model.RecurrenceRule{Freq: model.Monthly, ByDay: []model.WeekdayNum{{Weekday: 1, Ordinal: 5}}}, false},
			{model.RecurrenceRule{Freq: model.Weekly, ByDay: []model.WeekdayNum{{Weekday: 1, Ordinal: 2}}}, false},
			{model.RecurrenceRule{Freq: model.Daily, ByHour: []int{9}}, false},
			{model.RecurrenceRule{Freq: model.Weekly, Interval: 3}, true},
		} {
			if GraphCanHold(*rule(c.rule), day) != c.can {
				t.Errorf("%+v", c.rule)
			}
		}
		graphEventSeeds(t, func(data []byte) { checkGraphEventAndUID(t, data) })
	})
}
