// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davserver

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// PROPFIND and REPORT for the fake CalDAV server, answered as multistatus XML.

var (
	hrefElement      = regexp.MustCompile(`<(?:\w+:)?href>([^<]*)</`)
	syncTokenElement = regexp.MustCompile(`<(?:\w+:)?sync-token>([^<]*)</`)
	textMatch        = regexp.MustCompile(`<(?:\w+:)?text-match[^>]*>([^<]*)</`)
	rangeStart       = regexp.MustCompile(`start="(\d{8}T\d{6}Z)"`)
	rangeEnd         = regexp.MustCompile(`end="(\d{8}T\d{6}Z)"`)
)

func (s *CalDAV) propfind(r request) answer {
	depth, _ := r.value("Depth")
	deep := depth != "0"
	var responses []string
	where, path, uid := s.locate(r.path)
	switch where {
	case atPrincipal:
		home := calendarHome
		if s.homeHref != "" {
			home = escape(s.homeHref)
		}
		responses = []string{davResponse(r.path, "<d:current-user-principal><d:href>"+principal+"</d:href></d:current-user-principal>"+
			"<cal:calendar-home-set><d:href>"+home+"</d:href></cal:calendar-home-set>"+
			"<d:resourcetype><d:collection/><d:principal/></d:resourcetype>")}
	case atHome:
		responses = []string{davResponse(calendarHome, "<d:resourcetype><d:collection/></d:resourcetype>")}
		if deep {
			for _, p := range sortedKeys(s.calendars) {
				responses = append(responses, s.calendarResponse(p))
			}
		}
	case atCollection:
		responses = []string{s.calendarResponse(path)}
		if deep {
			for _, u := range sortedKeys(s.calendars[path].events) {
				responses = append(responses, s.eventResponse(path, u, false))
			}
		}
	case atMember:
		response := s.eventResponse(path, uid, false)
		if response == "" {
			return respond(http.StatusNotFound)
		}
		responses = []string{response}
	default:
		return respond(http.StatusNotFound)
	}
	return calMultistatus(responses, "")
}

func (s *CalDAV) report(r request) answer {
	where, path, _ := s.locate(r.path)
	if where != atCollection {
		return respond(http.StatusNotFound)
	}
	cal := s.calendars[path]
	body := r.body
	switch {
	case strings.Contains(body, "sync-collection"):
		return s.syncCollection(path, cal, body)
	case strings.Contains(body, "calendar-query"):
		var matching []string
		if uid, ok := wantedUID(body); ok {
			if s.refuseUIDLookup {
				s.refuseUIDLookup = false
				return respond(http.StatusInternalServerError)
			}
			for _, u := range sortedKeys(cal.events) {
				if got, ok := uidOf(cal.events[u].ics); ok && got == uid {
					matching = append(matching, s.eventResponse(path, u, false))
				}
			}
		} else {
			start, end := window(body)
			for _, u := range sortedKeys(cal.events) {
				if inWindow(cal.events[u].ics, start, end) {
					matching = append(matching, s.eventResponse(path, u, false))
				}
			}
		}
		return calMultistatus(matching, "")
	case !strings.Contains(body, "calendar-multiget"):
		return respond(http.StatusForbidden)
	}
	var hrefs, responses []string
	for _, m := range hrefElement.FindAllStringSubmatch(body, -1) {
		hrefs = append(hrefs, m[1])
	}
	s.multigets = append(s.multigets, hrefs)
	for _, href := range hrefs {
		where, eventPath, uid := s.locate(href)
		response := ""
		if where == atMember && eventPath == path {
			response = s.eventResponse(path, uid, true)
		}
		if response == "" {
			response = notFound(href)
		}
		responses = append(responses, response)
	}
	return calMultistatus(responses, "")
}

func (s *CalDAV) syncCollection(path string, cal *calendar, body string) answer {
	if !s.offersSync {
		return xmlAnswer(http.StatusForbidden, `<d:error xmlns:d="DAV:"><d:supported-report/></d:error>`)
	}
	token := ""
	if m := syncTokenElement.FindStringSubmatch(body); m != nil {
		token = m[1]
	}
	since := 0
	if token != "" {
		issued, ok := s.revisionOf(token)
		if !ok {
			return xmlAnswer(http.StatusForbidden, `<d:error xmlns:d="DAV:"><d:valid-sync-token/></d:error>`)
		}
		since = issued
	}
	type member struct {
		revision int
		xml      string
	}
	var members []member
	for uid, ev := range cal.events {
		if ev.modified > since {
			members = append(members, member{ev.modified, s.eventResponse(path, uid, false)})
		}
	}
	if token != "" {
		for uid, removed := range cal.removed {
			if removed > since {
				members = append(members, member{removed, notFound(memberPath(path, uid, ".ics"))})
			}
		}
	}
	slices.SortFunc(members, func(a, b member) int { return a.revision - b.revision })
	responses := make([]string, len(members))
	for i, m := range members {
		responses[i] = m.xml
	}
	return calMultistatus(responses, s.syncToken())
}

