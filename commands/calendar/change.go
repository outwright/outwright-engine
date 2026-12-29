// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Bounds on what a change takes.
const (
	// maxTitle is the longest title, place and notes kept, in bytes.
	maxTitle = 1_000
	maxNotes = 64 << 10
	// maxReminder is the earliest reminder, in minutes before the start: four weeks.
	maxReminder = 4 * 7 * 24 * 60
	// confirmTime bounds looking up what a question names.
	confirmTime = 5 * time.Second
)

// The answers calendar.respond takes, and what each is.
var answers = map[string]model.Response{
	"accept": model.ResponseAccepted, "tentative": model.ResponseTentative, "decline": model.ResponseDeclined,
}

func detailParams() []protocol.Param {
	return []protocol.Param{
		{Name: "title", Kind: protocol.KindString, Help: "What the event is called: \"Lunch with Bo\""},
		{Name: "start", Kind: protocol.KindDate, Help: "When it starts: friday, tomorrow, '2026-11-27 12:00'; a day alone makes it all day; " +
			"for a whole series, when its first occurrence starts"},
		{Name: "end", Kind: protocol.KindDate, Help: "When it ends: '2026-11-27 13:00', or the last day of an all-day event"},
		{Name: "place", Kind: protocol.KindString, CLIName: "location", Help: "Where it is: \"Room 4\""},
		{Name: "notes", Kind: protocol.KindString, Help: "Notes on the event"},
		{Name: "reminder", Kind: protocol.KindInt, Unit: protocol.UnitMinutes, Help: "How long before the start you are reminded: 15m, 1h, 1d"},
		{Name: "zone", Kind: protocol.KindString, Help: "The time zone its times are in: Europe/Stockholm; your own when left out"},
		{Name: "repeat", Kind: protocol.KindString, Help: "How it repeats: daily, every weekday, weekly, weekly on tuesday, every 2 weeks, monthly, " +
			"monthly on the weekday, yearly, every 3 days; then 10 times or until 2027-06-30; none stops it; or an RRULE"},
	}
}

// The params that name an event, and the calendar one goes in.
var (
	idParam = protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfEvent,
		Help: "The event: its title, its title and day (\"Lunch 2026-12-04\"), or its id as the list of events shows it"}
	occurrenceParam = protocol.Param{Name: "occurrence", Kind: protocol.KindString,
		Help: "One occurrence of a series, as the list of events shows it: 20261127T110000Z; the whole series when left out"}
	calendarParam = protocol.Param{Name: "calendar", Kind: protocol.KindID, Of: protocol.OfCalendar,
		Help: "The calendar it goes in, by name: Work; your default calendar when left out"}
)

// dropParam lets a change of a series' times or repeat drop the occurrences changed or removed
// one by one, which it otherwise refuses to.
var dropParam = protocol.Param{Name: "drop_changes", Kind: protocol.KindBool, Default: protocol.BoolNo, CLIName: "drop-changes",
	Help: "Let a change of a series' times or repeat drop the occurrences changed or removed one by one"}

// eventParams are id and occurrence: an event, or one occurrence of a series.
func eventParams() []protocol.Param { return []protocol.Param{idParam, occurrenceParam} }

// changeParams are a change's: the event, its details, a change of a zone keeping the event's
// when none is given, and whether a series' changed occurrences may be dropped.
func changeParams() []protocol.Param {
	params := append(append(eventParams(), detailParams()...), dropParam)
	for i := range params {
		if params[i].Name == "zone" {
			params[i].Help = "The time zone its times are in: Europe/Stockholm; the event's own when left out"
		}
	}
	return params
}

// newParams are a new event's: its calendar, then its details, the title the first word and the
// start needed.
func newParams() []protocol.Param {
	create := detailParams()
	create[0].Required, create[0].Positional, create[1].Required = true, 1, true
	return append([]protocol.Param{calendarParam}, create...)
}

