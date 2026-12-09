// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"encoding/base64"
	"errors"
	"math/rand/v2"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

// The tests of Tests/OutwrightDAVTests/CalDAVClientTests.swift.

var bg = context.Background()

func startCalDAV(t *testing.T) (*davserver.CalDAV, *url.URL) {
	t.Helper()
	server := davserver.StartCalDAV(t, davserver.Options{})
	return server, server.URL("/")
}

func account(password string) Client {
	return Client{User: "jk@example.org", Password: model.NewSecret(password), Hosts: []string{"127.0.0.1"}}
}

func calDAV(context *url.URL) *CalDAV { return NewCalDAV(account("secret"), context) }

func calEvent(uid, start, rule string) []byte {
	recurrence := ""
	if rule != "" {
		recurrence = "RRULE:" + rule + "\r\n"
	}
	return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\n" +
		"DTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\n" + recurrence + "SUMMARY:" + uid + "\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
}

func plainEvent(uid string) []byte { return calEvent(uid, "20260315T100000Z", "") }

func year(y int) time.Time { return time.Unix(int64(float64(y-1970)*365.25*86_400), 0) }

func base(u *url.URL) string { return path.Base(u.Path) }

func names[T any](items []T, href func(T) *url.URL) []string {
	var out []string
	for _, item := range items {
		out = append(out, base(href(item)))
	}
	slices.Sort(out)
	return out
}

func keyNames(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, path.Base(k))
	}
	slices.Sort(out)
	return out
}

func resourceHref(r Resource) *url.URL { return r.Href }
func changeHref(c Change) *url.URL     { return c.Href }
func itself(u *url.URL) *url.URL       { return u }

func TestFindsCalendarsAndSkipsNothingSilently(t *testing.T) {
	ca := fakes.NewCA(t)
	server := davserver.StartCalDAV(t, davserver.Options{CA: ca})
	server.AddCalendar("Work", davserver.Calendar{Color: "#D04A2FFF"})
	server.AddCalendar("Tasks", davserver.Calendar{Components: []string{"VTODO"}})
	server.AddCalendar("Shared", davserver.Calendar{ReadOnly: true})
	c := account("secret")
	c.HTTP = NewHTTPClient(lineconn.Options{RootCAs: ca.Pool()})
	calendars, err := NewCalDAV(c, server.URL("/")).Calendars(bg)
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
	work := byName["Work"]
	if work.Color != "#D04A2F" || !work.HoldsEvents || work.ReadOnly || !work.OffersSyncCollection || work.CTag == "" || work.SyncToken == "" {
		t.Errorf("work %+v", work)
	}
	if byName["Tasks"].HoldsEvents {
		t.Error("tasks hold events")
	}
	if shared := byName["Shared"]; !shared.ReadOnly || !shared.HoldsEvents {
		t.Errorf("shared %+v", shared)
	}
}

func TestSchedulingIsWhatTheServerSays(t *testing.T) {
	server, context := startCalDAV(t)
	server.AddCalendar("Work", davserver.Calendar{})
	schedules, err := calDAV(context).Schedules(bg)
	if err != nil || !schedules {
		t.Errorf("%v %v", schedules, err)
	}
	// RFC 6638 › 2: no calendar-auto-schedule in the DAV header, no scheduling.
	server.StopAutoScheduling()
	if plain, err := calDAV(context).Schedules(bg); err != nil || plain {
		t.Errorf("%v %v", plain, err)
	}
}

func TestTimeRangeListsOnlyTheWindow(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	server.PutEvent(string(calEvent("old", "20200301T100000Z", "")), "old", cal)
	server.PutEvent(string(calEvent("now", "20260315T100000Z", "")), "now", cal)
	server.PutEvent(string(calEvent("series", "20190101T090000Z", "FREQ=WEEKLY")), "series", cal)
	etags, err := calDAV(context).ETags(bg, cal, year(2026), year(2027))
	if err != nil || !slices.Equal(keyNames(etags), []string{"now.ics", "series.ics"}) {
		t.Errorf("%v %v", keyNames(etags), err)
	}
}

