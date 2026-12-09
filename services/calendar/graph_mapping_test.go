// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// GraphEventMappingTests, EventShowAsTests' Graph half and GraphEventFuzzTests.

var graphStockholm = mustZone("Europe/Stockholm")

func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func gJSON(object map[string]any) []byte {
	b, err := json.Marshal(object)
	if err != nil {
		panic(err)
	}
	return b
}

func gTime(text string, zone ...string) map[string]any {
	z := "UTC"
	if len(zone) > 0 {
		z = zone[0]
	}
	return map[string]any{"dateTime": text, "timeZone": z}
}

func with(object map[string]any, changes map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range object {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

// gWeekly is ten Mondays at 08:00 UTC (09:00 in Stockholm) from 2026-03-02, unless changed.
func gWeekly(changes map[string]any, pattern, rng map[string]any) map[string]any {
	if pattern == nil {
		pattern = map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"}
	}
	if rng == nil {
		rng = map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 10}
	}
	return with(map[string]any{
		"id": "series-1", "@odata.etag": `W/"ck1"`, "type": "seriesMaster", "subject": "Standup",
		"start": gTime("2026-03-02T08:00:00.0000000"), "end": gTime("2026-03-02T08:15:00.0000000"),
		"originalStartTimeZone": "W. Europe Standard Time", "originalEndTimeZone": "W. Europe Standard Time",
		"recurrence": map[string]any{"pattern": pattern, "range": rng},
	}, changes)
}

func gSingle(changes map[string]any) map[string]any {
	return with(map[string]any{
		"id": "single-1", "@odata.etag": `W/"ck1"`, "type": "singleInstance", "subject": "Lunch",
		"body": map[string]any{"contentType": "text", "content": "At noon"}, "location": map[string]any{"displayName": "Café"},
		"start": gTime("2026-03-04T11:00:00.0000000"), "end": gTime("2026-03-04T12:00:00.0000000"),
		"originalStartTimeZone": "W. Europe Standard Time",
	}, changes)
}

func mustSeries(t *testing.T, object map[string]any, own ...string) model.EventSeries {
	t.Helper()
	s, ok := GraphSeries(gJSON(object), own)
	if !ok || s.Base == nil {
		t.Fatalf("not read: %v", object)
	}
	return s
}

func graphOccurrences(s model.EventSeries) []model.Occurrence {
	return model.Occurrences(s, time.Unix(1_767_225_600, 0), time.Unix(1_830_297_600, 0), graphStockholm)
}

func localHours(found []model.Occurrence) []int {
	var out []int
	for _, o := range found {
		out = append(out, o.Start.In(graphStockholm).Hour())
	}
	return out
}

func localDays(found []model.Occurrence) []string {
	var out []string
	for _, o := range found {
		out = append(out, o.Start.In(graphStockholm).Format("2006-01-02"))
	}
	return out
}

func rule(r model.RecurrenceRule) *model.RecurrenceRule {
	if r.Interval == 0 {
		r.Interval = 1
	}
	if r.WeekStart == 0 {
		r.WeekStart = 1
	}
	return &r
}

func count(n int) *int { return &n }

func TestGraphUTCTimesBecomeWallTimeInTheEventsZone(t *testing.T) {
	s := mustSeries(t, gWeekly(nil, nil, nil))
	found := graphOccurrences(s)
	// 2026-03-29 moves the clocks: every Monday stays at nine.
	if len(found) != 10 || !slices.Equal(localHours(found), slices.Repeat([]int{9}, 10)) {
		t.Errorf("hours %v", localHours(found))
	}
	if s.Base.Start != model.Zoned(wall(2026, 3, 2, 9), "Europe/Berlin") {
		t.Errorf("start %+v", s.Base.Start)
	}
}

func TestGraphAllDayEastOfUTCKeepsItsDay(t *testing.T) {
	s := mustSeries(t, gSingle(map[string]any{"isAllDay": true, "start": gTime("2026-03-03T23:00:00.0000000"),
		"end": gTime("2026-03-04T23:00:00.0000000")}))
	if s.Base.Start != model.DateOnly(2026, 3, 4) || s.Base.End != model.DateOnly(2026, 3, 5) {
		t.Errorf("%+v %+v", s.Base.Start, s.Base.End)
	}
}

// An all-day event in a zone not known here still keeps its day, east or west of UTC.
func TestGraphAllDayInAnUnknownZoneKeepsItsDay(t *testing.T) {
	for _, start := range []string{"2026-03-03T23:00:00.0000000", "2026-03-04T05:00:00.0000000", "2026-03-04T00:00:00.0000000"} {
		s := mustSeries(t, gSingle(map[string]any{"isAllDay": true, "originalStartTimeZone": "tzone://Microsoft/Custom",
			"start": gTime(start), "end": gTime(start)}))
		if s.Base.Start != model.DateOnly(2026, 3, 4) {
			t.Errorf("%s: %+v", start, s.Base.Start)
		}
	}
}

func TestGraphUnknownZoneStaysUTC(t *testing.T) {
	s := mustSeries(t, gSingle(map[string]any{"originalStartTimeZone": "tzone://Microsoft/Custom"}))
	if s.Base.Start != model.UTCTime(time.Unix(1_772_622_000, 0)) {
		t.Errorf("%+v", s.Base.Start)
	}
}

func TestGraphTimesGivenInAnotherZoneAreReadInIt(t *testing.T) {
	s := mustSeries(t, gSingle(map[string]any{"start": gTime("2026-03-04T12:00:00", "W. Europe Standard Time"),
		"end": gTime("2026-03-04T13:00:00", "W. Europe Standard Time")}))
	if found := graphOccurrences(s); len(found) == 0 || !found[0].Start.Equal(time.Unix(1_772_622_000, 0)) {
		t.Errorf("%v", found)
	}
}

func TestGraphSingleEventsDetails(t *testing.T) {
	s := mustSeries(t, gSingle(map[string]any{
		"isReminderOn": true, "reminderMinutesBeforeStart": 15, "showAs": "tentative",
		"organizer": map[string]any{"emailAddress": map[string]any{"address": "boss@example.org", "name": "Boss"}},
		"attendees": []any{
			map[string]any{"emailAddress": map[string]any{"address": "a@example.org", "name": "A"}, "type": "required", "status": map[string]any{"response": "accepted"}},
			map[string]any{"emailAddress": map[string]any{"address": "b@example.org"}, "type": "optional", "status": map[string]any{"response": "tentativelyAccepted"}},
			map[string]any{"emailAddress": map[string]any{"address": "c@example.org"}, "type": "required", "status": map[string]any{"response": "declined"}},
			map[string]any{"emailAddress": map[string]any{"address": "d@example.org"}, "type": "resource", "status": map[string]any{"response": "none"}},
		},
	}))
	b := s.Base
	if s.Rule != nil || s.UID != "single-1" || b.Title != "Lunch" || b.Place != "Café" || b.Notes != "At noon" {
		t.Errorf("series %+v", s)
	}
	if b.Reminder == nil || *b.Reminder != 15 || b.Organizer != "boss@example.org" || b.Status != model.StatusTentative {
		t.Errorf("details %+v", b)
	}
	var responses []model.Response
	var roles []string
	for _, a := range b.Attendees {
		responses, roles = append(responses, a.Response), append(roles, a.Role)
	}
	if !slices.Equal(responses, []model.Response{model.ResponseAccepted, model.ResponseTentative, model.ResponseDeclined, model.ResponseNeedsAction}) ||
		!slices.Equal(roles, []string{"REQ-PARTICIPANT", "OPT-PARTICIPANT", "REQ-PARTICIPANT", "NON-PARTICIPANT"}) || b.Attendees[0].Name != "A" {
		t.Errorf("attendees %+v", b.Attendees)
	}
}

func TestTheInviteesOwnAnswerComesFromItsResponseStatus(t *testing.T) {
	boss := map[string]any{"emailAddress": map[string]any{"address": "boss@example.org"}}
	s := mustSeries(t, gSingle(map[string]any{"isOrganizer": false, "organizer": boss,
		"attendees":      []any{map[string]any{"emailAddress": map[string]any{"address": "Me@Example.org"}, "status": map[string]any{"response": "none"}}},
		"responseStatus": map[string]any{"response": "tentativelyAccepted"}}), "me@example.org")
	if len(s.Base.Attendees) != 1 || s.Base.Attendees[0].Response != model.ResponseTentative {
		t.Errorf("listed %+v", s.Base.Attendees)
	}
	added := mustSeries(t, gSingle(map[string]any{"isOrganizer": false, "organizer": boss,
		"responseStatus": map[string]any{"response": "accepted"}}), "me@example.org")
	if len(added.Base.Attendees) != 1 || added.Base.Attendees[0].Email != "me@example.org" || added.Base.Attendees[0].Response != model.ResponseAccepted {
		t.Errorf("added %+v", added.Base.Attendees)
	}
	// Someone else's event in a shared calendar says "none": the account is not made an invitee.
	shared := mustSeries(t, gSingle(map[string]any{"isOrganizer": false, "organizer": boss,
		"responseStatus": map[string]any{"response": "none"}}), "me@example.org")
	if len(shared.Base.Attendees) != 0 {
		t.Errorf("shared %+v", shared.Base.Attendees)
	}
}

// goid is a GlobalObjectId ([MS-OXCICAL] 2.1.3.1.1.20.26) as hex: the class id, the instance
// date, eight bytes of creation time, eight zero, then the data's length and the data.
func goid(date []byte, data []byte) string {
	if date == nil {
		date = []byte{0, 0, 0, 0}
	}
	b := []byte{0x04, 0x00, 0x00, 0x00, 0x82, 0x00, 0xE0, 0x00, 0x74, 0xC5, 0xB7, 0x10, 0x1A, 0x82, 0xE0, 0x08}
	b = append(b, date...)
	b = append(b, slices.Repeat([]byte{7}, 8)...)
	b = append(b, make([]byte, 8)...)
	n := len(data)
	b = append(b, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
	b = append(b, data...)
	return strings.ToUpper(fmt.Sprintf("%x", b))
}

func TestAMeetingFromOutsideKeepsTheUIDItsInvitationNamed(t *testing.T) {
	data := append(append([]byte("vCal-Uid"), 1, 0, 0, 0), append([]byte("meeting1@example.org"), 0)...)
	if s := mustSeries(t, gSingle(map[string]any{"iCalUId": goid(nil, data)})); s.UID != "meeting1@example.org" {
		t.Errorf("uid %q", s.UID)
	}
}

func TestAnExchangeMeetingIsItsCleanGlobalObjectID(t *testing.T) {
	data := []byte{0xAA, 0xBB, 0xCC}
	s := mustSeries(t, gSingle(map[string]any{"iCalUId": goid([]byte{0x07, 0xEA, 0x03, 0x04}, data)}))
	if s.UID != goid(nil, data) {
		t.Errorf("uid %q", s.UID)
	}
}

func TestAUIDThatIsNoGlobalObjectIDStaysAsItIs(t *testing.T) {
	classID := "040000008200E00074C5B7101A82E008"
	for _, uid := range []string{"plain@example.org", classID, classID + "00", classID + "0000000007070707070707070000000000000000FFFFFFFF"} {
		if s := mustSeries(t, gSingle(map[string]any{"iCalUId": uid})); s.UID != uid {
			t.Errorf("%q became %q", uid, s.UID)
		}
	}
}

func TestAGraphReminderOffIsNone(t *testing.T) {
	if s := mustSeries(t, gSingle(map[string]any{"isReminderOn": false, "reminderMinutesBeforeStart": 15})); s.Base.Reminder != nil {
		t.Error("a reminder")
	}
}

func TestGraphShowAsFreeAndCancelled(t *testing.T) {
	free := mustSeries(t, gSingle(map[string]any{"showAs": "free"}))
	if free.Base.ShowAs != model.ShowAsFree || free.Base.Status != model.StatusConfirmed {
		t.Errorf("free %+v", free.Base)
	}
	if c := mustSeries(t, gSingle(map[string]any{"isCancelled": true})); c.Base.Status != model.StatusCancelled {
		t.Errorf("cancelled %+v", c.Base)
	}
}

func TestTheAccountsOwnGraphEventHasNoOtherOrganizer(t *testing.T) {
	s := mustSeries(t, gSingle(map[string]any{"isOrganizer": true,
		"organizer": map[string]any{"emailAddress": map[string]any{"address": "alias@example.org"}}}))
	if s.Base.Organizer != "" {
		t.Errorf("organizer %q", s.Base.Organizer)
	}
}

func TestGraphPatterns(t *testing.T) {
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
		s := mustSeries(t, gWeekly(nil, c.pattern, nil))
		if !reflect.DeepEqual(s.Rule, rule(c.want)) {
			t.Errorf("%s: %+v", c.name, s.Rule)
		}
	}
}

func TestAGraphEndDateIsInclusive(t *testing.T) {
	s := mustSeries(t, gWeekly(nil, nil, map[string]any{"type": "endDate", "startDate": "2026-03-02", "endDate": "2026-03-16"}))
	if got := localDays(graphOccurrences(s)); !slices.Equal(got, []string{"2026-03-02", "2026-03-09", "2026-03-16"}) {
		t.Errorf("days %v", got)
	}
}

func TestAGraphSeriesWithNoEnd(t *testing.T) {
	s := mustSeries(t, gWeekly(nil, nil, map[string]any{"type": "noEnd", "startDate": "2026-03-02"}))
	if s.Rule == nil || s.Rule.Count != nil || s.Rule.Until != nil {
		t.Errorf("rule %+v", s.Rule)
	}
}

func TestAnUnknownGraphPatternIsUnreadable(t *testing.T) {
	if _, ok := GraphSeries(gJSON(gWeekly(nil, map[string]any{"type": "lunar", "interval": 1}, nil)), []string{""}); ok {
		t.Error("read")
	}
}

func TestGraphExceptionsBecomeOverridesAtTheirOriginalStart(t *testing.T) {
	exception := map[string]any{"id": "exception-1", "type": "exception", "subject": "Standup, later",
		"originalStart": "2026-03-16T08:00:00Z", "start": gTime("2026-03-16T10:00:00.0000000"), "end": gTime("2026-03-16T10:15:00.0000000")}
	found := graphOccurrences(mustSeries(t, gWeekly(map[string]any{"exceptionOccurrences": []any{exception}}, nil, nil)))
	if len(found) != 10 {
		t.Fatalf("%d occurrences", len(found))
	}
	var moved []model.Occurrence
	for _, o := range found {
		if o.Details.Title == "Standup, later" {
			moved = append(moved, o)
		}
	}
	sixteenth := 0
	for _, d := range localDays(found) {
		if d == "2026-03-16" {
			sixteenth++
		}
	}
	if len(moved) != 1 || !slices.Equal(localHours(moved), []int{11}) || sixteenth != 1 {
		t.Errorf("moved %v, %d on the 16th", moved, sixteenth)
	}
}

func TestGraphCancelledOccurrencesBecomeExdates(t *testing.T) {
	found := localDays(graphOccurrences(mustSeries(t, gWeekly(map[string]any{
		"cancelledOccurrences": []any{"OID.series-1.2026-03-09", "OID.series-1.2026-04-06", "nonsense"}}, nil, nil))))
	if len(found) != 8 || slices.Contains(found, "2026-03-09") || slices.Contains(found, "2026-04-06") {
		t.Errorf("days %v", found)
	}
}

// A series held in UTC (its zone not known here) at 23:30 UTC: a day east of UTC names its
// occurrences by the next date, and the cancelled one is the one at 23:30 the evening before.
func TestACancelledDayOfAUTCGraphSeriesIsTheNearestOccurrence(t *testing.T) {
	s := mustSeries(t, gWeekly(map[string]any{
		"originalStartTimeZone": "tzone://Microsoft/Custom", "originalEndTimeZone": "tzone://Microsoft/Custom",
		"start": gTime("2026-03-01T23:30:00"), "end": gTime("2026-03-01T23:45:00"),
		"cancelledOccurrences": []any{"OID.series-1.2026-03-09"},
	}, map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"sunday"}}, nil))
	found := graphOccurrences(s)
	cancelled := time.Unix(1_773_012_600, 0)
	if len(found) != 9 || slices.ContainsFunc(found, func(o model.Occurrence) bool { return o.Start.Equal(cancelled) }) {
		t.Errorf("%d occurrences", len(found))
	}
}

