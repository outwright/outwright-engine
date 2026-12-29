// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davserver

import (
	"bytes"
	"crypto/tls"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes"
)

type raw struct {
	t      *testing.T
	client *http.Client
	user   string
}

// got is what a request got.
type got struct {
	status int
	header http.Header
	body   string
}

func (r raw) do(method string, u *url.URL, header map[string]string, body string) got {
	r.t.Helper()
	req, err := http.NewRequest(method, u.String(), strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.SetBasicAuth(r.user, "secret")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return got{resp.StatusCode, resp.Header, string(data)}
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func plainClient(t *testing.T) raw {
	return raw{t, &http.Client{CheckRedirect: noRedirects}, "jk@example.org"}
}

func tlsClient(t *testing.T, ca *fakes.CA) raw {
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS12}}
	return raw{t, &http.Client{Transport: transport, CheckRedirect: noRedirects}, "jk@example.org"}
}

const sampleEvent = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//example.org//EN\r\nBEGIN:VEVENT\r\nUID:a\r\n" +
	"DTSTAMP:20260101T000000Z\r\nDTSTART:20260315T100000Z\r\nSUMMARY:a\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func member(collection *url.URL, name string) *url.URL { return collection.JoinPath(name) }

// TestTheDAVFakes is CalDAV and CardDAV answering as DAV servers do: a plain CalDAV server with
// one calendar, and a CardDAV server over TLS with one book, each taken through discovery, reports,
// conditional writes and its failures.
func TestTheDAVFakes(t *testing.T) {
	ca := fakes.NewCA(t)
	caldav := StartCalDAV(t, Options{})
	c := plainClient(t)
	cal := caldav.AddCalendar("Work", Calendar{Color: "#D04A2FFF"})
	caldav.PutEvent(sampleEvent, "a", cal)
	ev := member(cal, "b.ics")

	if !t.Run("CalDAV finds the principal and the calendar home with its colour", func(t *testing.T) {
		c.t = t
		if a := c.do("PROPFIND", caldav.URL("/"), map[string]string{"Depth": "0"}, ""); a.status != 207 || !strings.Contains(a.body, "/calendars/") {
			t.Fatalf("principal: %d %s", a.status, a.body)
		}
		if a := c.do("PROPFIND", caldav.URL("/calendars/"), map[string]string{"Depth": "1"}, ""); a.status != 207 || !strings.Contains(a.body, "Work") ||
			!strings.Contains(a.body, "#D04A2FFF") {
			t.Fatalf("home: %d %s", a.status, a.body)
		}
	}) {
		return
	}

	if !t.Run("CalDAV reports what is in a time window and what changed", func(t *testing.T) {
		c.t = t
		query := `<cal:calendar-query xmlns:d="DAV:" xmlns:cal="urn:ietf:params:xml:ns:caldav"><cal:filter><cal:comp-filter name="VCALENDAR">` +
			`<cal:comp-filter name="VEVENT"><cal:time-range start="20260101T000000Z" end="20270101T000000Z"/></cal:comp-filter></cal:comp-filter></cal:filter></cal:calendar-query>`
		if a := c.do("REPORT", cal, map[string]string{"Depth": "1"}, query); a.status != 207 || !strings.Contains(a.body, "a.ics") {
			t.Fatalf("calendar-query: %d %s", a.status, a.body)
		}
		outside := strings.ReplaceAll(strings.ReplaceAll(query, "2026", "2030"), "2027", "2031")
		if a := c.do("REPORT", cal, map[string]string{"Depth": "1"}, outside); strings.Contains(a.body, "a.ics") {
			t.Fatalf("outside the window: %s", a.body)
		}
		sync := `<d:sync-collection xmlns:d="DAV:"><d:sync-token/><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`
		if a := c.do("REPORT", cal, nil, sync); a.status != 207 || !strings.Contains(a.body, "a.ics") || !strings.Contains(a.body, "sync-token>http://fake.example/sync/") {
			t.Fatalf("sync-collection: %d %s", a.status, a.body)
		}
	}) {
		return
	}

	if !t.Run("CalDAV writes are conditional on the ETag", func(t *testing.T) {
		c.t = t
		created := c.do("PUT", ev, map[string]string{"If-None-Match": "*"}, sampleEvent)
		if created.status != 201 || created.header.Get("ETag") == "" {
			t.Fatalf("create: %d", created.status)
		}
		if a := c.do("PUT", ev, map[string]string{"If-Match": `"stale"`}, sampleEvent); a.status != 412 {
			t.Fatalf("stale PUT: %d", a.status)
		}
		if a := c.do("DELETE", ev, map[string]string{"If-Match": `"stale"`}, ""); a.status != 412 {
			t.Fatalf("stale DELETE: %d", a.status)
		}
		if a := c.do("PUT", ev, map[string]string{"If-Match": created.header.Get("ETag")}, sampleEvent); a.status != 204 {
			t.Fatalf("update: %d", a.status)
		}
		if a := c.do("DELETE", ev, map[string]string{"If-Match": caldav.ETag("b", cal)}, ""); a.status != 204 {
			t.Fatalf("delete: %d", a.status)
		}
		if _, ok := caldav.Events(cal)["b"]; ok {
			t.Fatal("b is still there")
		}
	}) {
		return
	}

	if !t.Run("a dropped answer closes the connection after the write is carried out", func(t *testing.T) {
		caldav.DropNextPutAnswer()
		req, _ := http.NewRequest("PUT", member(cal, "c.ics").String(), bytes.NewReader([]byte(sampleEvent)))
		req.SetBasicAuth("jk@example.org", "secret")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Fatalf("answered %d", resp.StatusCode)
		}
		if _, ok := caldav.Events(cal)["c"]; !ok {
			t.Fatal("the PUT was not carried out")
		}
	}) {
		return
	}

	carddav := StartCardDAV(t, Options{CA: ca})
	card := "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:a\r\nFN:A & B\r\nEND:VCARD\r\n"
	var book *url.URL
	d := tlsClient(t, ca)
	if !t.Run("CardDAV lists the books and answers a multiget with what is missing", func(t *testing.T) {
		d.t = t
		book = carddav.AddBook("Work", false)
		carddav.PutCard(card, "a", book)
		if a := d.do("PROPFIND", carddav.URL("/books/"), map[string]string{"Depth": "1"}, ""); a.status != 207 || !strings.Contains(a.body, "addressbook") {
			t.Fatalf("home: %d %s", a.status, a.body)
		}
		multiget := `<c:addressbook-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:prop><d:getetag/><c:address-data/></d:prop>` +
			`<d:href>` + member(book, "a.vcf").Path + `</d:href><d:href>` + member(book, "none.vcf").Path + `</d:href></c:addressbook-multiget>`
		a := d.do("REPORT", book, nil, multiget)
		if a.status != 207 || !strings.Contains(a.body, "FN:A &amp; B&#13;") || !strings.Contains(a.body, "404 Not Found") {
			t.Fatalf("multiget: %d %s", a.status, a.body)
		}
		sync := `<d:sync-collection xmlns:d="DAV:"><d:sync-token/><d:sync-level>1</d:sync-level></d:sync-collection>`
		if a := d.do("REPORT", book, nil, sync); a.status != 207 || !strings.Contains(a.body, "a.vcf") {
			t.Fatalf("sync-collection: %d %s", a.status, a.body)
		}
	}) {
		return
	}

	if !t.Run("CardDAV conditional writes, a read and a delete", func(t *testing.T) {
		d.t = t
		href := member(book, "a.vcf")
		if a := d.do("PUT", href, map[string]string{"If-Match": `"stale"`}, card); a.status != 412 {
			t.Fatalf("stale PUT: %d", a.status)
		}
		if a := d.do("PUT", href, map[string]string{"If-None-Match": "*"}, card); a.status != 412 {
			t.Fatalf("a create over one that exists: %d", a.status)
		}
		if a := d.do("DELETE", href, map[string]string{"If-Match": `"stale"`}, ""); a.status != 412 {
			t.Fatalf("stale DELETE: %d", a.status)
		}
		if a := d.do("GET", href, nil, ""); a.status != 200 || a.body != card {
			t.Fatalf("GET: %d %q", a.status, a.body)
		}
		if a := d.do("DELETE", href, map[string]string{"If-Match": carddav.ETag("a", book)}, ""); a.status != 204 {
			t.Fatalf("delete: %d", a.status)
		}
	}) {
		return
	}

	t.Run("a wrong user is refused and the well-known address redirects without a sign-in", func(t *testing.T) {
		d.t = t
		d.user = "someone@example.org"
		before := len(carddav.Requests())
		if a := d.do("PROPFIND", carddav.URL("/books/"), nil, ""); a.status != 401 || a.header.Get("WWW-Authenticate") == "" {
			t.Fatalf("wrong user: %d", a.status)
		}
		if a := d.do("GET", carddav.URL("/.well-known/carddav"), nil, ""); a.status != 301 || a.header.Get("Location") != "/principals/jk/" {
			t.Fatalf("well-known: %d %v", a.status, a.header)
		}
		requests := carddav.Requests()[before:]
		if len(requests) != 2 || requests[0].Method != "PROPFIND" || requests[1].Path != "/.well-known/carddav" || requests[0].Authorization == "" {
			t.Fatalf("requests %+v", requests)
		}
	})
}
