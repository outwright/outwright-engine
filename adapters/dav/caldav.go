// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// Calendar is a calendar collection on the server.
type Calendar struct {
	Href *url.URL
	Name string
	// Color is #RRGGBB: the server's calendar-color with any alpha dropped; empty for none.
	Color string
	// CTag is the CalendarServer getctag: it changes whenever anything in the calendar does.
	CTag                 string
	SyncToken            string
	OffersSyncCollection bool
	ReadOnly             bool
	// HoldsEvents: VEVENT is in the supported component set, or the server names no set.
	HoldsEvents bool
}

// CalDAV is CalDAV (RFC 4791) against one account's server: discovery, calendar-query for a
// window, sync-collection (RFC 6578), multiget, scheduling as the server says (RFC 6638), and
// writes with preconditions.
type CalDAV struct {
	client  Client
	context *url.URL
}

// NewCalDAV is a CalDAV client starting from context, the account's address on the server. The
// credential goes to c.Hosts, or to the context's host when c has none.
func NewCalDAV(c Client, context *url.URL) *CalDAV {
	if len(c.Hosts) == 0 {
		c.Hosts = []string{context.Hostname()}
	}
	// A token Renew gives is kept for every later request.
	c.renewed = &renewedToken{}
	return &CalDAV{client: c, context: context}
}

// Calendars is every calendar: current-user-principal, then calendar-home-set, then the home's
// members, at most MaxCalendars.
func (d *CalDAV) Calendars(ctx context.Context) ([]Calendar, error) {
	home, err := d.client.home(ctx, d.context, calDAVName("calendar-home-set"), "cal")
	if err != nil {
		return nil, err
	}
	props := "<d:resourcetype/><d:displayname/><ic:calendar-color/><cs:getctag/><d:sync-token/>" +
		"<d:supported-report-set/><cal:supported-calendar-component-set/><d:current-user-privilege-set/>"
	members, at, err := d.client.propfind(ctx, home, 1, props)
	if err != nil {
		return nil, err
	}
	var found []Calendar
	for _, r := range members.Responses {
		if len(found) == MaxCalendars {
			break
		}
		common, ok := collection(r, at, calDAVName("calendar"))
		if !ok {
			continue
		}
		cal := Calendar{Href: common.href, Name: common.name, CTag: common.ctag, SyncToken: common.token,
			OffersSyncCollection: common.offersSyncCollection, ReadOnly: common.readOnly, HoldsEvents: true}
		if c, ok := r.Property(QName{NSAppleICal, "calendar-color"}); ok {
			cal.Color = color(c.Text)
		}
		if components, ok := r.Property(calDAVName("supported-calendar-component-set")); ok {
			cal.HoldsEvents = false
			for _, name := range components.NameAttributes {
				cal.HoldsEvents = cal.HoldsEvents || strings.EqualFold(name, "VEVENT")
			}
		}
		found = append(found, cal)
	}
	return found, nil
}

// Schedules is whether the server schedules for this account (RFC 6638 › 2):
// calendar-auto-schedule in the DAV header of OPTIONS on the calendar home. Then it sends the
// owner's answers to invitations itself.
func (d *CalDAV) Schedules(ctx context.Context) (bool, error) {
	home, err := d.client.home(ctx, d.context, calDAVName("calendar-home-set"), "cal")
	if err != nil {
		return false, err
	}
	classes, err := d.client.davClasses(ctx, home)
	return classes["calendar-auto-schedule"], err
}

// ETags are the ETags of the events in from..to (and of recurring series that may fall in it),
// by calendar-query on VEVENT, href → ETag.
func (d *CalDAV) ETags(ctx context.Context, calendar *url.URL, from, to time.Time) (map[string]string, error) {
	filter := `<cal:time-range start="` + utc(from) + `" end="` + utc(to) + `"/>`
	return d.query(ctx, calendar, filter)
}

