// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/store"
)

// Reminders as the system's notifications (Reminders.swift): the nearest are handed over and the
// set is planned again after every sync, every change and every new day.

const (
	// ReminderPrefix starts every reminder's id.
	ReminderPrefix = "outwright.event."
	// ReminderLimit is the most reminders handed over at once (the system keeps 64 pending).
	ReminderLimit = 64
	// ReminderHorizon is how far ahead reminders are planned.
	ReminderHorizon = 14 * 24 * time.Hour
	// maxReminderMinutes is the longest reminder planned: four weeks before the start, four times.
	maxReminderMinutes = 40_320 * 4
)

// Reminder is one occurrence's reminder.
type Reminder struct {
	// ID is outwright.event.<event>.<start, Unix seconds>: the same for an occurrence however
	// often it is planned.
	ID    string
	Fire  time.Time
	Title string
	// Body is the occurrence's time and place.
	Body  string
	Event model.EventID
	// Occurrence is the RECURRENCE-ID of a series' occurrence, nil for an event that does not
	// repeat.
	Occurrence *model.EventTime
	// Account and Calendar are the event's, for the tap's info.
	Account  model.AccountID
	Calendar model.CalendarID
	// Start and End are the occurrence's; Day is an all-day one's day in the zone (YYYY-MM-DD),
	// "" for a timed one; Place its place trimmed: what a phone writes the body from in its own
	// language and clock.
	Start, End time.Time
	Day        string
	Place      string
}

// PlanReminders is the occurrences' reminders that fire after now, nearest first, at most limit,
// their times written in zone. A cancelled occurrence has none.
func PlanReminders(occurrences []model.CalendarEvent, now time.Time, limit int, zone *time.Location) []Reminder {
	if zone == nil {
		zone = time.Local
	}
	var planned []Reminder
	for _, e := range occurrences {
		d := e.Occurrence.Details
		if d.Reminder == nil || d.Status == model.StatusCancelled || *d.Reminder < 0 || *d.Reminder > maxReminderMinutes {
			continue
		}
		start := e.Occurrence.Start
		fire := start.Add(-time.Duration(*d.Reminder) * time.Minute)
		if !fire.After(now) {
			continue
		}
		var occurrence *model.EventTime
		if e.IsSeries {
			occurrence = e.Occurrence.RecurrenceID
		}
		planned = append(planned, Reminder{
			ID:   ReminderPrefix + strconv.FormatInt(int64(e.ID), 10) + "." + strconv.FormatInt(start.Unix(), 10),
			Fire: fire, Title: d.Title, Body: reminderBody(e.Occurrence, now, zone), Event: e.ID, Occurrence: occurrence,
			Account: e.AccountID, Calendar: e.CalendarID,
			Start: start, End: e.Occurrence.End, Day: allDay(e.Occurrence, zone), Place: strings.TrimSpace(d.Place),
		})
	}
	slices.SortFunc(planned, func(a, b Reminder) int {
		return cmp.Or(a.Fire.Compare(b.Fire), strings.Compare(a.ID, b.ID))
	})
	return planned[:min(len(planned), max(limit, 0))]
}

// allDay is an all-day occurrence's day in zone (YYYY-MM-DD), "" for a timed one.
func allDay(o model.Occurrence, zone *time.Location) string {
	if o.AllDayStart == 0 {
		return ""
	}
	return o.Start.In(zone).Format(time.DateOnly)
}

// reminderBody is the occurrence's time (its day too when it is not today's, or all day) and place.
func reminderBody(o model.Occurrence, now time.Time, zone *time.Location) string {
	start, end := o.Start.In(zone), o.End.In(zone)
	var when string
	switch {
	case o.AllDayStart != 0:
		when = start.Format("Mon 2 Jan")
	case Day(start, zone) == Day(now, zone):
		when = start.Format("15:04") + "–" + end.Format("15:04")
	default:
		when = start.Format("Mon 2 Jan 15:04") + "–" + end.Format("15:04")
	}
	if place := strings.TrimSpace(o.Details.Place); place != "" {
		return when + " · " + place
	}
	return when
}

// RemindersConfig is what Reminders works with.
type RemindersConfig struct {
	Store *store.Store
	// Notifier shows the reminders; nil shows none.
	Notifier platform.Notifier
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Zone is the zone the times are written in; nil is time.Local.
	Zone func() *time.Location
	// Log takes the codes of what failed, never an event's text; nil logs nowhere.
	Log *slog.Logger
}

// Reminders hands the system the reminders of the next two weeks (the nearest 64) and keeps them
// as the calendar is: one that is no longer planned (its event deleted, moved or turned off) is
// withdrawn unless it has gone off, a changed one replaced. What was handed is kept in the store, so a daemon started
// again withdraws what an earlier one handed over.
type Reminders struct {
	cfg RemindersConfig
	log *slog.Logger
	// quiet: a system without notifications was logged once; it is not logged again.
	quiet sync.Once
	// turn lets one replan run at a time, each planned from the store when its turn comes: one that
	// started earlier never finishes last with a plan the store has moved past.
	turn sync.Mutex
	// turnWaiting is how many replans wait for their turn now, for the tests to see.
	turnWaiting atomic.Int32
}

