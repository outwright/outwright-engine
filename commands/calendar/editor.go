// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The app's event editor, as the engine's: calendar.edit is the form it opens with, calendar.save
// stores what it saves, and calendar.rule_check says whether a calendar can hold a repeat
// (EventEditorModel.swift and its Save extension). What the editor opens of a series and how a
// save of the whole series moves it are worked out here, so every app edits alike.

// Edit is the editor's opening form. Start and End are edit times, End an all-day event's last
// day; Attendees are the guests, the organiser's own line left out. Series says the event repeats,
// Rule is its RRULE value when it repeats by a rule and RuleParts the same rule in parts, and
// Exceptions that a change of the series' times or rule drops its changed and removed occurrences.
// Zone is the IANA name of the zone the start is in, whatever its TZID names it (a Windows name
// among them); empty for a time in no zone, or in one only its calendar object defines.
type Edit struct {
	Calendar  string     `json:"calendar"`
	Account   string     `json:"account,omitempty"`
	Title     string     `json:"title"`
	Place     string     `json:"place,omitempty"`
	Notes     string     `json:"notes,omitempty"`
	Start     string     `json:"start"`
	End       string     `json:"end"`
	Reminder  *int       `json:"reminder,omitempty"`
	ShowAs    string     `json:"show_as"`
	Private   bool       `json:"private,omitempty"`
	Organizer *Person    `json:"organizer,omitempty"`
	Attendees []Attendee `json:"attendees,omitempty"`
	// AttendeesMore is how many guests there are beyond those listed (at most 100 are).
	AttendeesMore int                   `json:"attendees_more,omitempty"`
	Rule          string                `json:"rule,omitempty"`
	RuleParts     *model.RecurrenceRule `json:"rule_parts,omitempty"`
	Series        bool                  `json:"series,omitempty"`
	Exceptions    bool                  `json:"exceptions,omitempty"`
	Zone          string                `json:"zone,omitempty"`
}

// EditAnswer is calendar.edit's answer.
type EditAnswer struct {
	Edit Edit `json:"edit"`
}

// HoldsAnswer is calendar.rule_check's answer.
type HoldsAnswer struct {
	Holds bool `json:"holds"`
}

// editTrusted are the fields of an edit that are ours: its times carry a zone's name, the
// calendar object's text, and its rule the server's.
var editTrusted = []string{"calendar", "account", "reminder", "show_as", "private", "series", "exceptions", "attendees_more", "response"}

// The scopes an editor opens an event in.
const (
	scopeEvent      = "event"
	scopeOccurrence = "occurrence"
)

// showAsChoices are show_as's names, as the model writes them.
var showAsChoices = []string{"busy", "free", "tentative", "away"}

func editorRead(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.edit", Title: "Open an event in the editor", Group: eventsGroup,
				Summary: "What the editor opens with for an event, one occurrence of it or the whole series.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{{Name: "id", Kind: protocol.KindID, Required: true}, {Name: "occurrence", Kind: protocol.KindString},
					{Name: "scope", Kind: protocol.KindString, Default: scopeEvent, Choices: []string{scopeOccurrence, scopeEvent}}},
				Trusted: editTrusted,
			},
			Run: d.edit,
		},
		{
			Command: protocol.Command{
				Name: "calendar.rule_check", Title: "Check a repeat", Group: eventsGroup,
				Summary: "Whether a calendar can hold a repeat from a start.",
				Class:   protocol.ClassRead, Read: true,
				// The rule as rule_parts (calendar.edit's rule_parts) or as rule (an RRULE's value).
				Params: []protocol.Param{{Name: "calendar", Kind: protocol.KindID, Required: true},
					{Name: "rule", Kind: protocol.KindString}, {Name: "rule_parts", Kind: protocol.KindString},
					{Name: "start", Kind: protocol.KindString, Required: true}},
				Trusted: []string{"holds"},
			},
			Run: d.ruleCheck,
		},
	}
}

