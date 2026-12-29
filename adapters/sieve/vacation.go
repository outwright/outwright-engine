// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sieve

import (
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Outwright's automatic reply (L73) is two regions of their own markers: its require, first in
// the script, and its rule, right after the blocked senders' rule (a blocked sender gets no
// reply) or else after the owner's leading requires, before the owner's own rules.

var replyMarks = marks{
	"# Outwright automatic replies: begin (managed by Outwright, do not edit)",
	"# Outwright automatic replies: end",
}

const (
	// vacationHandle is the :handle of Outwright's reply, so a server tells its replies apart from
	// any other.
	vacationHandle = "outwright"
	// sieveDate is how a period's ends are written: UTC, compared with currentdate's iso8601 in
	// the zone +0000, which starts with this much.
	sieveDate = "2006-01-02T15:04:05"
	day       = 24 * time.Hour
)

// Vacation is Outwright's automatic reply in a script (RFC 5230): its message, the address it is
// sent from, the account's addresses it answers mail to, and the period it runs in (zero Start and
// End: always).
type Vacation struct {
	Message, From string
	Addresses     []string
	Start, End    time.Time
}

// hasPeriod is whether v runs only between Start and End.
func (v Vacation) hasPeriod() bool { return !v.Start.IsZero() && v.End.After(v.Start) }

// VacationRequires is the extensions v needs: vacation, and date and relational with a period.
func VacationRequires(v Vacation) []string {
	if v.hasPeriod() {
		return []string{"vacation", "date", "relational"}
	}
	return []string{"vacation"}
}

// ApplyVacation is script with Outwright's automatic reply set to v; nil takes it out. Everything
// outside its regions is kept byte for byte.
func ApplyVacation(script string, v *Vacation) string {
	owner := replyMarks.strip(script)
	if v == nil {
		return owner
	}
	require := replyMarks.wrap("require [" + quotedList(VacationRequires(*v), ",") + "];")
	at := afterBlockRule(owner)
	if at < 0 {
		at = afterRequires(owner)
	}
	head := owner[:at]
	if head != "" && !strings.HasSuffix(head, "\n") {
		// A region starts its own line, or it is not one (regions).
		head += "\n"
	}
	return require + head + replyMarks.wrap(vacationRule(*v)) + owner[at:]
}

// afterBlockRule is the offset after the blocked senders' rule region, -1 for none.
func afterBlockRule(script string) int {
	for _, r := range blockMarks.regions(script) {
		if strings.Contains(script[r[0]:r[1]], ruleStart) {
			return r[1]
		}
	}
	return -1
}

// vacationRule is v's rule: the vacation action, within its period's test when it has one.
func vacationRule(v Vacation) string {
	days := 7
	if v.hasPeriod() {
		days = max(1, int(v.End.Sub(v.Start)/day))
	}
	var b strings.Builder
	b.WriteString("vacation :days " + strconv.Itoa(days))
	if v.From != "" {
		b.WriteString(" :from " + quote(v.From))
	}
	if len(v.Addresses) > 0 {
		b.WriteString(" :addresses [" + quotedList(v.Addresses, ",") + "]")
	}
	b.WriteString(" :handle " + quote(vacationHandle) + " " + quoteText(model.AutoReplyMessage(v.Message)) + ";")
	if !v.hasPeriod() {
		return b.String()
	}
	test := func(op string, at time.Time) string {
		return `currentdate :zone "+0000" :value "` + op + `" "iso8601" "` + at.UTC().Format(sieveDate) + `"`
	}
	return "if allof (" + test("ge", v.Start) + ",\n          " + test("lt", v.End) + ") {\n  " + b.String() + "\n}"
}

// quoteText is a message as a Sieve quoted string: line breaks and tabs kept, other control
// characters taken out, quotes and backslashes escaped, and a '#' starting a line escaped too, so no
// line of the message reads as a region's marker ("\#" is "#", RFC 5228 § 2.4.2).
func quoteText(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	lineStart := false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
		case r < 0x20 || r == 0x7f:
			continue
		case r == '"' || r == '\\', r == '#' && lineStart:
			b.WriteByte('\\')
		}
		b.WriteRune(r)
		lineStart = r == '\n'
	}
	b.WriteByte('"')
	return b.String()
}

