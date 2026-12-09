// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests of Tests/OutwrightDAVTests/ITIPTests.swift, with ITIPFixtures.swift's invitations as
// files under testdata/itip: synthetic, in the shapes Outlook, Google and Stalwart send.

const (
	me          = "me@example.org"
	organizerAt = "org@example.org"
)

// fixture is testdata/itip/<name>.ics with its ${…} fields filled from vars over defaults, a
// field left empty taking its line away, and CRLF line ends.
func fixture(t testing.TB, name string, vars map[string]string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "itip", name+".ics"))
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{
		"METHOD": "REQUEST", "SEQUENCE": "0", "START": "20261109T090000", "END": "20261109T100000",
		"LOCATION": "Room 1", "STAMP": "20261101T120000Z", "OWN_PARTSTAT": "NEEDS-ACTION",
		"ATTENDEE": "bo@example.org", "PARTSTAT": "ACCEPTED",
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		line = os.Expand(line, func(key string) string {
			if v, ok := vars[key]; ok {
				return v
			}
			return defaults[key]
		})
		if line != "" {
			lines = append(lines, line)
		}
	}
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

func outlook(t testing.TB, vars map[string]string) []byte { return fixture(t, "outlook", vars) }

func google(t testing.TB, method string) []byte {
	return fixture(t, "google", map[string]string{"METHOD": method})
}

func stalwart(t testing.TB) []byte { return fixture(t, "stalwart", nil) }

func replyFrom(t testing.TB, attendee string, extra bool) []byte {
	vars := map[string]string{"ATTENDEE": attendee}
	if extra {
		vars["EXTRA_ATTENDEE"] = "ATTENDEE;PARTSTAT=DECLINED:mailto:other@example.org"
	}
	return fixture(t, "reply", vars)
}

func googleCancel(t testing.TB, recurrenceID string) []byte {
	vars := map[string]string{}
	if recurrenceID != "" {
		vars["RECURRENCE_ID"] = "RECURRENCE-ID:" + recurrenceID
	}
	return fixture(t, "google-cancel", vars)
}

func mustITIP(t *testing.T, data []byte, method string) ITIPMessage {
	t.Helper()
	m, ok := ReadITIP(data, method)
	if !ok {
		t.Fatalf("%q did not read", data)
	}
	return m
}

func vevents(c Component) []Component { return named(c, "VEVENT") }

func ownLine(event Component) (Property, bool) {
	for _, a := range event.All("ATTENDEE") {
		if strings.ToLower(a.Value) == "mailto:"+me {
			return a, true
		}
	}
	return Property{}, false
}

func ownPartstat(event Component) string {
	p, _ := ownLine(event)
	return p.Param("PARTSTAT")
}

// storedCopy is a stored copy: the invitation applied to nothing.
func storedCopy(t *testing.T, data []byte) Component {
	t.Helper()
	return Applying(mustITIP(t, data, ""), nil, Own{me})
}

func value(c Component, name string) string {
	p, _ := c.First(name)
	return p.Value
}

func has(c Component, name string) bool {
	_, ok := c.First(name)
	return ok
}

func TestReadsTheThreeShapes(t *testing.T) {
	o := mustITIP(t, outlook(t, nil), "")
	var emails, partstats []string
	for _, a := range o.Attendees {
		emails = append(emails, a.Email)
		partstats = append(partstats, a.Partstat)
	}
	if o.Method != MethodRequest || o.UID != "040000008200E00074C5B7101A82E00800000000outlook1" || o.Sequence != 0 ||
		o.Organizer != organizerAt || o.RecurrenceID != nil ||
		!slices.Equal(emails, []string{me, "bo@example.org"}) || !slices.Equal(partstats, []string{"NEEDS-ACTION", "NEEDS-ACTION"}) {
		t.Errorf("outlook %+v", o)
	}
	g := mustITIP(t, google(t, "REQUEST"), "")
	if g.Method != MethodRequest || g.UID != "g1@google.example.org" || g.Organizer != organizerAt ||
		len(g.Attendees) != 2 || g.Attendees[0].Partstat != "ACCEPTED" || g.Attendees[1].Partstat != "NEEDS-ACTION" {
		t.Errorf("google %+v", g)
	}
	s := mustITIP(t, stalwart(t), "")
	if s.Sequence != 2 || len(s.Attendees) != 2 || s.Attendees[0].Email != me || s.Attendees[1].Email != "cy@example.org" {
		t.Errorf("stalwart %+v", s)
	}
}