// Change is the commands that change the calendar: calendar.create, calendar.update and
// calendar.resolve (change), calendar.delete (delete), calendar.respond, the meeting commands and
// calendar.resolve_meeting (send), and
// subscriptions.add and subscriptions.remove (accounts). Each change is made here at once and reaches the server through
// the account's queue.
func Change(d Deps) []commands.Spec {
	idParams := eventParams()
	update := changeParams()
	return append([]commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.create", CLIPath: "event new", CLICommon: true, Title: "Make an event", Group: eventsGroup,
				Summary: "Add an event to your calendar. A day makes it all day; with no end it lasts an hour. " +
					"With guests it is a meeting, and they are sent the invitation.",
				Class: protocol.ClassChange,
				Params: append(newParams(), protocol.Param{Name: "guests", Kind: protocol.KindString,
					Help: "People to invite, by address: anna@example.org, bo@example.org"}),
				Trusted:   eventTrusted,
				CLIRoutes: []protocol.CLIRoute{{Given: "guests", Command: "calendar.create_meeting"}},
			},
			Run:      d.create,
			Accounts: d.calendarAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.update", CLIPath: "event edit", Title: "Change an event", Group: eventsGroup,
				Summary: "Change an event, or one occurrence of a series. What you give changes; the rest stays.",
				Class:   protocol.ClassChange,
				Params:  update,
				Trusted: eventTrusted,
				// A meeting's guests are sent the change.
				CLIRoutes: []protocol.CLIRoute{{OnCode: CodeHasGuests, Command: "calendar.update_meeting"}},
			},
			Run:      d.update,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.delete", CLIPath: "event delete", Title: "Delete an event", Group: eventsGroup,
				Summary: "Delete an event, or one occurrence of a series.",
				Class:   protocol.ClassDelete,
				Params:  idParams,
				Trusted: []string{"id", "occurrence"},
				// A meeting's guests are told it is cancelled.
				CLIRoutes: []protocol.CLIRoute{{OnCode: CodeHasGuests, Command: "calendar.cancel_meeting"}},
			},
			Prepare:  d.prepareDelete,
			Run:      d.delete,
			Confirm:  d.confirmDelete,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "calendar.respond", CLIPath: "event answer", Title: "Answer an invitation", Group: eventsGroup,
				Summary: "Accept, tentatively accept or decline an invitation, or one occurrence of it. " +
					"The organiser is sent your answer unless you choose not to reply; a decline can also take it out of your calendar.",
				Class: protocol.ClassSend,
				Params: append(eventParams(),
					protocol.Param{Name: "answer", Kind: protocol.KindString, Required: true, Choices: []string{"accept", "tentative", "decline"},
						Positional: 2, Help: "Your answer: accept, tentative or decline"},
					protocol.Param{Name: "comment", Kind: protocol.KindString, Help: "A note to the organiser with your answer"},
					protocol.Param{Name: "send", Kind: protocol.KindBool, Default: protocol.BoolYes, CLIName: "reply", CLIOff: "no-reply",
						Help: "Send the organiser your answer, or keep it to yourself"},
					protocol.Param{Name: "remove", Kind: protocol.KindBool, Default: protocol.BoolNo,
						Help: "With decline: take it out of your calendar too"}),
				Trusted: []string{"id", "response", "sent"},
			},
			Run:      d.respond,
			Confirm:  d.confirmRespond,
			Accounts: d.eventAccount,
		},
		{
			Command: protocol.Command{
				Name: "subscriptions.add", CLIPath: "calendars subscribe", Title: "Subscribe to a calendar", Group: calendarsGroup,
				Summary: "Subscribe to a calendar published on the web. It shows beside yours, read-only.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{
					{Name: "address", Kind: protocol.KindString, Required: true, Secret: true,
						Help: "Link of the calendar (paste it; it is not shown)"},
					{Name: "name", Kind: protocol.KindString, Help: "What to call it: Holidays; the calendar's own name when left out"},
					{Name: "color", Kind: protocol.KindString, Help: "Its colour: #3366cc"},
				},
				Trusted: calendarTrusted,
			},
			Run:     d.subscribe,
			Confirm: confirmSubscribe,
		},
		{
			Command: protocol.Command{
				Name: "subscriptions.remove", CLIPath: "calendars unsubscribe", Title: "Remove a subscribed calendar", Group: calendarsGroup,
				Summary: "Remove a calendar you subscribe to, with its events.",
				Class:   protocol.ClassAccounts, Destructive: true,
				Params: []protocol.Param{{Name: "calendar", Kind: protocol.KindID, Required: true, Of: protocol.OfCalendar, Positional: 1,
					Help: "The subscribed calendar, by name: Holidays"}},
				Trusted: []string{"calendar"},
			},
			Run:     d.unsubscribe,
			Confirm: d.confirmUnsubscribe,
		},
	}, slices.Concat(meetingSpecs(d), proposalSpecs(d), conflictChange(d), editorChange(d), settingsChange(d))...)
}

// when is a date param read: a day, or a time.
type when struct {
	at    time.Time
	isDay bool
}

// when reads a date param, a wall time on zone's clock.
func (d Deps) when(text string, zone *time.Location) (when, error) {
	t, isDay, err := instant(text, zone)
	return when{at: t, isDay: isDay}, err
}

// eventZone is the zone an event's times are read and kept in: the zone param when given (an
// IANA name), else the zone kept is in when it has one; "" and the daemon's zone otherwise.
func (d Deps) eventZone(params map[string]string, kept *model.EventTime) (string, *time.Location, error) {
	if name := strings.TrimSpace(params["zone"]); name != "" {
		z := model.ResolveZone(name, nil)
		loc, err := time.LoadLocation(z.IANA)
		if z.Kind != model.ZoneIANA || err != nil || z.IANA == "Local" || z.IANA == "" {
			return "", nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "Name a time zone as Europe/Stockholm.", Param: "zone"}
		}
		return z.IANA, loc, nil
	}
	if kept != nil && kept.Kind == model.TimeZoned {
		if loc, err := time.LoadLocation(kept.Zone); err == nil {
			return kept.Zone, loc, nil
		}
	}
	return "", d.DAV.Zone(), nil
}

