// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// withAttachments is the fake's mail.write with a list of files.
func withAttachments(f *fakeConn) *fakeConn {
	for i, c := range f.catalog.Commands {
		if c.Name == "mail.write" {
			c.Params = append(c.Params, protocol.Param{Name: "attachments", Kind: protocol.KindObjects, Fields: []protocol.Param{
				{Name: "name", Kind: protocol.KindString, Required: true}, {Name: "type", Kind: protocol.KindString},
				{Name: "data", Kind: protocol.KindData, Required: true}}})
			f.catalog.Commands[i] = c
		}
	}
	return f
}

// The CLI reads the owner's files itself and sends their bytes, never their paths: a path alone
// names the file by its base name and type, and name=, type= and file= say each.
func TestAttachmentsAreReadHereAndSentAsData(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.txt")
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(report, []byte("figures"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte{0, 1, 2}, 0o600); err != nil {
		t.Fatal(err)
	}
	f := withAttachments(newFake())
	code, _, errOut := runCLI(t, f, "mail", "write", "--to", "a@example.org", "--attachments", report,
		"--attachments=name=data.bin,type=application/x-test,file="+other)
	if code != 0 || len(f.sent) != 1 {
		t.Fatalf("exit %d, %q", code, errOut)
	}
	sent := f.sent[0].Params["attachments"]
	if strings.Contains(sent, dir) {
		t.Errorf("a path reached the daemon: %s", sent)
	}
	var got []map[string]string
	if err := json.Unmarshal([]byte(sent), &got); err != nil || len(got) != 2 {
		t.Fatalf("%v: %s", err, sent)
	}
	if got[0]["name"] != "report.txt" || !strings.HasPrefix(got[0]["type"], "text/plain") || got[0]["data"] != base64.StdEncoding.EncodeToString([]byte("figures")) {
		t.Errorf("the first: %v", got[0])
	}
	if got[1]["name"] != "data.bin" || got[1]["type"] != "application/x-test" || got[1]["data"] != "AAEC" {
		t.Errorf("the second: %v", got[1])
	}
}

// A file that can't be read is a usage error, and nothing is sent.
func TestAnAttachmentThatCannotBeReadIsUsage(t *testing.T) {
	f := withAttachments(newFake())
	for _, value := range []string{filepath.Join(t.TempDir(), "gone.txt"), "name=x.bin,nope=1", "name=x.bin"} {
		if code, _, _ := runCLI(t, f, "mail", "write", "--to", "a@example.org", "--attachments", value); code != 2 {
			t.Errorf("%q: exit %d", value, code)
		}
	}
	if len(f.sent) != 0 {
		t.Errorf("sent %v", f.sent)
	}
}

// answering is the fake answering every command with this payload.
func answering(name, payload string) *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: name, CLIPath: "x", Title: "X", Group: "Mail",
		Class: protocol.ClassRead, Read: true, Available: true})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "2 messages.", Payload: json.RawMessage(payload)}
	}
	return f
}

// lineWith is the line of the output holding every one of the words.
func lineWith(out string, words ...string) bool {
	for _, line := range strings.Split(out, "\n") {
		all := true
		for _, w := range words {
			all = all && strings.Contains(line, w)
		}
		if all {
			return true
		}
	}
	return false
}

const searchPayload = `{"messages":[
 {"id":"m1","thread":"t1","account":"a1","folder":"f1","date":"2026-11-18T09:00:00Z","from":{"name":"Bo Ek","email":"bo@example.org"},"to":[],"subject":"Quarterly figures","preview":"The figures","unread":true,"flagged":false,"has_attachments":true},
 {"id":"m2","thread":"t2","account":"a1","folder":"f1","date":"2026-11-17T09:00:00Z","from":{"email":"cy@example.org"},"to":[],"subject":"Lunch\u001b[31m\nnow","preview":"Noon?","unread":false,"flagged":true,"has_attachments":false}]}`