func TestTheMethodInTheBodyWinsOverTheContentType(t *testing.T) {
	if m := mustITIP(t, outlook(t, map[string]string{"METHOD": "CANCEL"}), "REQUEST"); m.Method != MethodCancel {
		t.Errorf("method %s", m.Method)
	}
	bare := ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:x@example.org", "END:VEVENT", "END:VCALENDAR")
	if m := mustITIP(t, bare, "add"); m.Method != MethodAdd {
		t.Errorf("method %s", m.Method)
	}
	if _, ok := ReadITIP(bare, ""); ok {
		t.Error("no method read")
	}
	if _, ok := ReadITIP(outlook(t, map[string]string{"METHOD": "PUBLISH"}), "REQUEST"); ok {
		t.Error("PUBLISH read")
	}
	if _, ok := ReadITIP(outlook(t, map[string]string{"METHOD": "COUNTER"}), ""); ok {
		t.Error("COUNTER read")
	}
}

func TestTwoUIDsAreRefused(t *testing.T) {
	two := ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:a@example.org", "END:VEVENT",
		"BEGIN:VEVENT", "UID:b@example.org", "END:VEVENT", "END:VCALENDAR")
	missing := ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:a@example.org", "END:VEVENT",
		"BEGIN:VEVENT", "END:VEVENT", "END:VCALENDAR")
	for _, data := range [][]byte{two, missing} {
		if _, ok := ReadITIP(data, "REQUEST"); ok {
			t.Errorf("%q read", data)
		}
	}
}

func TestNoVEVENTIsRefused(t *testing.T) {
	todo := ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VTODO", "UID:t@example.org", "END:VTODO", "END:VCALENDAR")
	for _, data := range [][]byte{todo, []byte("not a calendar")} {
		if _, ok := ReadITIP(data, "REQUEST"); ok {
			t.Errorf("%q read", data)
		}
	}
}

func TestTheOrganizerMayCancelOthersMayNot(t *testing.T) {
	cancel := mustITIP(t, outlook(t, map[string]string{"METHOD": "CANCEL"}), "")
	if !SenderMayApply(cancel, organizerAt) || SenderMayApply(cancel, "bo@example.org") || SenderMayApply(cancel, "") {
		t.Error("who may cancel")
	}
	noOrganizer := mustITIP(t, ics("BEGIN:VCALENDAR", "METHOD:CANCEL", "BEGIN:VEVENT", "UID:x@example.org", "END:VEVENT", "END:VCALENDAR"), "")
	if SenderMayApply(noOrganizer, organizerAt) {
		t.Error("a cancel without organizer applied")
	}
}

func TestAReplyNeedsTheReplyingAttendee(t *testing.T) {
	reply := mustITIP(t, replyFrom(t, "bo@example.org", false), "")
	if !SenderMayApply(reply, "bo@example.org") || SenderMayApply(reply, me) {
		t.Error("who may reply")
	}
	if SenderMayApply(mustITIP(t, replyFrom(t, "bo@example.org", true), ""), "bo@example.org") {
		t.Error("a reply of two applied")
	}
}

func TestTheSenderIsComparedIgnoringCase(t *testing.T) {
	if !SenderMayApply(mustITIP(t, outlook(t, nil), ""), "ORG@Example.ORG") ||
		!SenderMayApply(mustITIP(t, replyFrom(t, "Bo@Example.org", false), ""), "bo@EXAMPLE.org") {
		t.Error("case")
	}
}

func TestNewerBySequenceThenDTSTAMP(t *testing.T) {
	base := storedCopy(t, outlook(t, map[string]string{"SEQUENCE": "1", "STAMP": "20261101T120000Z"}))
	cases := []struct {
		sequence, stamp string
		newer           bool
	}{
		{"2", "20261101T110000Z", true}, {"0", "20261105T120000Z", false},
		{"1", "20261101T130000Z", true}, {"1", "20261101T120000Z", false},
	}
	for _, c := range cases {
		m := mustITIP(t, outlook(t, map[string]string{"SEQUENCE": c.sequence, "STAMP": c.stamp}), "")
		if IsNewer(m, base) != c.newer {
			t.Errorf("%+v", c)
		}
	}
}