// wantedUID is the text a calendar-query's prop-filter on UID asks for (text-match), unescaped.
func wantedUID(body string) (string, bool) {
	if !strings.Contains(body, `name="UID"`) {
		return "", false
	}
	m := textMatch.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&quot;", `"`, "&apos;", "'", "&amp;", "&").Replace(m[1]), true
}

// uidOf is the UID of the object's first VEVENT.
func uidOf(ics string) (string, bool) {
	for _, line := range strings.Split(ics, "\r\n") {
		if uid, ok := strings.CutPrefix(line, "UID:"); ok {
			return uid, true
		}
	}
	return "", false
}

// window is the start and end of the request's time-range, as yyyyMMddTHHmmssZ text.
func window(body string) (start, end string) {
	start, end = "00000000T000000Z", "99999999T235959Z"
	if m := rangeStart.FindStringSubmatch(body); m != nil {
		start = m[1]
	}
	if m := rangeEnd.FindStringSubmatch(body); m != nil {
		end = m[1]
	}
	return start, end
}

// inWindow is whether the resource has an RRULE, or a DTSTART (read as UTC) in the window. Only
// the VEVENT parts count: a VTIMEZONE has DTSTART and RRULE lines of its own.
func inWindow(ics, start, end string) bool {
	inside := false
	var lines []string
	for _, line := range strings.FieldsFunc(ics, func(r rune) bool { return r == '\r' || r == '\n' }) {
		if line == "BEGIN:VEVENT" || line == "END:VEVENT" {
			inside = strings.HasPrefix(line, "BEGIN")
			continue
		}
		if inside {
			lines = append(lines, line)
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "RRULE") {
			return true
		}
	}
	for _, line := range lines {
		colon := strings.LastIndexByte(line, ':')
		if !strings.HasPrefix(line, "DTSTART") || colon < 0 {
			continue
		}
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' || r == 'T' {
				return r
			}
			return -1
		}, line[colon+1:])
		if len(digits) == 8 {
			digits += "T000000"
		}
		if value := digits + "Z"; value >= start && value < end {
			return true
		}
	}
	return false
}

func (s *CalDAV) calendarResponse(path string) string {
	cal := s.calendars[path]
	if cal == nil {
		return ""
	}
	props := "<d:resourcetype><d:collection/><cal:calendar/></d:resourcetype>" +
		"<d:displayname>" + escape(cal.name) + "</d:displayname>" +
		`<cs:getctag>"` + itoa(cal.ctag) + `"</cs:getctag>`
	if cal.color != "" {
		props += "<ic:calendar-color>" + escape(cal.color) + "</ic:calendar-color>"
	}
	reports := "<d:supported-report><d:report><cal:calendar-multiget/></d:report></d:supported-report>" +
		"<d:supported-report><d:report><cal:calendar-query/></d:report></d:supported-report>"
	if s.offersSync {
		props += "<d:sync-token>" + s.syncToken() + "</d:sync-token>"
		reports += "<d:supported-report><d:report><d:sync-collection/></d:report></d:supported-report>"
	}
	props += "<d:supported-report-set>" + reports + "</d:supported-report-set><cal:supported-calendar-component-set>"
	for _, c := range cal.components {
		props += `<cal:comp name="` + c + `"/>`
	}
	props += "</cal:supported-calendar-component-set>" + privileges(cal.readOnly)
	return davResponse(path, props)
}

func (s *CalDAV) eventResponse(path, uid string, withData bool) string {
	ev := s.calendars[path].events[uid]
	if ev == nil {
		return ""
	}
	props := "<d:getetag>" + escape(ev.etag) + "</d:getetag><d:getcontenttype>text/calendar</d:getcontenttype><d:resourcetype/>"
	if withData {
		props += "<cal:calendar-data>" + escape(ev.ics) + "</cal:calendar-data>"
		if ev.scheduleTag != "" {
			props += "<cal:schedule-tag>" + escape(ev.scheduleTag) + "</cal:schedule-tag>"
		}
	}
	return davResponse(memberPath(path, uid, ".ics"), props)
}

func calMultistatus(responses []string, syncToken string) answer {
	token := ""
	if syncToken != "" {
		token = "<d:sync-token>" + syncToken + "</d:sync-token>"
	}
	return xmlAnswer(207, `<d:multistatus xmlns:d="DAV:" xmlns:cal="urn:ietf:params:xml:ns:caldav" `+
		`xmlns:cs="http://calendarserver.org/ns/" xmlns:ic="http://apple.com/ns/ical/">`+strings.Join(responses, "")+token+"</d:multistatus>")
}
