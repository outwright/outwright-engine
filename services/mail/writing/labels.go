// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strconv"
	"strings"
	"time"
)

// labels are the words a message is written with in one language: the quoted header's labels,
// the subject prefixes and the date, as the app's String Catalog and Foundation's `.complete`
// date with `.shortened` time write them.
type labels struct {
	from, sent, to, cc, subject string
	reply, forward              string
	date                        func(time.Time) string
}

var english = labels{
	from: "From:", sent: "Sent:", to: "To:", cc: "Cc:", subject: "Subject:", reply: "Re:", forward: "Fw:",
	date: englishDate,
}

// dayFirstEnglish is English as written where the day comes first and the clock has 24 hours
// (en-GB): "Friday 15 January 2027 at 09:00".
var dayFirstEnglish = labels{
	from: "From:", sent: "Sent:", to: "To:", cc: "Cc:", subject: "Subject:", reply: "Re:", forward: "Fw:",
	date: dayFirstEnglishDate,
}

var swedish = labels{
	from: "Från:", sent: "Skickat:", to: "Till:", cc: "Kopia:", subject: "Ämne:", reply: "Sv:", forward: "VB:",
	date: swedishDate,
}

// labelsFor is Swedish for a locale whose language is Swedish ("sv", "sv-SE", "sv_FI"), else
// English, the app's two languages: in the day-first form for a region that writes it so (en-GB,
// en-IE, en-AU, en-SE …), else in the US form (en-US, a bare "en", none).
func labelsFor(locale string) labels {
	tags := strings.FieldsFunc(strings.ToLower(locale), func(r rune) bool { return r == '-' || r == '_' })
	if len(tags) > 0 && tags[0] == "sv" {
		return swedish
	}
	if dayFirstRegions[region(tags)] {
		return dayFirstEnglish
	}
	return english
}

// region is a locale's region subtag, "" when it has none: the subtag after the language and a
// script, two letters or three digits.
func region(tags []string) string {
	if len(tags) < 2 {
		return ""
	}
	r := tags[1]
	if len(r) == 4 && len(tags) > 2 {
		r = tags[2]
	}
	if len(r) == 2 || len(r) == 3 && strings.Trim(r, "0123456789") == "" {
		return r
	}
	return ""
}

// dayFirstRegions are the regions whose English writes the day before the month and the 24-hour
// clock: the Commonwealth's day-first ones, Europe and its countries.
var dayFirstRegions = map[string]bool{
	"gb": true, "ie": true, "au": true, "nz": true, "in": true, "za": true, "sg": true, "mt": true, "150": true,
	"se": true, "dk": true, "fi": true, "no": true, "is": true, "de": true, "at": true, "ch": true, "nl": true,
	"be": true, "lu": true, "fr": true, "es": true, "pt": true, "it": true, "pl": true, "cz": true, "sk": true,
	"si": true, "hu": true, "ee": true, "lv": true, "lt": true, "gr": true, "cy": true, "ro": true, "bg": true,
	"hr": true,
}

var svWeekdays = [...]string{"söndag", "måndag", "tisdag", "onsdag", "torsdag", "fredag", "lördag"}

var svMonths = [...]string{"januari", "februari", "mars", "april", "maj", "juni", "juli", "augusti",
	"september", "oktober", "november", "december"}

// englishDate is "Friday, January 15, 2027 at 9:00 AM", a narrow no-break space before AM.
func englishDate(t time.Time) string {
	hour, suffix := t.Hour()%12, "AM"
	if t.Hour() >= 12 {
		suffix = "PM"
	}
	if hour == 0 {
		hour = 12
	}
	return t.Weekday().String() + ", " + t.Month().String() + " " + strconv.Itoa(t.Day()) + ", " +
		strconv.Itoa(t.Year()) + " at " + strconv.Itoa(hour) + ":" + twoDigits(t.Minute()) + " " + suffix
}

// dayFirstEnglishDate is "Friday 15 January 2027 at 09:00".
func dayFirstEnglishDate(t time.Time) string {
	return t.Weekday().String() + " " + strconv.Itoa(t.Day()) + " " + t.Month().String() + " " +
		strconv.Itoa(t.Year()) + " at " + twoDigits(t.Hour()) + ":" + twoDigits(t.Minute())
}

// swedishDate is "fredag 15 januari 2027 9:00".
func swedishDate(t time.Time) string {
	return svWeekdays[t.Weekday()%7] + " " + strconv.Itoa(t.Day()) + " " + svMonths[(t.Month()+11)%12] + " " +
		strconv.Itoa(t.Year()) + " " + strconv.Itoa(t.Hour()) + ":" + twoDigits(t.Minute())
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}