func TestCalendarSyncCollectionReportsChangesAndRemovals(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	for _, uid := range []string{"a", "b", "c"} {
		server.PutEvent(string(plainEvent(uid)), uid, cal)
	}
	dav := calDAV(context)
	first, err := dav.Changes(bg, cal, "")
	if err != nil || !slices.Equal(names(first.Changed, changeHref), []string{"a.ics", "b.ics", "c.ics"}) || first.Token == "" {
		t.Fatalf("%+v %v", first, err)
	}
	server.PutEvent(string(calEvent("b", "20260316T100000Z", "")), "b", cal)
	server.RemoveEvent("c", cal)
	second, err := dav.Changes(bg, cal, first.Token)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names(second.Changed, changeHref), []string{"b.ics"}) || !slices.Equal(names(second.Removed, itself), []string{"c.ics"}) {
		t.Errorf("%+v", second)
	}
	if second.Token == "" || second.Token == first.Token {
		t.Errorf("token %q", second.Token)
	}
}

func TestCalendarForgottenTokenIsReported(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	server.PutEvent(string(plainEvent("a")), "a", cal)
	dav := calDAV(context)
	first, err := dav.Changes(bg, cal, "")
	if err != nil || first.Token == "" {
		t.Fatal(err)
	}
	server.ForgetSyncTokens()
	if _, err := dav.Changes(bg, cal, first.Token); !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("got %v", err)
	}
}

func reports(requests []davserver.Request) int {
	n := 0
	for _, r := range requests {
		if r.Method == "REPORT" {
			n++
		}
	}
	return n
}

func TestCalendarMultigetReadsInBatches(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	for i := range 250 {
		uid := "u" + strconv.Itoa(i)
		server.PutEvent(string(plainEvent(uid)), uid, cal)
	}
	dav := calDAV(context)
	etags, err := dav.ETags(bg, cal, year(2026), year(2027))
	if err != nil || len(etags) != 250 {
		t.Fatalf("%d %v", len(etags), err)
	}
	found, err := dav.Resources(bg, cal, hrefsOf(t, etags))
	if err != nil || len(found) != 250 {
		t.Fatalf("%d %v", len(found), err)
	}
	if n := reports(server.Requests()); n != 4 {
		t.Errorf("%d reports", n)
	}
	for _, r := range found {
		uid := strings.TrimSuffix(base(r.Href), ".ics")
		if etags[r.Href.String()] != r.ETag || !strings.Contains(string(r.Data), "UID:"+uid+"\r\n") {
			t.Errorf("%s: %q", r.Href, r.ETag)
		}
	}
}

func hrefsOf(t *testing.T, etags map[string]string) []*url.URL {
	t.Helper()
	var out []*url.URL
	for k := range etags {
		out = append(out, mustURL(t, k))
	}
	return out
}

func TestPutAndDeleteUsePreconditions(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	dav := calDAV(context)
	href := cal.JoinPath("new.ics")
	created, err := dav.Put(bg, href, plainEvent("new"), "")
	if err != nil || created.ETag == "" {
		t.Fatalf("%+v %v", created, err)
	}
	if _, err := dav.Put(bg, href, calEvent("new", "20260401T100000Z", ""), `"stale"`); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("stale put: %v", err)
	}
	if server.Events(cal)["new"] != string(plainEvent("new")) {
		t.Error("a stale put went through")
	}
	if err := dav.Delete(bg, href, `"stale"`, true); !errors.Is(err, ErrPreconditionFailed) {
		t.Errorf("stale delete: %v", err)
	}
	if _, ok := server.Events(cal)["new"]; !ok {
		t.Error("a stale delete went through")
	}
	updated, err := dav.Put(bg, href, calEvent("new", "20260402T100000Z", ""), created.ETag)
	if err != nil || updated.ETag == "" || updated.ETag == created.ETag {
		t.Fatalf("%+v %v", updated, err)
	}
	if err := dav.Delete(bg, href, updated.ETag, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := server.Events(cal)["new"]; ok {
		t.Error("not deleted")
	}
	if err := dav.Delete(bg, href, created.ETag, true); err != nil {
		t.Errorf("deleting what is gone: %v", err)
	}
}

