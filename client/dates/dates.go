// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package dates reads a day or a time as a person writes it, as the daemon takes it: the command
// line and the MCP server take the same words.
package dates

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

var (
	clockTime = regexp.MustCompile(`^([01]?[0-9]|2[0-3]):([0-5][0-9])$`)
	errWhen   = errors.New("write a day as today, tomorrow, friday or 2026-11-27, and a time as 10:00 or 'friday 10:00' or '2026-11-27 10:00'")
)

// weekdays are the days' English names, from Sunday as time.Weekday counts.
var weekdays = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

// Parse is a day or a time as a person writes it, as the daemon takes it: a day as
// 2026-11-27, a time as the wall time it names (protocol.WallTime, no offset), which the daemon
// reads in the event's zone or its own; the day words are read in now's zone. It takes today, tomorrow, a weekday's name or its
// first three letters or more (the next such day, today counting), 2026-11-27, each followed by
// a time, a time alone (today), and RFC 3339 as it is.
func Parse(word string, now time.Time) (string, error) {
	word = strings.TrimSpace(word)
	if _, err := time.Parse(time.RFC3339, word); err == nil {
		return word, nil
	}
	if _, err := time.Parse(protocol.WallTime, word); err == nil {
		return word, nil
	}
	fields := strings.Fields(word)
	if len(fields) == 0 || len(fields) > 2 {
		return "", errWhen
	}
	at := ""
	if len(fields) == 2 {
		at = fields[1]
	}
	dayWord := fields[0]
	if len(fields) == 1 && clockTime.MatchString(dayWord) {
		dayWord, at = "today", dayWord
	}
	day, ok := dayOf(dayWord, now)
	if !ok {
		return "", errWhen
	}
	if at == "" {
		return day.Format(time.DateOnly), nil
	}
	m := clockTime.FindStringSubmatch(at)
	if m == nil {
		return "", errWhen
	}
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])
	return time.Date(day.Year(), day.Month(), day.Day(), hour, minute, 0, 0, time.UTC).Format(protocol.WallTime), nil
}

// dayOf is the day a word names, in now's zone.
func dayOf(word string, now time.Time) (time.Time, bool) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	lower := strings.ToLower(word)
	switch lower {
	case "today":
		return today, true
	case "tomorrow":
		return today.AddDate(0, 0, 1), true
	}
	if len(lower) >= 3 {
		for i, name := range weekdays {
			if strings.HasPrefix(name, lower) {
				ahead := (i - int(today.Weekday()) + 7) % 7
				return today.AddDate(0, 0, ahead), true
			}
		}
	}
	d, err := time.ParseInLocation(time.DateOnly, word, now.Location())
	return d, err == nil
}

// IsClock reports whether word is a time of day alone, such as 10:00.
func IsClock(word string) bool { return clockTime.MatchString(word) }