// NewReminders is the reminders of c's store.
func NewReminders(c RemindersConfig) *Reminders {
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Zone == nil {
		c.Zone = func() *time.Location { return time.Local }
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Reminders{cfg: c, log: log}
}

// ErrNotHanded is a replan the system refused part of; what it refused is tried again at the
// next replan.
var ErrNotHanded = errors.New("calendar: the system refused a reminder")

// Replan makes the reminders handed over the plan for now: what is no longer in it withdrawn,
// unless it has gone off (the owner clears that), what is new or changed scheduled. A reminder
// the system refuses is logged and tried again next time; the others go on.
func (r *Reminders) Replan(ctx context.Context) error { return r.replan(ctx, false) }

// Again hands every planned reminder to the system again, an unchanged one too, as the system
// shows them differently now (Do Not Disturb began or ended); what is no longer planned is
// withdrawn as Replan does.
func (r *Reminders) Again(ctx context.Context) error { return r.replan(ctx, true) }

func (r *Reminders) replan(ctx context.Context, again bool) error {
	if r.cfg.Notifier == nil {
		return nil
	}
	r.turnWaiting.Add(1)
	r.turn.Lock()
	r.turnWaiting.Add(-1)
	defer r.turn.Unlock()
	now := r.cfg.Now()
	held, err := r.cfg.Store.Occurrences(ctx, now, now.Add(ReminderHorizon), nil)
	if err != nil {
		return storeErr(err)
	}
	handed, err := r.cfg.Store.HandedReminders(ctx)
	if err != nil {
		return storeErr(err)
	}
	planned := map[string]store.HandedReminder{}
	// The plan's order, nearest first: handed over in it, as the system answers one at a time and a
	// reminder handed only once it is due is never shown.
	var order []string
	zone := r.cfg.Zone()
	tokens := occurrenceTokens{store: r.cfg.Store, local: zone, zones: map[model.EventID]map[string]model.ZoneRules{}}
	for _, p := range PlanReminders(held, now, ReminderLimit, zone) {
		if _, twice := planned[p.ID]; !twice {
			order = append(order, p.ID)
		}
		planned[p.ID] = store.HandedReminder{Fire: p.Fire.Unix(), Title: p.Title, Body: p.Body,
			Account: string(p.Account), Calendar: p.Calendar.Wire(), Event: p.Event.Wire(),
			Occurrence: tokens.of(ctx, p), Start: p.Start.Unix(), End: p.End.Unix(), Day: p.Day, Place: p.Place}
	}
	var refused bool
	after := map[string]store.HandedReminder{}
	for id, was := range handed {
		if _, still := planned[id]; still {
			continue
		}
		if was.Fire <= now.Unix() {
			// It has gone off: shown on the phone until the owner clears it, never taken back (#321).
			continue
		}
		if ctx.Err() != nil {
			// Cut short: kept as handed, withdrawn by the next replan.
			after[id] = was
			continue
		}
		if err := r.cfg.Notifier.Withdraw(id); err != nil {
			// Kept as handed, so the next replan withdraws it again.
			after[id] = was
			refused = true
			r.log.Warn("reminder", "op", "withdraw", "err", err.Error())
		}
	}
	for _, id := range order {
		p := planned[id]
		if was, ok := handed[id]; ok && was == p && !again {
			after[id] = p
			continue
		}
		if ctx.Err() != nil {
			// Cut short (the engine suspends): what was handed before stays so, the rest is
			// scheduled by the next replan.
			if was, ok := handed[id]; ok {
				after[id] = was
			}
			continue
		}
		info := map[string]string{"account": p.Account, "calendar": p.Calendar, "event": p.Event}
		if p.Occurrence != "" {
			info["occurrence"] = p.Occurrence
		}
		// The times and place, for a phone to write the body in its own language and clock.
		if p.Day != "" {
			info["day"] = p.Day
		} else {
			info["start"], info["end"] = strconv.FormatInt(p.Start, 10), strconv.FormatInt(p.End, 10)
		}
		if p.Place != "" {
			info["place"] = p.Place
		}
		if err := r.cfg.Notifier.Schedule(id, time.Unix(p.Fire, 0), p.Title, p.Body, info); err != nil {
			if errors.Is(err, platform.ErrNoNotifications) {
				// Nothing can be shown: not the calendar's failure, and said once.
				r.quiet.Do(func() { r.log.Warn("reminders off", "err", err.Error()) })
				return nil
			}
			refused = true
			r.log.Warn("reminder", "op", "schedule", "err", err.Error())
			if was, ok := handed[id]; ok {
				// The earlier one may still be pending: it differs from the plan, so the next replan
				// schedules this again, or withdraws it.
				after[id] = was
			}
			continue
		}
		after[id] = p
	}
	if err := r.cfg.Store.SetHandedReminders(context.WithoutCancel(ctx), after); err != nil {
		return storeErr(err)
	}
	if refused {
		return ErrNotHanded
	}
	return nil
}

// occurrenceTokens makes the reminders' occurrence tokens as calendar.events gives them, reading
// each series' zones once.
type occurrenceTokens struct {
	store *store.Store
	local *time.Location
	zones map[model.EventID]map[string]model.ZoneRules
}

// of is the token of the reminder's occurrence; "" for an event that does not repeat.
func (k *occurrenceTokens) of(ctx context.Context, p Reminder) string {
	if p.Occurrence == nil {
		return ""
	}
	var zones map[string]model.ZoneRules
	if p.Occurrence.Kind == model.TimeZoned {
		var held bool
		if zones, held = k.zones[p.Event]; !held {
			// A series that cannot be read is tokened in the zones the system knows.
			if series, ok, err := k.store.Series(ctx, p.Event); err == nil && ok {
				zones = series.Zones
			}
			k.zones[p.Event] = zones
		}
	}
	return model.OccurrenceToken(*p.Occurrence, k.local, zones)
}