// MARK: Writing

func plan() model.EventDetails {
	return model.EventDetails{Title: "Plan", Place: "Room 1", Notes: "Agenda", Start: stockholm(2026, 3, 5, 10), End: stockholm(2026, 3, 5, 11),
		Reminder: count(15), Attendees: []model.Attendee{{Email: "a@example.org", Name: "A"}}}
}

// asJSON is a body as Graph receives it.
func asJSON(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func bodyKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestAGraphCreateBodyCarriesEverything(t *testing.T) {
	body := asJSON(t, GraphBody(plan(), rule(model.RecurrenceRule{Freq: model.Weekly}), nil, graphStockholm))
	if body["subject"] != "Plan" || !reflect.DeepEqual(body["body"], map[string]any{"contentType": "text", "content": "Agenda"}) ||
		!reflect.DeepEqual(body["location"], map[string]any{"displayName": "Room 1"}) {
		t.Errorf("text %v", body)
	}
	start, _ := body["start"].(map[string]any)
	if start["dateTime"] != "2026-03-05T10:00:00" {
		t.Errorf("start %v", start)
	}
	// A Windows name whose clock is Stockholm's, winter and summer.
	name, _ := start["timeZone"].(string)
	zone := model.ResolveZone(name, nil)
	if zone.Kind != model.ZoneIANA || !strings.HasSuffix(name, "Standard Time") {
		t.Fatalf("zone %q", name)
	}
	named := mustZone(zone.IANA)
	for _, at := range []int64{1_767_225_600, 1_783_000_000} {
		_, a := time.Unix(at, 0).In(named).Zone()
		_, b := time.Unix(at, 0).In(graphStockholm).Zone()
		if a != b {
			t.Errorf("%q is not Stockholm's clock", name)
		}
	}
	if body["isAllDay"] != false || body["isReminderOn"] != true || body["reminderMinutesBeforeStart"] != float64(15) {
		t.Errorf("flags %v", body)
	}
	attendees, _ := body["attendees"].([]any)
	first, _ := attendees[0].(map[string]any)
	if !reflect.DeepEqual(first["emailAddress"], map[string]any{"address": "a@example.org", "name": "A"}) {
		t.Errorf("attendees %v", attendees)
	}
	recurrence, _ := body["recurrence"].(map[string]any)
	pattern, _ := recurrence["pattern"].(map[string]any)
	if pattern["type"] != "weekly" || !reflect.DeepEqual(pattern["daysOfWeek"], []any{"thursday"}) {
		t.Errorf("pattern %v", pattern)
	}
}

func heldOf(s model.EventSeries) *GraphHeld { return &GraphHeld{Base: s.Base, Rule: s.Rule} }

func TestAGraphUpdateBodyCarriesOnlyWhatChanged(t *testing.T) {
	held := mustSeries(t, gSingle(map[string]any{"body": map[string]any{"contentType": "html", "content": "<b>At noon</b>"},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": "a@example.org"}, "type": "required"}}}))
	edited := *held.Base
	edited.Title = "Dinner"
	if got := bodyKeys(GraphBody(edited, nil, heldOf(held), graphStockholm)); !slices.Equal(got, []string{"subject"}) {
		t.Errorf("keys %v", got)
	}
}

// The editor trims what is typed; Graph's text often ends in a line break: not an edit.
func TestSurroundingWhitespaceIsNotAGraphChange(t *testing.T) {
	held := mustSeries(t, gSingle(map[string]any{"subject": " Lunch", "body": map[string]any{"contentType": "text", "content": "At noon\r\n"},
		"location": map[string]any{"displayName": "Café\n"}}))
	edited := *held.Base
	edited.Title, edited.Notes, edited.Place = "Dinner", "At noon", "Café"
	if got := bodyKeys(GraphBody(edited, nil, heldOf(held), graphStockholm)); !slices.Equal(got, []string{"subject"}) {
		t.Errorf("keys %v", got)
	}
}

// A note longer than the app holds, untouched by an edit of the title, is not sent (so not cut).
func TestALongGraphNoteIsNotSentWhenTheTitleChanges(t *testing.T) {
	held := mustSeries(t, gSingle(map[string]any{"body": map[string]any{"contentType": "text", "content": strings.Repeat("Agenda ", 20_000)}}))
	edited := *held.Base
	edited.Title = "Dinner"
	if got := bodyKeys(GraphBody(edited, nil, heldOf(held), graphStockholm)); !slices.Equal(got, []string{"subject"}) {
		t.Errorf("keys %v", got)
	}
}

func TestRemovingTheRepeatSendsNull(t *testing.T) {
	held := mustSeries(t, gWeekly(nil, nil, nil))
	body := GraphBody(*held.Base, nil, heldOf(held), graphStockholm)
	if got := bodyKeys(body); !slices.Equal(got, []string{"recurrence"}) || asJSON(t, body)["recurrence"] != nil {
		t.Errorf("body %v", body)
	}
	if b, _ := json.Marshal(body); !strings.Contains(string(b), `"recurrence":null`) {
		t.Errorf("json %s", b)
	}
}

func TestAllDayIsWrittenToGraphAsMidnights(t *testing.T) {
	body := asJSON(t, GraphBody(model.EventDetails{Title: "Off", Start: model.DateOnly(2026, 3, 5), End: model.DateOnly(2026, 3, 6)}, nil, nil, graphStockholm))
	start, _ := body["start"].(map[string]any)
	end, _ := body["end"].(map[string]any)
	if body["isAllDay"] != true || start["dateTime"] != "2026-03-05T00:00:00" || end["dateTime"] != "2026-03-06T00:00:00" {
		t.Errorf("body %v", body)
	}
}

// Every repeat the editor offers survives a trip through Graph's pattern: the same occurrences.
func TestEveryOfferedRepeatRoundTripsThroughGraph(t *testing.T) {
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
}

// A UTC UNTIL ends the series on its date in the start's zone, not on its UTC date.
func TestAUTCUntilEndsOnItsDateInTheStartsZone(t *testing.T) {
	until := model.UTCTime(time.Date(2026, 5, 11, 3, 59, 59, 0, time.UTC))
	recurrence, ok := graphRecurrence(*rule(model.RecurrenceRule{Freq: model.Daily, Until: &until}),
		model.Zoned(wall(2026, 5, 1, 20), "America/New_York"), "Eastern Standard Time")
	rng, _ := recurrence["range"].(map[string]any)
	if !ok || rng["endDate"] != "2026-05-10" {
		t.Errorf("range %v", rng)
	}
}

func TestWhatGraphCannotHold(t *testing.T) {
	start := model.DateOnly(2026, 3, 5)
	for _, c := range []struct {
		rule model.RecurrenceRule
		can  bool
	}{
		{model.RecurrenceRule{Freq: model.Hourly}, false},
		{model.RecurrenceRule{Freq: model.Yearly, ByMonth: []int{3, 6}}, false},
		{model.RecurrenceRule{Freq: model.Monthly, ByDay: []model.WeekdayNum{{Weekday: 1, Ordinal: 5}}}, false},
		{model.RecurrenceRule{Freq: model.Weekly, Interval: 3}, true},
	} {
		if GraphCanHold(*rule(c.rule), start) != c.can {
			t.Errorf("%+v", c.rule)
		}
	}
}

// EventShowAsTests.showAsIsWrittenToGraph and privateIsWrittenToGraph.
func TestShowAsAndPrivateAreWrittenToGraphAndReadBack(t *testing.T) {
	details := func(showAs model.ShowAs, private bool) model.EventDetails {
		return model.EventDetails{Title: "Planning", Start: stockholm(2026, 11, 12, 9), End: stockholm(2026, 11, 12, 10),
			ShowAs: showAs, IsPrivate: private}
	}
	for showAs, name := range map[model.ShowAs]string{model.ShowAsBusy: "busy", model.ShowAsFree: "free", model.ShowAsTentative: "tentative", model.ShowAsAway: "oof"} {
		if body := GraphBody(details(showAs, false), nil, nil, time.UTC); body["showAs"] != name {
			t.Errorf("%v written as %v", showAs, body["showAs"])
		}
		read := mustSeries(t, map[string]any{"id": "e1", "type": "singleInstance", "subject": "Planning", "showAs": name,
			"start": gTime("2026-11-12T08:00:00.0000000"), "end": gTime("2026-11-12T09:00:00.0000000")})
		if read.Base.ShowAs != showAs {
			t.Errorf("%s read as %v", name, read.Base.ShowAs)
		}
	}
	// Unchanged, it is not sent again.
	held := details(model.ShowAsAway, false)
	renamed := held
	renamed.Title = "Planning, again"
	if _, sent := GraphBody(renamed, nil, &GraphHeld{Base: &held}, time.UTC)["showAs"]; sent {
		t.Error("showAs sent again")
	}
	if body := GraphBody(details(model.ShowAsBusy, true), nil, nil, time.UTC); body["sensitivity"] != "private" {
		t.Errorf("sensitivity %v", body["sensitivity"])
	}
	read := mustSeries(t, map[string]any{"id": "e1", "type": "singleInstance", "subject": "Planning", "sensitivity": "private",
		"start": gTime("2026-11-12T08:00:00.0000000"), "end": gTime("2026-11-12T09:00:00.0000000")})
	if !read.Base.IsPrivate {
		t.Error("not private")
	}
}

// MARK: Fuzz (GraphEventFuzzTests)

// checkGraphEvent reads data and, when it is an event, lays it out and writes it back: never a
// trap, and the caps hold.
func checkGraphEvent(t *testing.T, data []byte) {
	s, ok := GraphSeries(data, []string{"me@example.org"})
	if !ok {
		return
	}
	model.Occurrences(s, time.Unix(1_767_225_600, 0), time.Unix(1_830_297_600, 0), graphStockholm)
	if s.Base != nil {
		if len([]rune(s.Base.Title)) > graphMaxText || len([]rune(s.Base.Notes)) > graphMaxText || len(s.Base.Attendees) > graphMaxAttendees+1 {
			t.Errorf("past a cap: %d %d %d", len([]rune(s.Base.Title)), len([]rune(s.Base.Notes)), len(s.Base.Attendees))
		}
		GraphBody(*s.Base, s.Rule, nil, time.Local)
	}
}

// junk is a value of every JSON kind, the wrong ones for each property included.
func junk(rng *rand.Rand, depth int) any {
	switch rng.IntN(10) {
	case 0:
		return nil
	case 1:
		return rng.IntN(2) == 0
	case 2:
		return rng.IntN(2_000_000_001) - 1_000_000_000
	case 3:
		return (rng.Float64()*2 - 1) * 1e300
	case 4:
		texts := []string{"2026-03-02T08:00:00.0000000", "9999-99-99T99:99:99", "", "last", "weekly", "monday",
			"OID.x.2026-02-30", "W. Europe Standard Time", "tzone://Microsoft/Custom"}
		return texts[rng.IntN(len(texts))]
	case 5:
		return strings.Repeat("å", rng.IntN(70_001))
	case 6:
		if depth < 3 {
			out := []any{}
			for range rng.IntN(5) {
				out = append(out, junk(rng, depth+1))
			}
			return out
		}
	case 7:
		if depth < 3 {
			names := []string{"dateTime", "timeZone", "pattern", "range", "type", "interval", "daysOfWeek", "index", "month",
				"dayOfMonth", "numberOfOccurrences", "endDate", "emailAddress", "address", "status", "response"}
			out := map[string]any{}
			for range rng.IntN(6) {
				out[names[rng.IntN(len(names))]] = junk(rng, depth+1)
			}
			return out
		}
	}
	return "x"
}

func TestTheGraphReaderNeverTrapsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 7))
	for range 5_000 {
		b := make([]byte, rng.IntN(2049))
		for i := range b {
			b[i] = byte(rng.IntN(256))
		}
		checkGraphEvent(t, b)
	}
}

func TestTheGraphReaderNeverTrapsOverMutatedEvents(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 11))
	names := []string{"id", "subject", "body", "start", "end", "isAllDay", "location", "isReminderOn",
		"reminderMinutesBeforeStart", "organizer", "attendees", "isCancelled", "showAs", "originalStartTimeZone",
		"recurrence", "exceptionOccurrences", "cancelledOccurrences", "iCalUId", "isOrganizer", "responseStatus"}
	for range 3_000 {
		event := map[string]any{"id": "e", "start": gTime("2026-03-02T08:00:00"), "end": gTime("2026-03-02T09:00:00"),
			"recurrence": map[string]any{"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}},
				"range": map[string]any{"type": "noEnd", "startDate": "2026-03-02"}}}
		for range 1 + rng.IntN(4) {
			event[names[rng.IntN(len(names))]] = junk(rng, 0)
		}
		b, err := json.Marshal(event)
		if err == nil {
			checkGraphEvent(t, b)
		}
	}
}

