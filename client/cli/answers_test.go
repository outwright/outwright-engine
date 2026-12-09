// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// changing is a daemon whose command of class changes answers a sentence and a payload of ids.
func changing(name string, class protocol.Class, payload string) *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: name, CLIPath: "x", Title: "X", Group: "Mail",
		Class: class, Available: true})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done it.", Payload: json.RawMessage(payload)}
	}
	return f
}

// After a change its sentence alone is shown: no ids, no table of outcomes; --json gives it all.
func TestAChangeSaysItsSentenceAlone(t *testing.T) {
	for name, c := range map[string]struct {
		class   protocol.Class
		payload string
	}{
		"mail.write":      {protocol.ClassSend, `{"draft":"m21793","sent":true}`},
		"mail.move":       {protocol.ClassChange, `{"results":[{"id":"m21794","outcome":"ok"}]}`},
		"contacts.delete": {protocol.ClassDelete, `{"id":"c1362"}`},
		"calendar.delete": {protocol.ClassDelete, `{"id":"e409","occurrence":"20261224T130000Z"}`},
	} {
		_, out, _ := runCLI(t, changing(name, c.class, c.payload), "x")
		if strings.TrimSpace(out) != "Done it." {
			t.Errorf("%s: %q", name, out)
		}
		if _, out, _ = runCLI(t, changing(name, c.class, c.payload), "--json", "x"); !json.Valid([]byte(out)) {
			t.Errorf("%s --json: %q", name, out)
		}
	}
}

// Mail rows say who it is from, what it is about and whose it is: no folder ids, no markup.
func TestMailRowsSayWhoAndWhose(t *testing.T) {
	// Dated today: the mail list shows the last week's mail unless --since says otherwise.
	today := time.Now().UTC().Format(time.RFC3339)
	payload := `{"messages":[{"id":"m1","thread":"t1","account":"acct-7f3e","folder":"f3072","folder_kind":"inbox","folder_name":"INBOX",
	 "date":"` + today + `","from":{"name":"Bo Ek","email":"bo@example.org"},"subject":"Lunch",
	 "preview":"<a href=\"x\">Hi</a>","unread":true,"thread_count":2}]}`
	for _, command := range []string{"mail.list", "mail.thread", "mail.search"} {
		_, out, _ := runCLI(t, accountsAnswering(command, payload), "x")
		if !lineWith(out, "m1", "Bo Ek", "Lunch", "me@example.org") || strings.Contains(out, "f3072") || strings.Contains(out, "<a href") {
			t.Errorf("%s:\n%s", command, out)
		}
	}
	f := answering("mail.unread_count", `{"unread":2244}`)
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Answer: "2244 unread messages.", Payload: json.RawMessage(`{"unread":2244}`)}
	}
	_, out, _ := runCLI(t, f, "x")
	if strings.Count(out, "2244") != 1 {
		t.Errorf("unread said %d times: %q", strings.Count(out, "2244"), out)
	}
}