// ReadVacation is Outwright's automatic reply in script; false for none.
func ReadVacation(script string) (Vacation, bool) {
	for _, r := range replyMarks.regions(script) {
		toks, _ := tokenize(script[r[0]:r[1]])
		if v, ok := readVacation(toks); ok {
			return v, true
		}
	}
	return Vacation{}, false
}

// readVacation reads Outwright's rule from its tokens: the period's tests, then the action.
func readVacation(toks []token) (Vacation, bool) {
	var v Vacation
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind != tokIdent {
			continue
		}
		switch strings.ToLower(t.text) {
		case "currentdate":
			// currentdate :zone "+0000" :value "<op>" "iso8601" "<date>"
			if i+6 < len(toks) && toks[i+3].kind == tokTag && toks[i+4].kind == tokString && toks[i+6].kind == tokString {
				at, err := time.ParseInLocation(sieveDate, toks[i+6].text, time.UTC)
				if err == nil {
					switch toks[i+4].text {
					case "ge":
						v.Start = at
					case "lt":
						v.End = at
					}
				}
				i += 6
			}
		case "vacation":
			return readAction(toks[i+1:], v)
		}
	}
	return Vacation{}, false
}

// readAction reads the vacation action's arguments into v, up to its semicolon.
func readAction(toks []token, v Vacation) (Vacation, bool) {
	next := func(i int) (token, bool) {
		if i < len(toks) {
			return toks[i], true
		}
		return token{}, false
	}
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		switch {
		case t.kind == tokPunct && t.text == ";":
			return v, true
		case t.kind == tokTag && strings.EqualFold(t.text, "from"):
			if s, ok := next(i + 1); ok && s.kind == tokString {
				v.From = s.text
				i++
			}
		case t.kind == tokTag && strings.EqualFold(t.text, "addresses"):
			v.Addresses = nil
			for i++; i < len(toks) && !(toks[i].kind == tokPunct && toks[i].text == "]"); i++ {
				if toks[i].kind == tokString {
					v.Addresses = append(v.Addresses, toks[i].text)
				}
			}
		case t.kind == tokTag:
			// :days, :handle, :subject take one argument; :mime none.
			if s, ok := next(i + 1); ok && (s.kind == tokString || s.kind == tokNumber) && !strings.EqualFold(t.text, "mime") {
				i++
			}
		case t.kind == tokString:
			v.Message = t.text
		}
	}
	return Vacation{}, false
}

// ForeignVacation is whether script sends an automatic reply of another app's: a vacation action
// outside Outwright's regions, not as an argument (require's), not in a comment or a string, and
// not inside an "if false". A script too long to read is taken to hold one.
func ForeignVacation(script string) bool {
	toks, ok := tokenize(replyMarks.strip(blockMarks.strip(script)))
	if !ok {
		return true
	}
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind != tokIdent {
			continue
		}
		switch strings.ToLower(t.text) {
		case "require":
			for i < len(toks) && !(toks[i].kind == tokPunct && toks[i].text == ";") {
				i++
			}
		case "if", "elsif":
			if i+2 < len(toks) && toks[i+1].kind == tokIdent && strings.EqualFold(toks[i+1].text, "false") &&
				toks[i+2].kind == tokPunct && toks[i+2].text == "{" {
				i = skipBlock(toks, i+3)
			}
		case "vacation":
			return true
		}
	}
	return false
}

// skipBlock is the index of the '}' closing a block whose '{' is just before from (the last token
// when it never closes).
func skipBlock(toks []token, from int) int {
	depth := 1
	for i := from; i < len(toks); i++ {
		if toks[i].kind != tokPunct {
			continue
		}
		switch toks[i].text {
		case "{":
			depth++
		case "}":
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}
