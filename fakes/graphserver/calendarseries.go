// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// occurrence is an occurrence id's series and day, when the series exists.
func (s *Server) occurrence(id string) (series, d string, ok bool) {
	pieces := strings.Split(id, ".")
	if len(pieces) != 3 || pieces[0] != "occ" || s.event(pieces[1]) == nil {
		return "", "", false
	}
	return pieces[1], pieces[2], true
}

// materialise turns an occurrence into an exception event.
func (s *Server) materialise(seriesID, d string) *event {
	series := s.event(seriesID)
	if series == nil {
		return nil
	}
	starts := starts(series, time.Time{}, time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
	i := slices.IndexFunc(starts, func(t time.Time) bool { return day(t) == d })
	if i < 0 {
		return nil
	}
	start := starts[i]
	object := clone(series.json)
	delete(object, "recurrence")
	delete(object, "cancelledOccurrences")
	delete(object, "singleValueExtendedProperties")
	object["type"] = "exception"
	object["seriesMasterId"] = series.id
	object["originalStart"] = text(start) + "Z"
	object["start"] = map[string]any{"dateTime": text(start), "timeZone": "UTC"}
	object["end"] = map[string]any{"dateTime": text(start.Add(length(series))), "timeZone": "UTC"}
	s.calCounter++
	e := &event{id: fmt.Sprintf("event-%d", s.calCounter), calendar: series.calendar, json: object, version: 1}
	s.events = append(s.events, e)
	return e
}

// instancesIn is the singles, occurrences and exceptions in calendar (of series alone, when
// given) that overlap [from, to).
func (s *Server) instancesIn(calendar, only string, from, to time.Time) []*event {
	var found []*event
	for _, e := range s.events {
		if e.calendar != calendar {
			continue
		}
		switch typeOf(e) {
		case "seriesMaster":
			if only == "" || only == e.id {
				found = append(found, s.occurrences(e, from, to)...)
			}
		case "exception":
			if (only == "" || e.json["seriesMasterId"] == only) && overlaps(e, from, to) {
				found = append(found, e)
			}
		default:
			if only == "" && overlaps(e, from, to) {
				found = append(found, e)
			}
		}
	}
	return found
}

// occurrences is the occurrences of a series that overlap, less its cancelled days and its
// exceptions' days.
func (s *Server) occurrences(series *event, from, to time.Time) []*event {
	cancelled, _ := series.json["cancelledOccurrences"].([]any)
	moved := map[string]bool{}
	for _, other := range s.events {
		if other.json["seriesMasterId"] != series.id {
			continue
		}
		if start, ok := other.json["originalStart"].(string); ok {
			if at, ok := instant(start); ok {
				moved[day(at)] = true
			}
		}
	}
	var found []*event
	for _, start := range starts(series, from.Add(-length(series)), to) {
		d := day(start)
		if slices.Contains(cancelled, any("OID."+series.id+"."+d)) || moved[d] {
			continue
		}
		object := clone(series.json)
		object["type"] = "occurrence"
		object["seriesMasterId"] = series.id
		object["originalStart"] = text(start) + "Z"
		found = append(found, &event{id: "occ." + series.id + "." + d, calendar: series.calendar, json: object, version: series.version})
	}
	return found
}

var weekdays = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

// starts is a series' occurrence starts in [from, to].
func starts(series *event, from, to time.Time) []time.Time {
	first, ok := timeOf(series.json["start"])
	recurrence, ok2 := series.json["recurrence"].(map[string]any)
	if !ok || !ok2 {
		return nil
	}
	pattern, _ := recurrence["pattern"].(map[string]any)
	rng, _ := recurrence["range"].(map[string]any)
	interval := 1
	if v, ok := pattern["interval"].(float64); ok && v >= 1 {
		interval = int(v)
	}
	count := -1
	if rng["type"] == "numbered" {
		v, _ := rng["numberOfOccurrences"].(float64)
		count = int(v)
	}
	var until time.Time
	if rng["type"] == "endDate" {
		if end, ok := rng["endDate"].(string); ok {
			until, _ = instant(end + "T23:59:59Z")
		}
	}
	days := map[int]bool{}
	list, _ := pattern["daysOfWeek"].([]any)
	for _, name := range list {
		if i := slices.Index(weekdays, fmt.Sprint(name)); i >= 0 {
			days[i] = true
		}
	}
	weekly := pattern["type"] == "weekly"
	var found []time.Time
	made := 0
	for offset := range 366 * 4 {
		d := first.AddDate(0, 0, offset)
		if !until.IsZero() && d.After(until) {
			break
		}
		var isOne bool
		if weekly {
			isOne = days[int(d.Weekday())] && (offset/7)%interval == 0
		} else {
			isOne = offset%interval == 0
		}
		if !isOne {
			continue
		}
		made++
		if count >= 0 && made > count {
			break
		}
		if d.After(to) {
			break
		}
		if !d.Before(from) {
			found = append(found, d)
		}
	}
	return found
}

func overlaps(e *event, from, to time.Time) bool {
	start, ok1 := timeOf(e.json["start"])
	end, ok2 := timeOf(e.json["end"])
	return ok1 && ok2 && start.Before(to) && end.After(from)
}

func length(e *event) time.Duration {
	start, ok1 := timeOf(e.json["start"])
	end, ok2 := timeOf(e.json["end"])
	if !ok1 || !ok2 {
		return time.Hour
	}
	return end.Sub(start)
}

// MARK: JSON

func typeOf(e *event) string {
	if t, ok := e.json["type"].(string); ok {
		return t
	}
	return "singleInstance"
}

func eventETag(e *event) string { return fmt.Sprintf(`W/"ck%d"`, e.version) }

func stub(e *event) map[string]any {
	object := map[string]any{"id": e.id, "type": typeOf(e), "changeKey": fmt.Sprintf("ck%d", e.version)}
	if v, ok := e.json["seriesMasterId"].(string); ok {
		object["seriesMasterId"] = v
	}
	if v, ok := e.json["originalStart"].(string); ok {
		object["originalStart"] = v
	}
	return object
}

func (s *Server) object(e *event, expand bool) map[string]any {
	object := clone(e.json)
	delete(object, "singleValueExtendedProperties")
	object["id"] = e.id
	object["changeKey"] = fmt.Sprintf("ck%d", e.version)
	object["@odata.etag"] = eventETag(e)
	if typeOf(e) == "seriesMaster" {
		cancelled, _ := e.json["cancelledOccurrences"].([]any)
		if cancelled == nil {
			cancelled = []any{}
		}
		object["cancelledOccurrences"] = cancelled
		if expand {
			exceptions := []map[string]any{}
			for _, o := range s.events {
				if o.json["seriesMasterId"] == e.id {
					exceptions = append(exceptions, s.object(o, false))
				}
			}
			object["exceptionOccurrences"] = exceptions
		}
	}
	return object
}

func timeOf(v any) (time.Time, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return time.Time{}, false
	}
	s, ok := m["dateTime"].(string)
	if !ok {
		return time.Time{}, false
	}
	return instant(s)
}

// instant is "yyyy-MM-ddTHH:mm:ss", with fractions and a Z or none, read as UTC.
func instant(s string) (time.Time, bool) {
	s = strings.TrimSuffix(s, "Z")
	s, _, _ = strings.Cut(s, ".")
	t, err := time.ParseInLocation("2006-01-02T15:04:05", s, time.UTC)
	return t, err == nil
}

func text(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05") }

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }
