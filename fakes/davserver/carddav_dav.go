// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davserver

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// PROPFIND and REPORT for the fake CardDAV server, answered as multistatus XML.

// tokenOrCTag is a book's sync-token or ctag property, as BeGoogle leaves them out of a listing.
var tokenOrCTag = regexp.MustCompile(`<d:sync-token>[^<]*</d:sync-token>|<cs:getctag>[^<]*</cs:getctag>`)

func (s *CardDAV) propfind(r request) answer {
	depth, _ := r.value("Depth")
	deep := depth != "0"
	var responses []string
	where, path, uid := s.locate(r.path)
	switch where {
	case atPrincipal:
		responses = []string{davResponse(r.path, "<d:current-user-principal><d:href>"+principal+"</d:href></d:current-user-principal>"+
			"<c:addressbook-home-set><d:href>"+bookHome+"</d:href></c:addressbook-home-set>"+
			"<d:resourcetype><d:collection/><d:principal/></d:resourcetype>")}
	case atHome:
		responses = []string{davResponse(bookHome, "<d:resourcetype><d:collection/></d:resourcetype>")}
		if deep {
			for _, p := range sortedKeys(s.books) {
				response := s.bookResponse(p)
				if s.google {
					response = tokenOrCTag.ReplaceAllString(response, "")
				}
				responses = append(responses, response)
			}
		}
	case atCollection:
		responses = []string{s.bookResponse(path)}
		if deep {
			for _, u := range sortedKeys(s.books[path].cards) {
				responses = append(responses, s.cardResponse(path, u, false, true))
			}
			responses = append(responses, s.foreignResponses(path, false)...)
		}
	case atMember:
		response := s.cardResponse(path, uid, false, true)
		if response == "" {
			return respond(http.StatusNotFound)
		}
		responses = []string{response}
	default:
		return respond(http.StatusNotFound)
	}
	return cardMultistatus(responses, "")
}

func (s *CardDAV) report(r request) answer {
	where, path, _ := s.locate(r.path)
	if where != atCollection {
		return respond(http.StatusNotFound)
	}
	b := s.books[path]
	if strings.Contains(r.body, "sync-collection") {
		return s.syncCollection(path, b, r.body)
	}
	if !strings.Contains(r.body, "addressbook-multiget") {
		return respond(http.StatusForbidden)
	}
	var responses []string
	for _, m := range hrefElement.FindAllStringSubmatch(r.body, -1) {
		href := m[1]
		where, cardBook, uid := s.locate(href)
		response := ""
		if where == atMember && cardBook == path {
			response = s.cardResponse(path, uid, true, true)
		}
		if response == "" {
			response = notFound(href)
		}
		responses = append(responses, response)
	}
	return cardMultistatus(append(responses, s.foreignResponses(path, true)...), "")
}

func (s *CardDAV) syncCollection(path string, b *book, body string) answer {
	if !s.offersSync {
		return xmlAnswer(http.StatusForbidden, `<d:error xmlns:d="DAV:"><d:supported-report/></d:error>`)
	}
	token := ""
	if m := syncTokenElement.FindStringSubmatch(body); m != nil {
		token = m[1]
	}
	since := 0
	if token == "" && s.google {
		return answer{status: http.StatusBadRequest, header: [][2]string{{"Content-Type", "application/json"}},
			body: `{"error":{"code":400,"message":"Request contains an invalid argument.","status":"INVALID_ARGUMENT"}}`}
	}
	if token != "" {
		issued, ok := s.revisionOf(token)
		if !ok {
			status := http.StatusForbidden
			if s.google {
				status = http.StatusBadRequest
			}
			return xmlAnswer(status, `<d:error xmlns:d="DAV:"><d:valid-sync-token/></d:error>`)
		}
		since = issued
	}
	type member struct {
		revision int
		xml      string
	}
	var members []member
	for uid, c := range b.cards {
		if c.modified > since {
			members = append(members, member{c.modified, s.cardResponse(path, uid, false, !s.syncWithoutETags)})
		}
	}
	if token != "" {
		for uid, removed := range b.removed {
			if removed > since {
				members = append(members, member{removed, notFound(memberPath(path, uid, ".vcf"))})
			}
		}
	}
	slices.SortFunc(members, func(a, b member) int { return a.revision - b.revision })
	if size := s.syncPageSize; size <= 0 || len(members) <= size {
		var all []string
		for _, m := range members {
			all = append(all, m.xml)
		}
		return cardMultistatus(append(all, s.foreignResponses(path, false)...), s.syncToken())
	}
	page := members[:s.syncPageSize]
	var responses []string
	for _, m := range page {
		responses = append(responses, m.xml)
	}
	responses = append(responses, "<d:response><d:href>"+path+"</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response>")
	resume := tokenPrefix + itoa(s.epoch) + "-" + itoa(page[len(page)-1].revision)
	return cardMultistatus(responses, resume)
}

func (s *CardDAV) foreignResponses(path string, withData bool) []string {
	var out []string
	for _, href := range s.foreignMembers[path] {
		data := ""
		if withData {
			data = "<c:address-data>BEGIN:VCARD&#13;\nEND:VCARD&#13;\n</c:address-data>"
		}
		out = append(out, davResponse(href, `<d:getetag>"f"</d:getetag><d:resourcetype/>`+data))
	}
	return out
}

func (s *CardDAV) bookResponse(path string) string {
	b := s.books[path]
	if b == nil {
		return ""
	}
	props := "<d:resourcetype><d:collection/><c:addressbook/></d:resourcetype>" +
		"<d:displayname>" + escape(b.name) + "</d:displayname>" +
		`<cs:getctag>"` + itoa(b.ctag) + `"</cs:getctag>`
	reports := "<d:supported-report><d:report><c:addressbook-multiget/></d:report></d:supported-report>"
	if s.offersSync {
		props += "<d:sync-token>" + s.syncToken() + "</d:sync-token>"
		reports += "<d:supported-report><d:report><d:sync-collection/></d:report></d:supported-report>"
	}
	props += "<d:supported-report-set>" + reports + "</d:supported-report-set>" + privileges(b.readOnly)
	return davResponse(path, props)
}

func (s *CardDAV) cardResponse(path, uid string, withData, withETag bool) string {
	c := s.books[path].cards[uid]
	if c == nil {
		return ""
	}
	props := ""
	if withETag {
		props = "<d:getetag>" + escape(c.etag) + "</d:getetag>"
	}
	props += "<d:getcontenttype>text/vcard</d:getcontenttype><d:resourcetype/>"
	if withData {
		props += "<c:address-data>" + escape(c.vcard) + "</c:address-data>"
	}
	return davResponse(memberPath(path, uid, ".vcf"), props)
}

func cardMultistatus(responses []string, syncToken string) answer {
	token := ""
	if syncToken != "" {
		token = "<d:sync-token>" + syncToken + "</d:sync-token>"
	}
	return xmlAnswer(207, `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:carddav" `+
		`xmlns:cs="http://calendarserver.org/ns/">`+strings.Join(responses, "")+token+"</d:multistatus>")
}
