// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davserver

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// CalDAV is a fake CalDAV server: calendars under /calendars/, events at <calendar><uid>.ics.
// /.well-known/caldav redirects to the principal (or where RedirectWellKnown says) without asking
// for credentials. It schedules (RFC 6638) until StopAutoScheduling.
type CalDAV struct {
	*core
	offersSync    bool
	calendars     map[string]*calendar
	calendarCount int
	multigets     [][]string
	dropPut       bool
	dropDelete    bool
	autoSchedules bool
	// changeNextCreate stores the next create and then changes it, as a server may: the PUT is
	// answered with the ETag of what was sent, not of what is held.
	changeNextCreate bool
	// putsWithoutScheduleTag leaves Schedule-Tag out of PUT answers, as a server may (RFC 6638
	// › 3.2.10 asks for it only on some writes).
	putsWithoutScheduleTag bool
	// refusesAttendeeChanges refuses an attendee's PUT changing what the organiser controls.
	refusesAttendeeChanges bool
	refuseUIDLookup        bool
	// homeHref is the calendar-home-set the principal names; calendarHome when empty.
	homeHref      string
	scheduleCount int
	serverReplies []ServerReply
	created       []Created
}

// Calendar is how AddCalendar makes a calendar.
type Calendar struct {
	// Color is its calendar-color; none when empty.
	Color string
	// Components are its supported components; VEVENT when none.
	Components []string
	ReadOnly   bool
}

// ServerReply is an iMIP REPLY the server sent itself: one per PUT that changed the owner's
// PARTSTAT in an attendee's object it schedules, and a DECLINED per attendee DELETE of one without
// Schedule-Reply: F.
type ServerReply struct {
	UID, Partstat string
}

// Created is an object a PUT created, as it was created.
type Created struct {
	UID, ICS string
}

type event struct {
	ics, etag string
	modified  int
	// scheduleTag is set for an object the server's own scheduling keeps (RFC 6638).
	scheduleTag string
}

type calendar struct {
	name, color string
	components  []string
	readOnly    bool
	events      map[string]*event
	removed     map[string]int
	ctag        int
}

const calendarHome = "/calendars/"

// StartCalDAV starts a fake CalDAV server for the length of the test.
func StartCalDAV(t testing.TB, o Options) *CalDAV {
	t.Helper()
	s := &CalDAV{core: newCore(o, "/.well-known/caldav"), offersSync: !o.NoSyncCollection,
		calendars: map[string]*calendar{}, autoSchedules: true}
	s.start(t, o, s)
	return s
}

func (s *CalDAV) store(ics, uid, path string) string {
	cal, ok := s.calendars[path]
	if !ok {
		return ""
	}
	now := s.bump()
	etag := `"` + strconv.Itoa(now) + `"`
	tag := ""
	if old, ok := cal.events[uid]; ok {
		tag = old.scheduleTag
	}
	cal.events[uid] = &event{ics: ics, etag: etag, modified: now, scheduleTag: tag}
	delete(cal.removed, uid)
	cal.ctag = now
	return etag
}

func (s *CalDAV) remove(uid, path string) {
	cal, ok := s.calendars[path]
	if !ok || cal.events[uid] == nil {
		return
	}
	now := s.bump()
	delete(cal.events, uid)
	cal.removed[uid] = now
	cal.ctag = now
}

type place int

const (
	nowhere place = iota
	atPrincipal
	atHome
	atCollection
	atMember
)

// locate is what path is: the principal, the home, a calendar, or an event in one.
func (s *CalDAV) locate(path string) (where place, collection, uid string) {
	switch {
	case path == "/" || path == principal:
		return atPrincipal, "", ""
	case path == calendarHome:
		return atHome, "", ""
	case s.calendars[path] != nil:
		return atCollection, path, ""
	}
	collection, uid, ok := locateMember(path, ".ics")
	if !ok || s.calendars[collection] == nil {
		return nowhere, "", ""
	}
	return atMember, collection, uid
}

func (s *CalDAV) preempt(request) (answer, bool) { return answer{}, false }

func (s *CalDAV) dropsAnswer(r request) bool {
	if r.method == http.MethodDelete && s.dropDelete {
		s.dropDelete = false
		return true
	}
	if r.method == http.MethodPut && s.dropPut {
		s.dropPut = false
		return true
	}
	return false
}

func (s *CalDAV) handle(r request) answer {
	switch r.method {
	case "PROPFIND":
		return s.propfind(r)
	case "REPORT":
		return s.report(r)
	case http.MethodPut:
		return s.put(r)
	case http.MethodDelete:
		return s.delete(r)
	case http.MethodOptions:
		classes := "1, 3, calendar-access"
		if s.autoSchedules {
			classes += ", calendar-auto-schedule"
		}
		return respond(http.StatusOK, [2]string{"DAV", classes})
	}
	return respond(http.StatusMethodNotAllowed)
}

const attendeeRefusal = `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:allowed-attendee-scheduling-object-change/></D:error>`

