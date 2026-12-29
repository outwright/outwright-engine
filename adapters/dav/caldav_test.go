// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"errors"
	"math/rand/v2"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
)

// step runs one step of a scenario and ends the scenario when it fails: the steps after it build
// on the state it leaves.
func step(t *testing.T, name string, body func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, body) {
		t.FailNow()
	}
}

// The CalDAV client against the fake server, one calendar of events added to as the steps go.
func TestCalDAVAgainstTheFakeServer(t *testing.T) {
	ca := fakes.NewCA(t)
	server := davserver.StartCalDAV(t, davserver.Options{CA: ca})
	context := server.URL("/")
	secure := account("secret")
	secure.HTTP = NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()})
	client := NewCalDAV(secure, context)

	var work *url.URL
	step(t, "calendars are found with their colour, kind and rights, and none is skipped silently", func(t *testing.T) {
		work = server.AddCalendar("Work", davserver.Calendar{Color: "#D04A2FFF"})
		server.AddCalendar("Tasks", davserver.Calendar{Components: []string{"VTODO"}})
		server.AddCalendar("Shared", davserver.Calendar{ReadOnly: true})
		calendars, err := client.Calendars(bg)
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]Calendar{}
		for _, cal := range calendars {
			byName[cal.Name] = cal
		}
		if len(byName) != 3 {
			t.Fatalf("%+v", calendars)
		}
		if w := byName["Work"]; w.Color != "#D04A2F" || !w.HoldsEvents || w.ReadOnly || !w.OffersSyncCollection || w.CTag == "" || w.SyncToken == "" {
			t.Errorf("work %+v", w)
		}
		if byName["Tasks"].HoldsEvents {
			t.Error("tasks hold events")
		}
		if shared := byName["Shared"]; !shared.ReadOnly || !shared.HoldsEvents {
			t.Errorf("shared %+v", shared)
		}
		for text, want := range map[string]string{"#d04a2f": "#D04A2F", "#D04A2FFF": "#D04A2F", "#０１２３４５": "", "D04A2F": ""} {
			if got := color(text); got != want {
				t.Errorf("colour %q: %q", text, got)
			}
		}
		rng := rand.New(rand.NewPCG(7, 0))
		alphabet := append(strings.Split("#0123456789abcdefABCDEFgG \n０１２３ＡＢＣ٣é", ""), "́", "\r\n")
		for range 500 {
			var b strings.Builder
			for range rng.IntN(11) {
				b.WriteString(alphabet[rng.IntN(len(alphabet))])
			}
			if got := color(b.String()); got != "" && (len(got) != 7 || got[0] != '#' || strings.Trim(got[1:], "0123456789ABCDEF") != "") {
				t.Errorf("%q gave %q", b.String(), got)
			}
		}
	})

	step(t, "scheduling is what the server says, by its DAV header", func(t *testing.T) {
		if schedules, err := client.Schedules(bg); err != nil || !schedules {
			t.Errorf("%v %v", schedules, err)
		}
		server.StopAutoScheduling()
		if plain, err := client.Schedules(bg); err != nil || plain {
			t.Errorf("without calendar-auto-schedule: %v %v", plain, err)
		}
	})

	step(t, "a time-range lists only the window, zoned events and series included", func(t *testing.T) {
		server.PutEvent(string(calEvent("old", "20200301T100000Z", "")), "old", work)
		server.PutEvent(string(calEvent("now", "20260315T100000Z", "")), "now", work)
		server.PutEvent(string(calEvent("series", "20190101T090000Z", "FREQ=WEEKLY")), "series", work)
		zoned := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VTIMEZONE\r\n" +
			"TZID:Europe/Stockholm\r\nBEGIN:STANDARD\r\nDTSTART:20261025T030000\r\n" +
			"RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\n" +
			"END:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:zoned\r\nDTSTAMP:20200101T000000Z\r\n" +
			"DTSTART;TZID=Europe/Stockholm:20200301T100000\r\nSUMMARY:zoned\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		server.PutEvent(zoned, "zoned", work)
		etags, err := client.ETags(bg, work, year(2026), year(2027))
		if err != nil || !slices.Equal(keyNames(etags), []string{"now.ics", "series.ics"}) {
			t.Errorf("%v %v", keyNames(etags), err)
		}
		if got := utc(time.Date(2026, 3, 15, 11, 0, 0, 0, time.FixedZone("CET", 3600))); got != "20260315T100000Z" {
			t.Errorf("a time is written in UTC: %s", got)
		}
		for _, uid := range []string{"old", "now", "series", "zoned"} {
			server.RemoveEvent(uid, work)
		}
	})

	step(t, "sync-collection reports changes and removals, and a forgotten token is told", func(t *testing.T) {
		for _, uid := range []string{"a", "b", "c"} {
			server.PutEvent(string(plainEvent(uid)), uid, work)
		}
		first, err := client.Changes(bg, work, "")
		if err != nil || !slices.Equal(names(first.Changed, changeHref), []string{"a.ics", "b.ics", "c.ics"}) || first.Token == "" {
			t.Fatalf("%+v %v", first, err)
		}
		server.PutEvent(string(calEvent("b", "20260316T100000Z", "")), "b", work)
		server.RemoveEvent("c", work)
		second, err := client.Changes(bg, work, first.Token)
		if err != nil || !slices.Equal(names(second.Changed, changeHref), []string{"b.ics"}) || !slices.Equal(names(second.Removed, itself), []string{"c.ics"}) ||
			second.Token == "" || second.Token == first.Token {
			t.Errorf("%+v %v", second, err)
		}
		server.ForgetSyncTokens()
		if _, err := client.Changes(bg, work, second.Token); !errors.Is(err, ErrTokenInvalid) {
			t.Errorf("a forgotten token: %v", err)
		}
	})

	step(t, "a multiget reads in batches of the batch size, every event with its ETag", func(t *testing.T) {
		for i := range 7 {
			uid := "u" + strconv.Itoa(i)
			server.PutEvent(string(plainEvent(uid)), uid, work)
		}
		batched := NewCalDAV(secure, context)
		batched.client.Limits.MultigetBatch = 3
		etags, err := batched.ETags(bg, work, year(2026), year(2027))
		if err != nil || len(etags) < 7 {
			t.Fatalf("%d %v", len(etags), err)
		}
		total := len(etags)
		before := reports(server.Requests())
		found, err := batched.Resources(bg, work, hrefsOf(t, etags))
		if err != nil || len(found) != total {
			t.Fatalf("%d %v", len(found), err)
		}
		if n := reports(server.Requests()) - before; n != (total+2)/3 {
			t.Errorf("%d reports for %d events in batches of 3", n, total)
		}
		for _, r := range found {
			uid := strings.TrimSuffix(base(r.Href), ".ics")
			if etags[r.Href.String()] != r.ETag || !strings.Contains(string(r.Data), "UID:"+uid+"\r\n") {
				t.Errorf("%s: %q", r.Href, r.ETag)
			}
		}
	})

	step(t, "a put and a delete use preconditions, and a refused write keeps its condition", func(t *testing.T) {
		href := work.JoinPath("new.ics")
		created, err := client.Put(bg, href, plainEvent("new"), "")
		if err != nil || created.ETag == "" {
			t.Fatalf("%+v %v", created, err)
		}
		if _, err := client.Put(bg, href, calEvent("new", "20260401T100000Z", ""), `"stale"`); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("stale put: %v", err)
		}
		if server.Events(work)["new"] != string(plainEvent("new")) {
			t.Error("a stale put went through")
		}
		if err := client.Delete(bg, href, `"stale"`, true); !errors.Is(err, ErrPreconditionFailed) {
			t.Errorf("stale delete: %v", err)
		}
		updated, err := client.Put(bg, href, calEvent("new", "20260402T100000Z", ""), created.ETag)
		if err != nil || updated.ETag == "" || updated.ETag == created.ETag {
			t.Fatalf("%+v %v", updated, err)
		}
		if err := client.Delete(bg, href, updated.ETag, true); err != nil {
			t.Fatal(err)
		}
		if _, ok := server.Events(work)["new"]; ok {
			t.Error("not deleted")
		}
		if err := client.Delete(bg, href, created.ETag, true); err != nil {
			t.Errorf("deleting what is gone: %v", err)
		}
		shared := server.AddCalendar("ReadOnly", davserver.Calendar{ReadOnly: true})
		_, err = client.Put(bg, shared.JoinPath("new.ics"), plainEvent("new"), "")
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindStatus || e.Status != 403 || e.Condition != "need-privileges" {
			t.Errorf("a refused write: %v (%+v)", err, e)
		}
	})

	step(t, "a forbidden attendee change is told apart from a stale ETag, and the owner's answer is taken", func(t *testing.T) {
		invited := func(start, partstat string) []byte {
			return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VEVENT\r\nUID:inv\r\n" +
				"DTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\nSUMMARY:Review\r\n" +
				"ORGANIZER:mailto:boss@example.org\r\n" +
				"ATTENDEE;PARTSTAT=" + partstat + ":mailto:jk@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
		}
		server.PutEvent(string(invited("20260315T100000Z", "NEEDS-ACTION")), "inv", work)
		server.RefuseAttendeeChanges()
		href := work.JoinPath("inv.ics")
		fetched, err := client.Fetch(bg, work, []*url.URL{href})
		if err != nil || len(fetched.Found) != 1 {
			t.Fatalf("%+v %v", fetched, err)
		}
		etag := fetched.Found[0].ETag
		if _, err := client.Put(bg, href, invited("20260316T100000Z", "NEEDS-ACTION"), etag); !errors.Is(err, ErrAttendeeChangeRefused) {
			t.Errorf("got %v", err)
		}
		if _, err := client.Put(bg, href, invited("20260315T100000Z", "ACCEPTED"), etag); err != nil {
			t.Fatal(err)
		}
		if server.Events(work)["inv"] != string(invited("20260315T100000Z", "ACCEPTED")) {
			t.Error("the answer was not taken")
		}
	})

	step(t, "a schedule tag comes with reads and writes of an object the server schedules, and events are found by UID", func(t *testing.T) {
		server.PutEvent(string(plainEvent("plain")), "plain", work)
		server.PutEvent(string(plainEvent("kept")), "kept", work)
		server.MarkScheduled("kept", work)
		plain, kept := work.JoinPath("plain.ics"), work.JoinPath("kept.ics")
		fetched, err := client.Fetch(bg, work, []*url.URL{plain, kept})
		if err != nil {
			t.Fatal(err)
		}
		var keptCopy, plainCopy Resource
		for _, r := range fetched.Found {
			switch base(r.Href) {
			case "kept.ics":
				keptCopy = r
			case "plain.ics":
				plainCopy = r
			}
		}
		if keptCopy.ScheduleTag == "" || plainCopy.ScheduleTag != "" {
			t.Fatalf("kept %q plain %q", keptCopy.ScheduleTag, plainCopy.ScheduleTag)
		}
		if rewritten, err := client.Put(bg, kept, calEvent("kept", "20260316T100000Z", ""), keptCopy.ETag); err != nil || rewritten.ScheduleTag != keptCopy.ScheduleTag || rewritten.ETag == "" {
			t.Errorf("%+v %v", rewritten, err)
		}
		if written, err := client.Put(bg, plain, calEvent("plain", "20260316T100000Z", ""), plainCopy.ETag); err != nil || written.ScheduleTag != "" {
			t.Errorf("%+v %v", written, err)
		}
		server.PutEvent(string(plainEvent("a&b@example.org")), "first", work)
		server.MarkScheduled("first", work)
		found, err := client.EventsWithUID(bg, work, "a&b@example.org")
		if err != nil || !slices.Equal(names(found, resourceHref), []string{"first.ics"}) || found[0].ScheduleTag == "" {
			t.Errorf("%+v %v", found, err)
		}
		if none, err := client.EventsWithUID(bg, work, "missing@example.org"); err != nil || len(none) != 0 {
			t.Errorf("%+v %v", none, err)
		}
	})

	step(t, "a redirect off the domain sends no password, and a home on another host gets no credential", func(t *testing.T) {
		offDomain := davserver.StartCalDAV(t, davserver.Options{})
		offDomain.RedirectWellKnown("/hop/")
		offDomain.Redirect("/hop/", "https://other.example.net/dav/")
		_, err := calDAV(offDomain.URL("/").JoinPath(".well-known/caldav")).Calendars(bg)
		checkOffDomain(t, offDomain.Requests(), err, "/.well-known/caldav")

		home := davserver.StartCalDAV(t, davserver.Options{})
		other := davserver.StartCalDAV(t, davserver.Options{})
		other.AddCalendar("Elsewhere", davserver.Calendar{})
		home.NameCalendarHome("http://localhost:" + other.URL("/").Port() + "/calendars/")
		if _, err := calDAV(home.URL("/")).Calendars(bg); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("got %v", err)
		}
		requests := other.Requests()
		if len(requests) == 0 {
			t.Fatal("the other host was not asked")
		}
		for _, r := range requests {
			if r.Authorization != "" {
				t.Errorf("%s %s carried %q", r.Method, r.Path, r.Authorization)
			}
		}
	})
}
