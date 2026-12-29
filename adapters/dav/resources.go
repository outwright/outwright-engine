// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// Resource is one resource (a vCard or an iCalendar) as the server holds it.
type Resource struct {
	Href *url.URL
	ETag string
	Data []byte
	// ScheduleTag is the CalDAV Schedule-Tag (RFC 6638) of an object the server's own scheduling
	// keeps; empty for none, and always for a vCard.
	ScheduleTag string
}

// PutAnswer is what the server answered to a write: the new ETag and, for an object the server
// schedules, its Schedule-Tag; each empty when not given.
type PutAnswer struct {
	ETag, ScheduleTag string
	// Location is where the server kept a new resource, when it says so (RFC 9110 › 10.2.2) and
	// it is on the same server; nil for none.
	Location *url.URL
}

// Fetched is what a multiget handed over, and the members it left out because they are past the
// size cap (as opposed to members the server does not have).
type Fetched struct {
	Found     []Resource
	Oversized []*url.URL
}

// Change is a member changed since a sync token, with its ETag (empty when the server gave none).
type Change struct {
	Href *url.URL
	ETag string
}

// Changes is what changed in a collection since a sync token.
type Changes struct {
	Changed []Change
	Removed []*url.URL
	// Token is the token to ask with next time; empty for none.
	Token string
}

// xmlHeaders are the headers of a PROPFIND or REPORT.
func xmlHeaders(depth int) map[string]string {
	return map[string]string{"Depth": strconv.Itoa(depth), "Content-Type": "application/xml; charset=utf-8"}
}

// check maps a status to its error: nil for 2xx.
func check(reply Reply) error {
	if (reply.Status == 403 || reply.Status == 412) && bytes.Contains(reply.Body, []byte("allowed-attendee-scheduling-object-change")) {
		return fail(KindAttendeeChangeRefused)
	}
	switch {
	case reply.Status >= 200 && reply.Status <= 299:
		return nil
	case reply.Status == 401:
		return fail(KindUnauthorized)
	case reply.Status == 404:
		return fail(KindNotFound)
	case reply.Status == 412:
		return &Error{Kind: KindPreconditionFailed, Condition: Condition(reply.Body)}
	}
	return &Error{Kind: KindStatus, Status: reply.Status, Condition: Condition(reply.Body)}
}

// multistatusOf is the 207 answer read.
func multistatusOf(reply Reply, limits Limits) (Multistatus, error) {
	if err := check(reply); err != nil {
		return Multistatus{}, err
	}
	if reply.Status != 207 {
		return Multistatus{}, statusError(reply.Status)
	}
	return ParseMultistatusWith(bytes.NewReader(reply.Body), limits)
}

// isReadOnly is whether the server lists the user's privileges and none of them lets it write.
func isReadOnly(privileges Property, listed bool) bool {
	if !listed {
		return false
	}
	return !privileges.Descendants[davName("write")] && !privileges.Descendants[davName("write-content")] && !privileges.Descendants[davName("all")]
}

// firstHref is the first href inside the first response's property name, resolved against base.
func firstHref(status Multistatus, name QName, base *url.URL) (*url.URL, bool) {
	for _, r := range status.Responses {
		if p, ok := r.Property(name); ok && len(p.Hrefs) > 0 {
			if u, ok := resolve(p.Hrefs[0], base); ok {
				return u, true
			}
		}
	}
	return nil, false
}

// resolve is href against base; false for an empty or unreadable one.
func resolve(href string, base *url.URL) (*url.URL, bool) {
	if href == "" {
		return nil, false
	}
	u, err := base.Parse(href)
	return u, err == nil
}

// origin is a URL's scheme, host and port; empty for one without a scheme or host.
func origin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	return scheme + "://" + normalize(u.Hostname()) + ":" + port
}

// sameOrigin is the same scheme, host and port: an href the server names elsewhere is never
// followed.
func sameOrigin(a, b *url.URL) bool {
	left := origin(a)
	return left != "" && left == origin(b)
}

// same is the same resource, whether or not one of them ends in a slash.
func same(a, b *url.URL) bool {
	return strings.TrimRight(a.String(), "/") == strings.TrimRight(b.String(), "/")
}

// escape is text for an XML element's content.
func escape(text string) string {
	return xmlEscaper.Replace(text)
}

var xmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// The collection requests CardDAV and CalDAV share: sync-collection with paging, ETags, multiget
// in parts, writes with preconditions. Everything the server names is checked against the
// collection's origin.

