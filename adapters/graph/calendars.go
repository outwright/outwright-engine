// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Answer is an invitee's answer, as Graph's action on the event names it.
type Answer string

// The answers.
const (
	AnswerAccept            Answer = "accept"
	AnswerTentativelyAccept Answer = "tentativelyAccept"
	AnswerDecline           Answer = "decline"
)

// Calendar is a calendar of the signed-in user.
type Calendar struct {
	ID, Name string
	// Color is 0xRRGGBB from hexColor, when HasColor.
	Color              int
	HasColor           bool
	CanEdit, IsDefault bool
}

// Path is the calendar's path under the Graph base URL.
func (c Calendar) Path() string { return "me/calendars/" + segment(c.ID) }

// EventStub is what a listing says of an event: enough to tell whether it changed.
type EventStub struct {
	ID string
	// Type is singleInstance, occurrence, exception or seriesMaster.
	Type      string
	SeriesID  string
	ChangeKey string
}

// EventData is one event as Graph sent it: its id, its ETag (for If-Match) and its JSON.
type EventData struct {
	ID, ETag string
	Data     []byte
}

// Instance is an occurrence or exception of a series, with its original start.
type Instance struct {
	ID            string
	OriginalStart time.Time
}

// EventProperties are the event properties the app reads.
var EventProperties = []string{
	"id", "type", "subject", "body", "start", "end", "isAllDay", "location", "isReminderOn",
	"reminderMinutesBeforeStart", "organizer", "attendees", "isCancelled", "showAs", "sensitivity",
	"originalStartTimeZone", "originalEndTimeZone", "originalStart", "seriesMasterId", "recurrence", "changeKey",
	"isOrganizer", "iCalUId", "responseStatus", "responseRequested", "onlineMeeting", "allowNewTimeProposals",
}

// textBodies asks for event bodies as plain text.
const textBodies = `outlook.body-content-type="text"`

func eventSelect() string { return strings.Join(EventProperties, ",") }

// WantsResponse is whether an event's JSON asks its invitees to answer (responseRequested, true
// when absent).
func WantsResponse(data []byte) bool {
	m, _ := objectOf(data)
	v, ok := m["responseRequested"].(bool)
	return !ok || v
}

// ParseEvent is an event's id and ETag from its JSON; false when it has neither.
func ParseEvent(data []byte) (EventData, bool) {
	m, ok := objectOf(data)
	if !ok {
		return EventData{}, false
	}
	id, ok1 := idString(m["id"])
	etag, ok2 := idString(m["@odata.etag"])
	if !ok1 || !ok2 {
		return EventData{}, false
	}
	return EventData{ID: id, ETag: etag, Data: append([]byte(nil), data...)}, true
}