// zoneForDays refuses a zone given for an all-day event.
func zoneForDays(params map[string]string) error {
	if strings.TrimSpace(params["zone"]) != "" {
		return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "An all-day event has no time zone.", Param: "zone"}
	}
	return nil
}

// span is an event's times as given: two days (end the last one), or two times.
type span struct{ start, end when }

// times is the span as the event keeps it: days as dates (the end the day after the last), times
// in zone when one is named, else in the system's zone when it has a name, else in UTC. A day
// with a time, or an end before the start, is refused.
func (d Deps) times(s span, zone string) (model.EventTime, model.EventTime, error) {
	switch {
	case s.start.isDay != s.end.isDay:
		return model.EventTime{}, model.EventTime{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "Give the start and the end both as days (all day) or both with a time.", Param: "end"}
	case s.end.at.Before(s.start.at):
		return model.EventTime{}, model.EventTime{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The end is before the start.", Param: "end"}
	case s.start.isDay:
		after := s.end.at.AddDate(0, 0, 1)
		return model.DateOnly(s.start.at.Year(), int(s.start.at.Month()), s.start.at.Day()),
			model.DateOnly(after.Year(), int(after.Month()), after.Day()), nil
	}
	if zone != "" {
		if loc, err := time.LoadLocation(zone); err == nil {
			return model.Zoned(civil(s.start.at.In(loc)), zone), model.Zoned(civil(s.end.at.In(loc)), zone), nil
		}
	}
	system := d.DAV.Zone()
	return zoned(s.start.at, system), zoned(s.end.at, system), nil
}

// zoned is an instant as a time in zone, or in UTC when the zone has no name a calendar knows.
func zoned(t time.Time, zone *time.Location) model.EventTime {
	name := zone.String()
	if name == "Local" || name == "" {
		return model.UTCTime(t)
	}
	if _, err := time.LoadLocation(name); err != nil {
		return model.UTCTime(t)
	}
	w := t.In(zone)
	return model.Zoned(model.CivilTime{Year: w.Year(), Month: int(w.Month()), Day: w.Day(), Hour: w.Hour(), Minute: w.Minute(), Second: w.Second()}, name)
}

// texts sets the details' title, place, notes and reminder the params give.
func texts(dst *model.EventDetails, params map[string]string) error {
	for _, f := range []struct {
		name string
		to   *string
		max  int
	}{{"title", &dst.Title, maxTitle}, {"place", &dst.Place, maxTitle}, {"notes", &dst.Notes, maxNotes}} {
		v, given := params[f.name]
		if !given {
			continue
		}
		if len(v) > f.max {
			return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "That is too long.", Param: f.name}
		}
		*f.to = strings.TrimSpace(v)
	}
	if text, given := params["reminder"]; given {
		minutes, _ := strconv.Atoi(text)
		if minutes < 0 || minutes > maxReminder {
			return reminderFailure("reminder")
		}
		dst.Reminder = &minutes
	}
	return nil
}

// reminderFailure is a reminder out of bounds, the param at fault.
func reminderFailure(param string) error {
	return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "A reminder is at most four weeks before the start.", Param: param}
}

func (d Deps) create(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if strings.TrimSpace(req.Params["guests"]) != "" {
		return commands.Result{}, &commands.Failure{Code: CodeHasGuests,
			Msg: "An event with guests is a meeting: they are sent the invitation.", Use: "calendar.create_meeting", Param: "guests"}
	}
	cal, details, rule, err := d.newEvent(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	id, err := d.DAV.CreateEvent(ctx, details, rule, cal.ID)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(cal.AccountID)
	return d.answerEvent(ctx, id, nil, func(e model.CalendarEvent) string {
		return "Added " + quoted(details.Title) + ", " + d.spanOf(e) + "."
	})
}

// newEvent is the calendar and the details a create's params give: the calendar named, else the
// default one; an hour from the start when no end is given.
// newEvent is the calendar, the details and the repeat a create's params give: the calendar named,
// else the default one; an hour from the start when no end is given; a weekly repeat's start on its
// first day.
func (d Deps) newEvent(ctx context.Context, params map[string]string) (model.CalendarInfo, model.EventDetails, *model.RecurrenceRule, error) {
	cal, err := d.targetCalendar(ctx, params["calendar"])
	if err != nil {
		return model.CalendarInfo{}, model.EventDetails{}, nil, err
	}
	zone, loc, err := d.eventZone(params, nil)
	if err != nil {
		return model.CalendarInfo{}, model.EventDetails{}, nil, err
	}
	start, err := d.when(params["start"], loc)
	if err != nil {
		return model.CalendarInfo{}, model.EventDetails{}, nil, err
	}
	if start.isDay {
		if err := zoneForDays(params); err != nil {
			return model.CalendarInfo{}, model.EventDetails{}, nil, err
		}
	}
	s := span{start: start, end: start}
	if text := params["end"]; text != "" {
		if s.end, err = d.when(text, loc); err != nil {
			return model.CalendarInfo{}, model.EventDetails{}, nil, err
		}
	} else if !start.isDay {
		s.end.at = start.at.Add(time.Hour)
	}
	var details model.EventDetails
	if err := texts(&details, params); err != nil {
		return model.CalendarInfo{}, model.EventDetails{}, nil, err
	}
	if details.Title == "" {
		return model.CalendarInfo{}, model.EventDetails{}, nil, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "An event needs a title.", Param: "title"}
	}
	if details.Start, details.End, err = d.times(s, zone); err != nil {
		return model.CalendarInfo{}, model.EventDetails{}, nil, err
	}
	rule, _, err := readRepeat(params["repeat"], details.Start, loc)
	if err != nil {
		return model.CalendarInfo{}, model.EventDetails{}, nil, err
	}
	if rule != nil {
		details.Start, details.End = firstOn(*rule, details.Start, details.End, loc)
		if err := d.endsAfter(*rule, details.Start); err != nil {
			return model.CalendarInfo{}, model.EventDetails{}, nil, err
		}
		if err := d.holds(ctx, cal.ID, *rule, details.Start); err != nil {
			return model.CalendarInfo{}, model.EventDetails{}, nil, err
		}
	}
	return cal, details, rule, nil
}