// Any hex after the GlobalObjectId's class id (lengths that lie, a marker cut short) and any
// other text: an answer, never a trap.
func TestAnyICalUIdReadsWithoutATrap(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x601D, 0x601D))
	digits := "0123456789ABCDEFabcdefxZ"
	marker := strings.ToUpper(fmt.Sprintf("%x", "vCal-Uid")) + "01000000"
	for range 3_000 {
		var tail strings.Builder
		for range rng.IntN(121) {
			tail.WriteByte(digits[rng.IntN(len(digits))])
		}
		text := tail.String()
		if rng.IntN(2) == 0 {
			text = text[:min(48, len(text))] + marker + text
		}
		if rng.IntN(2) == 0 {
			text = "040000008200E00074C5B7101A82E008" + text
		}
		if got := graphUID(text); len(got) > max(len(text), 8_192) {
			t.Errorf("%d bytes from %d", len(got), len(text))
		}
	}
}

// What Graph says past the usual (no Swift test names these): a reminder past four weeks or before
// the start, an organiser's own answer, a confidential event, the organiser's attendee entry.
func TestGraphReadingEdges(t *testing.T) {
	for minutes, want := range map[int]int{50_000: 40_320, -5: 0} {
		s := mustSeries(t, gSingle(map[string]any{"isReminderOn": true, "reminderMinutesBeforeStart": minutes}))
		if s.Base.Reminder == nil || *s.Base.Reminder != want {
			t.Errorf("%d read as %v", minutes, s.Base.Reminder)
		}
	}
	own := mustSeries(t, gSingle(map[string]any{"isOrganizer": true, "responseStatus": map[string]any{"response": "accepted"}}), "me@example.org")
	if len(own.Base.Attendees) != 0 {
		t.Errorf("the organiser made an invitee: %+v", own.Base.Attendees)
	}
	if s := mustSeries(t, gSingle(map[string]any{"sensitivity": "confidential"})); !s.Base.IsPrivate {
		t.Error("confidential is not private")
	}
	s := mustSeries(t, gSingle(map[string]any{"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": "boss@example.org"},
		"status": map[string]any{"response": "organizer"}}}}))
	if s.Base.Attendees[0].Response != model.ResponseAccepted {
		t.Errorf("the organiser's entry %+v", s.Base.Attendees[0])
	}
}

