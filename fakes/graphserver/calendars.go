// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Calendar is a calendar the fake holds. A calendar can be edited unless ReadOnly.
type Calendar struct {
	Name string
	// Color is "#RRGGBB" or empty.
	Color    string
	ReadOnly bool
	Default  bool
}

type heldCalendar struct {
	id string
	Calendar
}

type event struct {
	id, calendar string
	json         map[string]any
	version      int
}

// calendars is the calendar half of the fake: calendars me/calendars/<id>, events
// me/events/<id>. Times are read as UTC whatever their timeZone says. A series expands daily or
// weekly (by daysOfWeek) only; its occurrences are occ.<series>.<yyyy-MM-dd> and carry the
// series's change key. Patching an occurrence makes it an exception; deleting one cancels its
// day. Change keys are ck<n>, ETags W/"ck<n>".
type calendars struct {
	cals       []heldCalendar
	events     []*event
	calCounter int
}

// answers are Graph's answer actions and the responseStatus each leaves.
var answers = map[string]string{"accept": "accepted", "tentativelyAccept": "tentativelyAccepted", "decline": "declined"}

// AddCalendar adds a calendar; its path for the client is "me/calendars/<id>".
func (s *Server) AddCalendar(c Calendar) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calCounter++
	id := fmt.Sprintf("calendar-%d", s.calCounter)
	s.cals = append(s.cals, heldCalendar{id: id, Calendar: c})
	return id
}

// PutEvent stores an event (Graph JSON without an id) in calendar; one with recurrence is a
// series. Its id.
func (s *Server) PutEvent(data []byte, calendar string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putEvent(objectOf(data), calendar)
}

// EventJSON is the event's JSON as Graph holds it; false when there is none.
func (s *Server) EventJSON(id string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.event(id)
	if e == nil {
		return nil, false
	}
	return eventJSON(e), true
}

func eventJSON(e *event) []byte {
	object := clone(e.json)
	object["id"] = e.id
	b, _ := json.Marshal(object)
	return b
}

// AllEventsJSON is every event Graph holds (series, singles and exceptions), as JSON.
func (s *Server) AllEventsJSON() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out [][]byte
	for _, e := range s.events {
		out = append(out, eventJSON(e))
	}
	return out
}

// CancelOccurrence cancels a series' occurrence on day ("yyyy-MM-dd"), as another client would.
func (s *Server) CancelOccurrence(series, day string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel(series, day)
}

// AddException makes the series' occurrence starting at start an exception with data over it;
// its id, false when there is no such occurrence.
func (s *Server) AddException(series string, start time.Time, data []byte) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	made := s.materialise(series, day(start))
	if made == nil {
		return "", false
	}
	for k, v := range objectOf(data) {
		made.json[k] = v
	}
	return made.id, true
}

// EditEvent changes an event's property (a string, or a JSON object as a map) as another client
// would (its change key moves).
func (s *Server) EditEvent(id, key string, value any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.event(id); e != nil {
		e.json[key] = value
		e.version++
	}
}

// TouchEvent gives an event a new change key and nothing else, as Exchange does on its own soon
// after an event is made.
func (s *Server) TouchEvent(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.event(id); e != nil {
		e.version++
	}
}

// AnswerAsGuest records a guest's answer (Graph's response word, "accepted") on the organiser's
// event, as Exchange does when the guest's reply comes in: its change key moves.
func (s *Server) AnswerAsGuest(id, address, response string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.event(id)
	if e == nil {
		return
	}
	attendees, _ := e.json["attendees"].([]any)
	for _, a := range attendees {
		attendee, _ := a.(map[string]any)
		email, _ := attendee["emailAddress"].(map[string]any)
		if held, _ := email["address"].(string); strings.EqualFold(held, address) {
			attendee["status"] = map[string]any{"response": response, "time": "2026-03-01T10:00:00Z"}
		}
	}
	e.version++
}

// RemoveEvent takes an event away.
func (s *Server) RemoveEvent(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = slices.DeleteFunc(s.events, func(e *event) bool { return e.id == id })
}

// MARK: serving