// multigetBatch is how many members one multiget asks for.
const multigetBatch = 100

// changes is what changed since token (empty: everything), by REPORT sync-collection, sync-level
// 1. A truncated answer (507 on the collection) is followed with its token until complete. A
// changed member the server gave no ETag for comes with an empty ETag.
func (c *Client) changes(ctx context.Context, collection *url.URL, token string, limit int) (Changes, error) {
	var order []*url.URL
	// latest is href → its ETag, or removed.
	type state struct {
		etag    string
		removed bool
	}
	latest := map[string]state{}
	for range MaxSyncRounds {
		page, err := c.syncPage(ctx, collection, token)
		if err != nil {
			return Changes{}, err
		}
		for _, m := range page.members {
			key := m.href.String()
			if _, seen := latest[key]; !seen {
				order = append(order, m.href)
			}
			latest[key] = state{m.etag, m.removed}
		}
		if len(latest) > limit {
			return Changes{}, fail(KindTooLarge)
		}
		if !page.truncated {
			var out Changes
			for _, href := range order {
				if s := latest[href.String()]; s.removed {
					out.Removed = append(out.Removed, href)
				} else {
					out.Changed = append(out.Changed, Change{href, s.etag})
				}
			}
			out.Token = page.token
			return out, nil
		}
		if page.token == "" || page.token == token {
			return Changes{}, fail(KindMalformed)
		}
		token = page.token
	}
	return Changes{}, fail(KindTooLarge)
}

type syncMember struct {
	href    *url.URL
	etag    string
	removed bool
}

// syncPage is one sync-collection answer: its members, its token, and whether the server cut it
// short.
type syncPage struct {
	members   []syncMember
	token     string
	truncated bool
}

func (c *Client) syncPage(ctx context.Context, collection *url.URL, token string) (syncPage, error) {
	tokenXML := "<d:sync-token/>"
	if token != "" {
		tokenXML = "<d:sync-token>" + escape(token) + "</d:sync-token>"
	}
	body := `<?xml version="1.0" encoding="utf-8"?><d:sync-collection xmlns:d="DAV:">` + tokenXML +
		`<d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`
	reply, err := c.Send(ctx, "REPORT", collection, xmlHeaders(0), []byte(body))
	if err != nil {
		return syncPage{}, err
	}
	refused := reply.Status == 403 || reply.Status == 409 || reply.Status == 400 && c.TokenRefusedAs400
	if refused && bytes.Contains(reply.Body, []byte("valid-sync-token")) {
		return syncPage{}, fail(KindTokenInvalid)
	}
	status, err := multistatusOf(reply, c.limits())
	if err != nil {
		return syncPage{}, err
	}
	page := syncPage{token: status.SyncToken}
	for _, r := range status.Responses {
		href, ok := resolve(r.Href, reply.URL)
		if !ok || !sameOrigin(href, collection) {
			continue
		}
		switch {
		case same(href, collection):
			page.truncated = page.truncated || r.Status == 507
		case r.Status == 404:
			page.members = append(page.members, syncMember{href: href, removed: true})
		case r.Status == 0 || r.Status >= 200 && r.Status <= 299:
			etag, _ := r.Property(davName("getetag"))
			page.members = append(page.members, syncMember{href: href, etag: etag.Text})
		}
	}
	return page, nil
}

// etags is every member's ETag by PROPFIND Depth 1, href → ETag.
func (c *Client) etags(ctx context.Context, collection *url.URL, limit int) (map[string]string, error) {
	status, at, err := c.propfind(ctx, collection, 1, "<d:getetag/><d:resourcetype/>")
	if err != nil {
		return nil, err
	}
	return etagsOf(status, at, collection, limit), nil
}

// etagsOf is the members with an ETag in a multistatus, href → ETag (collections and other
// origins left out).
func etagsOf(status Multistatus, base, collection *url.URL, limit int) map[string]string {
	etags := map[string]string{}
	for _, r := range status.Responses {
		if len(etags) >= limit {
			break
		}
		types, _ := r.Property(davName("resourcetype"))
		href, ok := resolve(r.Href, base)
		etag, _ := r.Property(davName("getetag"))
		if types.Descendants[davName("collection")] || !ok || !sameOrigin(href, collection) || same(href, collection) || etag.Text == "" {
			continue
		}
		etags[href.String()] = etag.Text
	}
	return etags
}