// What a write sends past the Swift tests: a new end alone moves the event, a changed show-as goes,
// a create without attendees names none, a moved series sends its pattern again, a resource stays
// one.
func TestGraphWritingEdges(t *testing.T) {
	held := plan()
	held.Attendees = nil
	later := held
	later.End = stockholm(2026, 3, 5, 12)
	if body := GraphBody(later, nil, &GraphHeld{Base: &held}, graphStockholm); body["end"] == nil {
		t.Errorf("a new end was not sent: %v", bodyKeys(body))
	}
	away := held
	away.ShowAs = model.ShowAsAway
	if body := GraphBody(away, nil, &GraphHeld{Base: &held}, graphStockholm); body["showAs"] != "oof" {
		t.Errorf("show-as %v", body["showAs"])
	}
	if _, sent := GraphBody(held, nil, nil, graphStockholm)["attendees"]; sent {
		t.Error("a create named attendees it has none of")
	}
	weekly := rule(model.RecurrenceRule{Freq: model.Weekly})
	moved := held
	moved.Start, moved.End = stockholm(2026, 3, 6, 10), stockholm(2026, 3, 6, 11)
	if body := GraphBody(moved, weekly, &GraphHeld{Base: &held, Rule: weekly}, graphStockholm); body["recurrence"] == nil {
		t.Error("a moved series did not send its pattern")
	}
	room := held
	room.Attendees = []model.Attendee{{Email: "room@example.org", Role: "NON-PARTICIPANT"}}
	attendees, _ := asJSON(t, GraphBody(room, nil, nil, graphStockholm))["attendees"].([]any)
	if first, _ := attendees[0].(map[string]any); first["type"] != "resource" {
		t.Errorf("attendees %v", attendees)
	}
}