func editorChange(d Deps) []commands.Spec {
	return []commands.Spec{{
		Command: protocol.Command{
			Name: "calendar.save", Title: "Save an event from the editor", Group: eventsGroup,
			Summary: "Store what the editor saves: a new event, one occurrence or the whole series; its guests are sent " +
				"the invitation, the change or the cancellation.",
			Class: protocol.ClassSend,
			Params: []protocol.Param{
				{Name: "id", Kind: protocol.KindID}, {Name: "occurrence", Kind: protocol.KindString},
				{Name: "scope", Kind: protocol.KindString, Default: scopeEvent, Choices: []string{scopeOccurrence, scopeEvent}},
				{Name: "calendar", Kind: protocol.KindID},
				{Name: "title", Kind: protocol.KindString}, {Name: "place", Kind: protocol.KindString}, {Name: "notes", Kind: protocol.KindString},
				{Name: "start", Kind: protocol.KindString, Required: true}, {Name: "end", Kind: protocol.KindString, Required: true},
				{Name: "reminder", Kind: protocol.KindInt},
				{Name: "show_as", Kind: protocol.KindString, Default: "busy", Choices: showAsChoices},
				{Name: "private", Kind: protocol.KindBool, Default: protocol.BoolNo},
				{Name: "guests", Kind: protocol.KindString}, {Name: "invite", Kind: protocol.KindString},
				{Name: "uninvite", Kind: protocol.KindString}, {Name: "rule", Kind: protocol.KindString},
				// The rule in parts, as calendar.edit's rule_parts; given, it is taken over rule.
				{Name: "rule_parts", Kind: protocol.KindString},
				// A new meeting's organiser: one of the account's addresses; left out, its own.
				{Name: "from", Kind: protocol.KindString},
			},
			Trusted: []string{"id"},
		},
		Prepare:  d.prepareSave,
		Run:      d.runSave,
		Confirm:  d.confirmSave,
		Accounts: d.saveAccount,
	}}
}

// opened is an event as the editor opened it: the occurrence, its series, the details the form
// shows, and the store's scope a save of it changes.
type opened struct {
	event   model.CalendarEvent
	series  model.EventSeries
	whole   bool
	details model.EventDetails
	scope   model.EditScope
}

// open is the event the params name, opened in their scope as the editor opens it.
func (d Deps) open(ctx context.Context, params map[string]string) (opened, error) {
	id, err := eventID(params["id"])
	if err != nil {
		return opened{}, err
	}
	scope, err := d.scopeOf(ctx, id, params)
	if err != nil {
		return opened{}, err
	}
	e, err := d.DAV.Event(ctx, id, scope.Occurrence)
	if err != nil {
		return opened{}, failure(err)
	}
	series, err := d.DAV.Series(ctx, id)
	if err != nil {
		return opened{}, failure(err)
	}
	o := opened{event: e, series: series, whole: params["scope"] != scopeOccurrence || !e.IsSeries || e.Occurrence.RecurrenceID == nil}
	if !o.whole {
		rid := *e.Occurrence.RecurrenceID
		o.scope = model.EditScope{Occurrence: &rid}
	}
	o.details = loaded(e, series, o.whole, d.DAV.Zone())
	return o, nil
}

