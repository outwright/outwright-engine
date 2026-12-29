// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// zonedWeekly is a weekly series from Thursday 3 December, 10:00 in Stockholm (09:00 UTC), whose
// end is written in UTC: an hour long. With an override of the second occurrence when overrideID
// is set.
func zonedWeekly(t *testing.T, overrideID string) Component {
	t.Helper()
	lines := []string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:z@example.org", "SEQUENCE:0", "DTSTAMP:20261101T080000Z",
		"DTSTART;TZID=Europe/Stockholm:20261203T100000", "DTEND:20261203T100000Z", "RRULE:FREQ=WEEKLY;COUNT=4",
		"SUMMARY:Weekly", "ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.org", "END:VEVENT"}
	if overrideID != "" {
		lines = append(lines, "BEGIN:VEVENT", "UID:z@example.org", "SEQUENCE:0", "DTSTAMP:20261101T080000Z", overrideID,
			"DTSTART;TZID=Europe/Stockholm:20261210T120000", "DTEND;TZID=Europe/Stockholm:20261210T130000", "LOCATION:Room 1",
			"SUMMARY:Weekly", "ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.org", "END:VEVENT")
	}
	return mustRead(t, ics(append(lines, "END:VCALENDAR")...))
}

// Invitations as Outlook, Google and Stalwart send them (testdata/itip, synthetic): read, who may
// apply them, applied to the owner's stored copy, answered, replied to and countered.
func TestICalITIP(t *testing.T) {
	step(t, "the three shapes are read, the method in the body wins, and what is no invitation is refused", func(t *testing.T) {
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
		if g.UID != "g1@google.example.org" || g.Organizer != organizerAt || len(g.Attendees) != 2 ||
			g.Attendees[0].Partstat != "ACCEPTED" || g.Attendees[1].Partstat != "NEEDS-ACTION" {
			t.Errorf("google %+v", g)
		}
		if s := mustITIP(t, stalwart(t), ""); s.Sequence != 2 || len(s.Attendees) != 2 || s.Attendees[1].Email != "cy@example.org" {
			t.Errorf("stalwart %+v", s)
		}
		if m := mustITIP(t, outlook(t, map[string]string{"METHOD": "CANCEL"}), "REQUEST"); m.Method != MethodCancel {
			t.Errorf("the body's method lost to the content type: %s", m.Method)
		}
		bare := ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:x@example.org", "END:VEVENT", "END:VCALENDAR")
		if m := mustITIP(t, bare, "add"); m.Method != MethodAdd {
			t.Errorf("method %s", m.Method)
		}
		for _, m := range []string{"COUNTER", "DECLINECOUNTER"} {
			if got := mustITIP(t, outlook(t, map[string]string{"METHOD": m}), ""); string(got.Method) != m {
				t.Errorf("%s read as %s", m, got.Method)
			}
		}
		two := ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:a@example.org", "END:VEVENT", "BEGIN:VEVENT", "UID:b@example.org", "END:VEVENT", "END:VCALENDAR")
		missing := ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:a@example.org", "END:VEVENT", "BEGIN:VEVENT", "END:VEVENT", "END:VCALENDAR")
		todo := ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VTODO", "UID:t@example.org", "END:VTODO", "END:VCALENDAR")
		for name, data := range map[string][]byte{"two UIDs": two, "a missing UID": missing, "no VEVENT": todo, "not a calendar": []byte("not a calendar"),
			"PUBLISH": outlook(t, map[string]string{"METHOD": "PUBLISH"})} {
			if _, ok := ReadITIP(data, "REQUEST"); ok {
				t.Errorf("%s was read", name)
			}
		}
		if _, ok := ReadITIP(bare, ""); ok {
			t.Error("a message with no method was read")
		}
	})

	step(t, "a sender may apply a message only in the role its method needs", func(t *testing.T) {
		cancel := mustITIP(t, outlook(t, map[string]string{"METHOD": "CANCEL"}), "")
		if !SenderMayApply(cancel, organizerAt) || !SenderMayApply(cancel, "ORG@Example.ORG") || SenderMayApply(cancel, "bo@example.org") || SenderMayApply(cancel, "") {
			t.Error("who may cancel")
		}
		if SenderMayApply(mustITIP(t, ics("BEGIN:VCALENDAR", "METHOD:CANCEL", "BEGIN:VEVENT", "UID:x@example.org", "END:VEVENT", "END:VCALENDAR"), ""), organizerAt) {
			t.Error("a cancel without organizer applied")
		}
		reply := mustITIP(t, replyFrom(t, "Bo@Example.org", false), "")
		if !SenderMayApply(reply, "bo@EXAMPLE.org") || SenderMayApply(reply, me) {
			t.Error("who may reply")
		}
		if SenderMayApply(mustITIP(t, replyFrom(t, "bo@example.org", true), ""), "bo@example.org") {
			t.Error("a reply of two applied")
		}
		decline := mustITIP(t, outlook(t, map[string]string{"METHOD": "DECLINECOUNTER"}), "")
		if !SenderMayApply(decline, organizerAt) || SenderMayApply(decline, me) || SenderMayApply(decline, "bo@example.org") {
			t.Error("who may decline a counter")
		}
		if SenderMayApply(mustITIP(t, outlook(t, map[string]string{"METHOD": "COUNTER"}), ""), me) {
			t.Error("a counter naming two attendees was taken")
		}
		request := mustITIP(t, outlook(t, nil), "")
		if !IsForward(request, "Bo@Example.org") || IsForward(request, organizerAt) || IsForward(request, "eve@example.org") || IsForward(request, "") {
			t.Error("who forwards")
		}
		if IsForward(mustITIP(t, google(t, "REQUEST"), ""), organizerAt) || IsForward(mustITIP(t, outlook(t, map[string]string{"METHOD": "CANCEL"}), ""), "bo@example.org") {
			t.Error("the organiser, or a cancel, forwards")
		}
	})

	step(t, "a message is newer by sequence, then by DTSTAMP, and the stamp is read", func(t *testing.T) {
		base := storedCopy(t, outlook(t, map[string]string{"SEQUENCE": "1", "STAMP": "20261101T120000Z"}))
		for _, c := range []struct {
			sequence, stamp string
			newer           bool
		}{{"2", "20261101T110000Z", true}, {"0", "20261105T120000Z", false}, {"1", "20261101T130000Z", true}, {"1", "20261101T120000Z", false}} {
			if IsNewer(mustITIP(t, outlook(t, map[string]string{"SEQUENCE": c.sequence, "STAMP": c.stamp}), ""), base) != c.newer {
				t.Errorf("%+v", c)
			}
		}
		stamp, ok := Stamp(mustITIP(t, outlook(t, map[string]string{"STAMP": "20261101T130000Z"}), ""))
		if !ok || !stamp.Equal(time.Date(2026, 11, 1, 13, 0, 0, 0, time.UTC)) {
			t.Errorf("stamp %v", stamp)
		}
	})

	step(t, "a new invitation has no method and needs an answer, also from an extra address of the owner", func(t *testing.T) {
		result := storedCopy(t, outlook(t, nil))
		if has(result, "METHOD") || ownPartstat(vevents(result)[0]) != "NEEDS-ACTION" {
			t.Errorf("got %+v", result)
		}
		bare := storedCopy(t, ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:n@example.org",
			"ORGANIZER:mailto:org@example.org", "ATTENDEE:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
		if ownPartstat(vevents(bare)[0]) != "NEEDS-ACTION" {
			t.Error("no PARTSTAT given")
		}
		extra := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:u1", "DTSTAMP:20261123T100000Z", "DTSTART:20261201T100000Z",
			"ORGANIZER:mailto:bo@example.org", "ATTENDEE:mailto:info@example.org", "END:VEVENT", "END:VCALENDAR"))
		got := Applying(ITIPMessage{Method: MethodRequest, Calendar: extra}, nil, Own{"anna@example.org", "info@example.org"})
		if a := ownAnswer(events(got)[0], Own{"info@example.org"}); a != "NEEDS-ACTION" {
			t.Errorf("own answer %q", a)
		}
	})

	step(t, "an update keeps the owner's answer and alarm, unless the time moved", func(t *testing.T) {
		accepted := SettingPartstat("ACCEPTED", storedCopy(t, outlook(t, nil)), Own{me}, nil)
		moved := mustITIP(t, outlook(t, map[string]string{"SEQUENCE": "1", "START": "20261109T110000", "END": "20261109T120000"}), "")
		event := vevents(Applying(moved, ptrTo(accepted), Own{me}))[0]
		if ownPartstat(event) != "NEEDS-ACTION" || value(event, "DTSTART") != "20261109T110000" || value(event, "SEQUENCE") != "1" {
			t.Errorf("a moved meeting: %+v", event)
		}
		elsewhere := mustITIP(t, outlook(t, map[string]string{"SEQUENCE": "1", "LOCATION": "Room 2"}), "")
		event = vevents(Applying(elsewhere, ptrTo(accepted), Own{me}))[0]
		if l, _ := event.First("LOCATION"); ownPartstat(event) != "ACCEPTED" || l.Text() != "Room 2" {
			t.Errorf("a new place: %+v", event)
		}
		mine := storedCopy(t, outlook(t, nil))
		alarm := Component{Name: "VALARM", Properties: []Property{NewProperty("ACTION", "DISPLAY"), NewProperty("TRIGGER", "-PT1H")}}
		for i := range mine.Components {
			if mine.Components[i].Name == "VEVENT" {
				mine.Components[i].Components = []Component{alarm}
			}
		}
		if alarms := named(vevents(Applying(elsewhere, &mine, Own{me}))[0], "VALARM"); len(alarms) != 1 || !alarms[0].Equal(alarm) {
			t.Errorf("alarms %+v", alarms)
		}
	})

	step(t, "an occurrence is an override beside the series, and a cancel marks only what it names", func(t *testing.T) {
		series := storedCopy(t, google(t, "REQUEST"))
		message := mustITIP(t, ics("BEGIN:VCALENDAR", "METHOD:REQUEST",
			"BEGIN:VEVENT", "UID:g1@google.example.org", "RECURRENCE-ID:20261117T080000Z",
			"DTSTART:20261117T090000Z", "DTEND:20261117T093000Z", "SEQUENCE:1", "DTSTAMP:20261105T080000Z",
			"ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.org",
			"END:VEVENT", "END:VCALENDAR"), "")
		all := vevents(Applying(message, &series, Own{me}))
		if len(all) != 2 || !has(all[0], "RRULE") || value(all[1], "DTSTART") != "20261117T090000Z" {
			t.Errorf("an occurrence request: %+v", all)
		}
		all = vevents(Applying(mustITIP(t, googleCancel(t, "20261117T080000Z"), ""), &series, Own{me}))
		master, _ := findEvent(all, "")
		override, ok := findEvent(all, "20261117T080000Z")
		if len(all) != 2 || !ok || value(master, "STATUS") != "CONFIRMED" || value(override, "STATUS") != "CANCELLED" ||
			value(override, "DTSTART") != "20261117T080000Z" || has(override, "RRULE") {
			t.Errorf("one occurrence cancelled: %+v", all)
		}
		series.Components = append(series.Components, Component{Name: "VEVENT", Properties: []Property{
			NewProperty("UID", "g1@google.example.org"), NewProperty("RECURRENCE-ID", "20261124T080000Z"), NewProperty("DTSTART", "20261124T100000Z"),
		}})
		all = vevents(Applying(mustITIP(t, googleCancel(t, ""), ""), &series, Own{me}))
		if len(all) != 2 || value(all[0], "STATUS") != "CANCELLED" || value(all[1], "STATUS") != "CANCELLED" {
			t.Errorf("the whole series cancelled: %+v", all)
		}
	})

	step(t, "a RECURRENCE-ID names the same instance in UTC or in its zone", func(t *testing.T) {
		stored := zonedWeekly(t, "RECURRENCE-ID;TZID=Europe/Stockholm:20261210T100000")
		update := mustITIP(t, ics("BEGIN:VCALENDAR", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:z@example.org", "SEQUENCE:1",
			"DTSTAMP:20261102T080000Z", "RECURRENCE-ID:20261210T090000Z", "DTSTART:20261210T110000Z", "DTEND:20261210T120000Z",
			"LOCATION:Room 2", "SUMMARY:Weekly", "ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:me@example.org",
			"END:VEVENT", "END:VCALENDAR"), "")
		all := vevents(Applying(update, &stored, Own{me}))
		if len(all) != 2 || value(all[1], "LOCATION") != "Room 2" {
			t.Errorf("an update of the override gives %d events", len(all))
		}
		recurrence := NewProperty("RECURRENCE-ID", "20261210T090000Z")
		if answered := vevents(SettingPartstat("DECLINED", stored, Own{me}, &recurrence)); len(answered) != 2 || ownPartstat(answered[1]) != "DECLINED" {
			t.Errorf("an answer for the override gives %d events", len(answered))
		}
	})

	step(t, "the owner's answer changes the attendee and nothing else; for an occurrence it makes one override", func(t *testing.T) {
		before := storedCopy(t, outlook(t, nil))
		after := SettingPartstat("accepted", before, Own{me}, nil)
		event := vevents(after)[0]
		own, _ := ownLine(event)
		if _, rsvp := own.LookupParam("RSVP"); own.Param("PARTSTAT") != "ACCEPTED" || own.Param("CN") != "Me" || rsvp {
			t.Errorf("own %+v", own)
		}
		attendees := event.All("ATTENDEE")
		if expected := vevents(before)[0].Replacing("ATTENDEE", attendees...); !event.Equal(expected) ||
			!slices.EqualFunc(named(after, "VTIMEZONE"), named(before, "VTIMEZONE"), Component.Equal) {
			t.Error("more than the attendee changed")
		}
		series := storedCopy(t, google(t, "REQUEST"))
		recurrence := NewProperty("RECURRENCE-ID", "20261117T080000Z")
		declined := SettingPartstat("DECLINED", series, Own{me}, &recurrence)
		all := vevents(declined)
		master, _ := findEvent(all, "")
		override, ok := findEvent(all, "20261117T080000Z")
		if s, _ := override.First("SUMMARY"); len(all) != 2 || !ok || ownPartstat(master) != "NEEDS-ACTION" || ownPartstat(override) != "DECLINED" ||
			value(override, "DTSTART") != "20261117T080000Z" || has(override, "RRULE") || s.Text() != "Weekly sync" {
			t.Errorf("an occurrence answer: %+v", all)
		}
		if again := SettingPartstat("ACCEPTED", declined, Own{me}, &recurrence); len(vevents(again)) != 2 {
			t.Errorf("answering again made %d events", len(vevents(again)))
		}
	})

	step(t, "an override keeps the series' length, measured on the wall clock or as instants", func(t *testing.T) {
		unmeasured := NewProperty("RECURRENCE-ID", "2026-11-17")
		for _, end := range []string{"DTEND:20261110T083000Z", "DTEND:soon", "DURATION:PT30M"} {
			series := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:d@example.org", "DTSTART:20261110T080000Z", end,
				"RRULE:FREQ=WEEKLY", "ORGANIZER:mailto:org@example.org", "ATTENDEE:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
			override, ok := findEvent(vevents(SettingPartstat("ACCEPTED", series, Own{me}, &unmeasured)), "2026-11-17")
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
		weekend := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:dst@example.org", "SEQUENCE:0", "DTSTAMP:20260301T080000Z",
			"DTSTART;TZID=Europe/Stockholm:20260328T100000", "DTEND;TZID=Europe/Stockholm:20260330T100000", "RRULE:FREQ=WEEKLY;COUNT=4",
			"SUMMARY:Weekend", "ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
		zone := Parameter{Name: "TZID", Values: []string{"Europe/Stockholm"}}
		recurrence := NewProperty("RECURRENCE-ID", "20260404T100000", zone)
		override, ok := findEvent(vevents(SettingPartstat("DECLINED", weekend, Own{me}, &recurrence)), "20260404T100000")
		if end, _ := override.First("DTEND"); !ok || end.Value != "20260406T100000" || end.Param("TZID") != "Europe/Stockholm" {
			t.Errorf("the wall clock length across a change of daylight saving time: %+v", end)
		}
		recurrence = NewProperty("RECURRENCE-ID", "20261210T100000", zone)
		override, ok = findEvent(vevents(SettingPartstat("DECLINED", zonedWeekly(t, ""), Own{me}, &recurrence)), "20261210T100000")
		if end, _ := override.First("DTEND"); !ok || end.Value != "20261210T110000" || end.Param("TZID") != "Europe/Stockholm" {
			t.Errorf("the length across zones: %+v", end)
		}
	})

	step(t, "a reply is the owner's answer alone, with its comment on one line, and only where there is someone to tell", func(t *testing.T) {
		reply, ok := Reply(storedCopy(t, outlook(t, map[string]string{"SEQUENCE": "3"})), me, "ACCEPTED", nil, replyNow, "")
		if !ok || value(reply, "METHOD") != "REPLY" || value(reply, "PRODID") != "-//Outwright//Outwright//EN" || len(vevents(reply)) != 1 {
			t.Fatalf("got %v %+v", ok, reply)
		}
		event := vevents(reply)[0]
		start, _ := event.First("DTSTART")
		own, _ := ownLine(event)
		if _, rsvp := own.LookupParam("RSVP"); value(event, "UID") != "040000008200E00074C5B7101A82E00800000000outlook1" || value(event, "SEQUENCE") != "3" ||
			value(event, "DTSTAMP") != "20261026T073320Z" || start.Param("TZID") != "W. Europe Standard Time" || !has(event, "DTEND") ||
			value(event, "ORGANIZER") != "mailto:org@example.org" || len(event.All("ATTENDEE")) != 1 || own.Param("PARTSTAT") != "ACCEPTED" || rsvp || len(event.Components) != 0 {
			t.Errorf("got %+v", event)
		}
		for _, absent := range []string{"DESCRIPTION", "ATTACH", "LOCATION", "X-MICROSOFT-CDO-BUSYSTATUS", "RECURRENCE-ID"} {
			if has(event, absent) {
				t.Errorf("%s is there", absent)
			}
		}
		if back := mustITIP(t, Write(reply), ""); back.Method != MethodReply || !SenderMayApply(back, me) {
			t.Errorf("back %+v", back)
		}
		recurrence := NewProperty("RECURRENCE-ID", "20261117T080000Z")
		occurrence, _ := Reply(storedCopy(t, google(t, "REQUEST")), me, "TENTATIVE", &recurrence, replyNow, " Away\r\nuntil Monday\x00 ")
		oe := vevents(occurrence)[0]
		if value(oe, "RECURRENCE-ID") != "20261117T080000Z" || value(oe, "DTEND") != "20261117T083000Z" || ownPartstat(oe) != "TENTATIVE" {
			t.Errorf("an occurrence reply: %+v", oe)
		}
		if c, _ := oe.First("COMMENT"); c.Text() != "Away  until Monday" {
			t.Errorf("comment %q", c.Text())
		}
		if blank, _ := Reply(storedCopy(t, google(t, "REQUEST")), me, "DECLINED", nil, replyNow, " \r\n"); has(vevents(blank)[0], "COMMENT") {
			t.Error("an empty comment was sent")
		}
		if _, ok := Reply(storedCopy(t, outlook(t, nil)), "stranger@example.org", "ACCEPTED", nil, time.Now(), ""); ok {
			t.Error("a stranger replied")
		}
		noOrganizer := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:o@example.org", "ATTENDEE:mailto:me@example.org", "END:VEVENT", "END:VCALENDAR"))
		if _, ok := Reply(noOrganizer, me, "ACCEPTED", nil, time.Now(), ""); ok {
			t.Error("a reply without organizer")
		}
	})

	step(t, "the client answers only when the organizer says so, and keeps what is the owner's over a held copy", func(t *testing.T) {
		plain := storedCopy(t, stalwart(t))
		withAgent := SettingScheduleAgentClient(plain)
		organizer, _ := vevents(withAgent)[0].First("ORGANIZER")
		if RepliesByClient(plain) || !RepliesByClient(withAgent) || organizer.Param("SCHEDULE-AGENT") != "CLIENT" || organizer.Param("CN") != "Org" {
			t.Errorf("organizer %+v", organizer)
		}
		twice, _ := vevents(SettingScheduleAgentClient(withAgent))[0].First("ORGANIZER")
		if n := len(slices.DeleteFunc(slices.Clone(twice.Params), func(p Parameter) bool { return p.Name != "SCHEDULE-AGENT" })); n != 1 {
			t.Errorf("%d agents", n)
		}
		none := mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:n@example.org", "ORGANIZER;SCHEDULE-AGENT=NONE:mailto:org@example.org", "END:VEVENT", "END:VCALENDAR"))
		if RepliesByClient(none) {
			t.Error("NONE")
		}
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
		reasked := KeepingOwn(event("20261202T090000Z", "ORGANIZER", "NEEDS-ACTION", false), held, Own{me})
		if !RepliesByClient(reasked) || ownPartstat(vevents(reasked)[0]) != "NEEDS-ACTION" || !slices.Equal(names(vevents(reasked)[0].Components), []string{"VALARM"}) {
			t.Errorf("a moved meeting asks again: %+v", reasked)
		}
		if RepliesByClient(KeepingOwn(withAgent, event("20261201T090000Z", "ORGANIZER", "ACCEPTED", false), Own{me})) {
			t.Error("the agent was not taken from the held copy")
		}
	})

	step(t, "a counter proposal and its decline round trip, and a forward keeps the organiser and the guests", func(t *testing.T) {
		start, end := NewProperty("DTSTART", "20261110T130000Z"), NewProperty("DTEND", "20261110T140000Z")
		recurrence := NewProperty("RECURRENCE-ID", "20261117T080000Z")
		counter, ok := Counter(storedCopy(t, google(t, "REQUEST")), me, "DECLINED", &recurrence, start, end, "Later?\r\n\x00", replyNow)
		if !ok {
			t.Fatal("no counter")
		}
		m := mustITIP(t, Write(counter), "")
		if m.Method != MethodCounter || m.RecurrenceID == nil || m.RecurrenceID.Value != "20261117T080000Z" ||
			len(m.Attendees) != 1 || m.Attendees[0].Email != me || m.Attendees[0].Partstat != "DECLINED" || !SenderMayApply(m, me) || SenderMayApply(m, organizerAt) {
			t.Fatalf("got %+v", m)
		}
		if s, e, note, ok := ProposalOf(m); !ok || s.Value != "20261110T130000Z" || e.Value != "20261110T140000Z" || note != "Later?" {
			t.Errorf("proposal %v %v %q %v", s, e, note, ok)
		}
		if held := mustITIP(t, google(t, "REQUEST"), ""); m.UID != held.UID || m.Sequence != held.Sequence || has(vevents(counter)[0], "DURATION") {
			t.Errorf("uid %s sequence %d", m.UID, m.Sequence)
		}
		decline, ok := DeclineCounter(storedCopy(t, outlook(t, map[string]string{"SEQUENCE": "2"})), "Bo@example.org", nil, replyNow)
		if !ok {
			t.Fatal("no decline")
		}
		d := mustITIP(t, Write(decline), "")
		if d.Method != MethodDeclineCounter || d.Organizer != organizerAt || d.Sequence != 2 || len(d.Attendees) != 1 || d.Attendees[0].Email != "bo@example.org" || !SenderMayApply(d, organizerAt) {
			t.Errorf("decline %+v", d)
		}
		forwarded, ok := Forwarded(storedCopy(t, outlook(t, nil)))
		if !ok {
			t.Fatal("not forwarded")
		}
		f := mustITIP(t, Write(forwarded), "")
		if f.Method != MethodRequest || f.Organizer != organizerAt || len(f.Attendees) != 2 || !SenderMayApply(f, organizerAt) {
			t.Errorf("forward %+v", f)
		}
		for _, e := range vevents(forwarded) {
			if len(e.Components) != 0 {
				t.Error("the owner's alarm went along")
			}
		}
		if !DisallowsCounter(vevents(mustRead(t, ics("BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:x", "X-MICROSOFT-DISALLOW-COUNTER:TRUE", "END:VEVENT", "END:VCALENDAR")))[0]) ||
			DisallowsCounter(vevents(storedCopy(t, outlook(t, nil)))[0]) {
			t.Error("DisallowsCounter")
		}
		invited := Inviting(mustITIP(t, outlook(t, nil), ""), "Cy@Example.org")
		read := mustITIP(t, Write(invited.Calendar), "")
		found := 0
		for _, a := range read.Attendees {
			if a.Email == "cy@example.org" && a.Partstat == "NEEDS-ACTION" {
				found++
			}
		}
		if found != 1 || len(Inviting(invited, "cy@example.org").Attendees) != len(invited.Attendees) {
			t.Errorf("the recipient was added %d times: %+v", found, read.Attendees)
		}
	})
}