// TestAForbiddenAttendeeChangeIsToldApart: RFC 6638 › 3.2.2.1: a server may refuse an attendee's
// change to what the organiser controls; the refusal is told apart from a stale ETag, and the
// owner's answer is still taken.
func TestAForbiddenAttendeeChangeIsToldApart(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	invited := func(start, partstat string) []byte {
		return []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VEVENT\r\nUID:inv\r\n" +
			"DTSTAMP:20260101T000000Z\r\nDTSTART:" + start + "\r\nSUMMARY:Review\r\n" +
			"ORGANIZER:mailto:boss@example.org\r\n" +
			"ATTENDEE;PARTSTAT=" + partstat + ":mailto:jk@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	}
	server.PutEvent(string(invited("20260315T100000Z", "NEEDS-ACTION")), "inv", cal)
	server.RefuseAttendeeChanges()
	dav := calDAV(context)
	href := cal.JoinPath("inv.ics")
	fetched, err := dav.Fetch(bg, cal, []*url.URL{href})
	if err != nil || len(fetched.Found) != 1 {
		t.Fatalf("%+v %v", fetched, err)
	}
	etag := fetched.Found[0].ETag
	if _, err := dav.Put(bg, href, invited("20260316T100000Z", "NEEDS-ACTION"), etag); !errors.Is(err, ErrAttendeeChangeRefused) {
		t.Errorf("got %v", err)
	}
	if _, err := dav.Put(bg, href, invited("20260315T100000Z", "ACCEPTED"), etag); err != nil {
		t.Fatal(err)
	}
	if server.Events(cal)["inv"] != string(invited("20260315T100000Z", "ACCEPTED")) {
		t.Error("the answer was not taken")
	}
}

// TestScheduleTagComesWithReadsAndWrites: RFC 6638: an object the server schedules comes with its
// Schedule-Tag, from a multiget and in the answer to a write; one it does not schedule has none.
func TestScheduleTagComesWithReadsAndWrites(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	server.PutEvent(string(plainEvent("plain")), "plain", cal)
	server.PutEvent(string(plainEvent("kept")), "kept", cal)
	server.MarkScheduled("kept", cal)
	dav := calDAV(context)
	plain, kept := cal.JoinPath("plain.ics"), cal.JoinPath("kept.ics")
	fetched, err := dav.Fetch(bg, cal, []*url.URL{plain, kept})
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
	rewritten, err := dav.Put(bg, kept, calEvent("kept", "20260316T100000Z", ""), keptCopy.ETag)
	if err != nil || rewritten.ScheduleTag != keptCopy.ScheduleTag || rewritten.ETag == "" {
		t.Errorf("%+v %v", rewritten, err)
	}
	plainWritten, err := dav.Put(bg, plain, calEvent("plain", "20260316T100000Z", ""), plainCopy.ETag)
	if err != nil || plainWritten.ScheduleTag != "" {
		t.Errorf("%+v %v", plainWritten, err)
	}
}

func TestEventsAreFoundByUID(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	server.PutEvent(string(plainEvent("a&b@example.org")), "first", cal)
	server.PutEvent(string(plainEvent("other@example.org")), "second", cal)
	server.MarkScheduled("first", cal)
	found, err := calDAV(context).EventsWithUID(bg, cal, "a&b@example.org")
	if err != nil || !slices.Equal(names(found, resourceHref), []string{"first.ics"}) || found[0].ScheduleTag == "" {
		t.Errorf("%+v %v", found, err)
	}
	if none, err := calDAV(context).EventsWithUID(bg, cal, "missing@example.org"); err != nil || len(none) != 0 {
		t.Errorf("%+v %v", none, err)
	}
}

func checkOffDomain(t *testing.T, requests []davserver.Request, err error, wellKnown string) {
	t.Helper()
	if !errors.Is(err, &Error{Kind: KindOffDomainRedirect, Host: "other.example.net"}) {
		t.Errorf("got %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("jk@example.org:secret"))
	var paths []string
	for _, r := range requests {
		paths = append(paths, r.Path)
		if r.Authorization != want {
			t.Errorf("%s with %q", r.Path, r.Authorization)
		}
	}
	if !slices.Equal(paths, []string{wellKnown, "/hop/"}) {
		t.Errorf("asked %v", paths)
	}
}

func TestCalendarOffDomainRedirectSendsNoPassword(t *testing.T) {
	server, context := startCalDAV(t)
	server.RedirectWellKnown("/hop/")
	server.Redirect("/hop/", "https://other.example.net/dav/")
	_, err := calDAV(context.JoinPath(".well-known/caldav")).Calendars(bg)
	checkOffDomain(t, server.Requests(), err, "/.well-known/caldav")
}

func TestZonedEventOutsideTheWindowIsNotListed(t *testing.T) {
	server, context := startCalDAV(t)
	cal := server.AddCalendar("Work", davserver.Calendar{})
	zoned := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VTIMEZONE\r\n" +
		"TZID:Europe/Stockholm\r\nBEGIN:STANDARD\r\nDTSTART:20261025T030000\r\n" +
		"RRULE:FREQ=YEARLY;BYMONTH=10;BYDAY=-1SU\r\nTZOFFSETFROM:+0200\r\nTZOFFSETTO:+0100\r\n" +
		"END:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:zoned\r\nDTSTAMP:20200101T000000Z\r\n" +
		"DTSTART;TZID=Europe/Stockholm:20200301T100000\r\nSUMMARY:zoned\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	server.PutEvent(zoned, "zoned", cal)
	etags, err := calDAV(context).ETags(bg, cal, year(2026), year(2027))
	if err != nil || len(etags) != 0 {
		t.Errorf("%v %v", etags, err)
	}
}

func TestColourNeedsASCIIHexDigits(t *testing.T) {
	for text, want := range map[string]string{"#d04a2f": "#D04A2F", "#D04A2FFF": "#D04A2F", "#０１２３４５": "", "D04A2F": ""} {
		if got := color(text); got != want {
			t.Errorf("%q: %q", text, got)
		}
	}
}

func TestColourIsEmptyOrSevenASCIICharacters(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 0))
	alphabet := append(strings.Split("#0123456789abcdefABCDEFgG \n０１２３ＡＢＣ٣é", ""), "́", "\r\n")
	for range 5_000 {
		var b strings.Builder
		for range rng.IntN(11) {
			b.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		got := color(b.String())
		if got == "" {
			continue
		}
		if len(got) != 7 || got[0] != '#' || strings.Trim(got[1:], "0123456789ABCDEF") != "" {
			t.Errorf("%q gave %q", b.String(), got)
		}
	}
}

func TestATimeIsWrittenInUTC(t *testing.T) {
	if got := utc(time.Date(2026, 3, 15, 11, 0, 0, 0, time.FixedZone("CET", 3600))); got != "20260315T100000Z" {
		t.Errorf("%s", got)
	}
}

// TestAHomeOnAnotherHostGetsNoCredential: the principal names a calendar home on a host the
// account was not given; the request there goes without the password, and is refused.
func TestAHomeOnAnotherHostGetsNoCredential(t *testing.T) {
	server, context := startCalDAV(t)
	other := davserver.StartCalDAV(t, davserver.Options{})
	other.AddCalendar("Elsewhere", davserver.Calendar{})
	server.NameCalendarHome("http://localhost:" + other.URL("/").Port() + "/calendars/")
	if _, err := calDAV(context).Calendars(bg); !errors.Is(err, ErrUnauthorized) {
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
}
