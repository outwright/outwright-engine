// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

// configured is a daemon on the fakes with one account and its calendars, the owner answering yes
// unless allow is false.
func configured(t *testing.T, allow bool) *composetest.Daemon {
	t.Helper()
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	caldav := davserver.StartCalDAV(t, davserver.Options{})
	caldav.AddCalendar("Work", davserver.Calendar{})
	caldav.AddCalendar("Home", davserver.Calendar{})
	return composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: allow, CalDAV: caldav.URL("/").String()})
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

func accountID(t *testing.T, d *composetest.Daemon) string {
	t.Helper()
	var list struct {
		Accounts []struct {
			ID string `json:"id"`
		} `json:"accounts"`
	}
	if end := run(t, d, "accounts.list", nil); json.Unmarshal(end.Payload, &list) != nil || len(list.Accounts) != 1 {
		t.Fatalf("accounts %+v", end)
	}
	return list.Accounts[0].ID
}

// A setting an agent changes is asked of the owner first, even one the owner's own settings
// change without asking, and even while the owner lets agents send and delete without asking;
// a yes changes it, a no changes nothing.
func TestConfigureAsksForEverySetting(t *testing.T) {
	for _, allow := range []bool{true, false} {
		d := configured(t, allow)
		d.SetRule(t, "send", "always")
		d.SetRule(t, "delete", "always")
		id := accountID(t, d)
		before := setting(t, d, "default_account")
		end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_account", "value": id})
		if n := len(d.Alert.Calls()); n != 1 {
			t.Errorf("allow %v: asked %d times", allow, n)
		}
		want := `"` + id + `"`
		if !allow {
			want = before
		}
		if got := setting(t, d, "default_account"); got != want {
			t.Errorf("allow %v: default_account %s, want %s (%+v)", allow, got, want, end)
		}
	}
}

// What agents may do is never changed through configure, however its key is written: refused
// before the owner is asked, the rule as it was.
func TestConfigureNeverReachesTheGate(t *testing.T) {
	d := configured(t, true)
	id := accountID(t, d)
	for _, key := range []string{"gate." + id + ".send", "Gate." + id + ".send", " gate." + id + ".send", "GATE." + id + ".delete"} {
		end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": key, "value": `"always"`})
		if end.Type != protocol.TypeError || end.Param != "key" {
			t.Errorf("%q: %+v", key, end)
		}
	}
	if n := len(d.Alert.Calls()); n != 0 {
		t.Errorf("asked %d times", n)
	}
	if got := setting(t, d, "gate."+id+".send"); got != `"ask"` {
		t.Errorf("the send rule is %s", got)
	}
}

// A value an agent gives as plain text is taken as a text, and JSON as JSON.
func TestConfigureTakesAPlainTextValue(t *testing.T) {
	d := configured(t, true)
	end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": "Best, Göran"})
	if end.Type != protocol.TypeResult {
		t.Fatalf("%+v", end)
	}
	if got := setting(t, d, "default_signature"); got != `"Best, Göran"` {
		t.Errorf("default_signature %s", got)
	}
}

// The default calendar is chosen through configure, asked of the owner.
func TestConfigureChoosesTheDefaultCalendar(t *testing.T) {
	d := configured(t, true)
	d.Flush(t)
	var list struct {
		Calendars []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Default bool   `json:"default"`
		} `json:"calendars"`
	}
	if end := run(t, d, "calendar.list", nil); json.Unmarshal(end.Payload, &list) != nil {
		t.Fatalf("%+v", end)
	}
	home := ""
	for _, c := range list.Calendars {
		if c.Name == "Home" {
			home = c.ID
		}
	}
	if home == "" {
		t.Fatalf("calendars %+v", list.Calendars)
	}
	if end := run(t, d, "configure.change", map[string]string{"kind": "default_calendar", "calendar": home}); end.Type != protocol.TypeResult {
		t.Fatalf("%+v", end)
	}
	if n := len(d.Alert.Calls()); n != 1 {
		t.Errorf("asked %d times", n)
	}
	if end := run(t, d, "calendar.list", nil); json.Unmarshal(end.Payload, &list) != nil {
		t.Fatalf("%+v", end)
	}
	for _, c := range list.Calendars {
		if c.Default != (c.ID == home) {
			t.Errorf("%s default %v", c.Name, c.Default)
		}
	}
}