// loaded is what the editor shows of a stored event: the series' own fields when the whole series
// is edited (an occurrence's change is not the series'), and always the times of the occurrence
// opened: its own change's, else the range's that holds it (its shift and length, in wall time as
// the range), else its own, the end the series' moved by as much.
func loaded(e model.CalendarEvent, series model.EventSeries, whole bool, phone *time.Location) model.EventDetails {
	o := e.Occurrence
	details := o.Details
	if whole && e.IsSeries && series.Base != nil {
		details = *series.Base
	}
	if !e.IsSeries || o.RecurrenceID == nil {
		return details
	}
	at := *o.RecurrenceID
	for _, own := range series.Overrides {
		if own.RecurrenceID == at {
			details.Start, details.End = own.Details.Start, own.Details.End
			return details
		}
	}
	if r, ok := model.RangeHolding(at, series, phone); ok {
		shift, ok := distance(r.RecurrenceID, r.Details.Start)
		length, ok2 := distance(r.Details.Start, r.Details.End)
		var start, end model.EventTime
		ok3, ok4 := false, false
		if ok && ok2 {
			if start, ok3 = moved(at, shift, r.Details.Start); ok3 {
				end, ok4 = moved(start, length, r.Details.End)
			}
		}
		if ok4 {
			details.Start, details.End = start, end
		} else {
			details.Start, details.End = makeAt(r.Details.Start, o.Start, phone, series.Zones), makeAt(r.Details.End, o.End, phone, series.Zones)
		}
		return details
	}
	details.Start = at
	if base := series.Base; base != nil {
		if delta, ok := distance(base.Start, at); ok {
			if end, ok := moved(base.End, delta, base.End); ok {
				details.End = end
				return details
			}
		}
	}
	details.End = makeAt(o.Details.End, o.End, phone, series.Zones)
	return details
}