func (s *CalDAV) put(r request) answer {
	where, path, uid := s.locate(r.path)
	if where != atMember {
		return respond(http.StatusConflict)
	}
	cal := s.calendars[path]
	existing := cal.events[uid]
	etag := ""
	if existing != nil {
		etag = existing.etag
	}
	if refusal, ok := putRefusal(r, etag, existing != nil, cal.readOnly); ok {
		return refusal
	}
	text := r.body
	// RFC 6638 › 3.2.2.1: an attendee may not change the SCHEDULE-AGENT of a scheduling object.
	if existing != nil && existing.scheduleTag != "" && organizerAgent(existing.ics) != organizerAgent(text) {
		return answer{http.StatusPreconditionFailed, nil, attendeeRefusal}
	}
	if existing != nil && s.refusesAttendeeChanges && s.isAttendees(text) &&
		!slices.Equal(organiserFields(existing.ics), organiserFields(text)) {
		return answer{http.StatusForbidden, nil, attendeeRefusal}
	}
	// RFC 6638 › 3.2.2.3: a PARTSTAT changed over an attendee's object the server schedules
	// (SCHEDULE-AGENT SERVER, the default) is a REPLY from here. A create replies to no one.
	tag := ""
	if existing != nil {
		tag = existing.scheduleTag
	}
	if existing != nil && s.isAttendeeScheduled(text) {
		before := ownPartstatsByOccurrence(existing.ics, s.user)
		after := ownPartstatsByOccurrence(text, s.user)
		keys := make([]string, 0, len(after))
		for k := range after {
			keys = append(keys, k)
		}
		slices.Sort(keys) // the series (an empty key) first, then the occurrences
		for _, k := range keys {
			if b, ok := before[k]; ok && b == after[k] {
				continue
			}
			s.serverReplies = append(s.serverReplies, ServerReply{uid, after[k]})
			if tag == "" {
				s.scheduleCount++
				tag = `"st-` + strconv.Itoa(s.scheduleCount) + `"`
			}
			break
		}
	}
	if existing == nil {
		s.created = append(s.created, Created{uid, text})
	}
	newETag := s.store(text, uid, path)
	if existing == nil && s.changeNextCreate {
		s.changeNextCreate = false
		s.store(text+"\r\n", uid, path)
	}
	cal.events[uid].scheduleTag = tag
	header := [][2]string{{"ETag", newETag}}
	if tag != "" && !s.putsWithoutScheduleTag {
		header = append(header, [2]string{"Schedule-Tag", tag})
	}
	status := http.StatusNoContent
	if existing == nil {
		status = http.StatusCreated
	}
	return answer{status: status, header: header}
}

// isAttendeeScheduled is whether the object is an attendee's that the server schedules.
func (s *CalDAV) isAttendeeScheduled(ics string) bool {
	return s.isAttendees(ics) && s.autoSchedules && organizerAgent(ics) == "SERVER"
}

var (
	scheduleAgent = regexp.MustCompile(`;SCHEDULE-AGENT=([A-Za-z-]+)`)
	partstatParam = regexp.MustCompile(`;PARTSTAT=([A-Za-z-]+)`)
)

// organizerAgent is the SCHEDULE-AGENT on the first ORGANIZER, SERVER when it has none.
func organizerAgent(ics string) string {
	for _, line := range unfolded(ics) {
		if strings.HasPrefix(strings.ToUpper(line), "ORGANIZER") {
			if m := scheduleAgent.FindStringSubmatch(line); m != nil {
				return strings.ToUpper(m[1])
			}
			return "SERVER"
		}
	}
	return "SERVER"
}

// OwnPartstats is the PARTSTAT of every ATTENDEE line for user, in order (NEEDS-ACTION when it
// has none).
func OwnPartstats(ics, user string) []string {
	var out []string
	for _, line := range unfolded(ics) {
		if isOwn(line, user) {
			out = append(out, partstat(line))
		}
	}
	return out
}

// ownPartstatsByOccurrence is the PARTSTAT for user per VEVENT, by its RECURRENCE-ID value (""
// for the series).
func ownPartstatsByOccurrence(ics, user string) map[string]string {
	found := map[string]string{}
	recurrence, own, has := "", "", false
	for _, line := range unfolded(ics) {
		switch {
		case line == "BEGIN:VEVENT":
			recurrence, own, has = "", "", false
		case line == "END:VEVENT":
			if has {
				found[recurrence] = own
			}
		case strings.HasPrefix(strings.ToUpper(line), "RECURRENCE-ID") && strings.Contains(line, ":"):
			recurrence = line[strings.LastIndexByte(line, ':')+1:]
		case isOwn(line, user):
			own, has = partstat(line), true
		}
	}
	return found
}

// unfolded is the iCalendar text's lines with continuation lines joined.
func unfolded(ics string) []string {
	var lines []string
	for _, line := range strings.Split(ics, "\r\n") {
		if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && len(lines) > 0 {
			lines[len(lines)-1] += line[1:]
		} else {
			lines = append(lines, line)
		}
	}
	return lines
}

func isOwn(line, user string) bool {
	return strings.HasPrefix(strings.ToUpper(line), "ATTENDEE") && strings.HasSuffix(strings.ToLower(line), ":mailto:"+strings.ToLower(user))
}