// A kind configure does not know, or a part of one missing, is said, and nothing is asked.
func TestConfigureSaysWhatItLacks(t *testing.T) {
	d := configured(t, true)
	for _, params := range []map[string]string{
		{"kind": "setting", "value": "x"},
		{"kind": "default_calendar"},
		{"kind": "subscription", "calendar": "c1"},
	} {
		if end := run(t, d, "configure.change", params); end.Type != protocol.TypeError {
			t.Errorf("%v: %+v", params, end)
		}
	}
	if n := len(d.Alert.Calls()); n != 0 {
		t.Errorf("asked %d times", n)
	}
}

// A text setting takes what is given as text, even text that reads as JSON; a value the setting
// does not take is refused before the owner is asked.
func TestConfigureChecksTheValueBeforeAsking(t *testing.T) {
	d := configured(t, true)
	if end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": "123"}); end.Type != protocol.TypeResult {
		t.Fatalf("%+v", end)
	}
	if got := setting(t, d, "default_signature"); got != `"123"` {
		t.Errorf("default_signature %s", got)
	}
	asked := len(d.Alert.Calls())
	if end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_account", "value": "no-such-account"}); end.Type != protocol.TypeError {
		t.Errorf("%+v", end)
	}
	if n := len(d.Alert.Calls()); n != asked {
		t.Errorf("asked about a value the setting does not take")
	}
}

// The owner is asked about a long value without all of it: the question stays readable.
func TestConfigureAsksAboutALongValueShortened(t *testing.T) {
	d := configured(t, false)
	long := strings.Repeat("Best regards. ", 200)
	run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": long})
	calls := d.Alert.Calls()
	if len(calls) != 1 || len(calls[0].Text) > 600 || !strings.Contains(calls[0].Text, "default_signature") {
		t.Errorf("asked %+v", calls)
	}
}

// A text given as a JSON string, as an agent reading "JSON" may give it, is that text, not
// the text with its quotes.
func TestConfigureTakesAQuotedTextAsTheText(t *testing.T) {
	d := configured(t, true)
	if end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "default_signature", "value": `"Best regards"`}); end.Type != protocol.TypeResult {
		t.Fatalf("%+v", end)
	}
	if got := setting(t, d, "default_signature"); got != `"Best regards"` {
		t.Errorf("default_signature %s", got)
	}
}

// An agent turning the account's calendars off while changes are not on the server yet: the owner
// is asked the setting's own question about losing them after the gate's, and a no to it changes
// nothing.
func TestConfigureAsksTheSettingsQuestion(t *testing.T) {
	d := configured(t, true)
	d.Flush(t)
	id := accountID(t, d)
	start := time.Now().UTC().Truncate(time.Hour).Add(5 * time.Hour).Format(time.RFC3339)
	if end := run(t, d, "calendar.create", map[string]string{"title": "Lunch", "start": start}); end.Type != protocol.TypeResult {
		t.Fatalf("%+v", end)
	}
	asked := len(d.Alert.Calls())
	d.Alert.Answers = []bool{true, false}
	end := run(t, d, "configure.change", map[string]string{"kind": "setting", "key": "caldav." + id, "value": "false"})
	if end.Type != protocol.TypeError {
		t.Errorf("a no to losing the changes: %+v", end)
	}
	if n := len(d.Alert.Calls()) - asked; n != 2 {
		t.Errorf("asked %d times, want the gate's question and the setting's", n)
	}
	if got := setting(t, d, "caldav."+id); got != "true" {
		t.Errorf("caldav %s", got)
	}
}
