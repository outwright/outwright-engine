// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The owner's meetings, as the app's editor saves them: a meeting made, changed or cancelled here
// is told to its guests by the account's sync (a REQUEST to each guest it keeps or gains, a
// CANCEL to each it loses or to all when it goes), by mail from the account where the calendar
// server does not schedule (iMIP, RFC 6047), else by the server (RFC 6638). Each is a send.

// Bounds on a meeting's guests.
const (
	// maxGuests is the most guests a meeting made or changed here has.
	maxGuests = 100
	// askedGuests is how many addresses a question names before it counts the rest.
	askedGuests = 10
	// maxAddress bounds one typed address, in characters.
	maxAddress = 320
)

// meetingKind is which of the meeting commands a change is.
type meetingKind int

const (
	meetingCreate meetingKind = iota + 1
	meetingUpdate
	meetingCancel
)

// meetingChange is a meeting command's change, worked out once before the owner is asked: what
// the question names is what is done.
type meetingChange struct {
	kind    meetingKind
	account model.AccountID
	// calendar is where a meeting made goes.
	calendar model.CalendarID
	// event is the meeting changed or cancelled, at the occurrence scope names.
	event model.CalendarEvent
	scope model.EditScope
	// details and rule are the meeting as it will be (made or changed).
	details model.EventDetails
	rule    *model.RecurrenceRule
	// moved: the change gives the meeting new times.
	moved bool
	// guests is how many guests are sent the meeting (or its cancellation).
	guests int
	// dropped is how many occurrences changed or removed one by one the change drops.
	dropped int
	// invited and uninvited are the addresses given, each checked as one.
	invited, uninvited []string
}

func meetingSpecs(d Deps) []commands.Spec {
	update := changeParams()
	// The meeting commands have no path at the command line: it runs them in place of the event
	// commands (event new with guests, event edit, delete and resolve on a meeting).
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "calendar.create_meeting", Title: "Make a meeting", Group: eventsGroup,
				Summary: "Make a meeting and invite its guests. They are sent the invitation.",
				Class:   protocol.ClassSend,
				Params: append(newParams(),
					protocol.Param{Name: "guests", Kind: protocol.KindString, Required: true,
						Help: "People to invite, by address: anna@example.org, bo@example.org"},
					// The address it is organised from: one of the account's; left out, its own.
					protocol.Param{Name: "from", Kind: protocol.KindString, CLIName: "as",
						Help: "Which of your addresses invites them: you@example.org; the account's own when left out"}),
				Trusted: eventTrusted,
			},
			Prepare:  d.prepareMeeting(meetingCreate),
			Run:      d.runMeeting(meetingCreate),
			Confirm:  d.confirmMeeting(meetingCreate),
			Accounts: d.meetingAccount(meetingCreate),
		},
		{
			Command: protocol.Command{
				Name: "calendar.update_meeting", Title: "Change a meeting", Group: eventsGroup,
				Summary: "Change a meeting you organise, or one occurrence of it, and invite guests or take them off. " +
					"Its guests are sent the update; those taken off are sent a cancellation.",
				Class: protocol.ClassSend,
				Params: append(update, protocol.Param{Name: "invite", Kind: protocol.KindString, CLIName: "add-guest",
					Help: "People to invite as well, by address: cy@example.org"},
					protocol.Param{Name: "uninvite", Kind: protocol.KindString, CLIName: "remove-guest",
						Help: "Guests to take off, by address: bo@example.org"}),
				Trusted: eventTrusted,
			},
			Prepare:  d.prepareMeeting(meetingUpdate),
			Run:      d.runMeeting(meetingUpdate),
			Confirm:  d.confirmMeeting(meetingUpdate),
			Accounts: d.meetingAccount(meetingUpdate),
		},
		{
			Command: protocol.Command{
				Name: "calendar.cancel_meeting", Title: "Cancel a meeting", Group: eventsGroup,
				Summary: "Cancel a meeting you organise, or one occurrence of it. Its guests are told, then it is deleted.",
				Class:   protocol.ClassSend, Destructive: true,
				Params:  eventParams(),
				Trusted: []string{"id", "occurrence"},
			},
			Prepare:  d.prepareMeeting(meetingCancel),
			Run:      d.runMeeting(meetingCancel),
			Confirm:  d.confirmMeeting(meetingCancel),
			Accounts: d.meetingAccount(meetingCancel),
		},
	}
}

func (d Deps) prepareMeeting(kind meetingKind) func(context.Context, commands.Request) (any, error) {
	return func(ctx context.Context, req commands.Request) (any, error) {
		return d.meetingChange(ctx, kind, req.Params)
	}
}