// entries is a listing page's entries that are objects.
func entries(page []byte) ([]map[string]any, error) {
	root, err := rootObject(page)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, raw := range rawEntries(root) {
		if m, ok := objectOf(raw); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func stub(entry map[string]any) (EventStub, bool) {
	id, ok1 := idString(entry["id"])
	typ, ok2 := idString(entry["type"])
	if !ok1 || !ok2 {
		return EventStub{}, false
	}
	series, _ := idString(entry["seriesMasterId"])
	key, _ := idString(entry["changeKey"])
	return EventStub{ID: id, Type: typ, SeriesID: series, ChangeKey: key}, true
}

// hexColor is "#RRGGBB" as 0xRRGGBB.
func hexColor(v any) (int, bool) {
	s, ok := v.(string)
	if !ok || len(s) != 7 || s[0] != '#' {
		return 0, false
	}
	n, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

// queryTime is an instant as Graph's query parameters take it.
func queryTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// Instant is a Graph DateTimeOffset ("2026-03-02T08:00:00Z", with up to seven fraction digits or
// an offset); false when v is not one.
func Instant(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok || len(s) > 40 {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// Calendars is the user's calendars.
func (c *Client) Calendars(ctx context.Context) ([]Calendar, error) {
	first, err := c.url("me/calendars", param{"$select", "id,name,hexColor,canEdit,isDefaultCalendar"}, param{"$top", "500"})
	if err != nil {
		return nil, err
	}
	pages, err := c.pages(ctx, first, "")
	if err != nil {
		return nil, err
	}
	var found []Calendar
	for _, page := range pages {
		list, err := entries(page)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			id, ok := idString(e["id"])
			if !ok {
				continue
			}
			name, _ := e["name"].(string)
			color, hasColor := hexColor(e["hexColor"])
			canEdit, _ := e["canEdit"].(bool)
			isDefault, _ := e["isDefaultCalendar"].(bool)
			found = append(found, Calendar{ID: id, Name: prefix(name, 256), Color: color, HasColor: hasColor,
				CanEdit: canEdit, IsDefault: isDefault})
		}
	}
	return found, nil
}

// CalendarView is the singles, occurrences and exceptions of cal that overlap [from, to).
func (c *Client) CalendarView(ctx context.Context, cal Calendar, from, to time.Time) ([]EventStub, error) {
	first, err := c.url(cal.Path()+"/calendarView",
		param{"startDateTime", queryTime(from)}, param{"endDateTime", queryTime(to)},
		param{"$select", "id,type,seriesMasterId,changeKey"}, param{"$top", "500"})
	if err != nil {
		return nil, err
	}
	pages, err := c.pages(ctx, first, "")
	if err != nil {
		return nil, err
	}
	var found []EventStub
	for _, page := range pages {
		list, err := entries(page)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			if s, ok := stub(e); ok {
				found = append(found, s)
			}
		}
	}
	return found, nil
}

// ChangeKey is an event's change key alone (a small answer); false when Graph has no such event.
func (c *Client) ChangeKey(ctx context.Context, id string) (string, bool, error) {
	u, err := c.url("me/events/"+segment(id), param{"$select", "id,changeKey"})
	if err != nil {
		return "", false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{})
	if errors.Is(err, ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	m, ok := objectOf(data)
	if !ok {
		return "", false, fail(KindMalformed)
	}
	key, _ := idString(m["changeKey"])
	return key, true, nil
}

// Event is a single event, an occurrence or an exception; false when Graph has none.
func (c *Client) Event(ctx context.Context, id string) (EventData, bool, error) {
	return c.getEvent(ctx, id, param{"$select", eventSelect()})
}

// Series is a series with its cancelled occurrences and its exceptions; false when Graph has none.
func (c *Client) Series(ctx context.Context, id string) (EventData, bool, error) {
	return c.getEvent(ctx, id, param{"$select", eventSelect() + ",cancelledOccurrences"},
		param{"$expand", "exceptionOccurrences($select=" + eventSelect() + ")"})
}

func (c *Client) getEvent(ctx context.Context, id string, query ...param) (EventData, bool, error) {
	u, err := c.url("me/events/"+segment(id), query...)
	if err != nil {
		return EventData{}, false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{prefer: textBodies})
	if errors.Is(err, ErrNotFound) {
		return EventData{}, false, nil
	}
	if err != nil {
		return EventData{}, false, err
	}
	event, ok := ParseEvent(data)
	if !ok {
		return EventData{}, false, fail(KindMalformed)
	}
	return event, true, nil
}

// Instances is the occurrences and exceptions of a series that overlap [from, to), with their
// original starts.
func (c *Client) Instances(ctx context.Context, series string, from, to time.Time) ([]Instance, error) {
	first, err := c.url("me/events/"+segment(series)+"/instances",
		param{"startDateTime", queryTime(from)}, param{"endDateTime", queryTime(to)}, param{"$select", "id,originalStart"})
	if err != nil {
		return nil, err
	}
	pages, err := c.pages(ctx, first, "")
	if err != nil {
		return nil, err
	}
	var found []Instance
	for _, page := range pages {
		list, err := entries(page)
		if err != nil {
			return nil, err
		}
		for _, e := range list {
			id, ok1 := idString(e["id"])
			start, ok2 := Instant(e["originalStart"])
			if ok1 && ok2 {
				found = append(found, Instance{ID: id, OriginalStart: start})
			}
		}
	}
	return found, nil
}

// CreateEvent makes an event in cal, marked with createID (see FindEvent) and sent with it as its
// transactionId.
func (c *Client) CreateEvent(ctx context.Context, body map[string]any, createID string, cal Calendar) (EventData, error) {
	if !isSafe(createID) {
		return EventData{}, fail(KindMalformed)
	}
	object := maps.Clone(body)
	if object == nil {
		object = map[string]any{}
	}
	object["transactionId"] = createID
	object["singleValueExtendedProperties"] = []map[string]string{{"id": CreateMarkerID, "value": createID}}
	data, err := json.Marshal(object)
	if err != nil {
		return EventData{}, fail(KindMalformed)
	}
	u, err := c.url(cal.Path() + "/events")
	if err != nil {
		return EventData{}, err
	}
	answer, err := c.send(ctx, http.MethodPost, u, request{body: data, prefer: textBodies})
	if err != nil {
		return EventData{}, err
	}
	made, ok := ParseEvent(answer)
	if !ok {
		return EventData{}, fail(KindMalformed)
	}
	return made, nil
}

// FindEvent is the event in cal a create with createID made; false when none did.
func (c *Client) FindEvent(ctx context.Context, createID string, cal Calendar) (EventData, bool, error) {
	if !isSafe(createID) {
		return EventData{}, false, fail(KindMalformed)
	}
	u, err := c.url(cal.Path()+"/events", param{"$filter", markerFilter(createID)}, param{"$select", eventSelect()})
	if err != nil {
		return EventData{}, false, err
	}
	data, err := c.send(ctx, http.MethodGet, u, request{prefer: textBodies})
	if err != nil {
		return EventData{}, false, err
	}
	root, err := rootObject(data)
	if err != nil {
		return EventData{}, false, err
	}
	for _, raw := range rawEntries(root) {
		if _, ok := objectOf(raw); !ok {
			continue
		}
		found, ok := ParseEvent(raw)
		if !ok {
			return EventData{}, false, fail(KindMalformed)
		}
		return found, true, nil
	}
	return EventData{}, false, nil
}

// UpdateEvent writes body over the event, if its ETag is still ifMatch ("" for any).
func (c *Client) UpdateEvent(ctx context.Context, id string, body map[string]any, ifMatch string) (EventData, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return EventData{}, fail(KindMalformed)
	}
	u, err := c.url("me/events/" + segment(id))
	if err != nil {
		return EventData{}, err
	}
	answer, err := c.send(ctx, http.MethodPatch, u, request{body: data, ifMatch: ifMatch, prefer: textBodies})
	if err != nil {
		return EventData{}, err
	}
	if updated, ok := ParseEvent(answer); ok {
		return updated, nil
	}
	fresh, ok, err := c.Event(ctx, id)
	if err != nil {
		return EventData{}, err
	}
	if !ok {
		return EventData{}, fail(KindNotFound)
	}
	return fresh, nil
}

// Respond answers an invitation (the event, or one occurrence's instance); with sendResponse,
// Graph tells the organiser, with the owner's comment when there is one, and with proposed the new
// time the owner proposes (proposedNewTime: a tentative or a decline only). Graph answers 202
// with no body.
// TimeSlot is a proposed new time: two instants, written in UTC.
type TimeSlot struct{ Start, End time.Time }

func slotJSON(t time.Time) map[string]any {
	return map[string]any{"dateTime": t.UTC().Format("2006-01-02T15:04:05"), "timeZone": "UTC"}
}

// ForwardEvent forwards the event to people (POST …/forward), with the owner's comment; Exchange
// sends them the invitation and tells the organiser. Graph answers 202 with no body.
func (c *Client) ForwardEvent(ctx context.Context, id string, to []string, comment string) error {
	u, err := c.url("me/events/" + segment(id) + "/forward")
	if err != nil {
		return err
	}
	recipients := make([]any, 0, len(to))
	for _, address := range to {
		recipients = append(recipients, map[string]any{"emailAddress": map[string]any{"address": address}})
	}
	object := map[string]any{"toRecipients": recipients}
	if comment != "" {
		object["comment"] = comment
	}
	data, err := json.Marshal(object)
	if err != nil {
		return fail(KindMalformed)
	}
	_, err = c.send(ctx, http.MethodPost, u, request{body: data})
	return err
}

func (c *Client) Respond(ctx context.Context, id string, answer Answer, sendResponse bool, comment string, proposed *TimeSlot) error {
	u, err := c.url("me/events/" + segment(id) + "/" + segment(string(answer)))
	if err != nil {
		return err
	}
	object := map[string]any{"sendResponse": sendResponse}
	if comment != "" {
		object["comment"] = comment
	}
	if proposed != nil && answer != AnswerAccept {
		object["proposedNewTime"] = map[string]any{"start": slotJSON(proposed.Start), "end": slotJSON(proposed.End)}
	}
	data, err := json.Marshal(object)
	if err != nil {
		return fail(KindMalformed)
	}
	_, err = c.send(ctx, http.MethodPost, u, request{body: data})
	return err
}

// DeleteEvent deletes the event (if its ETag is still ifMatch, when given); one already gone
// counts as deleted.
func (c *Client) DeleteEvent(ctx context.Context, id, ifMatch string) error {
	u, err := c.url("me/events/" + segment(id))
	if err != nil {
		return err
	}
	_, err = c.send(ctx, http.MethodDelete, u, request{ifMatch: ifMatch})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