func accepted(t *testing.T) Component {
	return SettingPartstat("ACCEPTED", storedCopy(t, outlook(t, nil)), Own{me}, nil)
}

func TestATimeChangeResetsThePartstat(t *testing.T) {
	moved := mustITIP(t, outlook(t, map[string]string{"SEQUENCE": "1", "START": "20261109T110000", "END": "20261109T120000"}), "")
	event := vevents(Applying(moved, ptrTo(accepted(t)), Own{me}))[0]
	if ownPartstat(event) != "NEEDS-ACTION" || value(event, "DTSTART") != "20261109T110000" || value(event, "SEQUENCE") != "1" {
		t.Errorf("got %+v", event)
	}
}

func TestAPlaceChangeKeepsThePartstat(t *testing.T) {
	elsewhere := mustITIP(t, outlook(t, map[string]string{"SEQUENCE": "1", "LOCATION": "Room 2"}), "")
	event := vevents(Applying(elsewhere, ptrTo(accepted(t)), Own{me}))[0]
	if l, _ := event.First("LOCATION"); ownPartstat(event) != "ACCEPTED" || l.Text() != "Room 2" {
		t.Errorf("got %+v", event)
	}
}

func TestAnUpdateKeepsTheOwnAlarm(t *testing.T) {
	mine := storedCopy(t, outlook(t, nil))
	alarm := Component{Name: "VALARM", Properties: []Property{NewProperty("ACTION", "DISPLAY"), NewProperty("TRIGGER", "-PT1H")}}
	for i := range mine.Components {
		if mine.Components[i].Name == "VEVENT" {
			mine.Components[i].Components = []Component{alarm}
			break
		}
	}
	update := mustITIP(t, outlook(t, map[string]string{"SEQUENCE": "1", "LOCATION": "Room 2"}), "")
	event := vevents(Applying(update, &mine, Own{me}))[0]
	if alarms := named(event, "VALARM"); len(alarms) != 1 || !alarms[0].Equal(alarm) {
		t.Errorf("alarms %+v", alarms)
	}
}

func TestARequestForAnOccurrenceAddsAnOverrideBesideTheSeries(t *testing.T) {
	series := storedCopy(t, google(t, "REQUEST"))
	message := mustITIP(t, ics("BEGIN:VCALENDAR", "METHOD:REQUEST",
		"BEGIN:VEVENT", "UID:g1@google.example.org", "RECURRENCE-ID:20261117T080000Z",
		"DTSTART:20261117T090000Z", "DTEND:20261117T093000Z", "SEQUENCE:1", "DTSTAMP:20261105T080000Z",
		"ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.org",
		"END:VEVENT", "END:VCALENDAR"), "")
	if message.RecurrenceID == nil || message.RecurrenceID.Value != "20261117T080000Z" {
		t.Fatalf("recurrence id %+v", message.RecurrenceID)
	}
	all := vevents(Applying(message, &series, Own{me}))
	if len(all) != 2 || !has(all[0], "RRULE") || value(all[1], "DTSTART") != "20261117T090000Z" {
		t.Errorf("got %+v", all)
	}
}

func findEvent(all []Component, recurrenceID string) (Component, bool) {
	for _, e := range all {
		if value(e, "RECURRENCE-ID") == recurrenceID && has(e, "RECURRENCE-ID") == (recurrenceID != "") {
			return e, true
		}
	}
	return Component{}, false
}

func TestCancellingOneOccurrenceMarksOnlyIt(t *testing.T) {
	series := storedCopy(t, google(t, "REQUEST"))
	all := vevents(Applying(mustITIP(t, googleCancel(t, "20261117T080000Z"), ""), &series, Own{me}))
	master, _ := findEvent(all, "")
	override, ok := findEvent(all, "20261117T080000Z")
	if len(all) != 2 || !ok || value(master, "STATUS") != "CONFIRMED" || value(override, "STATUS") != "CANCELLED" ||
		value(override, "DTSTART") != "20261117T080000Z" || has(override, "RRULE") {
		t.Errorf("got %+v", all)
	}
}