// prepared is the change the gate worked out for this request, else worked out now (a run with
// no gate before it).
func (d Deps) prepared(ctx context.Context, kind meetingKind, req commands.Request) (meetingChange, error) {
	if m, ok := req.Prepared.(meetingChange); ok && m.kind == kind {
		return m, nil
	}
	return d.meetingChange(ctx, kind, req.Params)
}

// meetingChange reads a meeting command's params and works out its change; a request that can't
// be done fails here, before the owner is asked.
func (d Deps) meetingChange(ctx context.Context, kind meetingKind, params map[string]string) (meetingChange, error) {
	if kind == meetingCreate {
		return d.newMeeting(ctx, params)
	}
	e, scope, err := d.target(ctx, params)
	if err != nil {
		return meetingChange{}, err
	}
	own, err := d.ownMeeting(ctx, e)
	if err != nil {
		return meetingChange{}, err
	}
	m := meetingChange{kind: kind, account: e.AccountID, event: e, scope: scope}
	before, err := d.guests(ctx, e, scope)
	if err != nil {
		return meetingChange{}, err
	}
	if kind == meetingCancel {
		if before == 0 {
			return meetingChange{}, &commands.Failure{Code: CodeNoGuests, Msg: "The event has no guests to tell: it is simply deleted.",
				Use: "calendar.delete"}
		}
		m.guests = before
		return m, nil
	}
	return d.changedMeeting(ctx, m, own, before, params)
}

// ownMeeting is the account's address that organises the event (the account's own for no meeting
// yet), else not_editable.
func (d Deps) ownMeeting(ctx context.Context, e model.CalendarEvent) (string, error) {
	if e.IsInvitation || !e.IsEditable {
		return "", notYours(e)
	}
	own, err := d.DAV.AccountAddresses(ctx, e.AccountID)
	if err != nil {
		return "", failure(err)
	}
	organizer := e.Occurrence.Details.Organizer
	if organizer == "" {
		return own[0], nil
	}
	if !model.IsOrganizer(e.Occurrence.Details, own) {
		return "", commands.Fail(CodeNotEditable, "Someone else organises this meeting, so only they can change it.")
	}
	return strings.ToLower(organizer), nil
}

// organizing is the account's address a new meeting is organised from: from when it is one of the
// account's addresses (resolve_failed when it is not), else the account's own.
func (d Deps) organizing(ctx context.Context, account model.AccountID, from string) (string, error) {
	own, err := d.DAV.AccountAddresses(ctx, account)
	if err != nil {
		return "", failure(err)
	}
	from = strings.ToLower(strings.TrimSpace(from))
	if from == "" {
		return own[0], nil
	}
	if !slices.Contains(own, from) {
		return "", &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The account does not send from that address.", Param: "from"}
	}
	if from != own[0] {
		extra, err := d.organizers(ctx, account)
		if err != nil {
			return "", failure(err)
		}
		if !slices.Contains(extra, from) {
			return "", &commands.Failure{Code: protocol.CodeResolveFailed,
				Msg: "The account's calendar sends invitations only from the account's own address.", Param: "from"}
		}
	}
	return from, nil
}

// organizers are the account's extra addresses (lower-cased) a new meeting in its calendars can
// be organised from: none over Graph, which sends a meeting's invitations from the mailbox's own
// address whatever it is given.
func (d Deps) organizers(ctx context.Context, account model.AccountID) ([]string, error) {
	via, err := d.DAV.CalendarVia(ctx, account)
	if err != nil {
		return nil, err
	}
	if via == model.CalendarViaGraph {
		return nil, nil
	}
	own, err := d.DAV.AccountAddresses(ctx, account)
	if err != nil || len(own) < 2 {
		return nil, err
	}
	return own[1:], nil
}

// newMeeting is calendar.create_meeting's change: the event calendar.create would make, organised
// by the account, its guests invited.
func (d Deps) newMeeting(ctx context.Context, params map[string]string) (meetingChange, error) {
	cal, details, rule, err := d.newEvent(ctx, params)
	if err != nil {
		return meetingChange{}, err
	}
	own, err := d.organizing(ctx, cal.AccountID, params["from"])
	if err != nil {
		return meetingChange{}, err
	}
	guests, err := addresses(params["guests"], own, d.limits().MaxGuests)
	if err != nil {
		return meetingChange{}, err
	}
	if len(guests) == 0 {
		return meetingChange{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "A meeting needs a guest; without one it is an event.",
			Use: "calendar.create", Param: "guests"}
	}
	details.Organizer = own
	for _, g := range guests {
		details.Attendees = append(details.Attendees, model.Attendee{Email: g.Email, Name: g.Name, RSVP: true})
	}
	m := meetingChange{kind: meetingCreate, account: cal.AccountID, calendar: cal.ID, details: details, rule: rule, moved: true, guests: len(guests)}
	for _, g := range guests {
		m.invited = append(m.invited, g.Email)
	}
	return m, nil
}