// multigetKind is what a multiget asks for: the report's root element, the element carrying the
// data, the largest resource kept, and the schedule-tag property where there is one (CalDAV's).
type multigetKind struct {
	root, data  QName
	maxBytes    int
	prefix      string
	scheduleTag QName
}

// multiget is the members at hrefs, by multiget in batches of multigetBatch. Members the server
// does not have, or past the size cap, are left out.
func (c *Client) multiget(ctx context.Context, collection *url.URL, hrefs []*url.URL, kind multigetKind, limit int) (Fetched, error) {
	wanted := hrefs[:min(len(hrefs), limit)]
	var out Fetched
	for start := 0; start < len(wanted); start += c.limits().MultigetBatch {
		part, err := c.multigetInParts(ctx, collection, wanted[start:min(start+c.limits().MultigetBatch, len(wanted))], kind)
		if err != nil {
			return Fetched{}, err
		}
		out.Found = append(out.Found, part.Found...)
		out.Oversized = append(out.Oversized, part.Oversized...)
	}
	return out, nil
}

// multigetInParts asks a batch whose answer is past a cap again in halves; a single member whose
// answer is still past it is left out like any member over the size cap. At most 2n requests.
func (c *Client) multigetInParts(ctx context.Context, collection *url.URL, hrefs []*url.URL, kind multigetKind) (Fetched, error) {
	parts := [][]*url.URL{hrefs}
	var out Fetched
	for len(parts) > 0 {
		part := parts[len(parts)-1]
		parts = parts[:len(parts)-1]
		batch, err := c.multigetOnce(ctx, collection, part, kind)
		switch {
		case errors.Is(err, ErrTooLarge) && len(part) > 1:
			middle := len(part) / 2
			parts = append(parts, part[middle:], part[:middle])
		case errors.Is(err, ErrTooLarge):
			out.Oversized = append(out.Oversized, part...)
		case err != nil:
			return Fetched{}, err
		default:
			out.Found = append(out.Found, batch.Found...)
			out.Oversized = append(out.Oversized, batch.Oversized...)
		}
	}
	return out, nil
}

func (c *Client) multigetOnce(ctx context.Context, collection *url.URL, hrefs []*url.URL, kind multigetKind) (Fetched, error) {
	var list strings.Builder
	for _, h := range hrefs {
		list.WriteString("<d:href>" + escape(h.EscapedPath()) + "</d:href>")
	}
	tag := ""
	if kind.scheduleTag.Local != "" {
		tag = "<" + kind.prefix + ":" + kind.scheduleTag.Local + "/>"
	}
	root := kind.prefix + ":" + kind.root.Local
	body := `<?xml version="1.0" encoding="utf-8"?><` + root + ` xmlns:d="DAV:" xmlns:` + kind.prefix + `="` + kind.root.Space + `">` +
		`<d:prop><d:getetag/><` + kind.prefix + ":" + kind.data.Local + "/>" + tag + "</d:prop>" + list.String() + "</" + root + ">"
	reply, err := c.Send(ctx, "REPORT", collection, map[string]string{"Content-Type": "application/xml; charset=utf-8"}, []byte(body))
	if err != nil {
		return Fetched{}, err
	}
	status, err := multistatusOf(reply, c.limits())
	if err != nil {
		return Fetched{}, err
	}
	var out Fetched
	for _, r := range status.Responses {
		href, ok := resolve(r.Href, reply.URL)
		etag, hasETag := r.Property(davName("getetag"))
		data, hasData := r.Property(kind.data)
		if !ok || !sameOrigin(href, collection) || !hasETag || etag.Text == "" || !hasData {
			continue
		}
		if len(data.Raw) > kind.maxBytes {
			out.Oversized = append(out.Oversized, href)
			continue
		}
		resource := Resource{Href: href, ETag: etag.Text, Data: []byte(data.Raw)}
		if kind.scheduleTag.Local != "" {
			if t, ok := r.Property(kind.scheduleTag); ok {
				resource.ScheduleTag = t.Text
			}
		}
		out.Found = append(out.Found, resource)
	}
	return out, nil
}

