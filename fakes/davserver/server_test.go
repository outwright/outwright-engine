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

// Test support tests: a raw HTTP client checks that each fake answers as a DAV server does.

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

func TestTheCalDAVFakeAnswers(t *testing.T) {
	ca := fakes.NewCA(t)
	for name, start := range map[string]func() (*CalDAV, raw){
		"plain": func() (*CalDAV, raw) { return StartCalDAV(t, Options{}), plainClient(t) },
		"tls":   func() (*CalDAV, raw) { return StartCalDAV(t, Options{CA: ca}), tlsClient(t, ca) },
	} {
		t.Run(name, func(t *testing.T) {
			server, c := start()
			c.t = t
			cal := server.AddCalendar("Work", Calendar{Color: "#D04A2FFF"})
			server.PutEvent(sampleEvent, "a", cal)

			if a := c.do("PROPFIND", server.URL("/"), map[string]string{"Depth": "0"}, ""); a.status != 207 || !strings.Contains(a.body, "/calendars/") {
				t.Errorf("principal: %d %s", a.status, a.body)
			}
			if a := c.do("PROPFIND", server.URL("/calendars/"), map[string]string{"Depth": "1"}, ""); a.status != 207 || !strings.Contains(a.body, "Work") ||
				!strings.Contains(a.body, "#D04A2FFF") {
				t.Errorf("home: %d %s", a.status, a.body)
			}
			query := `<cal:calendar-query xmlns:d="DAV:" xmlns:cal="urn:ietf:params:xml:ns:caldav"><cal:filter><cal:comp-filter name="VCALENDAR">` +
				`<cal:comp-filter name="VEVENT"><cal:time-range start="20260101T000000Z" end="20270101T000000Z"/></cal:comp-filter></cal:comp-filter></cal:filter></cal:calendar-query>`
			if a := c.do("REPORT", cal, map[string]string{"Depth": "1"}, query); a.status != 207 || !strings.Contains(a.body, "a.ics") {
				t.Errorf("calendar-query: %d %s", a.status, a.body)
			}
			outside := strings.ReplaceAll(query, "2026", "2030")
			if a := c.do("REPORT", cal, map[string]string{"Depth": "1"}, strings.ReplaceAll(outside, "2027", "2031")); strings.Contains(a.body, "a.ics") {
				t.Errorf("outside the window: %s", a.body)
			}
			sync := `<d:sync-collection xmlns:d="DAV:"><d:sync-token/><d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`
			if a := c.do("REPORT", cal, nil, sync); a.status != 207 || !strings.Contains(a.body, "a.ics") || !strings.Contains(a.body, "sync-token>http://fake.example/sync/") {
				t.Errorf("sync-collection: %d %s", a.status, a.body)
			}

			href := member(cal, "b.ics")
			created := c.do("PUT", href, map[string]string{"If-None-Match": "*"}, sampleEvent)
			if created.status != 201 || created.header.Get("ETag") == "" {
				t.Fatalf("create: %d", created.status)
			}
			if a := c.do("PUT", href, map[string]string{"If-Match": `"stale"`}, sampleEvent); a.status != 412 {
				t.Errorf("stale PUT: %d", a.status)
			}
			if a := c.do("DELETE", href, map[string]string{"If-Match": `"stale"`}, ""); a.status != 412 {
				t.Errorf("stale DELETE: %d", a.status)
			}
			if a := c.do("PUT", href, map[string]string{"If-Match": created.header.Get("ETag")}, sampleEvent); a.status != 204 {
				t.Errorf("update: %d", a.status)
			}
			if a := c.do("DELETE", href, map[string]string{"If-Match": server.ETag("b", cal)}, ""); a.status != 204 {
				t.Errorf("delete: %d", a.status)
			}
			if _, ok := server.Events(cal)["b"]; ok {
				t.Error("b is still there")
			}
		})
	}
}