// changedMeeting is calendar.update_meeting's change: the event changed as calendar.update
// changes it, the guests taken off gone and those invited added; an event with no guests before
// it and none invited is changed with calendar.update.
func (d Deps) changedMeeting(ctx context.Context, m meetingChange, own string, before int, params map[string]string) (meetingChange, error) {
	invite, err := addresses(params["invite"], own, d.limits().MaxGuests)
	if err != nil {
		return meetingChange{}, err
	}
	uninvite, err := addresses(params["uninvite"], own, d.limits().MaxGuests)
	if err != nil {
		return meetingChange{}, err
	}
	if before == 0 && len(invite) == 0 {
		return meetingChange{}, &commands.Failure{Code: CodeNoGuests, Msg: "The event has no guests to tell: it is simply changed.",
			Use: "calendar.update"}
	}
	details, rule, dropped, err := d.changedEvent(ctx, m.event, m.scope, params)
	if err != nil {
		return meetingChange{}, err
	}
	for _, u := range uninvite {
		i := slices.IndexFunc(details.Attendees, func(a model.Attendee) bool {
			return strings.EqualFold(a.Email, u.Email) && !strings.EqualFold(a.Email, details.Organizer)
		})
		if i < 0 {
			return meetingChange{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("%q is not a guest of the meeting.", u.Email),
				Param: "uninvite"}
		}
		details.Attendees = slices.Delete(slices.Clone(details.Attendees), i, i+1)
		m.uninvited = append(m.uninvited, u.Email)
	}
	for _, g := range invite {
		if slices.ContainsFunc(details.Attendees, func(a model.Attendee) bool { return strings.EqualFold(a.Email, g.Email) }) {
			continue
		}
		details.Attendees = append(details.Attendees, model.Attendee{Email: g.Email, Name: g.Name, RSVP: true})
		m.invited = append(m.invited, g.Email)
	}
	if details.Organizer == "" {
		details.Organizer = own
	}
	seen := map[string]bool{}
	guestsOf(details, seen)
	if m.scope.Occurrence == nil {
		if series, err := d.DAV.Series(ctx, m.event.ID); err == nil {
			for _, o := range series.Overrides {
				guestsOf(o.Details, seen)
			}
		}
	}
	for _, u := range m.uninvited {
		delete(seen, strings.ToLower(u))
	}
	if len(seen) > d.limits().MaxGuests {
		return meetingChange{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: fmt.Sprintf("A meeting has at most %d guests.", d.limits().MaxGuests),
			Param: "invite"}
	}
	_, movesStart := params["start"]
	_, movesEnd := params["end"]
	rezones, repeats := strings.TrimSpace(params["zone"]) != "", strings.TrimSpace(params["repeat"]) != ""
	m.details, m.rule, m.moved, m.guests, m.dropped = details, rule, movesStart || movesEnd || rezones || repeats, len(seen), dropped
	return m, nil
}

// addresses reads a list of addresses, "a@b.example" or "Name <a@b.example>", split at commas,
// semicolons and line breaks; own (the organiser) is left out, and each address is kept once. An
// entry that is not one address, or more than maxGuests, is resolve_failed.
func addresses(text, own string, most int) ([]model.Address, error) {
	var out []model.Address
	seen := map[string]bool{strings.ToLower(own): true}
	for _, entry := range strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' }) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		a, ok := address(entry)
		if !ok {
			return nil, commands.Fail(protocol.CodeResolveFailed, "%q is not an address: anna@example.org or Anna Berg <anna@example.org>.", entry)
		}
		if key := strings.ToLower(a.Email); !seen[key] {
			seen[key] = true
			out = append(out, a)
		}
		if len(out) > most {
			return nil, commands.Fail(protocol.CodeResolveFailed, "A meeting has at most %d guests.", most)
		}
	}
	return out, nil
}