func partstat(line string) string {
	if m := partstatParam.FindStringSubmatch(line); m != nil {
		return strings.ToUpper(m[1])
	}
	return "NEEDS-ACTION"
}

func (s *CalDAV) delete(r request) answer {
	where, path, uid := s.locate(r.path)
	if where != atMember || s.calendars[path].events[uid] == nil {
		return respond(http.StatusNotFound)
	}
	cal := s.calendars[path]
	ev := cal.events[uid]
	if refusal, ok := deleteRefusal(r, ev.etag, cal.readOnly); ok {
		return refusal
	}
	// RFC 6638 › 8.1: an attendee deleting an object the server schedules declines, unless the
	// request says Schedule-Reply: F.
	reply, _ := r.value("Schedule-Reply")
	if ev.scheduleTag != "" && strings.ToUpper(reply) != "F" && len(OwnPartstats(ev.ics, s.user)) > 0 &&
		!slices.ContainsFunc(unfolded(ev.ics), func(line string) bool {
			return strings.HasPrefix(strings.ToUpper(line), "ORGANIZER") && strings.HasSuffix(strings.ToLower(line), ":mailto:"+strings.ToLower(s.user))
		}) {
		s.serverReplies = append(s.serverReplies, ServerReply{uid, "DECLINED"})
	}
	s.remove(uid, path)
	return respond(http.StatusNoContent)
}

// The test controls.

// AddCalendar makes a calendar and is its URL.
func (s *CalDAV) AddCalendar(name string, c Calendar) *url.URL {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calendarCount++
	path := calendarHome + "c" + strconv.Itoa(s.calendarCount) + "/"
	components := c.Components
	if len(components) == 0 {
		components = []string{"VEVENT"}
	}
	s.calendars[path] = &calendar{name: name, color: c.Color, components: components, readOnly: c.ReadOnly,
		events: map[string]*event{}, removed: map[string]int{}, ctag: s.bump()}
	return s.URL(path)
}

// PutEvent stores ics as uid in calendar.
func (s *CalDAV) PutEvent(ics, uid string, calendar *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store(ics, uid, key(calendar))
}

// RemoveEvent removes uid from calendar.
func (s *CalDAV) RemoveEvent(uid string, calendar *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(uid, key(calendar))
}

// RemoveCalendar removes the calendar.
func (s *CalDAV) RemoveCalendar(calendar *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.calendars, key(calendar))
	s.revision++
}

// Events are calendar's events, uid → iCalendar text.
func (s *CalDAV) Events(calendar *url.URL) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	if cal := s.calendars[key(calendar)]; cal != nil {
		for uid, ev := range cal.events {
			out[uid] = ev.ics
		}
	}
	return out
}

// ETag is the ETag of uid in calendar; empty for none.
func (s *CalDAV) ETag(uid string, calendar *url.URL) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cal := s.calendars[key(calendar)]; cal != nil && cal.events[uid] != nil {
		return cal.events[uid].etag
	}
	return ""
}

// DropNextPutAnswer carries the next PUT out and never answers it: the connection closes.
func (s *CalDAV) DropNextPutAnswer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropPut = true
}

// DropNextDeleteAnswer carries the next DELETE out and never answers it: the connection closes.
func (s *CalDAV) DropNextDeleteAnswer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropDelete = true
}

// RefuseNextUIDLookup answers the next calendar-query on a UID with 500.
func (s *CalDAV) RefuseNextUIDLookup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseUIDLookup = true
}

// StopAutoScheduling: from now on the server does not schedule; it no longer says so, and sends
// no replies.
func (s *CalDAV) StopAutoScheduling() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoSchedules = false
}

// ChangeTheNextCreateOnStore changes the next create as it is stored (its ETag moves past the
// answer's).
func (s *CalDAV) ChangeTheNextCreateOnStore() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changeNextCreate = true
}

// AnswerPutsWithoutScheduleTag leaves Schedule-Tag out of PUT answers from now on.
func (s *CalDAV) AnswerPutsWithoutScheduleTag() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putsWithoutScheduleTag = true
}

// MarkScheduled has the server's own scheduling keep the object from now on: it gets a
// Schedule-Tag, and the owner's answers written to it are sent to the organiser from here.
func (s *CalDAV) MarkScheduled(uid string, calendar *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scheduleCount++
	if cal := s.calendars[key(calendar)]; cal != nil && cal.events[uid] != nil {
		cal.events[uid].scheduleTag = `"st-` + strconv.Itoa(s.scheduleCount) + `"`
	}
}

// Multigets are the hrefs of every calendar-multiget asked, one list per request.
func (s *CalDAV) Multigets() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.multigets)
}

// ServerReplies are the iMIP REPLYs the server sent itself.
func (s *CalDAV) ServerReplies() []ServerReply {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.serverReplies)
}

// CreatedObjects are the objects PUTs created, as created.
func (s *CalDAV) CreatedObjects() []Created {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.created)
}

// NameCalendarHome has the principal name href as its calendar-home-set (one on another host,
// say) instead of the server's own home.
func (s *CalDAV) NameCalendarHome(href string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.homeHref = href
}
