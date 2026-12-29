// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/client"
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

// run runs a command through the daemon's gate and is its last event.
func run(t *testing.T, d *composetest.Daemon, name string, params map[string]string) protocol.Event {
	t.Helper()
	end, err := d.Client.Run(context.Background(), protocol.CommandRequest{Command: name, Params: params}, nil)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return end
}

// setting is a setting's value in the snapshot the owner's settings show.
func setting(t *testing.T, d *composetest.Daemon, key string) string {
	t.Helper()
	resp, err := d.Client.Settings(context.Background(), protocol.SettingsRequest{Operation: protocol.SettingsGet})
	if err != nil {
		t.Fatal(err)
	}
	var snap struct {
		Fields []struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(resp.Snapshot, &snap); err != nil {
		t.Fatal(err)
	}
	for _, f := range snap.Fields {
		if f.Key == key {
			return string(f.Value)
		}
	}
	t.Fatalf("no setting %s", key)
	return ""
}

// ids is the ids of a list's items under key.
func ids(t *testing.T, end protocol.Event, key string) map[string]string {
	t.Helper()
	var raw map[string][]map[string]any
	if err := json.Unmarshal(end.Payload, &raw); err != nil {
		t.Fatalf("%s: %v", end.Payload, err)
	}
	out := map[string]string{}
	for _, item := range raw[key] {
		id, _ := item["id"].(string)
		name, _ := item["name"].(string)
		if name == "" {
			name, _ = item["path"].(string)
		}
		if name == "" {
			name, _ = item["title"].(string)
		}
		out[name] = id
	}
	return out
}

// The daemon on the fakes as the different callers meet it: the owner's app, an agent, the command
// line, a client of another name. What each is refused, asked about or given is the gate's, put
// to the real daemon.
func TestTheDaemonsCallers(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}, {"Old", ""}} {
		imap.AddFolder(folder[0], folder[1])
	}
	caldav := davserver.StartCalDAV(t, davserver.Options{})
	caldav.StopAutoScheduling()
	work := caldav.AddCalendar("Work", davserver.Calendar{})
	caldav.AddCalendar("Home", davserver.Calendar{})
	caldav.PutEvent(soon("m", "Board", 3), "m", work)
	carddav := davserver.StartCardDAV(t, davserver.Options{})
	carddav.AddBook("Contacts", false)
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: true, CalDAV: caldav.URL("/").String(), CardDAV: carddav.URL("/").String(), DefaultSignature: true})
	d.Flush(t)
	account := string(d.Account.ID)
	asked := func() int { return len(d.Alert.Calls()) }
	// declineNext has the owner say no to the next confirms, one each.
	declineNext := func(n int) {
		d.Alert.Answers = slices.Repeat([]bool{false}, n)
	}
	reset := func() {
		d.SetRule(t, "send", "ask")
		d.SetRule(t, "delete", "ask")
	}

	if !t.Run("configure asks the owner for every setting, takes a plain or quoted text, says what it lacks, and never reaches the gate", func(t *testing.T) {
		d.SetRule(t, "send", "always")
		d.SetRule(t, "delete", "always")
		defer reset()
		signature := setting(t, d, "default_signature")
		defer run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": signature})
		before := setting(t, d, "default_account")
		start := asked()
		declineNext(1)
		run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_account", "value": account})
		if n := asked() - start; n != 1 || setting(t, d, "default_account") != before {
			t.Errorf("a no: asked %d times, default_account now %s", n, setting(t, d, "default_account"))
		}
		run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_account", "value": account})
		if got := setting(t, d, "default_account"); got != `"`+account+`"` {
			t.Errorf("a yes: default_account %s", got)
		}
		start = asked()
		ruleBefore := setting(t, d, "gate."+account+".send")
		for _, key := range []string{"gate." + account + ".send", "Gate." + account + ".send", " gate." + account + ".send", "GATE." + account + ".delete"} {
			end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": key, "value": `"always"`})
			if end.Type != protocol.TypeError || end.Param != "key" {
				t.Errorf("%q: %+v", key, end)
			}
		}
		for _, params := range []map[string]string{{"kind": "setting", "value": "x"}, {"kind": "default_calendar"}, {"kind": "subscription", "calendar": "c1"},
			{"kind": "setting", "key": "default_account", "value": "no-such-account"}} {
			if end := run(t, d, "configure.change", params); end.Type != protocol.TypeError {
				t.Errorf("%v: %+v", params, end)
			}
		}
		if n := asked() - start; n != 0 {
			t.Errorf("asked %d times about what is refused before the owner is asked", n)
		}
		if got := setting(t, d, "gate."+account+".send"); got != ruleBefore {
			t.Errorf("the send rule went from %s to %s", ruleBefore, got)
		}
		for value, want := range map[string]string{"Best, Göran": `"Best, Göran"`, "123": `"123"`, `"Best regards"`: `"Best regards"`} {
			if end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": value}); end.Type != protocol.TypeResult {
				t.Fatalf("%q: %+v", value, end)
			}
			if got := setting(t, d, "default_signature"); got != want {
				t.Errorf("default_signature of %q is %s, want %s", value, got, want)
			}
		}
		start = asked()
		declineNext(1)
		run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": strings.Repeat("Best regards. ", 200)})
		calls := d.Alert.Calls()[start:]
		if len(calls) != 1 || len(calls[0].Text) > 600 || !strings.Contains(calls[0].Text, "default_signature") {
			t.Errorf("a long value was asked as %+v", calls)
		}
		// The default calendar is chosen through configure, asked of the owner.
		home := ids(t, run(t, d, "calendar.list", nil), "calendars")["Home"]
		if home == "" {
			t.Fatal("no Home calendar")
		}
		start = asked()
		if end := run(t, d, "configure.change", map[string]string{"kind": "default_calendar", "calendar": home}); end.Type != protocol.TypeResult || asked()-start != 1 {
			t.Fatalf("default_calendar: %+v, asked %d times", end, asked()-start)
		}
		var list struct {
			Calendars []struct {
				ID      string `json:"id"`
				Default bool   `json:"default"`
			} `json:"calendars"`
		}
		if json.Unmarshal(run(t, d, "calendar.list", nil).Payload, &list) != nil {
			t.Fatal("no calendars")
		}
		for _, c := range list.Calendars {
			if c.Default != (c.ID == home) {
				t.Errorf("%s default %v", c.ID, c.Default)
			}
		}
		// Turning the calendars off while changes are not on the server: the setting's own question after the gate's.
		d.Flush(t)
		startAt := time.Now().UTC().Truncate(time.Hour).Add(5 * time.Hour).Format(time.RFC3339)
		if end := run(t, d, "calendar.create", map[string]string{"title": "Lunch", "start": startAt}); end.Type != protocol.TypeResult {
			t.Fatalf("%+v", end)
		}
		start = asked()
		d.Alert.Answers = []bool{true, false}
		if end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "caldav." + account, "value": "false"}); end.Type != protocol.TypeError {
			t.Errorf("a no to losing the changes: %+v", end)
		}
		if n := asked() - start; n != 2 || setting(t, d, "caldav."+account) != "true" {
			t.Errorf("asked %d times, caldav %s", n, setting(t, d, "caldav."+account))
		}
		d.Flush(t)
	}) {
		return
	}

	if !t.Run("the app's own commands are refused to every other client, a refresh runs for the command line, sending again and dropping unsent work are the owner's", func(t *testing.T) {
		var fetched atomic.Int32
		feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fetched.Add(1)
			_, _ = w.Write([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n"))
		}))
		t.Cleanup(feed.Close)
		start := asked()
		for name, params := range map[string]map[string]string{
			"subscriptions.preview": {"address": feed.URL + "/calendar.ics"}, "sync.zone_changed": {"zone": "Asia/Tokyo"},
			"sync.day_changed": nil, "sync.network_changed": nil, "sync.reminders_again": nil,
			"accounts.dav_lookup": {"account": account}, "accounts.discover": {"email": "anna@example.org"},
			"mail.new_notices": {"account": account}, "calendar.find": {"account": account, "href": "/calendars/work/"},
			"push.status": nil, "mail.folder_refusal_dismiss": {"id": "r1"}, "mail.forget_found": {"ids": "m1"},
			"accounts.software": {"account": account},
		} {
			if end := run(t, d, name, params); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
				t.Errorf("%s on another client: %+v", name, end)
			}
		}
		if n := fetched.Load(); n != 0 || asked() != start {
			t.Fatalf("the calendar's address was fetched %d times, the owner asked %d", n, asked()-start)
		}
		if end := run(t, d, "sync.refresh", nil); end.Type != protocol.TypeResult {
			t.Errorf("sync.refresh on another client: %+v", end)
		}
		for name, params := range map[string]map[string]string{
			"calendar.retry_reply": {"id": "e999"}, "calendar.remove_cancelled": {"id": "e999"}, "calendar.discard_failed": {"id": "e999"},
			"contacts.discard_failed": {"id": "c999"}, "mail.pending_discard": {"id": "p999"},
		} {
			before := asked()
			declineNext(1)
			if end := run(t, d, name, params); end.Type != protocol.TypeError || end.Code != protocol.CodeDeclined || asked()-before != 1 {
				t.Errorf("%s after the owner's no: %+v, asked %d", name, end, asked()-before)
			}
		}
	}) {
		return
	}

	if !t.Run("the send rules hold for meetings through the gate; a folder delete always asks and the owner's own connection chooses; a draft is kept while agents may send nothing", func(t *testing.T) {
		defer reset()
		var week struct {
			Events []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"events"`
		}
		if err := json.Unmarshal(run(t, d, "calendar.events", nil).Payload, &week); err != nil {
			t.Fatal(err)
		}
		board := ""
		for _, e := range week.Events {
			if e.Title == "Board" {
				board = e.ID
			}
		}
		if board == "" {
			t.Fatalf("no Board meeting in %+v", week)
		}
		d.Flush(t)
		before := maps.Clone(caldav.Events(work))
		startAt := time.Now().UTC().Truncate(time.Hour).Add(6 * time.Hour).Format(time.RFC3339)
		for _, rule := range []string{"never", "drafts"} {
			d.SetRule(t, "send", rule)
			start, mailed := asked(), len(smtp.Received())
			for name, params := range map[string]map[string]string{
				"calendar.create_meeting": {"title": "Review", "start": startAt, "guests": "cy@example.org"},
				"calendar.update_meeting": {"id": board, "start": startAt, "invite": "cy@example.org"},
				"calendar.cancel_meeting": {"id": board},
			} {
				if end := run(t, d, name, params); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
					t.Errorf("%s under %s: %+v", name, rule, end)
				}
			}
			d.Flush(t)
			if n := asked() - start; n != 0 || len(smtp.Received()) != mailed || !maps.Equal(before, caldav.Events(work)) {
				t.Errorf("under %s: asked %d, mailed %d, the calendar changed %v", rule, n, len(smtp.Received())-mailed, !maps.Equal(before, caldav.Events(work)))
			}
		}
		// A draft is a change, not a send: kept while agents may send nothing, and a send stays refused.
		d.SetRule(t, "send", "never")
		letter := map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?"}
		var kept struct {
			Draft string `json:"draft"`
			Sent  bool   `json:"sent"`
		}
		start := asked()
		if end := run(t, d, "mail.save_draft", letter); end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &kept) != nil || kept.Draft == "" || kept.Sent {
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
		if asked() != start || len(imap.Messages("Drafts")) != 1 {
			t.Errorf("asked %d times, %d drafts on the server", asked()-start, len(imap.Messages("Drafts")))
		}
		// A folder delete asks whatever the rule, a no deletes nothing, and the owner's own pipe is never asked.
		d.SetRule(t, "delete", "always")
		old := ids(t, run(t, d, "mail.folders", nil), "folders")["Old"]
		start = asked()
		declineNext(1)
		end := run(t, d, "mail.folder_delete", map[string]string{"id": old})
		if asked()-start != 1 || end.Code != protocol.CodeDeclined {
			t.Fatalf("a folder delete under delete: always asked %d times: %+v", asked()-start, end)
		}
		d.Flush(t)
		if !slices.Contains(imap.Folders(), "Old") {
			t.Fatalf("the folder went from the server: %q", imap.Folders())
		}
		req := protocol.CommandRequest{Command: "mail.folder_delete", Params: map[string]string{"id": old}}
		owner := d.Owner(t)
		start = asked()
		if end, err := owner.Run(context.Background(), req, nil); err != nil || end.Code != protocol.CodeOwnerChoice || len(end.Payload) == 0 || end.Msg == "" {
			t.Fatalf("the owner's first call: %+v %v", end, err)
		}
		if end, err := owner.RunChosen(context.Background(), req, nil); err != nil || end.Type != protocol.TypeResult {
			t.Fatalf("chosen: %+v %v", end, err)
		}
		d.Flush(t)
		if asked() != start || slices.Contains(imap.Folders(), "Old") {
			t.Fatalf("the alert was asked %d times, the folder is still there: %v", asked()-start, slices.Contains(imap.Folders(), "Old"))
		}
	}) {
		return
	}

	if !t.Run("keeping the server's version of a conflict is a delete, keeping the owner's is not, and the catalog marks neither destructive", func(t *testing.T) {
		defer reset()
		d.Flush(t)
		d.SetRule(t, "delete", "never")
		startAt := time.Now().UTC().Truncate(time.Hour).Add(7 * time.Hour).Format(time.RFC3339)
		var event struct {
			Event struct {
				ID string `json:"id"`
			} `json:"event"`
		}
		if end := run(t, d, "calendar.create", map[string]string{"title": "Dinner", "start": startAt}); json.Unmarshal(end.Payload, &event) != nil || event.Event.ID == "" {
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
	}) {
		return
	}

	if !t.Run("an agent's and a person's mail carry their signatures, the client's name grants nothing, and stopping a queued send is gated by its account's rule", func(t *testing.T) {
		defer reset()
		d.SetRule(t, "send", "always")
		sendAs := func(name string) protocol.Event {
			var opts []client.Option
			if name != "" {
				opts = append(opts, client.WithClientName(name))
			}
			c, err := client.Dial(context.Background(), d.Home, append(opts, client.NoStart())...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			end, err := c.Run(context.Background(), protocol.CommandRequest{Command: "mail.write",
				Params: map[string]string{"to": "bo@example.org", "subject": "Hi", "text": "Hej", "send": "yes"}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return end
		}
		for name, want := range map[string]string{protocol.ClientMCP: "Sent from Outwright for agents on macOS", "": "Sent from Outwright for macOS"} {
			before := len(smtp.Received())
			if end := sendAs(name); end.Type != protocol.TypeResult {
				t.Fatalf("%q: %+v", name, end)
			}
			d.Flush(t)
			sent := smtp.Received()
			if len(sent) != before+1 || !bytes.Contains(sent[before].Data, []byte(want)) {
				t.Errorf("%q: sent %d, want %q", name, len(sent)-before, want)
			}
		}
		d.SetRule(t, "send", "ask")
		before, start := len(smtp.Received()), asked()
		declineNext(1)
		if end := sendAs(protocol.ClientMCP); asked()-start != 1 || end.Code != protocol.CodeDeclined {
			t.Fatalf("asked %d times, end %+v", asked()-start, end)
		}
		d.Flush(t)
		if len(smtp.Received()) != before {
			t.Fatalf("sent %d after a no", len(smtp.Received())-before)
		}
		// A queued send waits for its delay; discarding it is the delete rule of the account it is from.
		d.SetRule(t, "send", "always")
		if end := run(t, d, "mail.write", map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "send": protocol.BoolYes}); end.Type != protocol.TypeResult {
			t.Fatalf("mail.write: %+v", end)
		}
		var pending struct {
			Pending []struct {
				ID   string `json:"id"`
				Kind string `json:"kind"`
			} `json:"pending"`
		}
		end := run(t, d, "mail.pending", nil)
		if json.Unmarshal(end.Payload, &pending) != nil {
			t.Fatalf("mail.pending: %+v", end)
		}
		id := ""
		for _, p := range pending.Pending {
			if p.Kind == "send" {
				id = p.ID
			}
		}
		if id == "" {
			t.Fatalf("no send waiting: %s", end.Payload)
		}
		d.SetRule(t, "delete", "never")
		before = len(smtp.Received())
		if end := run(t, d, "mail.pending_discard", map[string]string{"id": id}); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
			t.Errorf("mail.pending_discard: %+v", end)
		}
		d.Flush(t)
		if len(smtp.Received()) != before+1 {
			t.Errorf("mailed %d, want the send to go", len(smtp.Received())-before)
		}
	}) {
		return
	}
}
