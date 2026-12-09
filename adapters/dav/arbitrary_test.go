// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf16"
)

// The property test of MultistatusTests.swift, and the fuzz target it seeds.

// checkParse holds what a parse always is: a multistatus within the caps, or malformed or too large.
func checkParse(t *testing.T, data []byte) {
	status, err := ParseMultistatus(bytes.NewReader(data))
	if err != nil {
		if !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrTooLarge) {
			t.Errorf("%q: %v", data, err)
		}
		return
	}
	if len(status.Responses) > MaxResponses {
		t.Errorf("%d responses", len(status.Responses))
	}
	for _, r := range status.Responses {
		for _, ps := range r.Propstats {
			for _, p := range ps.Properties {
				if len(p.NameAttributes) > MaxNameAttributes {
					t.Errorf("%d names", len(p.NameAttributes))
				}
			}
		}
	}
}

const fixture = `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response><d:href>/a/</d:href><d:propstat><d:prop>` +
	`<d:getetag>"1"</d:getetag><d:resourcetype><d:collection/></d:resourcetype>` +
	`<c:supported-calendar-component-set><c:comp name="VEVENT"/><c:comp name="VTODO"/>` +
	`</c:supported-calendar-component-set></d:prop>` +
	`<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>` +
	`<d:sync-token>t</d:sync-token></d:multistatus>`

const laughs = `<?xml version="1.0"?><!DOCTYPE m [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;">` +
	`<!ENTITY c "&b;&b;&b;&b;&b;&b;&b;&b;&b;&b;">]><d:multistatus xmlns:d="DAV:">` +
	`<d:sync-token>&c;</d:sync-token></d:multistatus>`

func utf16LE(s string) []byte {
	var out []byte
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func TestTheParserNeverFailsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(99, 0))
	for range 2_000 {
		b := make([]byte, rng.IntN(4097))
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		checkParse(t, b)
	}
	for cut := 0; cut < len(fixture); cut += 2 {
		checkParse(t, []byte(fixture[:cut]))
	}
	for range 3_000 {
		b := []byte(fixture)
		for range 1 + rng.IntN(6) {
			b[rng.IntN(len(b))] = byte(rng.IntN(256))
		}
		checkParse(t, b)
	}
	// Entity expansion, in UTF-16 too, and an unclosed nesting a hundred deep.
	checkParse(t, []byte(laughs))
	checkParse(t, utf16LE(laughs))
	checkParse(t, []byte(`<d:multistatus xmlns:d="DAV:"><d:response>`+strings.Repeat("<d:prop>", 100)))
}
