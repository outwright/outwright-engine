// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// An edit time is an EventTime as the app's editor reads and writes it (RFC 9557's suffix for a
// zone): a day (2026-11-20), a floating time (2026-11-20T09:00:00), a time in UTC
// (2026-11-20T08:00:00Z) or a time in a zone (2026-11-20T09:00:00[Europe/Stockholm]). The wall
// arithmetic below is the editor's (EditorTimes.swift): a time read as the wall clock it names,
// moved by seconds of that clock, and written back as the same kind of time.

// maxEditTime bounds an edit time's text, its zone's name included.
const maxEditTime = 160

const (
	editDay  = "2006-01-02"
	editWall = "2006-01-02T15:04:05"
)

// editTimeText is the edit time of t; an all-day end (end true) is its last day, the day before
// the one it is kept as.
func editTimeText(t model.EventTime, end bool) string {
	w := t.Wall
	switch t.Kind {
	case model.TimeDate:
		day := time.Date(w.Year, time.Month(w.Month), w.Day, 0, 0, 0, 0, time.UTC)
		if end {
			day = day.AddDate(0, 0, -1)
		}
		return day.Format(editDay)
	case model.TimeUTC:
		return time.Unix(t.UTC, 0).UTC().Format(editWall) + "Z"
	}
	text := fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d", w.Year, w.Month, w.Day, w.Hour, w.Minute, w.Second)
	if t.Kind == model.TimeZoned {
		text += "[" + t.Zone + "]"
	}
	return text
}

// parseEditTime reads an edit time; a zone must be one the system or the Windows table knows, or
// one zones (the event's object's VTIMEZONEs) defines. An all-day end (end true) is its last
// day, kept as the day after. Text that is none is resolve_failed.
func parseEditTime(text string, zones map[string]model.ZoneRules, end bool) (model.EventTime, error) {
	bad := commands.Fail(protocol.CodeResolveFailed, "%q is not an edit time", clip(text))
	if len(text) > maxEditTime {
		return model.EventTime{}, bad
	}
	if day, err := time.Parse(editDay, text); err == nil {
		if end {
			day = day.AddDate(0, 0, 1)
		}
		if !validYear(day.Year()) {
			return model.EventTime{}, bad
		}
		return model.DateOnly(day.Year(), int(day.Month()), day.Day()), nil
	}
	if rest, ok := strings.CutSuffix(text, "Z"); ok {
		t, err := time.Parse(editWall, rest)
		if err != nil || !validYear(t.Year()) {
			return model.EventTime{}, bad
		}
		return model.UTCTime(t), nil
	}
	wallText, zone := text, ""
	if open := strings.IndexByte(text, '['); open >= 0 {
		if !strings.HasSuffix(text, "]") {
			return model.EventTime{}, bad
		}
		wallText, zone = text[:open], text[open+1:len(text)-1]
		if zone == "" || model.ResolveZone(zone, zones).Kind == model.ZoneFloating {
			return model.EventTime{}, commands.Fail(protocol.CodeResolveFailed, "%q is no zone the event knows", clip(zone))
		}
	}
	t, err := time.Parse(editWall, wallText)
	if err != nil || !validYear(t.Year()) {
		return model.EventTime{}, bad
	}
	wall := civil(t)
	if zone == "" {
		return model.Floating(wall), nil
	}
	return model.Zoned(wall, zone), nil
}

func validYear(y int) bool { return y >= 1 && y <= 9999 }

// clip is text cut short for an error, by runes.
func clip(text string) string {
	if r := []rune(text); len(r) > 40 {
		return string(r[:40]) + "…"
	}
	return text
}

func civil(t time.Time) model.CivilTime {
	return model.CivilTime{Year: t.Year(), Month: int(t.Month()), Day: t.Day(), Hour: t.Hour(), Minute: t.Minute(), Second: t.Second()}
}

// wallOf is the wall time a value names, as UTC's clock: midnight for a date, the UTC clock for a
// UTC time; false for a wall time that is no date.
func wallOf(t model.EventTime) (time.Time, bool) {
	if t.Kind == model.TimeUTC {
		at := time.Unix(t.UTC, 0).UTC()
		return at, validYear(at.Year())
	}
	w := t.Wall
	if t.Kind == model.TimeDate {
		w.Hour, w.Minute, w.Second = 0, 0, 0
	}
	at := time.Date(w.Year, time.Month(w.Month), w.Day, w.Hour, w.Minute, w.Second, 0, time.UTC)
	if !validYear(w.Year) || civil(at) != w {
		return time.Time{}, false
	}
	return at, true
}

// distance is the wall seconds from one time to another, each read as the wall time it names.
func distance(from, to model.EventTime) (int64, bool) {
	a, ok := wallOf(from)
	b, ok2 := wallOf(to)
	if !ok || !ok2 {
		return 0, false
	}
	return b.Unix() - a.Unix(), true
}

// maxShift bounds a move, so a sum stays a date: about 9999 years.
const maxShift = 316_000_000_000

// moved is t moved by delta seconds of wall time, as the kind of template.
func moved(t model.EventTime, delta int64, template model.EventTime) (model.EventTime, bool) {
	w, ok := wallOf(t)
	if !ok || delta > maxShift || delta < -maxShift {
		return model.EventTime{}, false
	}
	at := w.Add(time.Duration(delta) * time.Second)
	if !validYear(at.Year()) {
		return model.EventTime{}, false
	}
	return makeWall(template, at), true
}