// put writes a resource; an empty ifMatch creates it (If-None-Match: *).
func (c *Client) put(ctx context.Context, href *url.URL, data []byte, ifMatch, contentType string) (PutAnswer, error) {
	header := map[string]string{"Content-Type": contentType}
	if ifMatch != "" {
		header["If-Match"] = ifMatch
	} else {
		header["If-None-Match"] = "*"
	}
	reply, err := c.Send(ctx, http.MethodPut, href, header, data)
	if err != nil {
		return PutAnswer{}, err
	}
	if err := check(reply); err != nil {
		return PutAnswer{}, err
	}
	answer := PutAnswer{ETag: reply.Header.Get("ETag"), ScheduleTag: reply.Header.Get("Schedule-Tag")}
	if location := reply.Header.Get("Location"); location != "" && reply.Status == http.StatusCreated {
		if u, err := href.Parse(location); err == nil && u.Scheme == href.Scheme && u.Host == href.Host {
			answer.Location = u
		}
	}
	return answer, nil
}

// delete deletes a resource if it still has etag; one already gone counts as deleted.
func (c *Client) delete(ctx context.Context, href *url.URL, etag string, header map[string]string) error {
	all := map[string]string{"If-Match": etag}
	for k, v := range header {
		all[k] = v
	}
	reply, err := c.Send(ctx, http.MethodDelete, href, all, nil)
	if err != nil {
		return err
	}
	if reply.Status == 404 {
		return nil
	}
	return check(reply)
}

// davClasses are the compliance classes in the DAV header of OPTIONS on u (RFC 4918 › 10.1),
// lower-cased.
func (c *Client) davClasses(ctx context.Context, u *url.URL) (map[string]bool, error) {
	reply, err := c.Send(ctx, http.MethodOptions, u, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := check(reply); err != nil {
		return nil, err
	}
	classes := map[string]bool{}
	for i, class := range strings.Split(reply.Header.Get("DAV"), ",") {
		if i > MaxDAVClasses {
			break
		}
		classes[strings.ToLower(strings.TrimSpace(class))] = true
	}
	return classes, nil
}

// propfind asks for props on u; the answer, and the URL that gave it.
func (c *Client) propfind(ctx context.Context, u *url.URL, depth int, props string) (Multistatus, *url.URL, error) {
	body := `<?xml version="1.0" encoding="utf-8"?><d:propfind xmlns:d="DAV:" xmlns:c="` + NSCardDAV + `" ` +
		`xmlns:cal="` + NSCalDAV + `" xmlns:ic="` + NSAppleICal + `" xmlns:cs="` + NSCalendarServer + `"><d:prop>` + props + "</d:prop></d:propfind>"
	reply, err := c.Send(ctx, "PROPFIND", u, xmlHeaders(depth), []byte(body))
	if err != nil {
		return Multistatus{}, nil, err
	}
	status, err := multistatusOf(reply, c.limits())
	return status, reply.URL, err
}

// home is the home of the account's collections: the principal, then its home-set property
// (prefix:name, c or cal).
func (c *Client) home(ctx context.Context, start *url.URL, homeSet QName, prefix string) (*url.URL, error) {
	first, firstBase, err := c.propfind(ctx, start, 0, "<d:current-user-principal/>")
	if err != nil {
		return nil, err
	}
	principal, ok := firstHref(first, davName("current-user-principal"), firstBase)
	if !ok {
		principal = firstBase
	}
	second, secondBase, err := c.propfind(ctx, principal, 0, "<"+prefix+":"+homeSet.Local+"/>")
	if err != nil {
		return nil, err
	}
	if home, ok := firstHref(second, homeSet, secondBase); ok {
		return home, nil
	}
	return secondBase, nil
}

// collectionOf is a calendar's or address book's common properties.
type collectionOf struct {
	href                 *url.URL
	name, ctag, token    string
	offersSyncCollection bool
	readOnly             bool
}

// collection reads a home member of resourcetype kind; false for anything else, or one on
// another origin.
func collection(r Response, base *url.URL, kind QName) (collectionOf, bool) {
	types, ok := r.Property(davName("resourcetype"))
	if !ok || !types.Descendants[kind] {
		return collectionOf{}, false
	}
	href, ok := resolve(r.Href, base)
	if !ok || !sameOrigin(href, base) {
		return collectionOf{}, false
	}
	reports, _ := r.Property(davName("supported-report-set"))
	name, _ := r.Property(davName("displayname"))
	ctag, _ := r.Property(QName{NSCalendarServer, "getctag"})
	token, _ := r.Property(davName("sync-token"))
	out := collectionOf{href: href, name: name.Text, ctag: ctag.Text, token: token.Text,
		offersSyncCollection: reports.Descendants[davName("sync-collection")], readOnly: isReadOnly(r.Property(davName("current-user-privilege-set")))}
	if out.name == "" {
		out.name = path.Base(href.Path)
	}
	return out, true
}
