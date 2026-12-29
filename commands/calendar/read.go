// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Bounds on a list of events.
const (
	defaultLimit = 50
	maxLimit     = 200
	// defaultDays is the window when none is given: the week from today.
	defaultDays = 7
	// maxWindow is the longest window one list takes.
	maxWindow = 366 * 24 * time.Hour
	// defaultSearch and maxSearch bound a search's events.
	defaultSearch = 20
	maxSearch     = 100
	// maxCalendars is the most calendars one list names.
	maxCalendars = 200
	// maxPeople is the most addresses calendar.events keeps the events of, each at most maxAddress.
	maxPeople = 50
	// maxQuery is the longest words a list is narrowed by.
	maxQuery = 200
)

// detailsTrusted are the fields of calendar.event's answer that are ours: an event's, and what
// the details add but the rule and the zone's name (the calendar object's text).
var detailsTrusted = append([]string{"zone_offset", "conflict", "change_failed", "reply_failed", "reply_sent_by_server", "can_answer",
	"can_remove", "can_withhold_reply", "can_propose", "can_forward", "forward_note"}, eventTrusted...)

// Read is the read commands: calendar.list, calendar.events, calendar.search, calendar.event and
// calendar.conflicts.
func Read(d Deps) []commands.Spec {
	return append([]commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.list", CLIPath: "calendars", CLICommon: true, Title: "List calendars", Group: calendarsGroup,
				Summary: "Show your calendars and the ones you subscribe to.",
				Class:   protocol.ClassRead, Read: true,
				Trusted: calendarTrusted,
			},
			Run: d.list,
		},
		{
			Command: protocol.Command{
				Name: "calendar.events", CLIPath: "events", CLICommon: true, Title: "List events", Group: eventsGroup,
				Summary: "Show what's on your calendar: this week, or from and to the days you give.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{
					{Name: "from", Kind: protocol.KindDate, Help: "The first day or time: today, friday, '2026-11-27 10:00'; today when left out"},
					{Name: "to", Kind: protocol.KindDate, Help: "The last day, or the time it ends: sunday, 2026-11-30; a week on when left out"},
					// The command line offers calendars alone, a name at a time.
					{Name: "calendar", Kind: protocol.KindID, CLIHidden: true, Help: "Only this calendar"},
					{Name: "calendars", Kind: protocol.KindIDs, CLIName: "calendar", Repeat: true, Of: protocol.OfCalendar,
						Help: "Only these calendars, by name: Work"},
					{Name: "people", Kind: protocol.KindString, CLIName: "with", Repeat: true,
						Help: "Only events with these people, by address: anna@example.org"},
					{Name: "query", Kind: protocol.KindString, Help: "Only occurrences with these words in their title, location, notes or people: dentist"},
					{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(d.limits().DefaultLimit), Help: "At most this many events on a page"},
				},
				Trusted: eventTrusted,
			},
			Run: d.events,
		},
		{
			Command: protocol.Command{
				Name: "calendar.search", CLIPath: "events search", Title: "Search events", Group: eventsGroup,
				Summary: "Find events by words in their title, location, notes or people. What is next comes first, then the past; a series once.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{
					{Name: "query", Kind: protocol.KindString, Required: true, Positional: 1, Help: "The words to look for: dentist"},
					{Name: "calendars", Kind: protocol.KindIDs, CLIName: "calendar", Repeat: true, Of: protocol.OfCalendar,
						Help: "Only these calendars, by name: Work"},
					{Name: "limit", Kind: protocol.KindInt, Default: strconv.Itoa(defaultSearch), Help: "At most this many events"},
				},
				Trusted: eventTrusted,
			},
			Run: d.search,
		},
		{
			Command: protocol.Command{
				Name: "calendar.event", CLIPath: "event show", Title: "Read an event", Group: eventsGroup,
				Summary: "Show an event, or one occurrence of a series: its times, location, notes and guests.",
				Class:   protocol.ClassRead, Read: true,
				Params: append(eventParams(), protocol.Param{Name: "attendees", Kind: protocol.KindString, Default: attendeesFirst,
					Choices: []string{attendeesFirst, attendeesAll}, CLIName: "guests",
					Help: "Which guests to show: first (the first 50) or all"}),
				Trusted: detailsTrusted,
			},
			Run: d.event,
		},
		conflictRead(d),
	}, append(editorRead(d), settingsRead(d)...)...)
}

func (d Deps) list(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	all, err := d.DAV.Calendars(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	subs, err := d.DAV.Subscribed(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	held := map[model.CalendarID]*model.CalendarSubscription{}
	for i := range subs {
		held[subs[i].Calendar.ID] = &subs[i]
	}
	answer := CalendarsAnswer{Calendars: make([]Calendar, 0, len(all))}
	organizers := map[model.AccountID][]string{}
	for _, c := range all {
		refused, err := d.DAV.RefusedEventCount(ctx, c.ID)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		sub := held[c.ID]
		if sub == nil && c.AccountID == "" {
			sub = &model.CalendarSubscription{Calendar: c}
		}
		row := calendarRow(c, sub, refused)
		if c.AccountID != "" && !c.IsReadOnly {
			list, seen := organizers[c.AccountID]
			if !seen {
				if list, err = d.organizers(ctx, c.AccountID); err != nil {
					return commands.Result{}, failure(err)
				}
				organizers[c.AccountID] = list
			}
			row.Organizers = list
		}
		answer.Calendars = append(answer.Calendars, row)
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Calendars), "calendar")}, nil
}

// eventsCursor is where the next page of a list starts, with the list itself: a cursor is sent
// back alone.
type eventsCursor struct {
	From     int64   `json:"f"`
	To       int64   `json:"t"`
	Calendar int64   `json:"k,omitempty"`
	Some     []int64 `json:"ks,omitempty"`
	// Query keeps the occurrences whose words match, as calendar.search matches.
	Query string `json:"q,omitempty"`
	// ByPeople keeps the events one of People (lower-cased addresses) organises or attends.
	ByPeople bool     `json:"bp,omitempty"`
	People   []string `json:"p,omitempty"`
	Limit    int      `json:"n"`
	Offset   int      `json:"o"`
}

const cursorPrefix = "v1."

func (c eventsCursor) String() string { return commands.EncodeCursor(cursorPrefix, c) }

// involves is whether one of people (lower-cased) organises or attends the event.
func involves(d model.EventDetails, people []string) bool {
	if slices.Contains(people, strings.ToLower(d.Organizer)) {
		return true
	}
	return slices.ContainsFunc(d.Attendees, func(a model.Attendee) bool { return slices.Contains(people, strings.ToLower(a.Email)) })
}

func readCursor(s string) (eventsCursor, error) {
	var c eventsCursor
	if !commands.DecodeCursor(cursorPrefix, s, &c) || c.Offset <= 0 || c.To <= c.From || time.Duration(c.To-c.From)*time.Second > maxWindow ||
		len(c.Some) > maxCalendars || len(c.Query) > maxQuery || len(c.People) > maxPeople || slices.ContainsFunc(c.People, func(p string) bool { return len(p) > maxAddress }) {
		return eventsCursor{}, commands.Fail(protocol.CodeResolveFailed, "That page of events is not one this list gave.")
	}
	return c, nil
}

// calendarList is the calendar ids a calendars param names, each once.
func calendarList(text string) ([]int64, error) {
	var some []int64
	for part := range strings.SplitSeq(text, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		id, err := calendarID(part)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(some, int64(id)) {
			some = append(some, int64(id))
		}
	}
	if len(some) > maxCalendars {
		return nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("Give at most %d calendars.", maxCalendars),
			Param: "calendars"}
	}
	return some, nil
}

// refuseOther fails a cursor sent beside words, calendars or a range other than its list's: a
// page is of the list it came from, and a cursor sent back alone goes on.
func (d Deps) refuseOther(c eventsCursor, params map[string]string) error {
	some, err := calendarList(params["calendars"])
	if err != nil {
		return err
	}
	other := commands.Fail(protocol.CodeResolveFailed, "the page asked for is not one this list gave; list again")
	if q := strings.TrimSpace(params["query"]); q != "" && q != c.Query ||
		len(some) > 0 && !slices.Equal(slices.Sorted(slices.Values(some)), slices.Sorted(slices.Values(c.Some))) {
		return other
	}
	if params["from"] != "" || params["to"] != "" {
		from, to, err := d.window(params["from"], params["to"])
		if err != nil {
			return err
		}
		if from.Unix() != c.From || to.Unix() != c.To {
			return other
		}
	}
	return nil
}