// endsAfter refuses a rule whose UNTIL is before start, which would make an event with no
// occurrence.
func (d Deps) endsAfter(rule model.RecurrenceRule, start model.EventTime) error {
	if rule.Until == nil {
		return nil
	}
	phone := d.DAV.Zone()
	until, ok := rule.Until.Instant(phone, nil)
	from, ok2 := start.Instant(phone, nil)
	if rule.Until.IsDate() {
		day, okDay := startDay(start, phone)
		ok2 = okDay
		from = day
		until = time.Date(rule.Until.Wall.Year, time.Month(rule.Until.Wall.Month), rule.Until.Wall.Day, 0, 0, 0, 0, time.UTC)
	}
	if ok && ok2 && until.Before(from) {
		return repeatFailure("The repeat ends before its first occurrence.")
	}
	return nil
}

// holds refuses a rule the calendar can't hold from start, as calendar.save refuses it.
func (d Deps) holds(ctx context.Context, cal model.CalendarID, rule model.RecurrenceRule, start model.EventTime) error {
	ok, err := d.DAV.CanHold(ctx, cal, rule, start)
	if err != nil {
		return failure(err)
	}
	if !ok {
		return commands.Fail(CodeRuleUnsupported, "the calendar can't hold the repeat")
	}
	return nil
}

// targetCalendar is the calendar a create names, else the default one.
func (d Deps) targetCalendar(ctx context.Context, text string) (model.CalendarInfo, error) {
	if text == "" {
		c, err := d.DAV.DefaultCalendar(ctx)
		if errors.Is(err, davsync.ErrNotFound) {
			return model.CalendarInfo{}, commands.Fail(CodeNoCalendars, "None of your accounts has a calendar an event can go in.")
		}
		return c, failure(err)
	}
	id, err := calendarID(text)
	if err != nil {
		return model.CalendarInfo{}, err
	}
	c, err := d.DAV.Calendar(ctx, id)
	if err != nil {
		return model.CalendarInfo{}, failure(err)
	}
	if c.AccountID == "" {
		return model.CalendarInfo{}, &commands.Failure{Code: CodeNotEditable, Msg: "A calendar you subscribe to is read-only.", Param: "calendar"}
	}
	return c, nil
}

// answerEvent is the event as a change left it, and say's sentence about it.
func (d Deps) answerEvent(ctx context.Context, id model.EventID, occurrence *model.EventTime, say func(model.CalendarEvent) string) (commands.Result, error) {
	e, err := d.DAV.Event(ctx, id, occurrence)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: EventAnswer{Event: row(e, d.DAV.Zone(), true, d.tokens().of(ctx, e))}, Answer: say(e)}, nil
}

// saying is a say that says text whatever the event.
func saying(text string) func(model.CalendarEvent) string {
	return func(model.CalendarEvent) string { return text }
}

// spanOf is the event's occurrence as a person reads its times: Fri 27 Nov 12:00–13:00.
func (d Deps) spanOf(e model.CalendarEvent) string {
	o, zone, now := e.Occurrence, d.DAV.Zone(), d.DAV.Now()
	if first, ok := dayOf(o.AllDayStart); ok {
		last, ok := dayOf(o.AllDayEnd)
		if !ok {
			last = first
		}
		if last.After(first) {
			last = last.AddDate(0, 0, -1)
		}
		return protocol.Span(first, last, true, now, zone)
	}
	return protocol.Span(o.Start, o.End, false, now, zone)
}

// quoted is a title the request gave, in quotation marks. Only text the request itself gave is
// said back: an answer is not framed as someone else's text.
func quoted(title string) string { return "“" + title + "”" }

// target is the event a command names and the scope it changes: one occurrence when it names one
// of a series, else the whole event.
func (d Deps) target(ctx context.Context, params map[string]string) (model.CalendarEvent, model.EditScope, error) {
	id, err := eventID(params["id"])
	if err != nil {
		return model.CalendarEvent{}, model.EditScope{}, err
	}
	scope, err := d.scopeOf(ctx, id, params)
	if err != nil {
		return model.CalendarEvent{}, model.EditScope{}, err
	}
	e, err := d.DAV.Event(ctx, id, scope.Occurrence)
	if err != nil {
		return model.CalendarEvent{}, model.EditScope{}, failure(err)
	}
	if !e.IsSeries {
		scope = model.EditScope{}
	}
	return e, scope, nil
}

