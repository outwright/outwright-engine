// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

var (
	months = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
	zones  = map[string]int{"ut": 0, "utc": 0, "gmt": 0, "z": 0, "est": -5, "edt": -4, "cst": -6, "cdt": -5,
		"mst": -7, "mdt": -6, "pst": -8, "pdt": -7}
)

// parseDate reads an RFC 5322 date, leniently, without locale or calendar.
func parseDate(in string) (time.Time, bool) {
	var toks []string
	for _, t := range strings.FieldsFunc(in, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' }) {
		if !strings.HasPrefix(t, "(") {
			toks = append(toks, t)
		}
	}
	if len(toks) > 0 {
		if _, err := strconv.Atoi(toks[0]); err != nil {
			toks = toks[1:]
		}
	}
	if len(toks) < 4 {
		return time.Time{}, false
	}
	day, err := strconv.Atoi(toks[0])
	if err != nil || day < 1 || day > 31 {
		return time.Time{}, false
	}
	year, ok := dateYear(toks[2])
	if !ok || year < 1900 {
		return time.Time{}, false
	}
	month := -1
	if m := strings.ToLower(toks[1]); len(m) >= 3 {
		for i, name := range months {
			if m[:3] == name {
				month = i
			}
		}
	}
	secs, ok := clock(toks[3])
	if month < 0 || !ok {
		return time.Time{}, false
	}
	zone := 0
	if len(toks) > 4 {
		zone = zoneSeconds(toks[4])
	}
	days := daysFromCivil(year, month+1, day)
	return time.Unix(int64(days)*86400+int64(secs-zone), 0).UTC(), true
}

func dateYear(t string) (int, bool) {
	v, err := strconv.Atoi(t)
	if err != nil || v < 0 || v > 9999 {
		return 0, false
	}
	switch len(t) {
	case 1, 2:
		if v < 50 {
			return 2000 + v, true
		}
		return 1900 + v, true
	case 3:
		return 1900 + v, true
	}
	return v, true
}

func clock(t string) (int, bool) {
	parts := strings.Split(t, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return 0, false
	}
	n := make([]int, 3)
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			return 0, false
		}
		n[i] = v
	}
	if n[0] < 0 || n[0] > 23 || n[1] < 0 || n[1] > 59 || n[2] < 0 || n[2] > 60 {
		return 0, false
	}
	return n[0]*3600 + n[1]*60 + n[2], true
}

func zoneSeconds(t string) int {
	if h, ok := zones[strings.ToLower(t)]; ok {
		return h * 3600
	}
	if len(t) != 5 || (t[0] != '+' && t[0] != '-') {
		return 0
	}
	h, err1 := strconv.Atoi(t[1:3])
	m, err2 := strconv.Atoi(t[3:5])
	if err1 != nil || err2 != nil || h < 0 || h >= 24 || m < 0 || m >= 60 {
		return 0
	}
	if t[0] == '-' {
		return -(h*3600 + m*60)
	}
	return h*3600 + m*60
}

// daysFromCivil is days since 1970-01-01 for a proleptic Gregorian date.
func daysFromCivil(year, month, day int) int {
	if month <= 2 {
		year--
	}
	era := year / 400
	yoe := year - era*400
	doy := (153*((month+9)%12)+2)/5 + day - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// formatDate writes a date as RFC 5322 in UTC, its year clamped to 1900 … 9999:
// "Fri, 06 Nov 2026 10:00:00 +0000".
func formatDate(t time.Time) string {
	u := t.UTC()
	if u.Year() < 1900 {
		u = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if u.Year() > 9999 {
		u = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	}
	return fmt.Sprintf("%s, %02d %s %d %02d:%02d:%02d +0000", u.Weekday().String()[:3], u.Day(), u.Month().String()[:3],
		u.Year(), u.Hour(), u.Minute(), u.Second())
}