func (d Deps) edit(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	o, err := d.open(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	det, s := o.details, o.series
	phone := d.DAV.Zone()
	start, end := shownTime(det.Start, s.Zones, phone), shownTime(det.End, s.Zones, phone)
	out := Edit{Calendar: o.event.CalendarID.Wire(), Account: string(o.event.AccountID), Title: det.Title, Place: det.Place, Notes: det.Notes,
		Start: editTimeText(start, false), End: editTimeText(end, det.Start.IsDate()), Reminder: det.Reminder,
		ShowAs: text(det.ShowAs), Private: det.IsPrivate, Series: o.event.IsSeries}
	if det.Organizer != "" {
		org := Person{Email: det.Organizer}
		for _, a := range det.Attendees {
			if strings.EqualFold(a.Email, det.Organizer) {
				org.Name = a.Name
			}
		}
		out.Organizer = &org
	}
	for _, a := range det.Attendees {
		if strings.EqualFold(a.Email, det.Organizer) {
			continue
		}
		if len(out.Attendees) == d.limits().MaxGuests {
			// Beyond what is listed: counted, so a save that leaves the guests out keeps them.
			out.AttendeesMore++
			continue
		}
		out.Attendees = append(out.Attendees, Attendee{Name: a.Name, Email: a.Email, Response: text(a.Response), Role: a.Role})
	}
	if o.event.IsSeries && s.Rule != nil {
		out.Rule, out.RuleParts = s.Rule.String(), s.Rule
	}
	if start.Kind == model.TimeZoned {
		if z := model.ResolveZone(start.Zone, s.Zones); z.Kind == model.ZoneIANA {
			out.Zone = z.IANA
		}
	}
	out.Exceptions = o.whole && (s.Rule != nil || len(s.RDates) > 0) && (len(s.Overrides) > 0 || len(s.ExDates) > 0)
	return commands.Result{Payload: EditAnswer{Edit: out}, Answer: "The editor's form."}, nil
}

func (d Deps) ruleCheck(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	cal, err := calendarID(req.Params["calendar"])
	if err != nil {
		return commands.Result{}, err
	}
	rule, err := ruleParam(req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if rule == nil {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "no rule to check")
	}
	start, err := parseEditTime(req.Params["start"], nil, false)
	if err != nil {
		return commands.Result{}, err
	}
	holds, err := d.DAV.CanHold(ctx, cal, *rule, start)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	said := "The calendar holds the repeat."
	if !holds {
		said = "The calendar can't hold the repeat."
	}
	return commands.Result{Payload: HoldsAnswer{Holds: holds}, Answer: said}, nil
}

// saveChange is a save worked out once before the owner is asked: what the question names is
// what is stored.
type saveChange struct {
	account  model.AccountID
	calendar model.CalendarID
	// o is the event saved, nil for a new one.
	o       *opened
	details model.EventDetails
	rule    *model.RecurrenceRule
	// guests is how many guests the save tells: those it keeps or gains, and those it takes off.
	guests int
}

func (d Deps) prepareSave(ctx context.Context, req commands.Request) (any, error) {
	return d.saveChange(ctx, req.Params)
}

// savePrepared is the save the gate worked out, else worked out now.
func (d Deps) savePrepared(ctx context.Context, req commands.Request) (saveChange, error) {
	if s, ok := req.Prepared.(saveChange); ok {
		return s, nil
	}
	return d.saveChange(ctx, req.Params)
}

// saveChange reads a save's form and works out what it stores; a save that can't be done fails
// here, before the owner is asked.
func (d Deps) saveChange(ctx context.Context, params map[string]string) (saveChange, error) {
	var s saveChange
	var form model.EventDetails
	var zones map[string]model.ZoneRules
	var own string
	if params["id"] != "" {
		o, err := d.open(ctx, params)
		if err != nil {
			return saveChange{}, err
		}
		if own, err = d.ownMeeting(ctx, o.event); err != nil {
			return saveChange{}, err
		}
		s.o, s.account, s.calendar, form, zones = &o, o.event.AccountID, o.event.CalendarID, o.details, o.series.Zones
	} else {
		cal, err := d.targetCalendar(ctx, params["calendar"])
		if err != nil {
			return saveChange{}, err
		}
		if cal.IsReadOnly {
			return saveChange{}, commands.Fail(CodeNotEditable, "the calendar is read-only")
		}
		if own, err = d.organizing(ctx, cal.AccountID, params["from"]); err != nil {
			return saveChange{}, err
		}
		if params["from"] != "" {
			form.Organizer = own
		}
		s.account, s.calendar = cal.AccountID, cal.ID
	}
	if err := d.fillForm(&form, params, zones); err != nil {
		return saveChange{}, err
	}
	if s.o != nil {
		// A time the editor was shown in another zone than the event's own goes back into it.
		phone := d.DAV.Zone()
		form.Start = keptTime(form.Start, s.o.details.Start, zones, phone)
		form.End = keptTime(form.End, s.o.details.End, zones, phone)
	}
	if guests, given := params["guests"]; given || s.o == nil {
		if err := cleaned(&form, guests, own, d.limits().MaxGuests); err != nil {
			return saveChange{}, err
		}
	} else if err := invited(&form, params["invite"], params["uninvite"], own, d.limits().MaxGuests); err != nil {
		return saveChange{}, err
	}
	s.details = form
	if s.o != nil && !s.o.whole {
		s.rule = s.o.series.Rule
	} else {
		rule, err := ruleParam(params)
		if err != nil {
			return saveChange{}, err
		}
		if rule != nil {
			holds, err := d.DAV.CanHold(ctx, s.calendar, *rule, form.Start)
			if err != nil {
				return saveChange{}, failure(err)
			}
			if !holds {
				return saveChange{}, commands.Fail(CodeRuleUnsupported, "the calendar can't hold the repeat")
			}
		}
		s.rule = rule
	}
	if s.o != nil && s.o.whole {
		s.details = d.seriesDetails(form, *s.o)
	}
	told := map[string]bool{}
	guestsOf(s.details, told)
	if s.o != nil {
		if err := d.guestSet(ctx, s.o.event, s.o.scope, told); err != nil {
			return saveChange{}, err
		}
	}
	s.guests = len(told)
	return s, nil
}

// fillForm sets the details the form gives: its texts trimmed, its times, reminder, show-as and
// privacy. A time that is none, a day with a time or an end before the start is resolve_failed.
func (d Deps) fillForm(dst *model.EventDetails, params map[string]string, zones map[string]model.ZoneRules) error {
	for _, f := range []struct {
		name string
		to   *string
		max  int
	}{{"title", &dst.Title, maxTitle}, {"place", &dst.Place, maxTitle}, {"notes", &dst.Notes, maxNotes}} {
		v := params[f.name]
		if len(v) > f.max {
			return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "That is too long.", Param: f.name}
		}
		*f.to = strings.TrimSpace(v)
	}
	start, err := parseEditTime(params["start"], zones, false)
	if err != nil {
		return err
	}
	end, err := parseEditTime(params["end"], zones, start.IsDate())
	if err != nil {
		return err
	}
	if start.IsDate() != end.IsDate() {
		return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "Give the start and the end both as days (all day) or both with a time.",
			Param: "end"}
	}
	phone := d.DAV.Zone()
	from, ok := start.Instant(phone, zones)
	to, ok2 := end.Instant(phone, zones)
	if !ok || !ok2 || to.Before(from) || (start.IsDate() && !to.After(from)) {
		return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The end is before the start.", Param: "end"}
	}
	dst.Start, dst.End = start, end
	dst.Reminder = nil
	if text, given := params["reminder"]; given {
		minutes, _ := strconv.Atoi(text)
		if minutes < 0 || minutes > maxReminder {
			return reminderFailure("reminder")
		}
		dst.Reminder = &minutes
	}
	if err := dst.ShowAs.UnmarshalText([]byte(params["show_as"])); err != nil {
		dst.ShowAs = model.ShowAsBusy
	}
	dst.IsPrivate = params["private"] == protocol.BoolYes
	return nil
}