// guestsOf is the people a meeting invites besides its organiser, each once, lower-cased.
func guestsOf(d model.EventDetails, into map[string]bool) {
	for _, a := range d.Attendees {
		if email := strings.ToLower(strings.TrimSpace(a.Email)); email != "" && !strings.EqualFold(email, d.Organizer) {
			into[email] = true
		}
	}
}

// guests is how many people a change of the event in scope would reach: one occurrence's guests,
// or for the whole event every guest of its own event and of each changed occurrence, each once.
func (d Deps) guests(ctx context.Context, e model.CalendarEvent, scope model.EditScope) (int, error) {
	seen := map[string]bool{}
	if err := d.guestSet(ctx, e, scope, seen); err != nil {
		return 0, err
	}
	return len(seen), nil
}

// guestSet adds the guests guests counts to into.
func (d Deps) guestSet(ctx context.Context, e model.CalendarEvent, scope model.EditScope, into map[string]bool) error {
	guestsOf(e.Occurrence.Details, into)
	if scope.Occurrence != nil {
		return nil
	}
	series, err := d.DAV.Series(ctx, e.ID)
	if err != nil {
		return failure(err)
	}
	if series.Base != nil {
		guestsOf(*series.Base, into)
	}
	for _, o := range series.Overrides {
		guestsOf(o.Details, into)
	}
	return nil
}

func (d Deps) update(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	e, scope, err := d.target(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if !e.IsEditable {
		return commands.Result{}, notYours(e)
	}
	if n, err := d.guests(ctx, e, scope); err != nil {
		return commands.Result{}, err
	} else if n > 0 {
		return commands.Result{}, &commands.Failure{Code: CodeHasGuests,
			Msg: "It is a meeting with guests, who are sent the change.", Use: "calendar.update_meeting"}
	}
	details, rule, dropped, err := d.changedEvent(ctx, e, scope, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.UpdateEvent(ctx, e.ID, details, rule, scope); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	tail := ""
	if dropped > 0 {
		tail = "; " + occurrences(dropped) + " changed one by one now follow the series"
	}
	return d.answerEvent(ctx, e.ID, scope.Occurrence, d.changedSay(req.Params, tail))
}

// notYours is the refusal to change or delete an event that is not the owner's: an invitation is
// answered instead; anything else is in a calendar that can't be changed.
func notYours(e model.CalendarEvent) error {
	if e.IsInvitation {
		return &commands.Failure{Code: CodeNotEditable, Msg: "It is an invitation: you answer it instead.", Use: "calendar.respond"}
	}
	return commands.Fail(CodeNotEditable, "That event can't be changed: its calendar is read-only.")
}

// changedSay says a change: the title when the request gave one, and the times the event has now
// when it moved; tail adds what the guests are sent.
func (d Deps) changedSay(params map[string]string, tail string) func(model.CalendarEvent) string {
	return func(e model.CalendarEvent) string {
		what := "the event"
		if title, given := params["title"]; given {
			what = quoted(strings.TrimSpace(title))
		}
		text := "Changed " + what
		_, movesStart := params["start"]
		_, movesEnd := params["end"]
		_, rezones := params["zone"]
		_, repeats := params["repeat"]
		if movesStart || movesEnd || rezones || repeats {
			text += ", now " + d.spanOf(e)
		}
		return text + tail + "."
	}
}

// changedEvent is the event's details (and rule) in scope with an update's params: what is given
// changes, the rest stays. A whole series moves to the start given as its first, and takes the
// repeat given; a change that would drop the occurrences changed or removed one by one is refused
// unless drop_changes says to, and dropped is how many it drops.
func (d Deps) changedEvent(ctx context.Context, e model.CalendarEvent, scope model.EditScope, params map[string]string) (details model.EventDetails, rule *model.RecurrenceRule, dropped int, err error) {
	details = e.Occurrence.Details
	_, movesStart := params["start"]
	_, movesEnd := params["end"]
	rezones := strings.TrimSpace(params["zone"]) != ""
	repeats := strings.TrimSpace(params["repeat"]) != ""
	var series model.EventSeries
	if scope.Occurrence != nil {
		if repeats {
			return model.EventDetails{}, nil, 0, &commands.Failure{Code: protocol.CodeResolveFailed,
				Msg: "A repeat is the whole series': leave out the occurrence.", Param: "repeat"}
		}
	} else {
		if series, err = d.DAV.Series(ctx, e.ID); err != nil {
			return model.EventDetails{}, nil, 0, failure(err)
		}
		if series.Base != nil {
			details = *series.Base
		}
		rule = series.Rule
	}
	if err := texts(&details, params); err != nil {
		return model.EventDetails{}, nil, 0, err
	}
	if details.Title == "" {
		return model.EventDetails{}, nil, 0, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "An event needs a title.", Param: "title"}
	}
	kept := details.Start
	zone, loc, err := d.eventZone(params, &kept)
	if err != nil {
		return model.EventDetails{}, nil, 0, err
	}
	current := e
	if scope.Occurrence == nil && series.Base != nil {
		current = baseEvent(e, *series.Base, series.Zones, d.DAV.Zone())
	}
	switch {
	case movesStart || movesEnd:
		s, err := d.moved(current, params, loc)
		if err != nil {
			return model.EventDetails{}, nil, 0, err
		}
		if s.start.isDay {
			if err := zoneForDays(params); err != nil {
				return model.EventDetails{}, nil, 0, err
			}
		}
		if details.Start, details.End, err = d.times(s, zone); err != nil {
			return model.EventDetails{}, nil, 0, err
		}
	case rezones:
		if details.Start.IsDate() {
			return model.EventDetails{}, nil, 0, zoneForDays(params)
		}
		details.Start, details.End = d.rezoned(details.Start, zone), d.rezoned(details.End, zone)
	}
	base := series.Base
	if repeats {
		next, _, err := readRepeat(params["repeat"], details.Start, loc)
		if err != nil {
			return model.EventDetails{}, nil, 0, err
		}
		rule = next
	} else if rule != nil && base != nil && base.Start != details.Start {
		kept := followed(*rule, base.Start, details.Start, d.DAV.Zone(), loc)
		rule = &kept
	}
	if rule != nil && (repeats || (base != nil && base.Start != details.Start)) {
		details.Start, details.End = firstOn(*rule, details.Start, details.End, loc)
		if err := d.endsAfter(*rule, details.Start); err != nil {
			return model.EventDetails{}, nil, 0, err
		}
	}
	if scope.Occurrence != nil || base == nil {
		return details, rule, 0, nil
	}
	changes := base.Start != details.Start || base.End != details.End || !sameRule(series.Rule, rule)
	if rule != nil && changes {
		if err := d.holds(ctx, e.CalendarID, *rule, details.Start); err != nil {
			return model.EventDetails{}, nil, 0, err
		}
	}
	if n := len(series.Overrides) + len(series.ExDates); changes && n > 0 {
		if params["drop_changes"] != protocol.BoolYes {
			return model.EventDetails{}, nil, 0, &commands.Failure{Code: protocol.CodeResolveFailed, Param: "drop_changes",
				Msg: fmt.Sprintf("This drops %s changed or removed one by one; say drop_changes to change it all the same.", occurrences(n))}
		}
		dropped = n
	}
	return details, rule, dropped, nil
}

// sameRule is whether two rules are one (both none, or the same text).
func sameRule(a, b *model.RecurrenceRule) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.String() == b.String()
}

