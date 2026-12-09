// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

// Keeping the server's version of a conflict drops the owner's changes, so an agent's is gated as
// a delete: refused where the owner never lets agents delete. Keeping the owner's is not.
func TestResolveTheirsIsDeleteClass(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	caldav := davserver.StartCalDAV(t, davserver.Options{})
	caldav.AddCalendar("Work", davserver.Calendar{})
	carddav := davserver.StartCardDAV(t, davserver.Options{})
	carddav.AddBook("Contacts", false)
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: true, CalDAV: caldav.URL("/").String(), CardDAV: carddav.URL("/").String()})
	d.Flush(t)
	d.SetRule(t, "delete", "never")

	start := time.Now().UTC().Truncate(time.Hour).Add(5 * time.Hour).Format(time.RFC3339)
	var event struct {
		Event struct {
			ID string `json:"id"`
		} `json:"event"`
	}
	if end := run(t, d, "calendar.create", map[string]string{"title": "Lunch", "start": start}); json.Unmarshal(end.Payload, &event) != nil || event.Event.ID == "" {
		t.Fatalf("calendar.create: %+v", end)
	}
	var contact struct {
		Contact struct {
			ID string `json:"id"`
		} `json:"contact"`
	}
	if end := run(t, d, "contacts.create", map[string]string{"display_name": "Cy Example"}); json.Unmarshal(end.Payload, &contact) != nil || contact.Contact.ID == "" {
		t.Fatalf("contacts.create: %+v", end)
	}
	for name, id := range map[string]string{"calendar.resolve": event.Event.ID, "contacts.resolve": contact.Contact.ID} {
		if end := run(t, d, name, map[string]string{"id": id, "keep": "theirs"}); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
			t.Errorf("%s keep theirs: %+v", name, end)
		}
		if end := run(t, d, name, map[string]string{"id": id, "keep": "mine"}); end.Code == protocol.CodeRefused {
			t.Errorf("%s keep mine: %+v", name, end)
		}
	}
}

// Whether resolving a conflict loses anything depends on the side kept, and the gate classes each
// call by that (above), so the catalog does not mark the command destructive: an agent keeping
// its own version is not told it destroys anything.
func TestResolveIsNotDestructiveInTheCatalog(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	caldav := davserver.StartCalDAV(t, davserver.Options{})
	carddav := davserver.StartCardDAV(t, davserver.Options{})
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: true, CalDAV: caldav.URL("/").String(), CardDAV: carddav.URL("/").String()})
	var cat protocol.Catalog
	if end := run(t, d, protocol.CommandCatalog, nil); json.Unmarshal(end.Payload, &cat) != nil {
		t.Fatalf("commands: %+v", end)
	}
	seen := 0
	for _, c := range cat.Commands {
		if c.Name == "calendar.resolve" || c.Name == "contacts.resolve" {
			seen++
			if c.Destructive {
				t.Errorf("%s is marked destructive", c.Name)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("found %d resolve commands", seen)
	}
}