func (d Deps) events(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	var cur eventsCursor
	if req.Cursor != "" {
		var err error
		if cur, err = readCursor(req.Cursor); err != nil {
			return commands.Result{}, err
		}
		if err := d.refuseOther(cur, req.Params); err != nil {
			return commands.Result{}, err
		}
	} else {
		from, to, err := d.window(req.Params["from"], req.Params["to"])
		if err != nil {
			return commands.Result{}, err
		}
		cur = eventsCursor{From: from.Unix(), To: to.Unix()}
		cur.Limit, _ = strconv.Atoi(req.Params["limit"])
		if text := req.Params["calendar"]; text != "" {
			id, err := calendarID(text)
			if err != nil {
				return commands.Result{}, err
			}
			cur.Calendar = int64(id)
		}
		some, err := calendarList(req.Params["calendars"])
		if err != nil {
			return commands.Result{}, err
		}
		cur.Some = some
		cur.Query = strings.TrimSpace(req.Params["query"])
		if len(cur.Query) > maxQuery {
			return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "Give a shorter search.", Param: "query"}
		}
		if text, given := req.Params["people"]; given && text != "" {
			cur.ByPeople = true
			for part := range strings.SplitSeq(text, ",") {
				if part = strings.ToLower(strings.TrimSpace(part)); part != "" && !slices.Contains(cur.People, part) {
					cur.People = append(cur.People, part)
				}
			}
			if len(cur.People) > maxPeople || slices.ContainsFunc(cur.People, func(p string) bool { return len(p) > maxAddress }) {
				return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
					Msg: fmt.Sprintf("Give at most %d addresses, each a usual length.", maxPeople), Param: "people"}
			}
		}
	}
	cur.Limit = max(1, min(cur.Limit, d.limits().MaxLimit))
	// Both a calendar and calendars: the calendar when it is among them.
	var calendars []model.CalendarID
	switch {
	case len(cur.Some) > 0:
		calendars = []model.CalendarID{}
		for _, id := range cur.Some {
			if cur.Calendar == 0 || id == cur.Calendar {
				calendars = append(calendars, model.CalendarID(id))
			}
		}
	case cur.Calendar != 0:
		calendars = []model.CalendarID{model.CalendarID(cur.Calendar)}
	}
	all, err := d.DAV.OccurrencesMatching(ctx, cur.Query, time.Unix(cur.From, 0), time.Unix(cur.To, 0), calendars)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	if cur.ByPeople {
		all = slices.DeleteFunc(all, func(e model.CalendarEvent) bool { return !involves(e.Occurrence.Details, cur.People) })
	}
	inDayOrder(all, d.DAV.Zone())
	page := all[min(cur.Offset, len(all)):]
	res := commands.Result{}
	if len(page) > cur.Limit {
		page = page[:cur.Limit]
		cur.Offset += cur.Limit
		res.Next = cur.String()
	}
	zone, tokens := d.DAV.Zone(), d.tokens()
	answer := EventsAnswer{Events: make([]Event, 0, len(page))}
	for _, e := range page {
		answer.Events = append(answer.Events, row(e, zone, false, tokens.of(ctx, e)))
	}
	res.Payload, res.Answer = answer, count(len(answer.Events), "event")
	if res.Next != "" {
		res.Answer += " More remain."
	}
	return res, nil
}