// occurrences is a count of occurrences in words.
func occurrences(n int) string {
	if n == 1 {
		return "1 occurrence"
	}
	return strconv.Itoa(n) + " occurrences"
}

// baseEvent is e with the series' own times as its occurrence's, so a change of the whole series
// moves from where the series starts, not from an occurrence moved on its own.
func baseEvent(e model.CalendarEvent, base model.EventDetails, zones map[string]model.ZoneRules, phone *time.Location) model.CalendarEvent {
	out := e
	out.Occurrence.AllDayStart, out.Occurrence.AllDayEnd = 0, 0
	if base.Start.IsDate() {
		out.Occurrence.AllDayStart = base.Start.Wall.Year*10_000 + base.Start.Wall.Month*100 + base.Start.Wall.Day
		out.Occurrence.AllDayEnd = base.End.Wall.Year*10_000 + base.End.Wall.Month*100 + base.End.Wall.Day
	}
	if at, ok := base.Start.Instant(phone, zones); ok {
		out.Occurrence.Start = at
	}
	if at, ok := base.End.Instant(phone, zones); ok {
		out.Occurrence.End = at
	}
	return out
}

// rezoned is a time's wall clock (a UTC time's on the daemon's clock) kept in zone, as the
// editor's zone picker moves an event.
func (d Deps) rezoned(t model.EventTime, zone string) model.EventTime {
	wall := t.Wall
	if t.Kind == model.TimeUTC {
		wall = civil(time.Unix(t.UTC, 0).In(d.DAV.Zone()))
	}
	return model.Zoned(wall, zone)
}