// address is one typed address; false when it is not one (no "@", no dot after it, spaces,
// control characters or separators inside), as the app's recipients are read.
func address(entry string) (model.Address, bool) {
	if utf8.RuneCountInString(entry) > maxAddress {
		return model.Address{}, false
	}
	name, email := "", entry
	if strings.HasSuffix(entry, ">") {
		if open := strings.LastIndexByte(entry, '<'); open >= 0 {
			name = strings.Trim(entry[:open], " \t\"")
			email = entry[open+1 : len(entry)-1]
		}
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 || !strings.Contains(email[at+1:], ".") {
		return model.Address{}, false
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune("<>,;\"", r) {
			return model.Address{}, false
		}
	}
	if strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return model.Address{}, false
	}
	return model.Address{Name: name, Email: email}, true
}

// runMeeting makes the change the owner was asked about, which the account's sync tells the
// guests. Under the drafts rule nothing is done: a meeting kept here would drift from what its
// guests were told.
func (d Deps) runMeeting(kind meetingKind) commands.Handler {
	return func(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
		if req.DraftsOnly {
			return commands.Result{}, commands.Fail(protocol.CodeRefused,
				"You let agents only write drafts, and a meeting's guests are told as soon as it changes, so nothing is changed.")
		}
		m, err := d.prepared(ctx, kind, req)
		if err != nil {
			return commands.Result{}, err
		}
		switch kind {
		case meetingCreate:
			id, err := d.DAV.CreateEvent(ctx, m.details, m.rule, m.calendar)
			if err != nil {
				return commands.Result{}, failure(err)
			}
			d.changed(m.account)
			return d.answerEvent(ctx, id, nil, func(e model.CalendarEvent) string {
				return "Added the meeting " + quoted(m.details.Title) + ", " + d.spanOf(e) + "; " + guestsAre(m.guests) + " sent the invitation."
			})
		case meetingUpdate:
			if err := d.DAV.UpdateEvent(ctx, m.event.ID, m.details, m.rule, m.scope); err != nil {
				return commands.Result{}, failure(err)
			}
			d.changed(m.account)
			tail := "; " + guestsAre(m.guests) + " sent the update"
			if m.dropped > 0 {
				tail += "; " + occurrences(m.dropped) + " changed one by one now follow the series"
			}
			return d.answerEvent(ctx, m.event.ID, m.scope.Occurrence, d.changedSay(req.Params, tail))
		}
		if err := d.DAV.DeleteEvent(ctx, m.event.ID, m.scope); err != nil {
			return commands.Result{}, failure(err)
		}
		d.changed(m.account)
		answer := DeleteAnswer{ID: m.event.ID.Wire()}
		if m.scope.Occurrence != nil {
			answer.Occurrence = req.Params["occurrence"]
		}
		return commands.Result{Payload: answer, Answer: "Cancelled the meeting; " + guestsAre(m.guests) + " told."}, nil
	}
}

// meetingAccount is the account of the meeting's calendar.
func (d Deps) meetingAccount(kind meetingKind) func(context.Context, commands.Request) ([]model.AccountID, error) {
	return func(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
		if m, ok := req.Prepared.(meetingChange); ok && m.kind == kind {
			return []model.AccountID{m.account}, nil
		}
		if kind == meetingCreate {
			return d.calendarAccount(ctx, req)
		}
		return d.eventAccount(ctx, req)
	}
}