// window is the list's [from, to): a day is read in the system's zone, and a day as to takes that
// whole day in. Without from it starts today; without to it runs a week.
func (d Deps) window(fromText, toText string) (time.Time, time.Time, error) {
	zone := d.DAV.Zone()
	y, m, day := d.DAV.Now().In(zone).Date()
	from := time.Date(y, m, day, 0, 0, 0, 0, zone)
	if fromText != "" {
		t, _, err := instant(fromText, zone)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		from = t
	}
	to := from.AddDate(0, 0, defaultDays)
	if toText != "" {
		t, isDay, err := instant(toText, zone)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		if to = t; isDay {
			to = t.AddDate(0, 0, 1)
		}
	}
	switch {
	case !to.After(from):
		return time.Time{}, time.Time{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The last day is before the first.", Param: "to"}
	case to.Sub(from) > maxWindow:
		return time.Time{}, time.Time{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "Show at most a year at a time.", Param: "to"}
	}
	return from, to, nil
}

// instant is a date param: a day at its start in zone (isDay), a wall time on zone's clock, or an
// RFC 3339 time.
func instant(text string, zone *time.Location) (time.Time, bool, error) {
	if t, err := time.ParseInLocation(time.DateOnly, text, zone); err == nil {
		return t, true, nil
	}
	if t, err := time.ParseInLocation(protocol.WallTime, text, zone); err == nil {
		return t, false, nil
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return time.Time{}, false, commands.Fail(protocol.CodeResolveFailed, "%q is not a day or a time: 2026-11-27, 2026-11-27T10:00:00 or 2026-11-27T10:00:00+01:00.", text)
	}
	return t, false, nil
}

// calendar.event's `attendees`: the first 50 guests, the rest counted; or all of them (up to
// 5000), as the app's Email attendees writes to them.
const (
	attendeesFirst = "first"
	attendeesAll   = "all"
)

func (d Deps) event(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	scope, err := d.scopeOf(ctx, id, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	e, err := d.DAV.Event(ctx, id, scope.Occurrence)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	limit := maxAttendees
	if req.Params["attendees"] == attendeesAll {
		limit = maxAllAttendees
	}
	out := rowOf(e, d.DAV.Zone(), true, d.tokens().of(ctx, e), limit)
	if err := d.details(ctx, &out, e); err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: EventAnswer{Event: out}}, nil
}

// details fills in what the app's details show beside the event: how it repeats, the zone it is
// written in, its conflict and failures, and what the owner can do, as an invitation's card says.
func (d Deps) details(ctx context.Context, out *Event, e model.CalendarEvent) error {
	if e.IsSeries {
		if series, err := d.DAV.Series(ctx, e.ID); err == nil && series.Rule != nil {
			out.Rule, out.RuleParts = series.Rule.String(), series.Rule
			start := e.Occurrence.Details.Start
			if series.Base != nil {
				start = series.Base.Start
			}
			out.Repeat = repeatText(*series.Rule, start, d.DAV.Zone())
		}
	}
	if start := e.Occurrence.Details.Start; start.Kind == model.TimeZoned {
		out.Zone, out.ZoneOffset = start.Zone, zoneOffset(ctx, d, e)
	}
	out.Conflict, out.ChangeFailed = e.ConflictChanges, e.ChangeFailed
	out.ReplyFailed, out.ReplySentByServer = e.ReplyFailed, e.ReplySentByServer
	writable := false
	if c, err := d.DAV.Calendar(ctx, e.CalendarID); err == nil {
		writable = !c.IsReadOnly && c.AccountID != ""
	}
	out.CanAnswer = writable && e.IsInvitation && !e.IsCancelled
	out.CanRemove = writable && e.IsCancelled && !e.IsEditable
	if out.CanAnswer {
		withholdable, err := d.DAV.CanWithholdReply(ctx, e)
		if err != nil {
			return failure(err)
		}
		out.CanWithholdReply = withholdable
	}
	return d.proposalDetails(ctx, out, e, writable)
}

func (d Deps) search(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	limit, _ := strconv.Atoi(req.Params["limit"])
	some, err := calendarList(req.Params["calendars"])
	if err != nil {
		return commands.Result{}, err
	}
	in := make([]model.CalendarID, len(some))
	for i, id := range some {
		in[i] = model.CalendarID(id)
	}
	found, err := d.DAV.SearchEvents(ctx, req.Params["query"], max(1, min(limit, maxSearch)), in...)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	zone, tokens := d.DAV.Zone(), d.tokens()
	answer := EventsAnswer{Events: make([]Event, 0, len(found))}
	for _, e := range found {
		answer.Events = append(answer.Events, row(e, zone, false, tokens.of(ctx, e)))
	}
	return commands.Result{Payload: answer, Answer: count(len(answer.Events), "event")}, nil
}

// inDayOrder puts occurrences in the order of their days in zone, a day's all-day ones first,
// then by start: as a list of several days is read, an all-day event later in the week after the
// days before it. The store gives them all-day first, then by start, so the sort is stable.
func inDayOrder(all []model.CalendarEvent, zone *time.Location) {
	day := func(e model.CalendarEvent) int {
		if e.Occurrence.AllDayStart != 0 {
			return e.Occurrence.AllDayStart
		}
		y, m, d := e.Occurrence.Start.In(zone).Date()
		return y*10_000 + int(m)*100 + d
	}
	slices.SortStableFunc(all, func(a, b model.CalendarEvent) int {
		if c := cmp.Compare(day(a), day(b)); c != 0 {
			return c
		}
		// All-day first on its day.
		return cmp.Compare(boolRank(a.Occurrence.AllDayStart == 0), boolRank(b.Occurrence.AllDayStart == 0))
	})
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