// moved is the event's times with the params' start and end: a start alone keeps the length, an
// end alone keeps the start. A day for a time (or the other way) without an end is a day, or an
// hour.
func (d Deps) moved(e model.CalendarEvent, params map[string]string, loc *time.Location) (span, error) {
	o := e.Occurrence
	current := span{start: when{at: o.Start}, end: when{at: o.End}}
	if o.AllDayStart != 0 {
		first, _ := dayOf(o.AllDayStart)
		last, _ := dayOf(o.AllDayEnd)
		if last.After(first) {
			last = last.AddDate(0, 0, -1)
		}
		zone := d.DAV.Zone()
		current = span{start: when{at: time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, zone), isDay: true},
			end: when{at: time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, zone), isDay: true}}
	}
	next := current
	var err error
	if text := params["start"]; text != "" {
		if next.start, err = d.when(text, loc); err != nil {
			return span{}, err
		}
	}
	if text := params["end"]; text != "" {
		if next.end, err = d.when(text, loc); err != nil {
			return span{}, err
		}
		return next, nil
	}
	switch {
	case next.start.isDay == current.start.isDay && next.start.isDay:
		days := int(current.end.at.Sub(current.start.at).Hours()/24 + 0.5)
		next.end = when{at: next.start.at.AddDate(0, 0, days), isDay: true}
	case next.start.isDay == current.start.isDay:
		next.end = when{at: next.start.at.Add(current.end.at.Sub(current.start.at))}
	case next.start.isDay:
		next.end = next.start
	default:
		next.end = when{at: next.start.at.Add(time.Hour)}
	}
	return next, nil
}

// deleting is the event a delete takes off, as its Prepare found it.
type deleting struct {
	event model.CalendarEvent
	scope model.EditScope
}

// prepareDelete finds the event a delete takes off, and refuses before the owner is asked what
// the delete would refuse anyway: an invitation, which is declined, and a meeting with guests,
// who are told it is cancelled.
func (d Deps) prepareDelete(ctx context.Context, req commands.Request) (any, error) {
	e, scope, err := d.target(ctx, req.Params)
	if err != nil {
		return nil, err
	}
	if e.IsInvitation {
		return nil, &commands.Failure{Code: CodeNotEditable, Msg: "It is an invitation: you decline it instead.", Use: "calendar.respond"}
	}
	if n, err := d.guests(ctx, e, scope); err != nil {
		return nil, err
	} else if n > 0 {
		return nil, &commands.Failure{Code: CodeHasGuests,
			Msg: "It is a meeting with guests, who are told it is cancelled.", Use: "calendar.cancel_meeting"}
	}
	return deleting{event: e, scope: scope}, nil
}

func (d Deps) delete(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	del, ok := req.Prepared.(deleting)
	if !ok {
		v, err := d.prepareDelete(ctx, req)
		if err != nil {
			return commands.Result{}, err
		}
		if del, ok = v.(deleting); !ok {
			return commands.Result{}, errors.New("calendar: the delete was not prepared")
		}
	}
	e, scope := del.event, del.scope
	if err := d.DAV.DeleteEvent(ctx, e.ID, scope); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	answer, said := DeleteAnswer{ID: e.ID.Wire()}, "Deleted the event."
	if scope.Occurrence != nil {
		answer.Occurrence, said = req.Params["occurrence"], "Deleted the event on "+d.spanOf(e)+"."
	}
	return commands.Result{Payload: answer, Answer: said}, nil
}

// confirmDelete is the question a delete asks the owner: the event by its title, one occurrence
// or all of it. A delete has no guests to tell: one with guests is refused.
func (d Deps) confirmDelete(req commands.Request) protocol.Ask {
	del, ok := req.Prepared.(deleting)
	if !ok {
		ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
		defer cancel()
		e, scope, err := d.target(ctx, req.Params)
		if err != nil {
			return protocol.Ask{Text: "Delete an event?"}
		}
		del = deleting{event: e, scope: scope}
	}
	e, scope := del.event, del.scope
	title := strconv.Quote(e.Occurrence.Details.Title)
	text := "Delete the event " + title + "?"
	if scope.Occurrence != nil {
		text = "Delete one occurrence of " + title + "?"
	}
	report, _ := json.Marshal(map[string]any{"title": e.Occurrence.Details.Title, "occurrence": scope.Occurrence != nil})
	return protocol.Ask{Text: text, Report: report}
}

// eventAccount is the account the event a command names belongs to; none for an event not held.
func (d Deps) eventAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	id, err := eventID(req.Params["id"])
	if err != nil {
		return nil, err
	}
	e, err := d.DAV.Event(ctx, id, nil)
	switch {
	case errors.Is(err, davsync.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case e.AccountID == "":
		return nil, nil
	}
	return []model.AccountID{e.AccountID}, nil
}

// calendarAccount is the account the calendar a create names (or the default one) belongs to.
func (d Deps) calendarAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	c, err := d.targetCalendar(ctx, req.Params["calendar"])
	if err != nil || c.AccountID == "" {
		return nil, nil
	}
	return []model.AccountID{c.AccountID}, nil
}