func (s *Server) calendarRoute(r Request, parts []string, query map[string]string) (response, bool) {
	n := len(parts)
	switch {
	case r.Method == "GET" && n == 2 && parts[0] == "me" && parts[1] == "calendars":
		list := []map[string]any{}
		for _, c := range s.cals {
			list = append(list, map[string]any{"id": c.id, "name": c.Name, "hexColor": c.Color, "canEdit": !c.ReadOnly,
				"isDefaultCalendar": c.Default})
		}
		return ok(map[string]any{"value": list}, 200), true
	case r.Method == "GET" && n == 4 && parts[1] == "calendars" && parts[3] == "calendarView":
		return s.view(parts[2], query), true
	case r.Method == "GET" && n == 4 && parts[1] == "calendars" && parts[3] == "events":
		return s.listEvents(parts[2], query), true
	case r.Method == "POST" && n == 4 && parts[1] == "calendars" && parts[3] == "events":
		return s.createEvent(r, parts[2]), true
	case r.Method == "GET" && n == 3 && parts[1] == "events":
		return s.getEvent(parts[2], query), true
	case r.Method == "GET" && n == 4 && parts[1] == "events" && parts[3] == "instances":
		return s.instances(parts[2], query), true
	case r.Method == "POST" && n == 4 && parts[1] == "events" && parts[3] == "forward":
		if s.event(parts[2]) == nil {
			if _, _, isOccurrence := s.occurrence(parts[2]); !isOccurrence {
				return status(404), true
			}
		}
		return status(202), true
	case r.Method == "POST" && n == 4 && parts[1] == "events" && answers[parts[3]] != "":
		return s.answer(r, parts[2], answers[parts[3]]), true
	case r.Method == "PATCH" && n == 3 && parts[1] == "events":
		return s.updateEvent(r, parts[2]), true
	case r.Method == "DELETE" && n == 3 && parts[1] == "events":
		return s.deleteEvent(r, parts[2]), true
	}
	return response{}, false
}

func (s *Server) hasCalendar(id string) *heldCalendar {
	for i := range s.cals {
		if s.cals[i].id == id {
			return &s.cals[i]
		}
	}
	return nil
}

func (s *Server) event(id string) *event {
	for _, e := range s.events {
		if e.id == id {
			return e
		}
	}
	return nil
}

func (s *Server) view(calendar string, query map[string]string) response {
	from, ok1 := instant(query["startDateTime"])
	to, ok2 := instant(query["endDateTime"])
	if s.hasCalendar(calendar) == nil || !ok1 || !ok2 {
		return status(400)
	}
	return stubs(s.instancesIn(calendar, "", from, to))
}

func stubs(found []*event) response {
	list := []map[string]any{}
	for _, e := range found {
		list = append(list, stub(e))
	}
	return ok(map[string]any{"value": list}, 200)
}

func (s *Server) listEvents(calendar string, query map[string]string) response {
	if s.hasCalendar(calendar) == nil {
		return status(404)
	}
	list := []map[string]any{}
	filter, filtered := query["$filter"]
	for _, e := range s.events {
		if e.calendar != calendar || typeOf(e) == "exception" {
			continue
		}
		if filtered && marker(e.json) != markerValue(filter) {
			continue
		}
		list = append(list, s.object(e, false))
	}
	return ok(map[string]any{"value": list}, 200)
}

func (s *Server) getEvent(id string, query map[string]string) response {
	if series, _, isOccurrence := s.occurrence(id); isOccurrence {
		// An occurrence never changed has no version of its own: no ETag.
		subject, _ := s.event(series).json["subject"].(string)
		return ok(map[string]any{"id": id, "type": "occurrence", "seriesMasterId": series, "subject": subject}, 200)
	}
	e := s.event(id)
	if e == nil {
		return status(404)
	}
	return ok(s.object(e, strings.Contains(query["$expand"], "exceptionOccurrences")), 200)
}

func (s *Server) instances(series string, query map[string]string) response {
	e := s.event(series)
	from, ok1 := instant(query["startDateTime"])
	to, ok2 := instant(query["endDateTime"])
	if e == nil || !ok1 || !ok2 {
		return status(404)
	}
	return stubs(s.instancesIn(e.calendar, series, from, to))
}