func TestCancellingTheWholeSeries(t *testing.T) {
	series := storedCopy(t, google(t, "REQUEST"))
	series.Components = append(series.Components, Component{Name: "VEVENT", Properties: []Property{
		NewProperty("UID", "g1@google.example.org"), NewProperty("RECURRENCE-ID", "20261124T080000Z"), NewProperty("DTSTART", "20261124T100000Z"),
	}})
	all := vevents(Applying(mustITIP(t, googleCancel(t, ""), ""), &series, Own{me}))
	if len(all) != 2 {
		t.Fatalf("%d events", len(all))
	}
	for _, e := range all {
		if value(e, "STATUS") != "CANCELLED" {
			t.Errorf("status %q", value(e, "STATUS"))
		}
	}
}

func TestANewInvitationHasNoMethodAndNeedsAction(t *testing.T) {
	result := storedCopy(t, outlook(t, nil))
	if has(result, "METHOD") || ownPartstat(vevents(result)[0]) != "NEEDS-ACTION" {
		t.Errorf("got %+v", result)
	}
	without := storedCopy(t, ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:n@example.org",
		"ORGANIZER:mailto:org@example.org", "ATTENDEE:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
	if ownPartstat(vevents(without)[0]) != "NEEDS-ACTION" {
		t.Error("no PARTSTAT given")
	}
}

func TestAPartstatOnTheMasterLeavesEverythingElse(t *testing.T) {
	before := storedCopy(t, outlook(t, nil))
	after := SettingPartstat("accepted", before, Own{me}, nil)
	event := vevents(after)[0]
	own, _ := ownLine(event)
	if own.Param("PARTSTAT") != "ACCEPTED" || own.Param("CN") != "Me" {
		t.Errorf("own %+v", own)
	}
	if _, ok := own.LookupParam("RSVP"); ok {
		t.Error("RSVP stays")
	}
	attendees, beforeAttendees := event.All("ATTENDEE"), vevents(before)[0].All("ATTENDEE")
	if !attendees[len(attendees)-1].Equal(beforeAttendees[len(beforeAttendees)-1]) {
		t.Error("the other attendee changed")
	}
	if value(event, "X-MICROSOFT-CDO-BUSYSTATUS") != "TENTATIVE" || value(event, "SEQUENCE") != "0" {
		t.Error("the rest changed")
	}
	if !slices.EqualFunc(named(after, "VTIMEZONE"), named(before, "VTIMEZONE"), Component.Equal) {
		t.Error("the zones changed")
	}
	if expected := vevents(before)[0].Replacing("ATTENDEE", attendees...); !event.Equal(expected) {
		t.Error("more than the attendees changed")
	}
}

func TestAPartstatOnAnOccurrenceMakesAnOverride(t *testing.T) {
	series := storedCopy(t, google(t, "REQUEST"))
	recurrence := NewProperty("RECURRENCE-ID", "20261117T080000Z")
	after := SettingPartstat("DECLINED", series, Own{me}, &recurrence)
	all := vevents(after)
	master, _ := findEvent(all, "")
	override, ok := findEvent(all, "20261117T080000Z")
	if s, _ := override.First("SUMMARY"); len(all) != 2 || !ok || ownPartstat(master) != "NEEDS-ACTION" || ownPartstat(override) != "DECLINED" ||
		value(override, "DTSTART") != "20261117T080000Z" || has(override, "RRULE") || s.Text() != "Weekly sync" {
		t.Errorf("got %+v", all)
	}
	// Answering it again changes the override, not a third copy.
	if again := SettingPartstat("ACCEPTED", after, Own{me}, &recurrence); len(vevents(again)) != 2 {
		t.Errorf("%d events", len(vevents(again)))
	}
}

func TestAnOverrideKeepsTheSeriesLengthWhenItCannotBeMeasured(t *testing.T) {
	recurrence := NewProperty("RECURRENCE-ID", "2026-11-17")
	for _, end := range []string{"DTEND:20261110T083000Z", "DTEND:soon", "DURATION:PT30M"} {
		series := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:d@example.org", "DTSTART:20261110T080000Z", end,
			"RRULE:FREQ=WEEKLY", "ORGANIZER:mailto:org@example.org", "ATTENDEE:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
		after := SettingPartstat("ACCEPTED", series, Own{me}, &recurrence)
		override, ok := findEvent(vevents(after), "2026-11-17")
		name := "DURATION"
		if strings.HasPrefix(end, "DTEND") {
			name = "DTEND"
		}
		got, _ := override.First(name)
		want, _ := vevents(series)[0].First(name)
		if !ok || !got.Equal(want) {
			t.Errorf("%s: %+v", end, got)
		}
	}
}

var replyNow = time.Unix(1_793_000_000, 0)

func TestAnOccurrenceReplyCarriesItsRecurrenceID(t *testing.T) {
	recurrence := NewProperty("RECURRENCE-ID", "20261117T080000Z")
	reply, ok := Reply(storedCopy(t, google(t, "REQUEST")), me, "TENTATIVE", &recurrence, replyNow, "")
	if !ok {
		t.Fatal("no reply")
	}
	event := vevents(reply)[0]
	if value(event, "RECURRENCE-ID") != "20261117T080000Z" || value(event, "DTSTART") != "20261117T080000Z" ||
		value(event, "DTEND") != "20261117T083000Z" || ownPartstat(event) != "TENTATIVE" {
		t.Errorf("got %+v", event)
	}
}

func TestAReplyHasOnlyTheOwnAttendeeAndNoDescription(t *testing.T) {
	reply, ok := Reply(storedCopy(t, outlook(t, map[string]string{"SEQUENCE": "3"})), me, "ACCEPTED", nil, replyNow, "")
	if !ok {
		t.Fatal("no reply")
	}
	if value(reply, "METHOD") != "REPLY" || value(reply, "PRODID") != "-//Outwright//Outwright//EN" || len(vevents(reply)) != 1 {
		t.Fatalf("got %+v", reply)
	}
	event := vevents(reply)[0]
	start, _ := event.First("DTSTART")
	summary, _ := event.First("SUMMARY")
	own, _ := ownLine(event)
	if value(event, "UID") != "040000008200E00074C5B7101A82E00800000000outlook1" || value(event, "SEQUENCE") != "3" ||
		value(event, "DTSTAMP") != "20261026T073320Z" || start.Param("TZID") != "W. Europe Standard Time" || !has(event, "DTEND") ||
		summary.Text() != "Planning" || value(event, "ORGANIZER") != "mailto:org@example.org" || len(event.All("ATTENDEE")) != 1 ||
		own.Param("PARTSTAT") != "ACCEPTED" || len(event.Components) != 0 {
		t.Errorf("got %+v", event)
	}
	if _, ok := own.LookupParam("RSVP"); ok {
		t.Error("RSVP stays")
	}
	for _, absent := range []string{"DESCRIPTION", "ATTACH", "LOCATION", "X-MICROSOFT-CDO-BUSYSTATUS", "RECURRENCE-ID"} {
		if has(event, absent) {
			t.Errorf("%s is there", absent)
		}
	}
	// It reads back as a REPLY from the owner.
	back := mustITIP(t, Write(reply), "")
	if back.Method != MethodReply || !SenderMayApply(back, me) {
		t.Errorf("back %+v", back)
	}
}

func TestAReplyCarriesTheCommentOnOneLine(t *testing.T) {
	reply, ok := Reply(storedCopy(t, google(t, "REQUEST")), me, "DECLINED", nil, replyNow, " Away\r\nuntil Monday\x00 ")
	if !ok {
		t.Fatal("no reply")
	}
	for _, e := range vevents(reply) {
		if c, _ := e.First("COMMENT"); c.Text() != "Away  until Monday" {
			t.Errorf("comment %q", c.Text())
		}
	}
	if reply, _ := Reply(storedCopy(t, google(t, "REQUEST")), me, "DECLINED", nil, replyNow, " \r\n"); has(vevents(reply)[0], "COMMENT") {
		t.Error("an empty comment was sent")
	}
}

func TestNoReplyWithoutAnOrganizerOrAnOwnAttendee(t *testing.T) {
	if _, ok := Reply(storedCopy(t, outlook(t, nil)), "stranger@example.org", "ACCEPTED", nil, time.Now(), ""); ok {
		t.Error("a stranger replied")
	}
	calendar := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:o@example.org", "ATTENDEE:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
	if _, ok := Reply(calendar, me, "ACCEPTED", nil, time.Now(), ""); ok {
		t.Error("a reply without organizer")
	}
}

func TestScheduleAgentClientOnTheOrganizer(t *testing.T) {
	result := SettingScheduleAgentClient(storedCopy(t, stalwart(t)))
	organizer, _ := vevents(result)[0].First("ORGANIZER")
	if organizer.Param("SCHEDULE-AGENT") != "CLIENT" || organizer.Param("CN") != "Org" {
		t.Errorf("organizer %+v", organizer)
	}
	twice, _ := vevents(SettingScheduleAgentClient(result))[0].First("ORGANIZER")
	agents := 0
	for _, p := range twice.Params {
		if p.Name == "SCHEDULE-AGENT" {
			agents++
		}
	}
	if agents != 1 {
		t.Errorf("%d agents", agents)
	}
}

func TestTheClientRepliesOnlyWhenTheOrganizerSaysSo(t *testing.T) {
	plain := storedCopy(t, stalwart(t))
	if RepliesByClient(plain) || !RepliesByClient(SettingScheduleAgentClient(plain)) {
		t.Error("client")
	}
	none := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:n@example.org",
		"ORGANIZER;SCHEDULE-AGENT=NONE:mailto:org@example.org", "END:VEVENT", "END:VCALENDAR"))
	if RepliesByClient(none) {
		t.Error("NONE")
	}
}