// Search rows are columns, a row a line, and a terminal escape in someone else's text never
// reaches the terminal.
func TestSearchRowsAreColumns(t *testing.T) {
	code, out, _ := runCLI(t, answering("mail.search", searchPayload), "x")
	if code != 0 || !lineWith(out, "m1", "Bo Ek", "Quarterly figures") || !lineWith(out, "m2", "cy@example.org", "Lunch") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "{") {
		t.Fatalf("not columns, or an escape got through:\n%q", out)
	}
}

func TestFoldersAndAccountsAreColumns(t *testing.T) {
	_, out, _ := runCLI(t, answering("mail.folders", `{"folders":[{"id":"f1","account":"a1","name":"Inbox","kind":"inbox","unread":3}]}`), "x")
	if !lineWith(out, "f1", "Inbox", "inbox", "3") {
		t.Errorf("folders:\n%s", out)
	}
	_, out, _ = runCLI(t, answering("accounts.list", `{"accounts":[{"id":"a1","name":"Göran","address":"j@example.org","provider":"own","sync":{"state":"idle","pending":2}}]}`), "x")
	if !lineWith(out, "1", "Göran", "j@example.org", "idle") {
		t.Errorf("accounts:\n%s", out)
	}
}

// A message is its headers and then its text.
func TestAMessageIsHeadersAndText(t *testing.T) {
	payload := `{"messages":[{"id":"m1","thread":"t1","account":"a1","folder":"f1","date":"2026-11-18T09:00:00Z",
	 "from":{"name":"Bo Ek","email":"bo@example.org"},"to":[{"email":"j@example.org"}],"cc":[],"reply_to":[],
	 "subject":"Quarterly figures","unread":false,"flagged":false,"text":"Hello,\nthe figures.\n",
	 "attachments":[{"index":0,"name":"q.pdf","type":"application/pdf","size":2048}]}]}`
	_, out, _ := runCLI(t, answering("mail.read", payload), "x")
	from, subject, body := strings.Index(out, "Bo Ek <bo@example.org>"), strings.Index(out, "Quarterly figures"), strings.Index(out, "the figures.")
	if from < 0 || subject < 0 || body < from || body < subject || !lineWith(out, "1", "q.pdf") || lineWith(out, "0", "q.pdf") || strings.Contains(out, `"text"`) {
		t.Fatalf("not headers and text:\n%s", out)
	}
}

// --json prints the payload as it came, whatever the command.
func TestJSONIsThePayloadForListsToo(t *testing.T) {
	_, out, _ := runCLI(t, answering("mail.search", searchPayload), "--json", "x")
	var p struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil || len(p.Messages) != 2 {
		t.Fatalf("%v:\n%s", err, out)
	}
}

// Events and contacts are columns, and a terminal escape in someone else's text never reaches the
// terminal. An occurrence of a series has its token on its line, to address it by.
func TestEventsAndContactsAreColumns(t *testing.T) {
	_, out, _ := runCLI(t, answering("calendar.events", `{"events":[
	 {"id":"e1","calendar":"k1","start":"2026-11-20T09:00:00Z","end":"2026-11-20T10:00:00Z","title":"Planning\u001b[31m","place":"Room 4","status":"confirmed","show_as":"busy"},
	 {"id":"e2","calendar":"k1","start":"2026-11-21","end":"2026-11-21","all_day":true,"title":"Conference","status":"confirmed","show_as":"busy","invitation":true,"response":"needsAction"}]}`), "x")
	if !lineWith(out, "e1", "Planning", "Room 4") || !lineWith(out, "e2", "2026-11-21", "Conference") || strings.Contains(out, "needsAction") ||
		strings.Contains(out, "\x1b") || strings.Contains(out, "{") {
		t.Errorf("events:\n%q", out)
	}
	_, out, _ = runCLI(t, answering("calendar.events", `{"events":[
	 {"id":"e3","occurrence":"20261127T090000Z","calendar":"k1","start":"2026-11-27T09:00:00Z","end":"2026-11-27T10:00:00Z","title":"Standup","status":"confirmed","show_as":"busy"}]}`), "x")
	if !lineWith(out, "e3", "20261127T090000Z", "Standup") {
		t.Errorf("an occurrence's token is not on its line:\n%s", out)
	}
	_, out, _ = runCLI(t, answering("contacts.search", `{"contacts":[{"id":"c1","account":"a1","book":"b1","name":"Bo Berg",
	 "organization":"Berg & Co","emails":[{"value":"bo@example.org"}],"phones":[{"label":"cell","value":"+46 70 1"}]}]}`), "x")
	if !lineWith(out, "c1", "Bo Berg", "bo@example.org", "+46 70 1") || strings.Contains(out, "{") {
		t.Errorf("contacts:\n%s", out)
	}
	_, out, _ = runCLI(t, answering("calendar.list", `{"calendars":[{"id":"k1","account":"a1","name":"Work","color":"#2F6FDB","read_only":true}]}`), "x")
	if !lineWith(out, "k1", "Work", "read-only") || strings.Contains(out, "{") {
		t.Errorf("calendars:\n%s", out)
	}
}