func TestTheCardDAVFakeAnswers(t *testing.T) {
	ca := fakes.NewCA(t)
	server, c := StartCardDAV(t, Options{CA: ca}), tlsClient(t, ca)
	book := server.AddBook("Work", false)
	card := "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:a\r\nFN:A & B\r\nEND:VCARD\r\n"
	server.PutCard(card, "a", book)

	if a := c.do("PROPFIND", server.URL("/books/"), map[string]string{"Depth": "1"}, ""); a.status != 207 || !strings.Contains(a.body, "addressbook") {
		t.Errorf("home: %d %s", a.status, a.body)
	}
	multiget := `<c:addressbook-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:prop><d:getetag/><c:address-data/></d:prop>` +
		`<d:href>` + member(book, "a.vcf").Path + `</d:href><d:href>` + member(book, "none.vcf").Path + `</d:href></c:addressbook-multiget>`
	a := c.do("REPORT", book, nil, multiget)
	if a.status != 207 || !strings.Contains(a.body, "FN:A &amp; B&#13;") || !strings.Contains(a.body, "404 Not Found") {
		t.Errorf("multiget: %d %s", a.status, a.body)
	}
	sync := `<d:sync-collection xmlns:d="DAV:"><d:sync-token/><d:sync-level>1</d:sync-level></d:sync-collection>`
	if a := c.do("REPORT", book, nil, sync); a.status != 207 || !strings.Contains(a.body, "a.vcf") {
		t.Errorf("sync-collection: %d %s", a.status, a.body)
	}
	href := member(book, "a.vcf")
	if a := c.do("PUT", href, map[string]string{"If-Match": `"stale"`}, card); a.status != 412 {
		t.Errorf("stale PUT: %d", a.status)
	}
	if a := c.do("PUT", href, map[string]string{"If-None-Match": "*"}, card); a.status != 412 {
		t.Errorf("a create over one that exists: %d", a.status)
	}
	if a := c.do("DELETE", href, map[string]string{"If-Match": `"stale"`}, ""); a.status != 412 {
		t.Errorf("stale DELETE: %d", a.status)
	}
	if a := c.do("GET", href, nil, ""); a.status != 200 || a.body != card {
		t.Errorf("GET: %d %q", a.status, a.body)
	}
	if a := c.do("DELETE", href, map[string]string{"If-Match": server.ETag("a", book)}, ""); a.status != 204 {
		t.Errorf("delete: %d", a.status)
	}
}

func TestAWrongPasswordIsRefusedAndTheWellKnownRedirectsWithoutOne(t *testing.T) {
	server := StartCardDAV(t, Options{})
	c := plainClient(t)
	c.user = "someone@example.org"
	if a := c.do("PROPFIND", server.URL("/books/"), nil, ""); a.status != 401 || a.header.Get("WWW-Authenticate") == "" {
		t.Errorf("wrong user: %d", a.status)
	}
	if a := c.do("GET", server.URL("/.well-known/carddav"), nil, ""); a.status != 301 || a.header.Get("Location") != "/principals/jk/" {
		t.Errorf("well-known: %d %v", a.status, a.header)
	}
	requests := server.Requests()
	if len(requests) != 2 || requests[0].Method != "PROPFIND" || requests[1].Path != "/.well-known/carddav" || requests[0].Authorization == "" {
		t.Errorf("requests %+v", requests)
	}
}

func TestADroppedAnswerClosesTheConnection(t *testing.T) {
	server := StartCalDAV(t, Options{})
	cal := server.AddCalendar("Work", Calendar{})
	server.DropNextPutAnswer()
	req, _ := http.NewRequest("PUT", member(cal, "a.ics").String(), bytes.NewReader([]byte(sampleEvent)))
	req.SetBasicAuth("jk@example.org", "secret")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("answered %d", resp.StatusCode)
	}
	if _, ok := server.Events(cal)["a"]; !ok {
		t.Error("the PUT was not carried out")
	}
}