// RFC 6638 › 3.2.2.1: written over the owner's copy, the organiser's change keeps what is the
// owner's there: the ORGANIZER's SCHEDULE-AGENT, the alarms, and the answer while the time stays.
func TestTheOrganisersChangeKeepsWhatIsTheOwnersInTheHeldCopy(t *testing.T) {
	event := func(start, organizer, partstat string, alarm bool) Component {
		lines := []string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:k@example.org", "SEQUENCE:1", "DTSTART:" + start,
			organizer + ":mailto:org@example.org", "ATTENDEE;PARTSTAT=" + partstat + ":mailto:" + me}
		if alarm {
			lines = append(lines, "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT5M", "END:VALARM")
		}
		return mustRead(t, ics(append(lines, "END:VEVENT", "END:VCALENDAR")...))
	}
	held := event("20261201T090000Z", "ORGANIZER;SCHEDULE-AGENT=CLIENT", "ACCEPTED", true)
	retitled := event("20261201T090000Z", "ORGANIZER", "NEEDS-ACTION", false)
	kept := KeepingOwn(retitled, held, Own{me})
	if !RepliesByClient(kept) || ownPartstat(vevents(kept)[0]) != "ACCEPTED" || !slices.Equal(names(vevents(kept)[0].Components), []string{"VALARM"}) {
		t.Errorf("kept %+v", kept)
	}
	moved := event("20261202T090000Z", "ORGANIZER", "NEEDS-ACTION", false)
	reasked := KeepingOwn(moved, held, Own{me})
	if !RepliesByClient(reasked) || ownPartstat(vevents(reasked)[0]) != "NEEDS-ACTION" || !slices.Equal(names(vevents(reasked)[0].Components), []string{"VALARM"}) {
		t.Errorf("reasked %+v", reasked)
	}
	plain := event("20261201T090000Z", "ORGANIZER", "ACCEPTED", false)
	if RepliesByClient(KeepingOwn(SettingScheduleAgentClient(retitled), plain, Own{me})) {
		t.Error("the agent was not taken from the held copy")
	}
}

func TestAStampIsTheMessagesDTSTAMP(t *testing.T) {
	stamp, ok := Stamp(mustITIP(t, outlook(t, map[string]string{"STAMP": "20261101T130000Z"}), ""))
	if !ok || !stamp.Equal(time.Date(2026, 11, 1, 13, 0, 0, 0, time.UTC)) {
		t.Errorf("stamp %v", stamp)
	}
}

func ptrTo[T any](v T) *T { return &v }