// Someone else's text cannot forge a line or turn itself around: line and paragraph separators
// and direction marks go, as the gate's alert removes them.
func TestSomeoneElsesTextLosesSeparatorsAndDirectionMarks(t *testing.T) {
	for _, r := range []rune{0x2028, 0x2029, 0x200e, 0x200f, 0x202e, 0x2066} {
		in := "a" + string(r) + "b"
		if got := oneLine(in); got != "a b" {
			t.Errorf("oneLine U+%04X: %q", r, got)
		}
		if got := textBlock(in); got != "ab" {
			t.Errorf("textBlock U+%04X: %q", r, got)
		}
	}
}

// Without --json no answer is shown as JSON, whatever its payload: its values are shown as lines
// and columns, someone else's text on one line; with --json the payload alone is.
func TestNoAnswerIsJSONWithoutTheFlag(t *testing.T) {
	payload := `{"account":"a1","state":"retired","published":true,"not_after":"2027-01-01T10:00:00Z",` +
		`"keys":[{"fingerprint":"AB12","use":"sign"},{"fingerprint":"CD34","use":"encrypt"}],` +
		`"addresses":["me@example.org","me@example.net"],"owner":{"name":"Ann\u001b[2J\nEvil"}}`
	f := newFake()
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(payload)}
	}
	code, out, _ := runCLI(t, f, "about")
	if code != exitDone || json.Valid([]byte(strings.TrimSpace(out))) || strings.ContainsAny(out, "{}\x1b") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	for _, value := range []string{"a1", "retired", "AB12", "CD34", "encrypt", "me@example.net", "Ann"} {
		if !strings.Contains(out, value) {
			t.Errorf("%q is not shown: %q", value, out)
		}
	}
	if strings.Contains(out, "Ann\nEvil") {
		t.Errorf("someone else's text broke the line: %q", out)
	}
	_, out, _ = runCLI(t, f, "--json", "about")
	if !json.Valid([]byte(strings.TrimSpace(out))) {
		t.Errorf("--json: %q", out)
	}
}

// Under the accounts, each piece of work an account has is a line of its own, naming the account
// by its number.
func TestAccountsShowEachPieceOfWork(t *testing.T) {
	const payload = `{"accounts":[{"id":"a1","name":"Work","address":"w@example.org","provider":"own","sync":{"state":"synced","pending":0,"work":[]}},` +
		`{"id":"a2","name":"Home","address":"h@example.org","provider":"own","sync":{"state":"syncing","pending":0,"work":[` +
		`{"kind":"fetch_ahead","folder":"f7","done":340,"total":3258,"per_minute":410},{"kind":"search","waiting":"server"}]}}]}`
	_, out, _ := runCLI(t, answering("accounts.list", payload), "x")
	if !lineWith(out, "2", "340", "3258", "410") || !lineWith(out, "2", "server") {
		t.Errorf("accounts with work:\n%s", out)
	}
	_, rest, _ := runCLI(t, answering("accounts.list", `{"accounts":[{"id":"a1","name":"Work","address":"w@example.org","provider":"own","sync":{"state":"synced","pending":0,"work":[]}}]}`), "x")
	if got, want := strings.Count(out, "\n")-strings.Count(rest, "\n"), 1+2; got != want {
		t.Errorf("%d more lines for a second account and its two pieces, want %d:\n%s", got, want, out)
	}
}