// makeWall is the same kind of time as template at a wall time (UTC's clock).
func makeWall(template model.EventTime, wall time.Time) model.EventTime {
	switch template.Kind {
	case model.TimeDate:
		return model.DateOnly(wall.Year(), int(wall.Month()), wall.Day())
	case model.TimeFloating:
		return model.Floating(civil(wall))
	case model.TimeZoned:
		return model.Zoned(civil(wall), template.Zone)
	}
	return model.UTCTime(wall)
}

// makeAt is the same kind of time as template at an instant: read in phone for a date or a
// floating time, on its zone's clock for a zoned one (an IANA id, a Windows name or one of zones,
// the object's VTIMEZONEs; the phone's when none knows it), to the minute.
func makeAt(template model.EventTime, at time.Time, phone *time.Location, zones map[string]model.ZoneRules) model.EventTime {
	switch template.Kind {
	case model.TimeDate:
		d := at.In(phone)
		return model.DateOnly(d.Year(), int(d.Month()), d.Day())
	case model.TimeFloating:
		return model.Floating(clock(at, phone))
	case model.TimeZoned:
		if t, ok := model.ZonedAt(at, template.Zone, zones); ok {
			t.Wall.Second = 0
			return t
		}
		return model.Zoned(clock(at, phone), template.Zone)
	}
	return model.UTCTime(at)
}

// clock is the wall clock of an instant in a zone, to the minute.
func clock(at time.Time, zone *time.Location) model.CivilTime {
	w := civil(at.In(zone))
	w.Second = 0
	return w
}

// sameKind is whether two times are of one kind, zoned ones in the same zone.
func sameKind(a, b model.EventTime) bool {
	return a.Kind == b.Kind && (a.Kind != model.TimeZoned || a.Zone == b.Zone)
}

// parseRuleText reads an RRULE's value; "" is none. Text that is no rule is resolve_failed.
func parseRuleText(text string) (*model.RecurrenceRule, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	r, ok := model.ParseRule(text)
	if !ok {
		return nil, commands.Fail(protocol.CodeResolveFailed, "the rule is not an RRULE's value")
	}
	return &r, nil
}

// maxRuleParts is the longest rule_parts read.
const maxRuleParts = 16 << 10

// ruleParam is the rule an editor's save or check gives: rule_parts (a RecurrenceRule's JSON, held
// to the rule's bounds as it is read) when given, else rule's RRULE value; nil for none. Parts that
// are no rule, or whose UNTIL names no time, are resolve_failed.
func ruleParam(params map[string]string) (*model.RecurrenceRule, error) {
	parts := strings.TrimSpace(params["rule_parts"])
	if parts == "" {
		return parseRuleText(params["rule"])
	}
	var r model.RecurrenceRule
	bad := &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "The repeat is not a rule.", Param: "rule_parts"}
	if len(parts) > maxRuleParts || json.Unmarshal([]byte(parts), &r) != nil {
		return nil, bad
	}
	if r.Until != nil {
		if _, ok := r.Until.Instant(time.UTC, nil); !ok {
			return nil, bad
		}
	}
	return &r, nil
}

// colorOf reads #RRGGBB.
func colorOf(text string) (int, error) {
	hex, ok := strings.CutPrefix(text, "#")
	if !ok || len(hex) != 6 {
		return 0, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "A colour is written like #3366cc.", Param: "color"}
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		return 0, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "A colour is written like #3366cc.", Param: "color"}
	}
	return int(v), nil
}

// shownTime is a time as the editor opens it: a time in a zone only the calendar object defines
// in the IANA zone that keeps its clock, else as the UTC instant it names; any other as it is.
func shownTime(t model.EventTime, zones map[string]model.ZoneRules, phone *time.Location) model.EventTime {
	if t.Kind != model.TimeZoned {
		return t
	}
	resolved := model.ResolveZone(t.Zone, zones)
	if resolved.Kind != model.ZoneRulesKind || resolved.Rules == nil {
		return t
	}
	if iana, ok := model.MatchZone(t.Zone, *resolved.Rules, t.Wall.Year); ok {
		return model.Zoned(t.Wall, iana)
	}
	if at, ok := t.Instant(phone, zones); ok {
		return model.UTCTime(at)
	}
	return t
}

// keptTime is a saved time back in the zone of the time the editor opened (was), when that is one
// only the calendar object defines and the editor kept it as it showed it: the IANA zone it
// matched, or a UTC instant. Any other time is as saved.
func keptTime(t, was model.EventTime, zones map[string]model.ZoneRules, phone *time.Location) model.EventTime {
	if was.Kind != model.TimeZoned || model.ResolveZone(was.Zone, zones).Kind != model.ZoneRulesKind {
		return t
	}
	shown := shownTime(was, zones, phone)
	switch {
	case t.Kind == model.TimeZoned && shown.Kind == model.TimeZoned && t.Zone == shown.Zone:
		return model.Zoned(t.Wall, was.Zone)
	case t.Kind == model.TimeUTC && shown.Kind == model.TimeUTC:
		if kept, ok := model.ZonedAt(time.Unix(t.UTC, 0), was.Zone, zones); ok {
			return kept
		}
	}
	return t
}
