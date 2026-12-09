// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

// The tests of Tests/OutwrightDAVTests/MultistatusTests.swift.

func parse(t *testing.T, xml string) Multistatus {
	t.Helper()
	status, err := ParseMultistatus(strings.NewReader(xml))
	if err != nil {
		t.Fatalf("parsing: %v", err)
	}
	return status
}

func TestReadsResponsesPropstatsAndSyncToken(t *testing.T) {
	status := parse(t, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:CS="http://calendarserver.org/ns/">
  <D:response>
    <D:href>/books/work/</D:href>
    <D:propstat>
      <D:prop>
        <D:displayname>Work &amp; friends</D:displayname>
        <D:current-user-principal><D:href>/principals/jk/</D:href></D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
    <D:propstat>
      <D:prop><CS:getctag/></D:prop>
      <D:status>HTTP/1.1 404 Not Found</D:status>
    </D:propstat>
  </D:response>
  <D:response>
    <D:href>/books/work/gone.vcf</D:href>
    <D:status>HTTP/1.1 404 Not Found</D:status>
  </D:response>
  <D:sync-token>http://example.org/sync/7</D:sync-token>
</D:multistatus>`)
	if len(status.Responses) != 2 || status.SyncToken != "http://example.org/sync/7" {
		t.Fatalf("%d responses, token %q", len(status.Responses), status.SyncToken)
	}
	first := status.Responses[0]
	if first.Href != "/books/work/" {
		t.Errorf("href %q", first.Href)
	}
	if p, _ := first.Property(davName("displayname")); p.Text != "Work & friends" {
		t.Errorf("name %q", p.Text)
	}
	if p, _ := first.Property(davName("current-user-principal")); !slices.Equal(p.Hrefs, []string{"/principals/jk/"}) {
		t.Errorf("principal %v", p.Hrefs)
	}
	if _, ok := first.Property(QName{NSCalendarServer, "getctag"}); ok {
		t.Error("a 404 property was given")
	}
	var statuses []int
	for _, p := range first.Propstats {
		statuses = append(statuses, p.Status)
	}
	if !slices.Equal(statuses, []int{200, 404}) {
		t.Errorf("statuses %v", statuses)
	}
	second := status.Responses[1]
	if second.Href != "/books/work/gone.vcf" || second.Status != 404 || len(second.Propstats) != 0 {
		t.Errorf("second %+v", second)
	}
}

func TestReadsCalendarColorAndComponentSet(t *testing.T) {
	status := parse(t, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:I="http://apple.com/ns/ical/">
  <D:response>
    <D:href>/cal/work/</D:href>
    <D:propstat>
      <D:prop>
        <I:calendar-color>#D04A2FFF</I:calendar-color>
        <C:supported-calendar-component-set>
          <C:comp name="VEVENT"/><C:comp name="VTODO"/>
        </C:supported-calendar-component-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
	response := status.Responses[0]
	if p, _ := response.Property(QName{NSAppleICal, "calendar-color"}); p.Text != "#D04A2FFF" {
		t.Errorf("colour %q", p.Text)
	}
	components, _ := response.Property(calDAVName("supported-calendar-component-set"))
	if !slices.Equal(components.NameAttributes, []string{"VEVENT", "VTODO"}) {
		t.Errorf("components %v", components.NameAttributes)
	}
	if !maps.Equal(components.Descendants, map[QName]bool{calDAVName("comp"): true}) {
		t.Errorf("descendants %v", components.Descendants)
	}
}

func TestComponentNamesAreCapped(t *testing.T) {
	comps := strings.Repeat(`<c:comp name="VEVENT"/>`, MaxNameAttributes+1)
	status := parse(t, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response><d:href>/a/</d:href>`+
		`<d:propstat><d:prop><c:supported-calendar-component-set>`+comps+`</c:supported-calendar-component-set>`+
		`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	p, ok := status.Responses[0].Property(calDAVName("supported-calendar-component-set"))
	if !ok || len(p.NameAttributes) != MaxNameAttributes {
		t.Errorf("%d names", len(p.NameAttributes))
	}
}

// TestRawTextIsKeptExactly: a property's Raw is its content as sent, for address-data; Text is
// trimmed.
func TestRawTextIsKeptExactly(t *testing.T) {
	status := parse(t, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/a</d:href>`+
		"<d:propstat><d:prop><c:address-data>BEGIN:VCARD&#13;\nEND:VCARD&#13;\n  </c:address-data><d:getetag> \"1\" </d:getetag>"+
		`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
	data, _ := status.Responses[0].Property(cardDAVName("address-data"))
	if data.Raw != "BEGIN:VCARD\r\nEND:VCARD\r\n  " {
		t.Errorf("raw %q", data.Raw)
	}
	if etag, _ := status.Responses[0].Property(davName("getetag")); etag.Text != `"1"` {
		t.Errorf("etag %q", etag.Text)
	}
}

func TestARootOtherThanMultistatusIsMalformed(t *testing.T) {
	for _, xml := range []string{"", `<d:error xmlns:d="DAV:"/>`, `<multistatus/>`, "not xml"} {
		if _, err := ParseMultistatus(strings.NewReader(xml)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%q: %v", xml, err)
		}
	}
}

func TestStatusLines(t *testing.T) {
	for line, want := range map[string]int{"HTTP/1.1 404 Not Found": 404, "HTTP/1.1 207": 207, "HTTP/1.1 99 x": 0,
		"HTTP/1.1 1000 x": 0, "404": 0, "": 0, "HTTP/1.1 abc": 0} {
		if got := statusCode(line); got != want {
			t.Errorf("%q: %d", line, got)
		}
	}
}

func TestDeepNestingIsTooLarge(t *testing.T) {
	deep := `<d:multistatus xmlns:d="DAV:"><d:response>` + strings.Repeat("<d:prop>", 10_000)
	if _, err := ParseMultistatus(strings.NewReader(deep)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestTooManyResponsesAreTooLarge(t *testing.T) {
	many := `<d:multistatus xmlns:d="DAV:">` + strings.Repeat("<d:response><d:href>/x</d:href></d:response>", 60_000) + `</d:multistatus>`
	if _, err := ParseMultistatus(strings.NewReader(many)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

func TestAnAnswerPastTheSizeCapIsTooLarge(t *testing.T) {
	big := `<d:multistatus xmlns:d="DAV:"><d:sync-token>` + strings.Repeat("a", MaxResponseBytes) + `</d:sync-token></d:multistatus>`
	if _, err := ParseMultistatus(strings.NewReader(big)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

// TestTooManyTokensAreTooLarge: a document within the size cap made of the smallest tokens is
// refused before the parser has gone through millions of them.
func TestTooManyTokensAreTooLarge(t *testing.T) {
	many := `<d:multistatus xmlns:d="DAV:"><d:response><d:href>/a</d:href><d:propstat><d:prop><d:x>` +
		strings.Repeat("<y/>", MaxXMLTokens/2+1) + `</d:x></d:prop></d:propstat></d:response></d:multistatus>`
	if len(many) > MaxResponseBytes {
		t.Fatalf("%d bytes", len(many))
	}
	if _, err := ParseMultistatus(strings.NewReader(many)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
}

// TestEntitiesAreNeverExpanded: a document type, in UTF-8 or UTF-16, is refused, and its entities
// with it.
func TestEntitiesAreNeverExpanded(t *testing.T) {
	for name, data := range map[string][]byte{"utf-8": []byte(laughs), "utf-16": utf16LE(laughs),
		"undeclared": []byte(`<d:multistatus xmlns:d="DAV:"><d:sync-token>&c;</d:sync-token></d:multistatus>`)} {
		if _, err := ParseMultistatus(bytes.NewReader(data)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
