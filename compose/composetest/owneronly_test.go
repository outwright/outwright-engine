// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

func daemonWithDAV(t *testing.T, allow bool) *composetest.Daemon {
	t.Helper()
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	caldav := davserver.StartCalDAV(t, davserver.Options{})
	caldav.AddCalendar("Work", davserver.Calendar{})
	return composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: allow, CalDAV: caldav.URL("/").String()})
}

// The app's own commands are refused to every other client (the MCP server, the CLI, any program
// on the socket) before they do anything: a calendar address is not fetched, the zone not
// changed, the owner's notices and refusals not taken, no server looked for.
func TestTheAppsOwnCommandsAreRefusedToEveryOtherClient(t *testing.T) {
	var fetched atomic.Int32
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched.Add(1)
		_, _ = w.Write([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n"))
	}))
	t.Cleanup(feed.Close)
	d := daemonWithDAV(t, true)
	account := string(d.Account.ID)
	for name, params := range map[string]map[string]string{
		"subscriptions.preview":       {"address": feed.URL + "/calendar.ics"},
		"sync.zone_changed":           {"zone": "Asia/Tokyo"},
		"sync.day_changed":            nil,
		"sync.network_changed":        nil,
		"sync.reminders_again":        nil,
		"accounts.dav_lookup":         {"account": account},
		"accounts.discover":           {"email": "anna@example.org"},
		"mail.new_notices":            {"account": account},
		"calendar.find":               {"account": account, "href": "/calendars/work/"},
		"push.status":                 nil,
		"mail.folder_refusal_dismiss": {"id": "r1"},
		"mail.forget_found":           {"ids": "m1"},
		"accounts.software":           {"account": account},
	} {
		if end := run(t, d, name, params); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
			t.Errorf("%s on another client: %+v", name, end)
		}
	}
	if n := fetched.Load(); n != 0 {
		t.Fatalf("the calendar's address was fetched %d times", n)
	}
	if n := len(d.Alert.Calls()); n != 0 {
		t.Fatalf("the owner was asked %d times", n)
	}
}

// Checking the servers now is the command line's too: any client may ask for it.
func TestARefreshRunsForTheCommandLine(t *testing.T) {
	d := daemonWithDAV(t, true)
	if end := run(t, d, "sync.refresh", nil); end.Type != protocol.TypeResult {
		t.Errorf("sync.refresh on another client: %+v", end)
	}
}

// Sending a reply again sends mail, and dropping a send waiting in the queue, a refused change or
// a cancelled meeting drops the owner's unsent work: an agent does neither without the owner's yes.
func TestSendingAgainAndDroppingUnsentWorkAskTheOwner(t *testing.T) {
	d := daemonWithDAV(t, false)
	for name, params := range map[string]map[string]string{
		"calendar.retry_reply":      {"id": "e999"},
		"calendar.remove_cancelled": {"id": "e999"},
		"calendar.discard_failed":   {"id": "e999"},
		"contacts.discard_failed":   {"id": "c999"},
		"mail.pending_discard":      {"id": "p999"},
	} {
		asked := len(d.Alert.Calls())
		end := run(t, d, name, params)
		if end.Type != protocol.TypeError || end.Code != protocol.CodeDeclined {
			t.Errorf("%s after the owner's no: %+v", name, end)
		}
		if n := len(d.Alert.Calls()) - asked; n != 1 {
			t.Errorf("%s asked the owner %d times", name, n)
		}
	}
}