// A contact is a card: its book by name, its numbers with their labels, its note in its lines,
// no version.
func TestAContactIsACard(t *testing.T) {
	f := accountsAnswering("contacts.get", `{"contact":{"id":"c109","account":"acct-7f3e","book":"b375","name":"Roland Albrecht",
	 "given_name":"Roland","family_name":"Albrecht","display_name":"Roland Albrecht","organization":"QRTech",
	 "emails":[{"value":"roland@example.org","origin":0}],"phones":[{"label":"cell","value":"+46 766","origin":0}],
	 "note":"First\nSecond","version":"0b0c996ca6e35f66"}}`)
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "contacts.books", Class: protocol.ClassRead, Read: true, Available: true})
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "contacts.books" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"books":[{"id":"b375","account":"acct-7f3e","name":"Friends"}]}`)}
		}
		return inner(req)
	}
	_, out, _ := runCLI(t, f, "x")
	if !strings.Contains(out, "Friends") || !lineWith(out, "+46 766", "mobile") || !lineWith(out, "First") || !lineWith(out, "Second") ||
		lineWith(out, "First", "Second") || strings.Contains(out, "0b0c996") || strings.Contains(out, "b375") {
		t.Errorf("card:\n%s", out)
	}
}

// One's own keys and certificates show the fingerprint a person gives to act on them.
func TestOwnKeysShowTheirFingerprint(t *testing.T) {
	_, out, _ := runCLI(t, accountsAnswering("openpgp.keys", `{"own":[{"account":"acct-7f3e","address":"me@example.org","enabled":true,
	 "sign":true,"encrypt":true,"keys":[{"fingerprint":"9777edb28424dd7935829b8c0627e90cf3af3ea4","state":"current","published":"published"}]}]}`), "x")
	if !lineWith(out, "me@example.org", "9777edb28424dd7935829b8c0627e90cf3af3ea4") {
		t.Errorf("keys:\n%s", out)
	}
	_, out, _ = runCLI(t, accountsAnswering("smime.certificates", `{"own":[{"account":"acct-7f3e","address":"me@example.org","on":true,
	 "usable":true,"rank":0,"certificates":[{"fingerprint":"2f4cb843","not_after":"2027-12-31T11:36:00Z","has_key":true}]}]}`), "x")
	if !lineWith(out, "me@example.org", "2f4cb843") || strings.Contains(out, "RANK") {
		t.Errorf("certificates:\n%s", out)
	}
}

// Every reshaped answer is, with --json, the payload as it came.
func TestJSONIsUnchanged(t *testing.T) {
	payload := `{"messages":[{"id":"m1","account":"acct-7f3e","subject":"Lunch"}]}`
	_, out, _ := runCLI(t, accountsAnswering("mail.list", payload), "--json", "x")
	var got, want any
	if json.Unmarshal([]byte(out), &got) != nil || json.Unmarshal([]byte(payload), &want) != nil || !jsonEqual(got, want) {
		t.Errorf("%q", out)
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// daemon jobs lists what is being done now, by the commands a person runs; what has ended is not.
func TestJobsAreWhatRunsNow(t *testing.T) {
	f := presenting()
	f.jobs = []protocol.JobSnapshot{{ID: "j1", Command: "mail.write", State: protocol.JobRunning},
		{ID: "j2", Command: "mail.mark", State: protocol.JobDone}, {ID: "j3", Command: "mail.search", State: protocol.JobWaiting}}
	_, out, _ := runCLI(t, f, "daemon", "jobs")
	if !lineWith(out, "j1", "write") || !lineWith(out, "j3", "search") || strings.Contains(out, "j2") || strings.Contains(out, "mail.write") {
		t.Errorf("jobs:\n%s", out)
	}
}

// The setup's items are said in words, and an address's settings once.
func TestTheSetupsItemsAreWords(t *testing.T) {
	_, out, _ := runCLI(t, answering("setup.items", `{"items":[{"kind":"ownKey","label":"me@example.org (F3AF3EA4)"},
	 {"kind":"addressSettings","label":"me@example.org"},{"kind":"addressSettings","label":"me@example.org"},{"kind":"contactKey","label":"bo@example.org (A52B)"}]}`), "x")
	if strings.Contains(out, "ownKey") || strings.Contains(out, "addressSettings") || strings.Count(out, "me@example.org\n") > 1 {
		t.Errorf("items:\n%s", out)
	}
}

// A refresh's accounts are named by address, with how each stands in words.
func TestARefreshNamesItsAccounts(t *testing.T) {
	_, out, _ := runCLI(t, accountsAnswering("sync.refresh", `{"accounts":[{"id":"acct-7f3e","state":"synced","pending":2}]}`), "x")
	if !lineWith(out, "me@example.org", "synced") || strings.Contains(out, "acct-7f3e") {
		t.Errorf("refresh:\n%s", out)
	}
}

// A change that some messages could not take names each of them and why, in words, after its
// sentence; those it took are not listed.
func TestAChangeNamesWhatFailed(t *testing.T) {
	_, out, _ := runCLI(t, changing("mail.move", protocol.ClassChange,
		`{"results":[{"id":"m1","outcome":"ok"},{"id":"m2","outcome":"failed","code":"no_folder"},{"id":"m3","outcome":"failed","code":"folder_ambiguous"}]}`), "x")
	if !strings.HasPrefix(out, "Done it.") || strings.Contains(out, "m1") || !lineWith(out, "m2", "folder") ||
		!lineWith(out, "m3", "folder") || strings.Contains(out, "no_folder") || strings.Contains(out, "folder_ambiguous") {
		t.Errorf("%q", out)
	}
}
