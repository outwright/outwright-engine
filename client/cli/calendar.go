// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// eventAnswers are the commands whose answer is one event (calendar.EventAnswer).
var eventAnswers = map[string]bool{"calendar.event": true, "calendar.create": true, "calendar.update": true,
	"calendar.create_meeting": true, "calendar.update_meeting": true}

// eventCard is an event as calendar.event gives it, with what a person reads of it.
type eventCard struct {
	ID         string `json:"id"`
	Calendar   string `json:"calendar"`
	Account    string `json:"account"`
	Occurrence string `json:"occurrence"`
	Start      string `json:"start"`
	End        string `json:"end"`
	AllDay     bool   `json:"all_day"`
	Title      string `json:"title"`
	Place      string `json:"place"`
	Status     string `json:"status"`
	Invitation bool   `json:"invitation"`
	Response   string `json:"response"`
	Reminder   *int   `json:"reminder"`
	Notes      string `json:"notes"`
	Organizer  *struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"organizer"`
	Attendees []struct {
		Name     string `json:"name"`
		Email    string `json:"email"`
		Response string `json:"response"`
	} `json:"attendees"`
	AttendeesMore int    `json:"attendees_more"`
	Rule          string `json:"rule"`
	Repeat        string `json:"repeat"`
	Series        bool   `json:"series"`
}

// answerWords is an answer to an invitation as a person says it (iCalendar's PARTSTAT, as the
// protocol carries it).
func answerWords(response string) string {
	switch strings.ToLower(response) {
	case "needsaction", "needs-action":
		return "no answer yet"
	case "accepted":
		return "accepted"
	case "tentative":
		return "tentatively accepted"
	case "declined":
		return "declined"
	case "delegated":
		return "delegated"
	}
	return oneLine(response)
}

// whenSpan is when an event is, in the local zone: a day or days for an all-day event, else its
// day, start and end (the end's day too when it ends on another).
func whenSpan(start, end string, allDay bool) string {
	if allDay {
		if end == "" || end == start {
			return oneLine(start) + ", all day"
		}
		return oneLine(start) + " to " + oneLine(end) + ", all day"
	}
	s, err1 := time.Parse(time.RFC3339, start)
	e, err2 := time.Parse(time.RFC3339, end)
	if err1 != nil || err2 != nil {
		return oneLine(start)
	}
	s, e = s.Local(), e.Local()
	if s.YearDay() == e.YearDay() && s.Year() == e.Year() {
		return s.Format("Mon 2 Jan 2006 15:04") + "–" + e.Format("15:04")
	}
	return s.Format("Mon 2 Jan 2006 15:04") + " to " + e.Format("Mon 2 Jan 2006 15:04")
}

// reminderWords is a reminder, minutes before the start, as a person says it.
func reminderWords(minutes int) string {
	switch {
	case minutes == 0:
		return "when it starts"
	case minutes%(24*60) == 0:
		return plural(minutes/(24*60), "day") + " before"
	case minutes%60 == 0:
		return plural(minutes/60, "hour") + " before"
	}
	return plural(minutes, "minute") + " before"
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// event writes one event as a person reads it: what and when first, the notes last in their own
// lines.
func (r renderer) event(payload json.RawMessage) bool {
	var a struct {
		Event *eventCard `json:"event"`
	}
	if json.Unmarshal(payload, &a) != nil || a.Event == nil {
		return false
	}
	e := a.Event
	fmt.Fprintln(r.out, oneLine(e.Title))
	w := tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(w, "  %s:\t%s\n", label, value)
		}
	}
	line("When", whenSpan(e.Start, e.End, e.AllDay))
	if strings.EqualFold(e.Status, "cancelled") {
		line("Status", "cancelled")
	}
	line("Where", oneLine(e.Place))
	line("Calendar", oneLine(r.calendar(e.Calendar)))
	if e.Account != "" {
		line("Account", oneLine(r.account(e.Account)))
	}
	if e.Organizer != nil {
		line("Organiser", address{Name: e.Organizer.Name, Email: e.Organizer.Email}.String())
	}
	if e.Invitation {
		line("Your answer", answerWords(e.Response))
	}
	switch {
	case e.Repeat != "":
		line("Repeats", oneLine(e.Repeat))
	case e.Rule != "":
		line("Repeats", "by a rule of its own")
	}
	if e.Reminder != nil {
		line("Reminder", reminderWords(*e.Reminder))
	}
	line("Id", e.ID)
	line("Occurrence", oneLine(e.Occurrence))
	_ = w.Flush()
	if len(e.Attendees) > 0 {
		fmt.Fprintln(r.out, "\nGuests:")
		w = tabwriter.NewWriter(r.out, 0, 4, 2, ' ', 0)
		for _, g := range e.Attendees {
			fmt.Fprintf(w, "  %s\t%s\n", address{Name: g.Name, Email: g.Email}.String(), answerWords(g.Response))
		}
		_ = w.Flush()
		if e.AttendeesMore > 0 {
			fmt.Fprintf(r.out, "  and %d more (--guests all shows them)\n", e.AttendeesMore)
		}
	}
	if notes := strings.TrimSpace(textBlock(e.Notes)); notes != "" {
		fmt.Fprintln(r.out, "\nNotes:")
		for _, l := range strings.Split(notes, "\n") {
			fmt.Fprintln(r.out, "  "+strings.TrimRight(l, " \t"))
		}
	}
	return true
}

// calendar is how a calendar is shown: by its name, its id when the daemon did not say it.
func (r renderer) calendar(id string) string {
	if name, ok := r.calendars[id]; ok {
		return name
	}
	return id
}

// calendarNames is each calendar's name by its id, a name two calendars share with its account's
// address after it; empty when the daemon does not say.
func calendarNames(ctx context.Context, conn Conn, accounts map[string]string) map[string]string {
	out := map[string]string{}
	end, err := conn.Run(ctx, protocol.CommandRequest{Command: "calendar.list", Params: map[string]string{}}, nil)
	var list struct {
		Calendars []struct {
			ID      string `json:"id"`
			Account string `json:"account"`
			Name    string `json:"name"`
		} `json:"calendars"`
	}
	if err != nil || end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &list) != nil {
		return out
	}
	named := map[string]int{}
	for _, c := range list.Calendars {
		named[strings.ToLower(c.Name)]++
	}
	for _, c := range list.Calendars {
		name := c.Name
		if address := accounts[c.Account]; named[strings.ToLower(c.Name)] > 1 && address != "" {
			name += " (" + address + ")"
		}
		out[c.ID] = name
	}
	return out
}

// namesACalendar is whether an answer shows a calendar by its name: an event with its calendar.
func namesACalendar(command string, payload json.RawMessage) bool {
	var a struct {
		Event *eventCard `json:"event"`
	}
	return eventAnswers[command] && json.Unmarshal(payload, &a) == nil && a.Event != nil && a.Event.Calendar != ""
}

// bookNames is each address book's name by its id; empty when the daemon does not say.
func bookNames(ctx context.Context, conn Conn) map[string]string {
	out := map[string]string{}
	end, err := conn.Run(ctx, protocol.CommandRequest{Command: "contacts.books", Params: map[string]string{}}, nil)
	var list struct {
		Books []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"books"`
	}
	if err != nil || end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &list) != nil {
		return out
	}
	for _, b := range list.Books {
		out[b.ID] = b.Name
	}
	return out
}

// namesABook is whether an answer is a contact with its book.
func namesABook(payload json.RawMessage) bool {
	var a struct {
		Contact *struct {
			Book string `json:"book"`
		} `json:"contact"`
	}
	return json.Unmarshal(payload, &a) == nil && a.Contact != nil && a.Contact.Book != ""
}