// cleaned makes the guests the details' attendees: the organiser's own line kept, each guest once,
// one already invited keeping their line (and answer), a new one asked to answer. An event with
// guests and no organiser is organised by own, the calendar's account.
func cleaned(dst *model.EventDetails, guestsText, own string, most int) error {
	guests, err := addresses(guestsText, own, most)
	if err != nil {
		return err
	}
	var lines []model.Attendee
	seen := map[string]bool{}
	for _, a := range dst.Attendees {
		if dst.Organizer != "" && strings.EqualFold(a.Email, dst.Organizer) {
			lines = append(lines, a)
			seen[strings.ToLower(a.Email)] = true
		}
	}
	for _, g := range guests {
		key := strings.ToLower(g.Email)
		if seen[key] {
			continue
		}
		seen[key] = true
		line := model.Attendee{Email: g.Email, Name: strings.TrimSpace(g.Name), RSVP: true}
		for _, a := range dst.Attendees {
			if strings.EqualFold(a.Email, g.Email) {
				line = a
				break
			}
		}
		lines = append(lines, line)
	}
	dst.Attendees = lines
	if len(guests) > 0 && dst.Organizer == "" {
		dst.Organizer = own
	}
	return nil
}

// invited changes an event's guests by name, every other guest kept as they are (a save that
// leaves `guests` out, of a meeting whose guests the editor did not all list): those of uninvite
// taken off, those of invite asked to answer. An event given guests and no organiser is organised
// by own.
func invited(dst *model.EventDetails, inviteText, uninviteText, own string, most int) error {
	invite, err := addresses(inviteText, own, most)
	if err != nil {
		return err
	}
	uninvite, err := addresses(uninviteText, own, most)
	if err != nil {
		return err
	}
	gone := map[string]bool{}
	for _, u := range uninvite {
		gone[strings.ToLower(u.Email)] = true
	}
	lines := make([]model.Attendee, 0, len(dst.Attendees)+len(invite))
	for _, a := range dst.Attendees {
		if gone[strings.ToLower(a.Email)] && !strings.EqualFold(a.Email, dst.Organizer) {
			continue
		}
		lines = append(lines, a)
	}
	for _, g := range invite {
		if slices.ContainsFunc(lines, func(a model.Attendee) bool { return strings.EqualFold(a.Email, g.Email) }) {
			continue
		}
		lines = append(lines, model.Attendee{Email: g.Email, Name: strings.TrimSpace(g.Name), RSVP: true})
	}
	dst.Attendees = lines
	if len(invite) > 0 && dst.Organizer == "" {
		dst.Organizer = own
	}
	return nil
}