// query is the ETags of the VEVENTs a calendar-query filter inside the VEVENT comp-filter matches.
func (d *CalDAV) query(ctx context.Context, calendar *url.URL, filter string) (map[string]string, error) {
	body := `<?xml version="1.0" encoding="utf-8"?><cal:calendar-query xmlns:d="DAV:" xmlns:cal="` + NSCalDAV + `">` +
		`<d:prop><d:getetag/></d:prop><cal:filter><cal:comp-filter name="VCALENDAR"><cal:comp-filter name="VEVENT">` +
		filter + `</cal:comp-filter></cal:comp-filter></cal:filter></cal:calendar-query>`
	reply, err := d.client.Send(ctx, "REPORT", calendar, xmlHeaders(1), []byte(body))
	if err != nil {
		return nil, err
	}
	status, err := multistatusOf(reply, d.client.limits())
	if err != nil {
		return nil, err
	}
	return etagsOf(status, reply.URL, calendar, MaxResourcesPerCalendar), nil
}

// Changes is what changed since token (empty: everything), by sync-collection.
func (d *CalDAV) Changes(ctx context.Context, calendar *url.URL, token string) (Changes, error) {
	return d.client.changes(ctx, calendar, token, MaxResourcesPerCalendar)
}

// Resources are the events at hrefs, by calendar-multiget in batches of 100. Events the server
// does not have, or past the iCalendar size cap, are left out.
func (d *CalDAV) Resources(ctx context.Context, calendar *url.URL, hrefs []*url.URL) ([]Resource, error) {
	fetched, err := d.Fetch(ctx, calendar, hrefs)
	return fetched.Found, err
}

// Fetch is the events at hrefs with their Schedule-Tag where the server schedules them, and
// those left out because they are past the iCalendar size cap (an event the server does not have
// is in neither).
func (d *CalDAV) Fetch(ctx context.Context, calendar *url.URL, hrefs []*url.URL) (Fetched, error) {
	kind := multigetKind{root: calDAVName("calendar-multiget"), data: calDAVName("calendar-data"),
		maxBytes: d.client.limits().MaxICalendarBytes, prefix: "cal", scheduleTag: calDAVName("schedule-tag")}
	return d.client.multiget(ctx, calendar, hrefs, kind, MaxResourcesPerCalendar)
}

// EventsWithUID are the events in calendar whose UID is uid (calendar-query with a UID
// prop-filter, RFC 4791 › 9.7.5), read by multiget with their Schedule-Tag. Those past the size
// cap are left out.
func (d *CalDAV) EventsWithUID(ctx context.Context, calendar *url.URL, uid string) ([]Resource, error) {
	etags, err := d.query(ctx, calendar, `<cal:prop-filter name="UID"><cal:text-match collation="i;octet">`+escape(uid)+
		`</cal:text-match></cal:prop-filter>`)
	if err != nil || len(etags) == 0 {
		return nil, err
	}
	hrefs := make([]*url.URL, 0, len(etags))
	for key := range etags {
		if u, err := url.Parse(key); err == nil {
			hrefs = append(hrefs, u)
		}
	}
	return d.Resources(ctx, calendar, hrefs)
}

// Put writes an event; an empty ifMatch creates it (If-None-Match: *). The answer has the new
// ETag and the Schedule-Tag (the server schedules the object, RFC 6638) when the server gives them.
func (d *CalDAV) Put(ctx context.Context, href *url.URL, data []byte, ifMatch string) (PutAnswer, error) {
	return d.client.put(ctx, href, data, ifMatch, "text/calendar; charset=utf-8")
}

// Delete deletes an event if it still has etag; one already gone counts as deleted. With
// scheduleReply false the request carries Schedule-Reply: F (RFC 6638 › 8.1): the server sends
// the organiser nothing for it (no DECLINED for an attendee's copy).
func (d *CalDAV) Delete(ctx context.Context, href *url.URL, etag string, scheduleReply bool) error {
	var header map[string]string
	if !scheduleReply {
		header = map[string]string{"Schedule-Reply": "F"}
	}
	return d.client.delete(ctx, href, etag, header)
}

// color is #RRGGBB from #RRGGBB or #RRGGBBAA; empty for anything else.
func color(text string) string {
	digits, ok := strings.CutPrefix(text, "#")
	if !ok || len(digits) != 6 && len(digits) != 8 || strings.Trim(digits, "0123456789abcdefABCDEF") != "" {
		return ""
	}
	return "#" + strings.ToUpper(digits[:6])
}

// utc is t as yyyyMMddTHHmmssZ in UTC, as CalDAV time ranges are written.
func utc(t time.Time) string { return t.UTC().Format("20060102T150405Z") }
