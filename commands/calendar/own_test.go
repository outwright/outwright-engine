// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar_test

import (
	"strings"
	"testing"
	"time"

	calendarcmd "github.com/outwright/outwright-engine/commands/calendar"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

const alias = "info@example.org"

func (f *fixture) connectWithAlias() {
	f.t.Helper()
	f.account = f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()),
		func(a *model.Account) {
			a.CalDAV, a.CardDAVOff = f.caldav.URL("/").String(), true
			a.Addresses = []model.SenderAddress{{Email: alias, Name: "Info"}}
		})
}

// A meeting made from an extra address is organised by it, and its invitations go out from it.
func TestNewMeetingFrom(t *testing.T) {
	f := newFixture(t)
	f.caldav.StopAutoScheduling()
	f.connectWithAlias()
	start := now.Add(3 * time.Hour)
	a, _ := answer[calendarcmd.EventAnswer](f, "calendar.create_meeting", map[string]string{"title": "Review",
		"start": start.Format(time.RFC3339), "guests": "bo@example.org", "from": alias}, "")
	if a.Event.Organizer == nil || a.Event.Organizer.Email != alias || !a.Event.Editable {
		t.Fatalf("made %+v", a.Event)
	}
	f.env.SendChanges(t)
	if ics := unfolded(f.serverObject("SUMMARY:Review")); !strings.Contains(ics, "ORGANIZER") || !strings.Contains(ics, alias) {
		t.Fatalf("the server's copy: %s", ics)
	}
	received := f.smtp.Received()
	if len(received) != 1 || received[0].From != alias {
		t.Fatalf("received %+v", received)
	}
	if _, err := f.run("calendar.create_meeting", map[string]string{"title": "X", "start": start.Format(time.RFC3339),
		"guests": "bo@example.org", "from": "other@example.org"}); code(err) != protocol.CodeResolveFailed {
		t.Fatalf("an address not the account's: %v", err)
	}
}

// A calendar's row says which extra addresses a new meeting in it can be organised from: the
// account's, where its calendar server sends what the owner gives it.
func TestACalendarSaysWhoCanOrganise(t *testing.T) {
	f := newFixture(t)
	f.connectWithAlias()
	if got := f.calendarNamed("Work").Organizers; len(got) != 1 || got[0] != alias {
		t.Fatalf("organizers %v", got)
	}
}

// Graph sends a meeting's invitations from the mailbox's own address whatever it is given, so a
// Microsoft calendar offers no other organiser and refuses one: it would go out from another
// address than the one shown.
func TestAGraphCalendarIsOrganisedByTheAccountOnly(t *testing.T) {
	f := newFixture(t)
	f.connectWithAlias()
	f.overGraph()
	if got := f.calendarNamed("Work").Organizers; len(got) != 0 {
		t.Fatalf("organizers %v", got)
	}
	start := now.Add(3 * time.Hour)
	if _, err := f.run("calendar.create_meeting", map[string]string{"title": "Review", "start": start.Format(time.RFC3339),
		"guests": "bo@example.org", "from": alias}); code(err) != protocol.CodeResolveFailed {
		t.Fatalf("got %v", err)
	}
}
