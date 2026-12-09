// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/jmapserver"
)

// A folder of emails with large headers is read whole, whatever the server's limits allow in one
// request: no request is asked for more than its answer can hold, and one whose answer is too large
// anyway is asked for again in halves.
func TestEmailsWithLargeHeadersAreRead(t *testing.T) {
	s := jmapserver.New(t)
	s.SetLimits(jmapserver.Limits{MaxObjectsInGet: 1000, MaxCallsInRequest: 64})
	var pad strings.Builder
	for i := range 64 {
		pad.WriteString("X-Pad-" + strconv.Itoa(i) + ": " + strings.Repeat("p", 1000) + "\r\n")
	}
	var ids []string
	for i := range 600 {
		raw := "From: Ann <ann@example.org>\r\nSubject: Letter " + strconv.Itoa(i) + "\r\n" + pad.String() + "\r\nHello.\r\n"
		ids = append(ids, s.Deliver("Inbox", []byte(raw)))
	}
	c := openFake(t, s)
	got, missing, _, err := c.Emails(context.Background(), ids, GetOptions{Properties: PropertiesRow})
	if err != nil {
		t.Fatalf("emails with large headers: %v", err)
	}
	if len(got) != len(ids) || len(missing) != 0 {
		t.Fatalf("%d found, %d missing of %d", len(got), len(missing), len(ids))
	}
}