// confirmMeeting is the question a meeting command asks the owner: the meeting by its title, the
// times it moves from and to, how many guests are sent it, and the addresses invited and taken
// off. The text quotes what others wrote, so nothing in it can forge the question; the report
// carries each as a field.
func (d Deps) confirmMeeting(kind meetingKind) func(commands.Request) protocol.Ask {
	fallback := map[meetingKind]string{meetingCreate: "Make a meeting?", meetingUpdate: "Change a meeting?", meetingCancel: "Cancel a meeting?"}[kind]
	return func(req commands.Request) protocol.Ask {
		m, ok := req.Prepared.(meetingChange)
		if !ok || m.kind != kind {
			ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
			defer cancel()
			var err error
			if m, err = d.meetingChange(ctx, kind, req.Params); err != nil {
				return protocol.Ask{Text: fallback}
			}
		}
		zone := d.DAV.Zone()
		report := map[string]any{"title": m.details.Title, "guests": m.guests, "invited": nonNil(m.invited), "uninvited": nonNil(m.uninvited),
			"occurrence": m.scope.Occurrence != nil, "repeats": m.rule != nil && m.scope.Occurrence == nil, "dropped": m.dropped}
		var text string
		switch kind {
		case meetingCreate:
			report["start"], report["end"] = eventTimes(m.details, zone)
			what := "the meeting"
			if m.rule != nil {
				what = "the repeating meeting"
			}
			text = fmt.Sprintf("Make %s %s, %s, and invite %s?", what, strconv.Quote(m.details.Title), spoken(report["start"], report["end"], zone, d.DAV.Now()), listed(m.invited))
		case meetingUpdate:
			old := m.event.Occurrence.Details.Title
			text = "Change the meeting " + strconv.Quote(old) + "?"
			if m.scope.Occurrence != nil {
				text = "Change one occurrence of the meeting " + strconv.Quote(old) + "?"
			}
			if m.details.Title != old {
				text += " Its title becomes " + strconv.Quote(m.details.Title) + "."
			}
			if m.moved {
				was := row(m.event, zone, false, "")
				report["start_before"], report["end_before"] = was.Start, was.End
				report["start"], report["end"] = eventTimes(m.details, zone)
				text += fmt.Sprintf(" It moves from %s to %s.", spoken(was.Start, was.End, zone, d.DAV.Now()), spoken(report["start"], report["end"], zone, d.DAV.Now()))
			}
			if m.dropped > 0 {
				text += " " + occurrences(m.dropped) + " changed one by one follow the series again."
			}
			text += " " + guestsAre(m.guests) + " sent the update."
			if len(m.invited) > 0 {
				text += " Invited: " + listed(m.invited) + "."
			}
			if len(m.uninvited) > 0 {
				text += " Taken off, and sent a cancellation: " + listed(m.uninvited) + "."
			}
		default:
			report["title"] = m.event.Occurrence.Details.Title
			was := row(m.event, zone, false, "")
			report["start"], report["end"] = was.Start, was.End
			text = "Cancel the meeting " + strconv.Quote(m.event.Occurrence.Details.Title) + ", " + spoken(was.Start, was.End, zone, d.DAV.Now()) + "?"
			if m.scope.Occurrence != nil {
				text = "Cancel the meeting " + strconv.Quote(m.event.Occurrence.Details.Title) + " on " + spoken(was.Start, was.End, zone, d.DAV.Now()) + " only?"
			}
			text += " " + guestsAre(m.guests) + " told it is cancelled."
		}
		b, _ := json.Marshal(report)
		return protocol.Ask{Text: text, Report: b}
	}
}

// eventTimes is the details' start and end as an answer gives them: RFC 3339 times in UTC, or
// days, the end the last day.
func eventTimes(details model.EventDetails, zone *time.Location) (string, string) {
	if details.Start.IsDate() {
		end := time.Date(details.End.Wall.Year, time.Month(details.End.Wall.Month), details.End.Wall.Day, 0, 0, 0, 0, time.UTC)
		start := time.Date(details.Start.Wall.Year, time.Month(details.Start.Wall.Month), details.Start.Wall.Day, 0, 0, 0, 0, time.UTC)
		if end.After(start) {
			end = end.AddDate(0, 0, -1)
		}
		return start.Format(time.DateOnly), end.Format(time.DateOnly)
	}
	start, _ := details.Start.Instant(zone, nil)
	end, _ := details.End.Instant(zone, nil)
	return start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339)
}

// spoken is a start and an end as an answer gives them (days, or RFC 3339 times) as the owner
// reads them in zone.
func spoken(start, end any, zone *time.Location, now time.Time) string {
	from, to := fmt.Sprint(start), fmt.Sprint(end)
	if a, err := time.Parse(time.DateOnly, from); err == nil {
		b, err := time.Parse(time.DateOnly, to)
		if err != nil {
			b = a
		}
		return protocol.Span(a, b, true, now, zone)
	}
	a, errA := time.Parse(time.RFC3339, from)
	b, errB := time.Parse(time.RFC3339, to)
	if errA != nil || errB != nil {
		return from + " – " + to
	}
	return protocol.Span(a, b, false, now, zone)
}

// listed is addresses quoted, the first askedGuests of them, then how many more.
func listed(list []string) string {
	named := make([]string, 0, askedGuests+1)
	for i, a := range list {
		if i == askedGuests {
			named = append(named, fmt.Sprintf("and %d more", len(list)-i))
			break
		}
		named = append(named, strconv.Quote(a))
	}
	if len(named) == 0 {
		return "nobody"
	}
	return strings.Join(named, ", ")
}

// guestsAre is "1 guest is", "3 guests are".
func guestsAre(n int) string {
	if n == 1 {
		return "1 guest is"
	}
	return strconv.Itoa(n) + " guests are"
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}