// Patterns Graph cannot hold, or that are no pattern: a count of none, a weekly day with an
// ordinal, a rule by the hour.
func TestGraphPatternEdges(t *testing.T) {
	if _, ok := GraphSeries(gJSON(gWeekly(nil, nil, map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 0})), []string{""}); ok {
		t.Error("a count of none read")
	}
	start := model.DateOnly(2026, 3, 5)
	for _, r := range []model.RecurrenceRule{
		{Freq: model.Weekly, ByDay: []model.WeekdayNum{{Weekday: 1, Ordinal: 2}}},
		{Freq: model.Daily, ByHour: []int{9}},
	} {
		if GraphCanHold(*rule(r), start) {
			t.Errorf("%+v held", r)
		}
	}
}

// graphEventSeeds are FuzzGraphEvent's seeds, run as unit cases by TestGraphEventSeeds.
func graphEventSeeds(_ testing.TB, add func(data []byte)) {
	for _, object := range []map[string]any{gWeekly(nil, nil, nil), gSingle(nil),
		gWeekly(map[string]any{"cancelledOccurrences": []any{"OID.series-1.2026-03-09"}, "exceptionOccurrences": []any{
			map[string]any{"originalStart": "2026-03-16T08:00:00Z", "start": gTime("2026-03-16T10:00:00"), "end": gTime("2026-03-16T10:15:00")}}}, nil, nil)} {
		add(gJSON(object))
	}
}

func TestGraphEventSeeds(t *testing.T) {
	graphEventSeeds(t, func(data []byte) { checkGraphEventAndUID(t, data) })
}

func checkGraphEventAndUID(t *testing.T, data []byte) {
	checkGraphEvent(t, data)
	graphUID(string(data))
}