func (s *Server) createEvent(r Request, calendar string) response {
	home := s.hasCalendar(calendar)
	if home == nil {
		return status(404)
	}
	if home.ReadOnly {
		return status(403)
	}
	body, isObject := parseObject(r.Body)
	if !isObject {
		return status(400)
	}
	id := s.putEvent(body, calendar)
	if s.dropPost {
		s.dropPost = false
		return response{drop: true}
	}
	return ok(s.object(s.event(id), false), 201)
}

func (s *Server) updateEvent(r Request, id string) response {
	body, isObject := parseObject(r.Body)
	if !isObject {
		return status(400)
	}
	e := s.event(id)
	if e == nil {
		if series, d, isOccurrence := s.occurrence(id); isOccurrence {
			e = s.materialise(series, d)
		}
	}
	if e == nil {
		return status(404)
	}
	if m := r.Header.Get("If-Match"); m != "" && m != eventETag(e) {
		return status(412)
	}
	for k, v := range body {
		e.json[k] = v
	}
	e.version++
	_, start := body["start"]
	_, end := body["end"]
	_, rec := body["recurrence"]
	if typeOf(e) == "seriesMaster" && (start || end || rec) {
		// Graph drops the exceptions and cancellations when the series' times or pattern change.
		s.events = slices.DeleteFunc(s.events, func(o *event) bool { return o.json["seriesMasterId"] == e.id })
		e.json["cancelledOccurrences"] = []any{}
	}
	return ok(s.object(e, false), 200)
}

// answer is an invitee's answer: held as the event's responseStatus, with a new change key. A
// declined event leaves the calendar (Graph moves it to Deleted Items); a declined occurrence's
// day is cancelled. A response sent to a meeting whose organiser asked for none is refused with
// 400.
func (s *Server) answer(r Request, id, reply string) response {
	body, _ := parseObject(r.Body)
	held := s.event(id)
	series, d, isOccurrence := s.occurrence(id)
	if held == nil && isOccurrence {
		held = s.event(series)
	}
	if body["sendResponse"] == true && held != nil && held.json["responseRequested"] == false {
		return status(400)
	}
	if reply == "declined" {
		if isOccurrence {
			s.cancel(series, d)
			return status(202)
		}
		if s.event(id) == nil {
			return status(404)
		}
		s.events = slices.DeleteFunc(s.events, func(o *event) bool { return o.id == id || o.json["seriesMasterId"] == id })
		return status(202)
	}
	e := s.event(id)
	if e == nil && isOccurrence {
		e = s.materialise(series, d)
	}
	if e == nil {
		return status(404)
	}
	e.json["responseStatus"] = map[string]any{"response": reply}
	e.version++
	return status(202)
}

func (s *Server) deleteEvent(r Request, id string) response {
	if series, d, isOccurrence := s.occurrence(id); isOccurrence {
		s.cancel(series, d)
		return status(204)
	}
	e := s.event(id)
	if e == nil {
		return status(404)
	}
	if m := r.Header.Get("If-Match"); m != "" && m != eventETag(e) {
		return status(412)
	}
	s.events = slices.DeleteFunc(s.events, func(o *event) bool { return o == e })
	if series, ok := e.json["seriesMasterId"].(string); ok {
		if start, ok := e.json["originalStart"].(string); ok {
			if at, ok := instant(start); ok {
				s.cancel(series, day(at))
			}
		}
	}
	s.events = slices.DeleteFunc(s.events, func(o *event) bool { return o.json["seriesMasterId"] == id })
	return status(204)
}

// MARK: controls

func (s *Server) putEvent(object map[string]any, calendar string) string {
	s.calCounter++
	id := fmt.Sprintf("event-%d", s.calCounter)
	if _, ok := object["type"]; !ok {
		if _, recurs := object["recurrence"]; recurs {
			object["type"] = "seriesMaster"
		} else {
			object["type"] = "singleInstance"
		}
	}
	s.events = append(s.events, &event{id: id, calendar: calendar, json: object, version: 1})
	return id
}

func (s *Server) cancel(series, d string) {
	e := s.event(series)
	if e == nil {
		return
	}
	cancelled, _ := e.json["cancelledOccurrences"].([]any)
	// The series' change key stays: a cancelled occurrence shows only in the listings.
	e.json["cancelledOccurrences"] = append(slices.Clone(cancelled), "OID."+series+"."+d)
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
