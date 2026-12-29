// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"

	"github.com/outwright/outwright-engine/protocol"
)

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

func answering(name, payload string) *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: name, CLIPath: "x", Title: "X", Group: "Mail",
		Class: protocol.ClassRead, Read: true, Available: true})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "2 messages.", Payload: json.RawMessage(payload)}
	}
	return f
}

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

func changing(name string, class protocol.Class, payload string) *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: name, CLIPath: "x", Title: "X", Group: "Mail",
		Class: class, Available: true})
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done it.", Payload: json.RawMessage(payload)}
	}
	return f
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func calendarDaemon(name, payload string) *fakeConn {
	f := answering(name, payload)
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "accounts.list", Class: protocol.ClassRead, Read: true, Available: true},
		protocol.Command{Name: "calendar.list", Class: protocol.ClassRead, Read: true, Available: true})
	inner := f.answer
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		switch req.Command {
		case "accounts.list":
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"accounts":[{"id":"acct-7f3e","name":"Work","address":"me@example.org"}]}`)}
		case "calendar.list":
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
				`{"calendars":[{"id":"k376","account":"acct-7f3e","name":"Team","color":"#000000","default":true}]}`)}
		}
		return inner(req)
	}
	return f
}

const meetingPayload = `{"event":{"id":"e402","calendar":"k376","account":"acct-7f3e","start":"2026-12-01T16:00:00Z",
 "end":"2026-12-01T18:55:00Z","title":"Beer","place":"The pub","status":"confirmed","show_as":"busy","invitation":true,
 "response":"accepted","reminder":15,"notes":"First line\nSecond line","organizer":{"email":"org@example.org"},
 "attendees":[{"email":"me@example.org","response":"accepted","role":"REQ-PARTICIPANT"},
  {"name":"Bo Ek","email":"bo@example.org","response":"needsAction","role":"OPT-PARTICIPANT"}],
 "rule":"FREQ=WEEKLY;COUNT=3;BYDAY=TU","repeat":"weekly on tuesday, 3 times","series":true,"occurrence":"20261201T160000Z"}}`

const samplePairingCode = "OWSETUP:1:Q2xhc3NpY2FsIHRlc3QgY29kZQ:192.0.2.10:7443"

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

func modules(t *testing.T, drawn string) [][]bool {
	t.Helper()
	var grid [][]bool
	for _, line := range strings.Split(ansi.ReplaceAllString(drawn, ""), "\n") {
		if !strings.ContainsAny(line, "█▀▄") && strings.TrimSpace(line) != "" || line == "" {
			if len(grid) > 0 {
				break
			}
			continue
		}
		top, bottom := []bool{}, []bool{}
		for _, r := range line {
			top = append(top, r == '█' || r == '▀')
			bottom = append(bottom, r == '█' || r == '▄')
		}
		grid = append(grid, top, bottom)
	}
	return grid
}

func decode(t *testing.T, grid [][]bool) string {
	t.Helper()
	const scale = 4
	img := image.NewGray(image.Rect(0, 0, len(grid[0])*scale, len(grid)*scale))
	for y := range img.Bounds().Dy() {
		for x := range img.Bounds().Dx() {
			c := color.Gray{Y: 255}
			if row := grid[y/scale]; x/scale < len(row) && row[x/scale] {
				c = color.Gray{Y: 0}
			}
			img.SetGray(x, y, c)
		}
	}
	bmp, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	res, err := qrcode.NewQRCodeReader().Decode(bmp, nil)
	if err != nil {
		t.Fatalf("the drawn code does not decode: %v", err)
	}
	return res.GetText()
}

// What the command line shows, as a person reads it: rows as columns a line each, ids replaced by
// the words a person knows them by, someone else's text kept to its line, a change as its
// sentence alone, the pairing code as a picture and as text, and --json as the payload itself.
func TestTheCommandLineReadsAsAPerson(t *testing.T) {
	if !t.Run("mail rows, a message, folders and accounts are columns a line each, no escape from someone else's text reaches the terminal, and the dates and minutes are a person's", func(t *testing.T) {
		code, out, _ := runCLI(t, answering("mail.search", searchPayload), "x")
		if code != 0 || !lineWith(out, "m1", "Bo Ek", "Quarterly figures") || !lineWith(out, "m2", "cy@example.org", "Lunch") ||
			strings.Contains(out, "\x1b") || strings.Contains(out, "{") {
			t.Fatalf("exit %d:\n%q", code, out)
		}
		payload := `{"messages":[{"id":"m1","thread":"t1","account":"a1","folder":"f1","date":"2026-11-18T09:00:00Z",
		 "from":{"name":"Bo Ek","email":"bo@example.org"},"to":[{"email":"j@example.org"}],"cc":[],"reply_to":[],
		 "subject":"Quarterly figures","unread":false,"flagged":false,"text":"Hello,\nthe figures.\n",
		 "attachments":[{"index":0,"name":"q.pdf","type":"application/pdf","size":2048}]}]}`
		_, out, _ = runCLI(t, answering("mail.read", payload), "x")
		from, subject, text := strings.Index(out, "Bo Ek <bo@example.org>"), strings.Index(out, "Quarterly figures"), strings.Index(out, "the figures.")
		if from < 0 || subject < 0 || text < from || text < subject || !lineWith(out, "1", "q.pdf") || lineWith(out, "0", "q.pdf") || strings.Contains(out, `"text"`) {
			t.Fatalf("not headers and text:\n%s", out)
		}
		_, out, _ = runCLI(t, answering("mail.folders", `{"folders":[{"id":"f1","account":"a1","name":"Inbox","kind":"inbox","unread":3}]}`), "x")
		if !lineWith(out, "f1", "Inbox", "inbox", "3") {
			t.Errorf("folders:\n%s", out)
		}
		_, out, _ = runCLI(t, answering("accounts.list", `{"accounts":[{"id":"a1","name":"Göran","address":"j@example.org","provider":"own","sync":{"state":"idle","pending":2}}]}`), "x")
		if !lineWith(out, "1", "Göran", "j@example.org", "idle") {
			t.Errorf("accounts:\n%s", out)
		}
		for _, r := range []rune{0x2028, 0x2029, 0x200e, 0x200f, 0x202e, 0x2066} {
			in := "a" + string(r) + "b"
			if oneLine(in) != "a b" || textBlock(in) != "ab" {
				t.Errorf("U+%04X: %q, %q", r, oneLine(in), textBlock(in))
			}
		}
		for word, want := range map[string]string{"15": "15", "15m": "15", "1h": "60", "2d": "2880", "1w": "10080", "0m": "0"} {
			if got, err := parseMinutes(word); err != nil || got != want {
				t.Errorf("%q: got %q, %v; want %q", word, got, err, want)
			}
		}
		for _, word := range []string{"", "m", "-5m", "1.5h", "soon", "1y", "99999999999999999999d", "9999d", "5w"} {
			if got, err := parseMinutes(word); err == nil {
				t.Errorf("%q: took it as %q", word, got)
			}
		}
	}) {
		return
	}
	if !t.Run("events, contacts, calendars and a card are columns and lines with their ids and codes left out, and an account is its address", func(t *testing.T) {
		_, out, _ := runCLI(t, answering("calendar.events", `{"events":[
		 {"id":"e1","calendar":"k1","start":"2026-11-20T09:00:00Z","end":"2026-11-20T10:00:00Z","title":"Planning\u001b[31m","place":"Room 4","status":"confirmed","show_as":"busy"},
		 {"id":"e2","calendar":"k1","start":"2026-11-21","end":"2026-11-21","all_day":true,"title":"Conference","status":"confirmed","show_as":"busy","invitation":true,"response":"needsAction"},
		 {"id":"e3","occurrence":"20261127T090000Z","calendar":"k1","start":"2026-11-27T09:00:00Z","end":"2026-11-27T10:00:00Z","title":"Standup","status":"confirmed","show_as":"busy"}]}`), "x")
		if !lineWith(out, "e1", "Planning", "Room 4") || !lineWith(out, "e2", "2026-11-21", "Conference") || !lineWith(out, "e3", "20261127T090000Z", "Standup") ||
			strings.Contains(out, "needsAction") || strings.Contains(out, "\x1b") || strings.Contains(out, "{") {
			t.Errorf("events:\n%q", out)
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
		_, out, _ = runCLI(t, calendarDaemon("calendar.list", ""), "x")
		if !lineWith(out, "k376", "Team", "me@example.org", "default") || strings.Contains(out, "acct-7f3e") {
			t.Errorf("calendars say whose:\n%s", out)
		}
		_, out, _ = runCLI(t, calendarDaemon("calendar.search", `{"events":[{"id":"e1","calendar":"k376","start":"2025-03-04T09:00:00Z",
		 "end":"2025-03-04T10:00:00Z","title":"Dentist","place":"Clinic","status":"confirmed","show_as":"busy","notes":"Bring the card"}]}`), "x")
		if !lineWith(out, "e1", "2025-03-04", "Dentist", "Clinic") || strings.Contains(out, "Bring the card") || strings.Contains(out, "k376") {
			t.Errorf("a search's events are rows:\n%s", out)
		}
		for _, command := range []string{"calendar.event", "calendar.create", "calendar.update"} {
			code, out, _ := runCLI(t, calendarDaemon(command, meetingPayload), "x")
			if code != exitDone || !strings.Contains(out, "Team") || !strings.Contains(out, "me@example.org") ||
				!lineWith(out, "weekly on tuesday, 3 times") || !lineWith(out, "First line") || !lineWith(out, "Second line") ||
				lineWith(out, "First line", "Second line") || !lineWith(out, "Bo Ek", "bo@example.org") {
				t.Errorf("%s: exit %d:\n%s", command, code, out)
			}
			for _, hidden := range []string{"k376", "acct-7f3e", "FREQ=", "needsAction", "REQ-PARTICIPANT", "zone_offset"} {
				if strings.Contains(out, hidden) {
					t.Errorf("%s: %q shown:\n%s", command, hidden, out)
				}
			}
			// The CLI shows times in the machine's zone, so the expected ones are read in it too.
			from := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC).In(time.Local).Format("15:04")
			to := time.Date(2026, 12, 1, 18, 55, 0, 0, time.UTC).In(time.Local).Format("15:04")
			if start, end := strings.Index(out, from), strings.Index(out, to); start < 0 || end < start {
				t.Errorf("%s: the start is not before the end:\n%s", command, out)
			}
		}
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
		_, out, _ = runCLI(t, f, "x")
		if !strings.Contains(out, "Friends") || !lineWith(out, "+46 766", "mobile") || !lineWith(out, "First") || !lineWith(out, "Second") ||
			lineWith(out, "First", "Second") || strings.Contains(out, "0b0c996") || strings.Contains(out, "b375") {
			t.Errorf("card:\n%s", out)
		}
		g := accountsAnswering("contacts.search", `{"contacts":[
		 {"id":"c1","account":"acct-7f3e","name":"Dan Berg","emails":[{"value":"dan@example.org"}]},
		 {"id":"c2","account":"acct-9a9a","name":"Dan Berg","emails":[{"value":"DAN@example.org"}],"phones":[{"value":"070 1"}]},
		 {"id":"c3","account":"acct-7f3e","name":"Dan Berg","phones":[{"value":"+46 8 1"}]}]}`)
		inner = g.answer
		g.answer = func(req protocol.CommandRequest) protocol.Event {
			e := inner(req)
			if req.Command == "contacts.search" {
				e.Answer = "3 contacts."
			}
			return e
		}
		_, out, _ = runCLI(t, g, "x")
		rows := 0
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "Dan Berg") {
				rows++
			}
		}
		if rows != 2 || !strings.Contains(out, "2 contacts") || !lineWith(out, "c1", "c2", "Dan Berg") || !lineWith(out, "c3", "Dan Berg") {
			t.Errorf("one person is one row, %d rows:\n%s", rows, out)
		}
		for name, c := range map[string]struct{ payload, shown string }{
			"mail.folders":    {`{"folders":[{"id":"f1","account":"acct-7f3e","name":"Inbox","path":"Projects/Inbox","kind":"other","unread":3}]}`, "Projects/Inbox"},
			"contacts.search": {`{"contacts":[{"id":"c1","account":"acct-7f3e","book":"b1","name":"Bo Berg","emails":[{"value":"bo@example.org"}]}]}`, "Bo Berg"},
			"openpgp.keys":    {`{"own":[{"address":"me@example.org","account":"acct-7f3e","enabled":true}],"account":"acct-7f3e"}`, "me@example.org"},
		} {
			_, out, _ := runCLI(t, accountsAnswering(name, c.payload), "x")
			if !strings.Contains(out, c.shown) || !strings.Contains(out, "me@example.org") || strings.Contains(out, "acct-7f3e") {
				t.Errorf("%s shows an account by its id:\n%s", name, out)
			}
		}
		_, out, _ = runCLI(t, accountsAnswering("openpgp.keys", `{"own":[{"account":"acct-7f3e","address":"me@example.org","enabled":true,
		 "sign":true,"encrypt":true,"keys":[{"fingerprint":"9777edb28424dd7935829b8c0627e90cf3af3ea4","state":"current","published":"published"}]}]}`), "x")
		if !lineWith(out, "me@example.org", "9777edb28424dd7935829b8c0627e90cf3af3ea4") {
			t.Errorf("keys:\n%s", out)
		}
		_, out, _ = runCLI(t, accountsAnswering("smime.certificates", `{"own":[{"account":"acct-7f3e","address":"me@example.org","on":true,
		 "usable":true,"rank":0,"certificates":[{"fingerprint":"2f4cb843","not_after":"2027-12-31T11:36:00Z","has_key":true}]}]}`), "x")
		if !lineWith(out, "me@example.org", "2f4cb843") || strings.Contains(out, "RANK") {
			t.Errorf("certificates:\n%s", out)
		}
	}) {
		return
	}
	if !t.Run("an account's pieces of work are lines of their own naming the folder and saying each wait in words, and a refresh and the setup's items are said in words", func(t *testing.T) {
		const work = `{"accounts":[{"id":"a1","name":"Work","address":"w@example.org","provider":"own","sync":{"state":"synced","pending":0,"work":[]}},` +
			`{"id":"a2","name":"Home","address":"h@example.org","provider":"own","sync":{"state":"syncing","pending":0,"work":[` +
			`{"kind":"fetch_ahead","folder":"f7","done":340,"total":3258,"per_minute":410},{"kind":"search","waiting":"server"}]}}]}`
		_, out, _ := runCLI(t, answering("accounts.list", work), "x")
		if !lineWith(out, "2", "340", "3258", "410") || !lineWith(out, "2", "server") || strings.Contains(out, "f7") {
			t.Errorf("accounts with work:\n%s", out)
		}
		_, rest, _ := runCLI(t, answering("accounts.list", `{"accounts":[{"id":"a1","name":"Work","address":"w@example.org","provider":"own","sync":{"state":"synced","pending":0,"work":[]}}]}`), "x")
		if got, want := strings.Count(out, "\n")-strings.Count(rest, "\n"), 1+2; got != want {
			t.Errorf("%d more lines for a second account and its two pieces, want %d:\n%s", got, want, out)
		}
		f := answering("accounts.list", work)
		f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "mail.folders", Class: protocol.ClassRead, Read: true, Available: true})
		inner := f.answer
		f.answer = func(req protocol.CommandRequest) protocol.Event {
			if req.Command == "mail.folders" {
				return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"folders":[{"id":"f7","account":"a2","name":"Projects","path":"Work/Projects","kind":"other"}]}`)}
			}
			return inner(req)
		}
		if _, out, _ = runCLI(t, f, "x"); !lineWith(out, "2", "Work/Projects", "340") || strings.Contains(out, "f7") {
			t.Errorf("work in a folder:\n%s", out)
		}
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
		_, out, _ = runCLI(t, accountsAnswering("sync.refresh", `{"accounts":[{"id":"acct-7f3e","state":"synced","pending":2}]}`), "x")
		if !lineWith(out, "me@example.org", "synced") || strings.Contains(out, "acct-7f3e") {
			t.Errorf("refresh:\n%s", out)
		}
		_, out, _ = runCLI(t, answering("setup.items", `{"items":[{"kind":"ownKey","label":"me@example.org (F3AF3EA4)"},
		 {"kind":"addressSettings","label":"me@example.org"},{"kind":"addressSettings","label":"me@example.org"},{"kind":"contactKey","label":"bo@example.org (A52B)"}]}`), "x")
		if strings.Contains(out, "ownKey") || strings.Contains(out, "addressSettings") || strings.Contains(out, "me@example.org\n") && strings.Count(out, "me@example.org\n") > 1 {
			t.Errorf("items:\n%s", out)
		}
	}) {
		return
	}
	if !t.Run("a change says its sentence alone and names only what failed, an answer is never JSON without the flag, and --json is the payload as it came", func(t *testing.T) {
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
		_, out, _ := runCLI(t, changing("mail.move", protocol.ClassChange,
			`{"results":[{"id":"m1","outcome":"ok"},{"id":"m2","outcome":"failed","code":"no_folder"},{"id":"m3","outcome":"failed","code":"folder_ambiguous"}]}`), "x")
		if !strings.HasPrefix(out, "Done it.") || strings.Contains(out, "m1") || !lineWith(out, "m2", "folder") ||
			!lineWith(out, "m3", "folder") || strings.Contains(out, "no_folder") || strings.Contains(out, "folder_ambiguous") {
			t.Errorf("a change that some messages could not take: %q", out)
		}
		payload := `{"account":"a1","state":"retired","published":true,"not_after":"2027-01-01T10:00:00Z",` +
			`"keys":[{"fingerprint":"AB12","use":"sign"},{"fingerprint":"CD34","use":"encrypt"}],` +
			`"addresses":["me@example.org","me@example.net"],"owner":{"name":"Ann\u001b[2J\nEvil"}}`
		f := newFake()
		f.answer = func(protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(payload)}
		}
		code, out, _ := runCLI(t, f, "about")
		if code != exitDone || json.Valid([]byte(strings.TrimSpace(out))) || strings.ContainsAny(out, "{}\x1b") || strings.Contains(out, "Ann\nEvil") {
			t.Fatalf("exit %d, stdout %q", code, out)
		}
		for _, value := range []string{"a1", "retired", "AB12", "CD34", "encrypt", "me@example.net", "Ann"} {
			if !strings.Contains(out, value) {
				t.Errorf("%q is not shown: %q", value, out)
			}
		}
		if _, out, _ = runCLI(t, f, "--json", "about"); !json.Valid([]byte(strings.TrimSpace(out))) {
			t.Errorf("--json: %q", out)
		}
		list := `{"messages":[{"id":"m1","account":"acct-7f3e","subject":"Lunch"}]}`
		_, out, _ = runCLI(t, accountsAnswering("mail.list", list), "--json", "x")
		var got, want any
		if json.Unmarshal([]byte(out), &got) != nil || json.Unmarshal([]byte(list), &want) != nil || !jsonEqual(got, want) {
			t.Errorf("a reshaped answer with --json: %q", out)
		}
		_, out, _ = runCLI(t, answering("mail.search", searchPayload), "--json", "x")
		var p struct {
			Messages []map[string]any `json:"messages"`
		}
		if err := json.Unmarshal([]byte(out), &p); err != nil || len(p.Messages) != 2 {
			t.Fatalf("%v:\n%s", err, out)
		}
	}) {
		return
	}
	if !t.Run("mail rows say who and whose, and an unread count is said once", func(t *testing.T) {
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
		if _, out, _ := runCLI(t, f, "x"); strings.Count(out, "2244") != 1 {
			t.Errorf("unread said %d times: %q", strings.Count(out, "2244"), out)
		}
	}) {
		return
	}
	if !t.Run("attachments are read here and sent as data, never as paths, and one that cannot be read is a usage error", func(t *testing.T) {
		dir := t.TempDir()
		report, other := filepath.Join(dir, "report.txt"), filepath.Join(dir, "other")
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
		var got []map[string]string
		if err := json.Unmarshal([]byte(sent), &got); err != nil || len(got) != 2 || strings.Contains(sent, dir) {
			t.Fatalf("%v: %s", err, sent)
		}
		if got[0]["name"] != "report.txt" || !strings.HasPrefix(got[0]["type"], "text/plain") || got[0]["data"] != base64.StdEncoding.EncodeToString([]byte("figures")) {
			t.Errorf("the first: %v", got[0])
		}
		if got[1]["name"] != "data.bin" || got[1]["type"] != "application/x-test" || got[1]["data"] != "AAEC" {
			t.Errorf("the second: %v", got[1])
		}
		bad := withAttachments(newFake())
		for _, value := range []string{filepath.Join(dir, "gone.txt"), "name=x.bin,nope=1", "name=x.bin"} {
			if code, _, _ := runCLI(t, bad, "mail", "write", "--to", "a@example.org", "--attachments", value); code != 2 {
				t.Errorf("%q: exit %d", value, code)
			}
		}
		if len(bad.sent) != 0 {
			t.Errorf("sent %v", bad.sent)
		}
	}) {
		return
	}
	if !t.Run("the pairing code is drawn as a code that decodes to its text on a terminal, and is its text alone off one", func(t *testing.T) {
		var b bytes.Buffer
		if err := drawQR(&b, samplePairingCode); err != nil {
			t.Fatal(err)
		}
		if got := decode(t, modules(t, b.String())); got != samplePairingCode || !strings.Contains(b.String(), "\n"+samplePairingCode+"\n") {
			t.Fatalf("decoded %q", got)
		}
		b.Reset()
		long := strings.Repeat("x", 8000)
		_ = drawQR(&b, long)
		if !strings.Contains(b.String(), long) {
			t.Fatal("the text is not printed when it can't be drawn")
		}
		event := protocol.Event{Type: protocol.TypeProgress, Note: "Scan or type this code on your other device: " + samplePairingCode,
			Payload: []byte(`{"pairing_code":"` + samplePairingCode + `"}`)}
		var out, errOut bytes.Buffer
		(&renderer{out: &out, err: &errOut}).progress(event)
		if got := errOut.String(); strings.ContainsAny(got, "\x1b█▀▄") || !strings.Contains(got, samplePairingCode) {
			t.Fatalf("off a terminal: %q", got)
		}
		errOut.Reset()
		r := renderer{out: &out, err: &errOut, terminal: true}
		r.progress(event)
		if got := decode(t, modules(t, errOut.String())); got != samplePairingCode {
			t.Fatalf("decoded %q", got)
		}
		errOut.Reset()
		r.progress(protocol.Event{Type: protocol.TypeProgress, Note: "Looking for the other device"})
		if strings.ContainsAny(errOut.String(), "█▀▄") || errOut.Len() == 0 {
			t.Fatalf("a plain note: %q", errOut.String())
		}
	}) {
		return
	}
	if !t.Run("events and calendars are groups of their own, each group's help lists its own commands and the overview names both", func(t *testing.T) {
		_, out, _ := runCLI(t, composed(t), "events", "--help")
		if !lineWith(out, "event new") || !lineWith(out, "events search") || lineWith(out, "calendars subscribe") {
			t.Errorf("events:\n%s", out)
		}
		_, out, _ = runCLI(t, composed(t), "calendars", "--help")
		if !lineWith(out, "calendars subscribe") || !lineWith(out, "calendars default") || lineWith(out, "event new") {
			t.Errorf("calendars:\n%s", out)
		}
		_, out, _ = runCLI(t, composed(t))
		groups := map[string]bool{}
		for _, line := range strings.Split(out, "\n") {
			if fields := strings.Fields(line); strings.HasPrefix(line, "  ") && len(fields) > 0 {
				groups[fields[0]] = true
			}
		}
		if !groups["events"] || !groups["calendars"] || groups["calendar"] {
			t.Errorf("overview:\n%s", out)
		}
	}) {
		return
	}
}