// seriesDetails is the series' own event after a save of the whole series: its own times when the
// owner left the occurrence's alone, else moved by as much as the occurrence was, from the series'
// own start. Both are read as the clock the edit is in (a zone picked, a UTC change), so the move
// is counted in that clock's hours, across a summer-time change too.
func (d Deps) seriesDetails(edited model.EventDetails, o opened) model.EventDetails {
	s := o.series
	if s.Base == nil || (s.Rule == nil && len(s.RDates) == 0) {
		return edited
	}
	base, result := *s.Base, edited
	if edited.Start == o.details.Start && edited.End == o.details.End {
		result.Start, result.End = base.Start, base.End
		return result
	}
	phone := d.DAV.Zone()
	inKind := func(t, template model.EventTime) model.EventTime {
		if sameKind(t, template) {
			return t
		}
		at, ok := t.Instant(phone, s.Zones)
		if !ok {
			at = time.Unix(0, 0)
		}
		return makeAt(template, at, phone, s.Zones)
	}
	from := inKind(base.Start, edited.Start)
	delta, ok := distance(inKind(o.details.Start, edited.Start), edited.Start)
	length, ok2 := distance(edited.Start, edited.End)
	if !ok || !ok2 {
		return edited
	}
	start, ok := moved(from, delta, edited.Start)
	if !ok {
		return edited
	}
	end, ok := moved(start, length, edited.End)
	if !ok {
		return edited
	}
	result.Start, result.End = start, end
	return result
}

// runSave stores the save the owner was asked about; the account's sync tells its guests. Under
// the drafts rule a save that tells anyone is refused: a meeting kept here would drift from what
// its guests were told.
func (d Deps) runSave(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	s, err := d.savePrepared(ctx, req)
	if err != nil {
		return commands.Result{}, err
	}
	if req.DraftsOnly && s.guests > 0 {
		return commands.Result{}, commands.Fail(protocol.CodeRefused, "You let agents only write drafts, and a meeting's guests are told as soon as it changes, so nothing is saved.")
	}
	said := "Saved."
	if s.guests > 0 {
		said = "Saved; its guests are told."
	}
	if s.o == nil {
		id, err := d.DAV.CreateEvent(ctx, s.details, s.rule, s.calendar)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		d.changed(s.account)
		return commands.Result{Payload: IDAnswer{ID: id.Wire()}, Answer: said}, nil
	}
	if err := d.DAV.UpdateEvent(ctx, s.o.event.ID, s.details, s.rule, s.o.scope); err != nil {
		return commands.Result{}, failure(err)
	}
	d.changed(s.account)
	return commands.Result{Payload: IDAnswer{ID: s.o.event.ID.Wire()}, Answer: said}, nil
}

// confirmSave is the question a save asks the owner: the event by its title, new or changed, one
// occurrence or all, and how many guests are told.
func (d Deps) confirmSave(req commands.Request) protocol.Ask {
	s, ok := req.Prepared.(saveChange)
	if !ok {
		ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
		defer cancel()
		var err error
		if s, err = d.saveChange(ctx, req.Params); err != nil {
			return protocol.Ask{Text: "Save an event?"}
		}
	}
	title := strconv.Quote(s.details.Title)
	text := "Save the new event " + title + "?"
	switch {
	case s.o != nil && !s.o.whole:
		text = "Save one occurrence of " + title + "?"
	case s.o != nil:
		text = "Save the event " + title + "?"
	}
	if s.guests > 0 {
		text += " " + guestsAre(s.guests) + " told."
	}
	report, _ := json.Marshal(map[string]any{"title": s.details.Title, "new": s.o == nil, "occurrence": s.o != nil && !s.o.whole,
		"guests": s.guests})
	return protocol.Ask{Text: text, Report: report}
}

// saveAccount is the account a save touches: the event's, or the calendar's of a new one.
func (d Deps) saveAccount(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	if s, ok := req.Prepared.(saveChange); ok {
		return []model.AccountID{s.account}, nil
	}
	if req.Params["id"] != "" {
		return d.eventAccount(ctx, req)
	}
	return d.calendarAccount(ctx, req)
}