// accountsAnswering is answering, with the daemon's accounts listed: acct-7f3e is me@example.org.
func accountsAnswering(name, payload string) *fakeConn {
	f := answering(name, payload)
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "accounts.list", Class: protocol.ClassRead, Read: true, Available: true})
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "accounts.list" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"accounts":[{"id":"acct-7f3e","name":"Work","address":"me@example.org"}]}`)}
		}
		return inner(req)
	}
	return f
}

// An account is shown by its address, never its id: on a folder's and a contact's row, which say
// whose they are, and in an answer with no shape of its own. A folder shows its path, so a folder
// named Inbox under another is not taken for the Inbox.
func TestAnAccountIsShownByItsAddress(t *testing.T) {
	_, out, _ := runCLI(t, accountsAnswering("mail.folders",
		`{"folders":[{"id":"f1","account":"acct-7f3e","name":"Inbox","path":"Projects/Inbox","kind":"other","unread":3}]}`), "x")
	if !lineWith(out, "f1", "Projects/Inbox", "me@example.org") || strings.Contains(out, "acct-7f3e") {
		t.Errorf("folders:\n%s", out)
	}
	_, out, _ = runCLI(t, accountsAnswering("contacts.search", `{"contacts":[{"id":"c1","account":"acct-7f3e","book":"b1",
	 "name":"Bo Berg","emails":[{"value":"bo@example.org"}]}]}`), "x")
	if !lineWith(out, "c1", "Bo Berg", "me@example.org") || strings.Contains(out, "acct-7f3e") {
		t.Errorf("contacts:\n%s", out)
	}
	_, out, _ = runCLI(t, accountsAnswering("openpgp.keys",
		`{"own":[{"address":"me@example.org","account":"acct-7f3e","enabled":true}],"account":"acct-7f3e"}`), "x")
	if strings.Contains(out, "acct-7f3e") || !strings.Contains(out, "me@example.org") {
		t.Errorf("an answer of no shape of its own:\n%s", out)
	}
}

// A piece of work in a folder names the folder by its name, never its id; a folder the daemon
// does not name is left out.
func TestAPieceOfWorkNamesItsFolder(t *testing.T) {
	const payload = `{"accounts":[{"id":"a2","name":"Home","address":"h@example.org","provider":"own","sync":{"state":"syncing","pending":0,"work":[` +
		`{"kind":"fetch_ahead","folder":"f7","done":340,"total":3258}]}}]}`
	f := answering("accounts.list", payload)
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "mail.folders", Class: protocol.ClassRead, Read: true, Available: true})
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "mail.folders" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"folders":[{"id":"f7","account":"a2","name":"Projects","path":"Work/Projects","kind":"other"}]}`)}
		}
		return inner(req)
	}
	_, out, _ := runCLI(t, f, "x")
	if !lineWith(out, "2", "Work/Projects", "340") || strings.Contains(out, "f7") {
		t.Errorf("work in a folder:\n%s", out)
	}
	_, out, _ = runCLI(t, answering("accounts.list", payload), "x")
	if !lineWith(out, "2", "340") || strings.Contains(out, "f7") {
		t.Errorf("work in a folder not named:\n%s", out)
	}
}

// What a piece of work waits for is said in words, as the app says it: never the wire's token, and
// each wait its own.
func TestAWaitIsSaidInWords(t *testing.T) {
	seen := map[string]string{}
	for _, wait := range []string{"server", "connection", "backoff", "network", "setting", "sign_in"} {
		payload := `{"accounts":[{"id":"a2","name":"Home","address":"h@example.org","provider":"own","sync":{"state":"syncing","pending":0,"work":[` +
			`{"kind":"sync","waiting":"` + wait + `"}]}}]}`
		_, out, _ := runCLI(t, answering("accounts.list", payload), "x")
		line := ""
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, "syncing") {
				line = l
			}
		}
		if line == "" || strings.Contains(line, "backoff") || strings.Contains(line, "for setting") {
			t.Errorf("waiting %s: %q", wait, line)
		}
		if other, ok := seen[line]; ok {
			t.Errorf("waiting %s reads as waiting %s: %q", wait, other, line)
		}
		seen[line] = wait
	}
}
