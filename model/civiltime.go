// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

// CivilTime is a wall-clock date and time as a calendar writes it: no zone, and not normalised,
// so it may name no date at all (a day 35 is kept as read and names none).
type CivilTime struct {
	Year   int `json:"year"`
	Month  int `json:"month"`
	Day    int `json:"day"`
	Hour   int `json:"hour,omitempty"`
	Minute int `json:"minute,omitempty"`
	Second int `json:"second,omitempty"`
}

// Proleptic Gregorian arithmetic on day numbers (days since 1970-01-01), years 1...9999.
const (
	minYear       = 1
	maxYear       = 9999
	secondsPerDay = 86_400
)

func validYear(year int) bool { return year >= minYear && year <= maxYear }

func isLeap(year int) bool { return year%4 == 0 && (year%100 != 0 || year%400 == 0) }

func daysInMonth(year, month int) int {
	switch month {
	case 2:
		if isLeap(year) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}

func daysInYear(year int) int {
	if isLeap(year) {
		return 366
	}
	return 365
}

// dayNumber is the day number of a valid date (the caller checks the ranges).
func dayNumber(year, month, day int) int {
	shifted := year
	if month <= 2 {
		shifted--
	}
	era := floorDiv(shifted, 400)
	yearOfEra := shifted - era*400
	m := month + 9
	if month > 2 {
		m = month - 3
	}
	dayOfYear := (153*m+2)/5 + day - 1
	dayOfEra := yearOfEra*365 + yearOfEra/4 - yearOfEra/100 + dayOfYear
	return era*146_097 + dayOfEra - 719_468
}

// civilDate is a date with its day number.
type civilDate struct{ year, month, day, number int }

func dateOf(number int) civilDate {
	shifted := number + 719_468
	era := floorDiv(shifted, 146_097)
	dayOfEra := shifted - era*146_097
	yearOfEra := (dayOfEra - dayOfEra/1_460 + dayOfEra/36_524 - dayOfEra/146_096) / 365
	dayOfYear := dayOfEra - (365*yearOfEra + yearOfEra/4 - yearOfEra/100)
	monthIndex := (5*dayOfYear + 2) / 153
	day := dayOfYear - (153*monthIndex+2)/5 + 1
	month := monthIndex - 9
	if monthIndex < 10 {
		month = monthIndex + 3
	}
	year := yearOfEra + era*400
	if month <= 2 {
		year++
	}
	return civilDate{year: year, month: month, day: day, number: number}
}

// weekdayOf is the ISO weekday of a day number, 1 = Monday ... 7 = Sunday.
func weekdayOf(number int) int { return floorMod(number+3, 7) + 1 }

func floorDiv(a, b int) int {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func floorMod(a, b int) int { return a - floorDiv(a, b)*b }

func (d civilDate) weekday() int   { return weekdayOf(d.number) }
func (d civilDate) dayOfYear() int { return d.number - dayNumber(d.year, 1, 1) + 1 }
func (d civilDate) yyyymmdd() int  { return d.year*10_000 + d.month*100 + d.day }

// wallTime is a wall-clock time, kept as seconds since 1970-01-01T00:00 as if it were UTC.
type wallTime int

// newWall is a valid wall time; a leap second reads as 59.
func newWall(year, month, day, hour, minute, second int) (wallTime, bool) {
	if !validYear(year) || month < 1 || month > 12 || day < 1 || day > daysInMonth(year, month) ||
		hour < 0 || hour > 23 || minute < 0 || minute > 59 || second < 0 || second > 60 {
		return 0, false
	}
	return wallTime(dayNumber(year, month, day)*secondsPerDay + hour*3_600 + minute*60 + min(second, 59)), true
}

func wallOf(c CivilTime) (wallTime, bool) {
	return newWall(c.Year, c.Month, c.Day, c.Hour, c.Minute, c.Second)
}

// maxInterval bounds the instants a wall time is made from, as Swift's 3e11 seconds.
const maxInterval = 300_000_000_000

// wallAt is the wall time offset seconds east of UTC at an instant (seconds since 1970), when
// the instant lies in years 1...9999.
func wallAt(instant int64, offset int) (wallTime, bool) {
	if instant >= maxInterval || instant <= -maxInterval {
		return 0, false
	}
	local := int(instant) + offset
	if !validYear(dateOf(floorDiv(local, secondsPerDay)).year) {
		return 0, false
	}
	return wallTime(local), true
}

func (w wallTime) dayNumber() int     { return floorDiv(int(w), secondsPerDay) }
func (w wallTime) secondOfDay() int   { return floorMod(int(w), secondsPerDay) }
func (w wallTime) date() civilDate    { return dateOf(w.dayNumber()) }
func (w wallTime) hour() int          { return w.secondOfDay() / 3_600 }
func (w wallTime) minute() int        { return w.secondOfDay() % 3_600 / 60 }
func (w wallTime) second() int        { return w.secondOfDay() % 60 }
func (w wallTime) add(s int) wallTime { return w + wallTime(s) }

func (w wallTime) civil() CivilTime {
	d := w.date()
	return CivilTime{Year: d.year, Month: d.month, Day: d.day, Hour: w.hour(), Minute: w.minute(), Second: w.second()}
}