func (d Deps) respond(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	e, scope, err := d.target(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if !e.IsInvitation {
		return commands.Result{}, commands.Fail(CodeNotEditable, "Only an invitation is answered; this event is yours.")
	}
	response := answers[req.Params["answer"]]
	if len(req.Params["comment"]) > model.MaxComment*4 {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: fmt.Sprintf("The note is too long: at most %d characters.", model.MaxComment), Param: "comment"}
	}
	if req.Params["remove"] == protocol.BoolYes {
		if response != model.ResponseDeclined {
			return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
				Msg: "Only a decline takes the invitation out of your calendar.", Param: "remove"}
		}
		if req.DraftsOnly {
			return commands.Result{}, commands.Fail(protocol.CodeRefused,
				"You let agents only write drafts, and a decline that removes the invitation always sends a reply.")
		}
		if err := d.DAV.DeclineByDeleting(ctx, e.ID, scope); err != nil {
			return commands.Result{}, failure(err)
		}
		d.changed(e.AccountID)
		return commands.Result{Payload: RespondAnswer{ID: e.ID.Wire(), Response: text(response), Sent: true},
			Answer: "Declined and taken out of your calendar; the organiser is sent your answer."}, nil
	}
	sent, err := d.DAV.Respond(ctx, e.ID, response, scope, req.Params["send"] != protocol.BoolNo, req.Params["comment"], req.DraftsOnly)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(e.AccountID)
	verb := map[model.Response]string{model.ResponseAccepted: "Accepted", model.ResponseTentative: "Tentatively accepted",
		model.ResponseDeclined: "Declined"}[response]
	said := verb + "; the organiser is sent your answer."
	if !sent {
		said = verb + "; no reply is sent."
	}
	return commands.Result{Payload: RespondAnswer{ID: e.ID.Wire(), Response: text(response), Sent: sent}, Answer: said}, nil
}

// confirmRespond is the question an answer asks the owner: the answer, the meeting by its title,
// its organiser, and what happens to the reply, as the answer will do it: under the drafts rule
// none goes; else it goes when asked for, and always where the server sends it whatever is
// written (by_server).
func (d Deps) confirmRespond(req commands.Request) protocol.Ask {
	verb := map[string]string{"accept": "Accept", "tentative": "Tentatively accept", "decline": "Decline"}[req.Params["answer"]]
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	e, _, err := d.target(ctx, req.Params)
	if err != nil || verb == "" {
		return protocol.Ask{Text: "Answer an invitation?"}
	}
	withholdable, err := d.DAV.CanWithholdReply(ctx, e)
	if err != nil {
		return protocol.Ask{Text: "Answer an invitation?"}
	}
	details := e.Occurrence.Details
	removes := req.Params["remove"] == protocol.BoolYes
	reply := !req.DraftsOnly && (req.Params["send"] != protocol.BoolNo || !withholdable || removes)
	byServer := reply && !withholdable
	text := verb + " " + strconv.Quote(details.Title) + "?"
	switch {
	case !reply:
		text += " No reply is sent."
	case byServer && details.Organizer != "":
		text += " The calendar server sends " + strconv.Quote(details.Organizer) + " a reply."
	case details.Organizer != "":
		text += " A reply goes to " + strconv.Quote(details.Organizer) + "."
	}
	report, _ := json.Marshal(map[string]any{"title": details.Title, "organizer": details.Organizer, "answer": req.Params["answer"],
		"reply": reply, "by_server": byServer})
	return protocol.Ask{Text: text, Report: report}
}

func (d Deps) subscribe(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	var color *int
	if text := req.Params["color"]; text != "" {
		c, err := colorOf(text)
		if err != nil {
			return commands.Result{}, err
		}
		color = &c
	}
	sub, err := d.DAV.Subscribe(ctx, req.Params["address"], strings.TrimSpace(req.Params["name"]), color)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	text := "Subscribed."
	if sub.Failure != "" {
		text = "Subscribed, but the calendar could not be fetched yet: " + subscriptionFailure(string(sub.Failure)) + " It is tried again later."
	}
	return commands.Result{Payload: SubscriptionAnswer{Calendar: calendarRow(sub.Calendar, &sub, 0)}, Answer: text}, nil
}

// confirmSubscribe is the question a subscription asks the owner, naming the address's host only:
// the address is a secret.
func confirmSubscribe(req commands.Request) protocol.Ask {
	text := strings.TrimSpace(req.Params["address"])
	if len(text) >= len("webcal://") && strings.EqualFold(text[:len("webcal://")], "webcal://") {
		text = "https://" + text[len("webcal://"):]
	}
	u, err := url.Parse(text)
	if err != nil || u.Hostname() == "" {
		return protocol.Ask{Text: "Subscribe to a published calendar?"}
	}
	report, _ := json.Marshal(map[string]any{"host": u.Hostname()})
	return protocol.Ask{Text: "Subscribe to the calendar published at " + u.Hostname() + "?", Report: report}
}

func (d Deps) unsubscribe(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := calendarID(req.Params["calendar"])
	if err != nil {
		return commands.Result{}, err
	}
	if err := d.DAV.Unsubscribe(ctx, id); err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: RemovedAnswer{Calendar: id.Wire()}, Answer: "Removed the calendar and its events."}, nil
}

// confirmUnsubscribe is the question a removal asks the owner, naming the calendar.
func (d Deps) confirmUnsubscribe(req commands.Request) protocol.Ask {
	id, err := model.ParseCalendarID(req.Params["calendar"])
	if err != nil {
		return protocol.Ask{Text: "Remove a subscribed calendar?"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	c, err := d.DAV.Calendar(ctx, id)
	if err != nil {
		return protocol.Ask{Text: "Remove a subscribed calendar?"}
	}
	return protocol.Ask{Text: "Remove the subscribed calendar " + strconv.Quote(c.Name) + " with its events?"}
}
