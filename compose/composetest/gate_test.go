// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

// soon is a calendar object with one meeting the account organises, Bo its guest, an hour long
// and starting hours from the system clock, which the daemon on the fakes keeps.
func soon(uid, title string, hours int) string {
	start := time.Now().UTC().Truncate(time.Hour).Add(time.Duration(hours) * time.Hour)
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", "DTSTART:" + start.Format("20060102T150405Z"),
		"DTEND:" + start.Add(time.Hour).Format("20060102T150405Z"), "SUMMARY:" + title,
		"ORGANIZER:mailto:" + imapserver.User, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:" + imapserver.User,
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:bo@example.org",
		"END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

// The owner's send rule holds for meetings through the real gate: under never each meeting
// command is refused before it runs, under drafts it refuses itself; either way the owner is
// asked nothing, no guest is mailed, and the server's calendar stays as it was.
func TestTheSendRulesHoldForMeetingsThroughTheGate(t *testing.T) {
	for _, rule := range []string{"never", "drafts"} {
		t.Run(rule, func(t *testing.T) {
			imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
			for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
				imap.AddFolder(folder[0], folder[1])
			}
			caldav := davserver.StartCalDAV(t, davserver.Options{})
			caldav.StopAutoScheduling()
			work := caldav.AddCalendar("Work", davserver.Calendar{})
			caldav.PutEvent(soon("m", "Board", 3), "m", work)
			d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
				Allow: true, CalDAV: caldav.URL("/").String()})
			d.SetRule(t, "send", rule)

			end := run(t, d, "calendar.events", nil)
			var week struct {
				Events []struct {
					ID string `json:"id"`
				} `json:"events"`
			}
			if err := json.Unmarshal(end.Payload, &week); err != nil || len(week.Events) != 1 {
				t.Fatalf("the week %s: %v", end.Payload, err)
			}
			id := week.Events[0].ID
			before := maps.Clone(caldav.Events(work))

			start := time.Now().UTC().Truncate(time.Hour).Add(5 * time.Hour).Format(time.RFC3339)
			for name, params := range map[string]map[string]string{
				"calendar.create_meeting": {"title": "Review", "start": start, "guests": "cy@example.org"},
				"calendar.update_meeting": {"id": id, "start": start, "invite": "cy@example.org"},
				"calendar.cancel_meeting": {"id": id},
			} {
				if end := run(t, d, name, params); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
					t.Errorf("%s: %+v", name, end)
				}
			}
			d.Flush(t)
			if n := len(d.Alert.Calls()); n != 0 {
				t.Errorf("the owner was asked %d times", n)
			}
			if sent := smtp.Received(); len(sent) != 0 {
				t.Errorf("mailed %+v", sent)
			}
			if after := caldav.Events(work); !maps.Equal(before, after) {
				t.Errorf("the server's calendar went from %v to %v", before, after)
			}
		})
	}
}

// run runs a command through the daemon's gate and is its last event.
func run(t *testing.T, d *composetest.Daemon, name string, params map[string]string) protocol.Event {
	t.Helper()
	end, err := d.Client.Run(context.Background(), protocol.CommandRequest{Command: name, Params: params}, nil)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return end
}

// Deleting a folder takes the mail in it from the server for good: the owner is asked whatever the
// account's delete rule, and a no deletes nothing.
func TestAFolderDeleteAlwaysAsks(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	imap.AddFolder("Old", "")
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: false})
	d.SetRule(t, "delete", "always")
	var folders struct {
		Folders []struct {
			ID   string `json:"id"`
			Path string `json:"path"`
		} `json:"folders"`
	}
	if err := json.Unmarshal(run(t, d, "mail.folders", nil).Payload, &folders); err != nil {
		t.Fatal(err)
	}
	old := ""
	for _, f := range folders.Folders {
		if f.Path == "Old" {
			old = f.ID
		}
	}
	end := run(t, d, "mail.folder_delete", map[string]string{"id": old})
	if n := len(d.Alert.Calls()); n != 1 {
		t.Fatalf("the owner was asked %d times under delete: always", n)
	}
	if end.Type != protocol.TypeError || end.Code != protocol.CodeDeclined {
		t.Fatalf("after a no: %+v", end)
	}
	d.Flush(t)
	if !slices.Contains(imap.Folders(), "Old") {
		t.Fatalf("the folder went from the server: %q", imap.Folders())
	}
}

// A draft is a change, not a send: kept through mail.save_draft while the owner lets agents send
// nothing and without asking them, sent to no one, while mail.write with send stays refused. A
// draft command takes no send.
func TestADraftIsKeptWhileAgentsMaySendNothing(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password, Allow: true})
	d.SetRule(t, "send", "never")
	letter := map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?"}

	end := run(t, d, "mail.save_draft", letter)
	var kept struct {
		Draft string `json:"draft"`
		Sent  bool   `json:"sent"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &kept) != nil || kept.Draft == "" || kept.Sent {
		t.Fatalf("mail.save_draft: %+v", end)
	}
	sending := maps.Clone(letter)
	sending["send"] = protocol.BoolYes
	if end := run(t, d, "mail.write", sending); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
		t.Errorf("mail.write with send: %+v", end)
	}
	if end := run(t, d, "mail.save_draft", sending); end.Type != protocol.TypeError {
		t.Errorf("mail.save_draft with send: %+v", end)
	}
	d.Flush(t)
	if n := len(d.Alert.Calls()); n != 0 {
		t.Errorf("the owner was asked %d times", n)
	}
	if sent := smtp.Received(); len(sent) != 0 {
		t.Errorf("mailed %+v", sent)
	}
	if n := len(imap.Messages("Drafts")); n != 1 {
		t.Errorf("%d drafts on the server", n)
	}
}
