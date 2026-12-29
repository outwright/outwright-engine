// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"
)

// The namespaces of the properties read.
const (
	NSDAV            = "DAV:"
	NSCardDAV        = "urn:ietf:params:xml:ns:carddav"
	NSCalDAV         = "urn:ietf:params:xml:ns:caldav"
	NSCalendarServer = "http://calendarserver.org/ns/"
	NSAppleICal      = "http://apple.com/ns/ical/"
)

// QName is an element name with its namespace.
type QName struct {
	Space, Local string
}

func davName(local string) QName     { return QName{NSDAV, local} }
func calDAVName(local string) QName  { return QName{NSCalDAV, local} }
func cardDAVName(local string) QName { return QName{NSCardDAV, local} }

// Multistatus is a WebDAV multistatus (RFC 4918 › 13), read with caps on size, depth, tokens and
// responses.
type Multistatus struct {
	Responses []Response
	// SyncToken is the document's sync-token (RFC 6578); empty for none.
	SyncToken string
}

// Response is one response element.
type Response struct {
	Href string
	// Status is the response's own status, when it has one instead of propstats; 0 for none.
	Status    int
	Propstats []Propstat
}

// Propstat is one propstat: the properties and the status they came with.
type Propstat struct {
	Status     int
	Properties []Property
}

// Property is one property: its text, the names of every element inside it, and the hrefs inside it.
type Property struct {
	Name QName
	// Text is the text with surrounding white space trimmed, for scalar values (ETag, names, tokens).
	Text string
	// Raw is the text exactly as sent, for content such as address-data.
	Raw string
	// Descendants are the names of every element inside it.
	Descendants map[QName]bool
	Hrefs       []string
	// NameAttributes are the name attributes of the elements inside it (<comp name="VEVENT"/>),
	// at most MaxNameAttributes.
	NameAttributes []string
}

// Property is the property as the server gave it with a 2xx status.
func (r Response) Property(name QName) (Property, bool) {
	for _, ps := range r.Propstats {
		if ps.Status < 200 || ps.Status > 299 {
			continue
		}
		for _, p := range ps.Properties {
			if p.Name == name {
				return p, true
			}
		}
	}
	return Property{}, false
}

// ParseMultistatus reads a multistatus of at most MaxResponseBytes. A document type is refused,
// so no entity is ever declared, let alone expanded.
func ParseMultistatus(r io.Reader) (Multistatus, error) {
	return ParseMultistatusWith(r, DefaultLimits())
}

// ParseMultistatusWith is ParseMultistatus within limits.
func ParseMultistatusWith(r io.Reader, limits Limits) (Multistatus, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(limits.MaxResponseBytes)+1))
	if err != nil {
		return Multistatus{}, netError(err)
	}
	if len(data) > limits.MaxResponseBytes {
		return Multistatus{}, fail(KindTooLarge)
	}
	m := multistatusReader{limits: limits}
	if err := m.read(data); err != nil {
		return Multistatus{}, err
	}
	return m.result, nil
}

// statusCode is the code in a status line such as "HTTP/1.1 404 Not Found"; 0 for none.
func statusCode(line string) int {
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return 0
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil || code < 100 || code > 999 {
		return 0
	}
	return code
}

// multistatusReader is a stack of element names and the response being built.
type multistatusReader struct {
	limits   Limits
	result   Multistatus
	sawRoot  bool
	stack    []QName
	response *Response
	propstat *Propstat
	property *Property
	text     strings.Builder
	// raw is the property's text as sent, so far.
	raw strings.Builder
}

func (m *multistatusReader) read(data []byte) error {
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	for tokens := 0; ; tokens++ {
		if tokens == m.limits.MaxXMLTokens {
			return fail(KindTooLarge)
		}
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail(KindMalformed)
		}
		switch token := token.(type) {
		case xml.StartElement:
			if err := m.start(token); err != nil {
				return err
			}
		case xml.EndElement:
			m.end()
		case xml.CharData:
			m.text.Write(token)
			if m.property != nil {
				m.raw.Write(token)
			}
		case xml.Directive:
			return fail(KindMalformed) // a document type: entities are a way to blow a small answer up
		}
	}
	if !m.sawRoot {
		return fail(KindMalformed)
	}
	return nil
}

func (m *multistatusReader) start(e xml.StartElement) error {
	name := QName{e.Name.Space, e.Name.Local}
	m.stack = append(m.stack, name)
	m.text.Reset()
	depth := len(m.stack)
	if depth > m.limits.MaxXMLDepth {
		return fail(KindTooLarge)
	}
	switch {
	case depth == 1:
		m.sawRoot = name == davName("multistatus")
		if !m.sawRoot {
			return fail(KindMalformed)
		}
	case depth == 2 && name == davName("response"):
		if len(m.result.Responses) >= m.limits.MaxResponses {
			return fail(KindTooLarge)
		}
		m.response = &Response{}
	case depth == 3 && name == davName("propstat") && m.response != nil:
		m.propstat = &Propstat{}
	case depth == 5 && m.propstat != nil && m.stack[depth-2] == davName("prop"):
		m.property = &Property{Name: name, Descendants: map[QName]bool{}}
		m.raw.Reset()
	case depth >= 6 && m.property != nil:
		m.property.Descendants[name] = true
		for _, a := range e.Attr {
			if a.Name.Space == "" && a.Name.Local == "name" && len(m.property.NameAttributes) < m.limits.MaxNameAttributes {
				m.property.NameAttributes = append(m.property.NameAttributes, a.Value)
			}
		}
	}
	return nil
}

func (m *multistatusReader) end() {
	depth := len(m.stack)
	if depth == 0 {
		return
	}
	name := m.stack[depth-1]
	value := strings.TrimSpace(m.text.String())
	switch {
	case depth == 2 && name == davName("response"):
		if m.response != nil {
			m.result.Responses = append(m.result.Responses, *m.response)
		}
		m.response = nil
	case depth == 2 && name == davName("sync-token"):
		m.result.SyncToken = value
	case depth == 3 && name == davName("href") && m.response != nil:
		m.response.Href = value
	case depth == 3 && name == davName("status") && m.response != nil:
		m.response.Status = statusCode(value)
	case depth == 3 && name == davName("propstat"):
		if m.propstat != nil && m.response != nil {
			m.response.Propstats = append(m.response.Propstats, *m.propstat)
		}
		m.propstat = nil
	case depth == 4 && name == davName("status") && m.propstat != nil:
		m.propstat.Status = statusCode(value)
	case depth == 5:
		if m.property != nil && m.propstat != nil {
			m.property.Raw = m.raw.String()
			m.property.Text = strings.TrimSpace(m.property.Raw)
			m.propstat.Properties = append(m.propstat.Properties, *m.property)
		}
		m.property = nil
	case depth >= 6 && name == davName("href") && m.property != nil:
		m.property.Hrefs = append(m.property.Hrefs, value)
	}
	m.stack = m.stack[:depth-1]
	m.text.Reset()
}
