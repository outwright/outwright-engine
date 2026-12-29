// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

// fakeConn is a daemon that answers from a script.
type fakeConn struct {
	catalog protocol.Catalog
	answer  func(protocol.CommandRequest) protocol.Event
	sent    []protocol.CommandRequest
	// settings answers a settings control; nil answers an empty snapshot.
	settings     func(protocol.SettingsRequest) (protocol.SettingsResponse, error)
	settingsSent []protocol.SettingsRequest
	// jobs answers daemon jobs; nil answers one running job.
	jobs []protocol.JobSnapshot
}

func (f *fakeConn) Settings(_ context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
	f.settingsSent = append(f.settingsSent, req)
	if f.settings == nil {
		return protocol.SettingsResponse{Snapshot: json.RawMessage(`{"fields":[]}`)}, nil
	}
	return f.settings(req)
}

func (f *fakeConn) Catalog(context.Context) (protocol.Catalog, error) { return f.catalog, nil }

func (f *fakeConn) Run(_ context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	f.sent = append(f.sent, req)
	e := f.answer(req)
	if on != nil {
		on(protocol.Event{Type: protocol.TypeProgress, JobID: "j1", Note: "working"})
		on(e)
	}
	return e, nil
}

func (f *fakeConn) Jobs(context.Context) ([]protocol.JobSnapshot, error) {
	if f.jobs != nil {
		return f.jobs, nil
	}
	return []protocol.JobSnapshot{{ID: "j9", Command: "mail.sync", State: protocol.JobRunning}}, nil
}

func (f *fakeConn) Attach(ctx context.Context, id string, on func(protocol.Event)) (protocol.Event, error) {
	return f.Run(ctx, protocol.CommandRequest{Command: protocol.ControlAttach, Params: map[string]string{"id": id}}, on)
}

func (f *fakeConn) Cancel(context.Context, string) (protocol.JobSnapshot, error) {
	return protocol.JobSnapshot{}, errors.New("unknown_job")
}

func (f *fakeConn) DaemonVersion() string { return "0.3.0" }

func (f *fakeConn) Plan() string { return "open" }

func (f *fakeConn) Close() error { return nil }

func newFake() *fakeConn {
	return &fakeConn{
		catalog: protocol.Catalog{Commands: []protocol.Command{
			{Name: "about", CLIPath: "about", Title: "About", Group: "Daemon", Class: protocol.ClassRead, Read: true, Available: true},
			{Name: "mail.write", CLIPath: "mail write", Title: "Write", Group: "Mail", Class: protocol.ClassSend, Available: true,
				Params: []protocol.Param{{Name: "to", Kind: protocol.KindString, Required: true}, {Name: "send", Kind: protocol.KindBool}}},
		}},
		answer: func(req protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done.", Payload: json.RawMessage(`{"version":"0.3.0"}`)}
		},
	}
}

func runCLI(t *testing.T, f *fakeConn, args ...string) (int, string, string) {
	t.Helper()
	code, out, errOut, _ := runCLIModes(t, f, args...)
	return code, out, errOut
}

func runCLIModes(t *testing.T, f *fakeConn, args ...string) (int, string, string, []dialMode) {
	t.Helper()
	var out, errOut bytes.Buffer
	var modes []dialMode
	env := env{dial: func(_ context.Context, m dialMode) (Conn, error) { modes = append(modes, m); return f, nil }, stop: func(bool, bool) error { return nil }}
	code := env.main(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String(), modes
}

// withAdd is the fake's catalog with accounts.add, whose password is a secret.
func withAdd(f *fakeConn) *fakeConn {
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{
		Name: "accounts.add", CLIPath: "accounts add", Title: "Add an account", Group: "Accounts",
		Class: protocol.ClassAccounts, Available: true,
		Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true},
			{Name: "password", Kind: protocol.KindString, Required: true, Secret: true},
			{Name: "name", Kind: protocol.KindString}},
	})
	return f
}

func runWithInput(t *testing.T, f *fakeConn, input string, args ...string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	env := env{dial: func(context.Context, dialMode) (Conn, error) { return f, nil }, stop: func(bool, bool) error { return nil }}
	code := env.main(args, strings.NewReader(input), &out, &errOut)
	return code, errOut.String()
}

// withSignIn is the fake's catalog with accounts.add, accounts.provider and accounts.signin, the
// provider claiming the addresses of example.org for the browser.
func withSignIn(f *fakeConn) *fakeConn {
	withAdd(f)
	add := &f.catalog.Commands[len(f.catalog.Commands)-1]
	add.Params = append(add.Params, protocol.Param{Name: "imap", Kind: protocol.KindString})
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "accounts.provider", CLIPath: "accounts provider", Title: "Provider", Group: "Accounts",
			Class: protocol.ClassRead, Read: true, Available: true,
			Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true}}},
		protocol.Command{Name: "accounts.signin", CLIPath: "accounts signin", Title: "Sign in", Group: "Accounts",
			Class: protocol.ClassAccounts, Available: true,
			Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true}, {Name: "provider", Kind: protocol.KindString}}},
	)
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "accounts.provider" {
			if strings.HasSuffix(req.Params["email"], "@example.org") {
				return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"provider":"browser-test","oauth":true}`)}
			}
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"provider":"standard","oauth":false}`)}
		}
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Done."}
	}
	return f
}

func setupAsk(t *testing.T, report string, options ...string) protocol.Ask {
	t.Helper()
	return protocol.Ask{ID: "q1", Kind: protocol.KindSetup, Text: "Use it here?", Options: options, Report: json.RawMessage(report)}
}

const listReport = `{"kind":"list","source":"file","items":[{"kind":"account","label":"pat@example.org"},
	{"kind":"calendar","label":"Holidays"},{"kind":"account","label":"bo@example.org"}],"leftOff":["bo@example.org"],
	"title":{"en":"Import","sv":"Läs in"},"text":{"en":"What you already have stays.","sv":"Det du redan har förblir."},
	"use":{"en":"Import","sv":"Läs in"},"keep":{"en":"","sv":""}}`

const differenceReport = `{"kind":"servers","source":"device","part":"accounts","id":"servers:pat","account":"pat@example.org",
	"here":"imap.here.example.org","there":"imap.there.example.org‮",
	"title":{"en":"Different on this device","sv":"Annorlunda på den här enheten"},
	"text":{"en":"The server details differ. Use them here?","sv":"Serveruppgifterna skiljer sig."},
	"use":{"en":"Use them","sv":"Använd"},"keep":{"en":"Keep this one","sv":"Behåll den här enhetens"}}`

const sendReport = `{"kind":"send","source":"device","device":"New Mac","items":[{"kind":"account","label":"pat@example.org"}],
	"title":{"en":"Send","sv":"Skicka"},"text":{"en":"Send your accounts and keys to New Mac?","sv":"Skicka?"},
	"use":{"en":"Send","sv":"Skicka"},"keep":{"en":"","sv":""}}`

// setupDaemon is a fake daemon's setup commands: setup.export makes file, read back through
// transfer.download; transfer.upload holds what comes until setup.import takes it.
type setupDaemon struct {
	file     []byte
	uploaded []byte
}

func (d *setupDaemon) fake() *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "setup.export", CLIPath: "setup export", Title: "Make a setup file", Group: "Setup",
			Class: protocol.ClassAccounts, Available: true, NotForAgents: true,
			Params: []protocol.Param{{Name: "passphrase", Kind: protocol.KindString, Required: true, Secret: true, Twice: true}}},
		protocol.Command{Name: "setup.import", CLIPath: "setup import", Title: "Import", Group: "Setup",
			Class: protocol.ClassAccounts, Available: true,
			Params: []protocol.Param{{Name: "data", Kind: protocol.KindData}, {Name: "upload", Kind: protocol.KindString, Secret: true},
				{Name: "passphrase", Kind: protocol.KindString, Required: true, Secret: true}}},
		protocol.Command{Name: "transfer.download", Title: "Download", Group: "Setup", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true},
		protocol.Command{Name: "transfer.upload", Title: "Upload", Group: "Setup", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		var payload any
		switch req.Command {
		case "setup.export":
			payload = map[string]any{"download": "dl-token", "size": len(d.file), "items": []any{}}
		case "transfer.download":
			offset, _ := strconv.Atoi(req.Params["offset"])
			end := min(offset+protocol.TransferChunk, len(d.file))
			payload = map[string]any{"data": base64.StdEncoding.EncodeToString(d.file[offset:end]), "offset": offset, "size": len(d.file)}
		case "transfer.upload":
			piece, _ := base64.StdEncoding.DecodeString(req.Params["data"])
			d.uploaded = append(d.uploaded, piece...)
			payload = map[string]any{"upload": "up-token", "received": len(d.uploaded)}
		default:
			payload = map[string]any{"added": []any{}}
		}
		b, _ := json.Marshal(payload)
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1",
			Answer: "Made a setup file.", Payload: b}
	}
	return f
}

func newFakeWith(cat protocol.Catalog) *fakeConn {
	f := newFake()
	f.catalog = cat
	return f
}

// withExport is a daemon whose setup export makes file, read back in pieces.
func withExport(file []byte) *fakeConn { return (&setupDaemon{file: file}).fake() }

func runCapturing(f *fakeConn, input string, args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	env := env{dial: func(context.Context, dialMode) (Conn, error) { return f, nil }, stop: func(bool, bool) error { return nil }}
	code := env.main(args, strings.NewReader(input), &out, &errOut)
	return code, out.String(), errOut.String()
}

// fakeSettings answers settings.get with two fields and settings.set with the value it was given,
// refusing a gate rule as the owner would.
func fakeSettings(f *fakeConn) *fakeConn {
	f.settings = func(req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
		switch {
		case req.Operation == protocol.SettingsGet:
			return protocol.SettingsResponse{Snapshot: json.RawMessage(`{"fields":[
				{"key":"focused","title":"Focused Inbox","group":"Mail","control":"toggle","value":true},
				{"key":"sync_window_days","title":"Mail kept in step","group":"Mail","control":"select","value":"90",
				 "choices":[{"value":"30","title":"30 days"},{"value":"90","title":"90 days"}]},
				{"key":"do_not_disturb","title":"Do Not Disturb until","group":"Mail","control":"text","value":""},
				{"key":"default_signature","title":"Default signature","group":"Mail","control":"text","value":""},
				{"key":"signature.a1","title":"Signature","group":"Accounts","account":"a1","control":"text","value":"Hi"},
				{"key":"gate.a1.send","title":"Send","group":"Agents","account":"a1","control":"select","value":"ask",
				 "choices":[{"value":"ask","title":"Ask"},{"value":"always","title":"Always"}]}]}`)}, nil
		case strings.HasPrefix(req.Key, "gate."):
			return protocol.SettingsResponse{}, &client.ControlError{Code: protocol.CodeDeclined, Msg: "the owner said no"}
		}
		return protocol.SettingsResponse{Value: req.Value}, nil
	}
	return f
}

// The two accounts of grouped's daemon, by the ids a person never types.
const (
	workID = "bc06c51b-5f8f-496b-b581-5fe49d491b4b"
	homeID = "7e2f0a91-33c4-4d1e-9a6b-0c5d8e2f1a77"
)

// grouped is a daemon whose catalog has three groups, Accounts with more commands than the top
// level shows, and whose accounts.list answers two accounts.
func grouped() *fakeConn {
	account := protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount,
		CLIName: "account", Help: "The account: its address or name, such as me@example.org"}
	accounts := func(name, path, summary string, params ...protocol.Param) protocol.Command {
		return protocol.Command{Name: name, CLIPath: path, Summary: summary, Group: "Accounts", Class: protocol.ClassAccounts,
			Available: true, Params: params}
	}
	list := accounts("accounts.list", "accounts", "List your accounts.")
	list.Class, list.Read, list.CLICommon = protocol.ClassRead, true, true
	add := accounts("accounts.add", "accounts add", "Add an account.",
		protocol.Param{Name: "email", Kind: protocol.KindString, Required: true, Positional: 1,
			Help: "The account's address, such as me@example.org"})
	add.CLICommon = true
	f := newFakeWith(protocol.Catalog{Commands: []protocol.Command{
		accounts("accounts.set", "accounts set", "Change an account's setting.", account),
		list,
		add,
		accounts("accounts.remove", "accounts remove", "Remove an account.", account),
		accounts("accounts.check", "accounts check", "Check an account.", account),
		accounts("accounts.addresses.add", "accounts addresses add", "Let an account send from another address.", account,
			protocol.Param{Name: "address", Kind: protocol.KindString, Required: true, Positional: 2,
				Help: "The other address, such as sales@example.org"}),
		{Name: "mail.write", CLIPath: "write", Summary: "Write a message.", Group: "Mail", Class: protocol.ClassSend,
			Available: true, CLIAliases: []protocol.CLIAlias{{Path: "reply", Params: map[string]string{"kind": "reply"},
				Summary: "Reply to a message."}}, Params: []protocol.Param{
				{Name: "kind", Kind: protocol.KindString, Help: "What to write"}}},
		{Name: "mail.read", CLIPath: "read", Summary: "Read a message.", Group: "Mail", Class: protocol.ClassRead, Read: true,
			CLICommon: true, Available: true, Params: []protocol.Param{{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1,
				Help: "The message, by the id search shows"}}},
		{Name: "mail.folders", CLIPath: "folders", Summary: "List folders.", Group: "Mail", Class: protocol.ClassRead,
			Read: true, Available: true, Params: []protocol.Param{{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount,
				Help: "The account whose folders to list"}}},
		{Name: "mail.folder_create", CLIPath: "folders add", Summary: "Make a folder.", Group: "Mail",
			Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
				{Name: "name", Kind: protocol.KindString, Required: true, Positional: 1, Help: "The folder's name"},
				{Name: "account", Kind: protocol.KindID, Required: true, Of: protocol.OfAccount,
					Help: "The account to make it in"}}},
		{Name: "calendar.create", CLIPath: "event new", Summary: "Make an event.", Group: "Calendar",
			Class: protocol.ClassChange, Available: true, CLICommon: true},
	}})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command == "accounts.list" {
			return protocol.Event{Type: protocol.TypeResult, Answer: "2 accounts.", Payload: json.RawMessage(`{"accounts":[` +
				`{"id":"` + workID + `","name":"Work","address":"me@example.org","provider":"own"},` +
				`{"id":"` + homeID + `","name":"Home","initials":"HM","address":"me@example.net","provider":"own"}]}`)}
		}
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done.", Payload: json.RawMessage(`{}`)}
	}
	return f
}

// sentOtherThan is the commands sent, without the lists read to resolve names.
func sentOtherThan(f *fakeConn, lists ...string) []string {
	var out []string
	for _, req := range f.sent {
		if !strings.Contains(strings.Join(lists, " "), req.Command) {
			out = append(out, req.Command)
		}
	}
	return out
}

// presenting is a daemon whose catalog uses every presentation field, and whose lists answer two
// accounts, three folders (two named Archive) and a calendar.
func presenting() *fakeConn {
	read := protocol.ClassRead
	f := newFakeWith(protocol.Catalog{Commands: []protocol.Command{
		{Name: "mail.mark", CLIPath: "mark", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "ids", Kind: protocol.KindIDs, Required: true, Positional: 1},
			{Name: "read", Kind: protocol.KindBool, CLIOff: "unread"},
			{Name: "flagged", Kind: protocol.KindBool, CLIName: "flag", CLIOff: "unflag"},
		}},
		{Name: "mail.search", CLIPath: "search", Class: read, Read: true, Available: true, Params: []protocol.Param{
			{Name: "query", Kind: protocol.KindQuery, Positional: 1},
			{Name: "server", Kind: protocol.KindBool, CLIName: "on-server"},
			{Name: "limit", Kind: protocol.KindInt},
		}},
		{Name: "mail.write", CLIPath: "write", Class: protocol.ClassSend, Available: true,
			CLIAliases: []protocol.CLIAlias{{Path: "reply", Params: map[string]string{"kind": "reply"}},
				{Path: "send", Params: map[string]string{"send": protocol.BoolYes}}},
			Params: []protocol.Param{
				{Name: "kind", Kind: protocol.KindString, Choices: []string{"new", "reply"}},
				{Name: "id", Kind: protocol.KindID, Positional: 1},
				{Name: "to", Kind: protocol.KindString},
				{Name: "send", Kind: protocol.KindBool},
				{Name: "whole", Kind: protocol.KindBool, CLIHidden: true},
			}},
		{Name: "contacts.update", CLIPath: "contacts edit", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1},
			{Name: "phones", Kind: protocol.KindString, CLIName: "phone", Repeat: true},
			{Name: "given_name", Kind: protocol.KindString, CLIName: "first-name"},
		}},
		{Name: "contacts.resolve", CLIPath: "contacts resolve", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1},
			{Name: "keep", Kind: protocol.KindString, Required: true, Choices: []string{"mine", "theirs"},
				CLIChoices: map[string]string{"server": "theirs"}},
		}},
		{Name: "accounts.check", CLIPath: "accounts check", Class: read, Read: true, Available: true, Params: []protocol.Param{
			{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount},
		}},
		{Name: "mail.move", CLIPath: "move", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "ids", Kind: protocol.KindIDs, Required: true, Positional: 1},
			{Name: "folder", Kind: protocol.KindID, CLIName: "to", Of: protocol.OfFolder},
			{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount},
		}},
		{Name: "calendar.create", CLIPath: "event new", Class: protocol.ClassChange, Available: true, Params: []protocol.Param{
			{Name: "calendar", Kind: protocol.KindID, Of: protocol.OfCalendar},
			{Name: "title", Kind: protocol.KindString, Required: true, Positional: 1},
			{Name: "start", Kind: protocol.KindDate},
			{Name: "reminder", Kind: protocol.KindInt, Unit: protocol.UnitMinutes},
		}},
		{Name: "accounts.list", Class: read, Read: true, Available: true},
		{Name: "mail.folders", Class: read, Read: true, Available: true, Params: []protocol.Param{{Name: "account", Kind: protocol.KindID}}},
		{Name: "calendar.list", Class: read, Read: true, Available: true},
		{Name: "calendar.events", CLIPath: "events", Class: read, Read: true, Available: true, Params: []protocol.Param{
			{Name: "calendars", Kind: protocol.KindString, CLIName: "calendar", Repeat: true, Of: protocol.OfCalendar},
		}},
	}})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		lists := map[string]string{
			"accounts.list": `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"},{"id":"a2","name":"Home","address":"me@example.net"}]}`,
			"mail.folders": `{"folders":[{"id":"f1","account":"a1","name":"Archive","path":"Archive"},` +
				`{"id":"f2","account":"a2","name":"Archive","path":"Archive"},{"id":"f3","account":"a1","name":"Receipts","path":"Money/Receipts"}]}`,
			"calendar.list": `{"calendars":[{"id":"c1","account":"a1","name":"Work"},{"id":"c2","account":"a2","name":"Home"}]}`,
		}
		if list, ok := lists[req.Command]; ok {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(list)}
		}
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done."}
	}
	return f
}

// last is the request the CLI sent for the command it ran, after any lists it read to resolve names.
func last(t *testing.T, f *fakeConn) protocol.CommandRequest {
	t.Helper()
	if len(f.sent) == 0 {
		t.Fatal("nothing sent")
	}
	return f.sent[len(f.sent)-1]
}

// atNoon sets the command line's clock to Tuesday 24 November 2026 at noon in Stockholm.
func atNoon(t *testing.T) {
	t.Helper()
	stockholm, err := time.LoadLocation("Europe/Stockholm")
	if err != nil {
		t.Fatal(err)
	}
	was := now
	now = func() time.Time { return time.Date(2026, 11, 24, 12, 0, 0, 0, stockholm) }
	t.Cleanup(func() { now = was })
}

// routing is a daemon with an event's commands that route to a meeting's: create to
// create_meeting when guests are given, update and delete to theirs when the event has guests
// (has_guests). update_meeting declines when declined is set.
func routing(declined bool) *fakeConn {
	str := func(name string) protocol.Param { return protocol.Param{Name: name, Kind: protocol.KindString} }
	id := protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1}
	f := newFakeWith(protocol.Catalog{Commands: []protocol.Command{
		{Name: "calendar.create", CLIPath: "event new", Class: protocol.ClassChange, Available: true,
			Params:    []protocol.Param{{Name: "title", Kind: protocol.KindString, Required: true, Positional: 1}, str("guests")},
			CLIRoutes: []protocol.CLIRoute{{Given: "guests", Command: "calendar.create_meeting"}}},
		{Name: "calendar.create_meeting", Class: protocol.ClassSend, Available: true,
			Params: []protocol.Param{{Name: "title", Kind: protocol.KindString, Required: true}, str("guests"), {Name: "from", Kind: protocol.KindString, CLIName: "as"}}},
		{Name: "calendar.update", CLIPath: "event edit", Class: protocol.ClassChange, Available: true,
			Params:    []protocol.Param{id, str("title")},
			CLIRoutes: []protocol.CLIRoute{{OnCode: "has_guests", Command: "calendar.update_meeting"}}},
		{Name: "calendar.update_meeting", Class: protocol.ClassSend, Available: true,
			Params: []protocol.Param{id, str("title"), {Name: "invite", Kind: protocol.KindString, CLIName: "add-guest"}}},
	}})
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		switch {
		case req.Command == "calendar.update":
			return protocol.Event{Type: protocol.TypeError, Code: "has_guests", Msg: "it has guests"}
		case req.Command == "calendar.update_meeting" && declined:
			return protocol.Event{Type: protocol.TypeError, Code: protocol.CodeDeclined, Msg: "you said no"}
		}
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done."}
	}
	return f
}

// dated is a daemon whose mail list answers three pages, newest first: a message a day ago, three
// days ago, and ten days ago, one a page.
func dated(t *testing.T) *fakeConn {
	f := composed(t)
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		if req.Command != "mail.list" {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{}`)}
		}
		page := 1
		if req.Cursor != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(req.Cursor, "c"))
		}
		ago := map[int]int{1: 1, 2: 3, 3: 10}[page]
		date := now().AddDate(0, 0, -ago).UTC().Format(time.RFC3339)
		e := protocol.Event{Type: protocol.TypeResult, Answer: "1 conversation.",
			Payload: json.RawMessage(`{"messages":[{"id":"m` + strconv.Itoa(page) + `","date":"` + date + `","subject":"x"}]}`)}
		if page < 3 {
			e.Next = "c" + strconv.Itoa(page+1)
		}
		return e
	}
	return f
}

// attachmentDaemon answers mail.attachment with file, inline or as a download read in pieces,
// and transfer.upload by keeping what it is sent.
type attachmentDaemon struct {
	name     string
	file     []byte
	inline   bool
	uploaded [][]byte
}

func (d *attachmentDaemon) fake() *fakeConn {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands,
		protocol.Command{Name: "mail.attachment", CLIPath: "mail attachment", Title: "Attachment", Group: "Mail",
			Class: protocol.ClassRead, Read: true, Available: true,
			Params: []protocol.Param{{Name: "id", Kind: protocol.KindString, Required: true}}},
		protocol.Command{Name: "mail.send", CLIPath: "mail send", Title: "Send", Group: "Mail", Class: protocol.ClassSend, Available: true,
			Params: []protocol.Param{{Name: "to", Kind: protocol.KindString, Required: true},
				{Name: "attachments", Kind: protocol.KindObjects, Fields: []protocol.Param{
					{Name: "name", Kind: protocol.KindString}, {Name: "type", Kind: protocol.KindString},
					{Name: "data", Kind: protocol.KindData}, {Name: "upload", Kind: protocol.KindUpload}}}}},
		protocol.Command{Name: "transfer.download", Title: "Download", Group: "Mail", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true},
		protocol.Command{Name: "transfer.upload", Title: "Upload", Group: "Mail", Class: protocol.ClassRead, Read: true,
			Available: true, NotForAgents: true})
	var piece []byte
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		var payload any
		switch req.Command {
		case "mail.attachment":
			if d.inline {
				payload = map[string]any{"size": len(d.file), "name": d.name, "data": base64.StdEncoding.EncodeToString(d.file)}
			} else {
				payload = map[string]any{"size": len(d.file), "name": d.name, "download": "dl"}
			}
		case "transfer.download":
			offset, _ := strconv.Atoi(req.Params["offset"])
			end := min(offset+protocol.TransferChunk, len(d.file))
			payload = map[string]any{"data": base64.StdEncoding.EncodeToString(d.file[offset:end])}
		case "transfer.upload":
			b, _ := base64.StdEncoding.DecodeString(req.Params["data"])
			if req.Params["offset"] == "0" {
				piece = nil
			}
			piece = append(piece, b...)
			if size, _ := strconv.Atoi(req.Params["size"]); len(piece) == size {
				d.uploaded = append(d.uploaded, piece)
			}
			payload = map[string]any{"upload": "up-" + strconv.Itoa(len(d.uploaded))}
		default:
			payload = map[string]any{}
		}
		b, _ := json.Marshal(payload)
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: b}
	}
	return f
}

// paging is a daemon whose search answers page n of three, each but the last with the next cursor.
func paging() *fakeConn {
	f := presenting()
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		page := 1
		if req.Cursor != "" {
			page, _ = strconv.Atoi(strings.TrimPrefix(req.Cursor, "c"))
		}
		e := protocol.Event{Type: protocol.TypeResult, Answer: "1 message. More remain.",
			Payload: json.RawMessage(`{"messages":[{"id":"m` + strconv.Itoa(page) + `","date":"2026-11-18T09:00:00Z","subject":"Page ` + strconv.Itoa(page) + `"}]}`)}
		if page < 3 {
			e.Next = "c" + strconv.Itoa(page+1)
		}
		return e
	}
	return f
}

// failing is a daemon that fails every command with a code, a command to use instead and a param.
func failing() *fakeConn {
	f := presenting()
	f.answer = func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeError, Code: "has_guests", Msg: "it has guests", Use: "contacts.update", Param: "given_name"}
	}
	return f
}

// ran is the commands a run sent, without the lists read to resolve names.
func ran(f *fakeConn) []protocol.CommandRequest {
	var out []protocol.CommandRequest
	for _, req := range f.sent {
		if req.Command != "accounts.list" && req.Command != "mail.folders" && req.Command != "calendar.list" {
			out = append(out, req)
		}
	}
	return out
}

// TestTheCommandLineOverAFakeDaemon is one person's session at the command line: a daemon that
// answers from a catalog, and every kind of command run against it in turn.
func TestTheCommandLineOverAFakeDaemon(t *testing.T) {
	atNoon(t)

	if !t.Run("usage errors are exit 2 and send nothing", func(t *testing.T) {
		for _, args := range [][]string{
			{"teleport"}, {"about", "--nope"}, {"mail", "write"}, {"mail", "write", "a@example.org", "b@example.org"},
			{"mail", "--unread", "--flagged"}, {"mail", "--since", "soon"},
		} {
			f := dated(t)
			if args[0] == "mail" && args[1] == "write" || args[0] == "about" || args[0] == "teleport" {
				f = newFake()
			}
			if code, _, errOut := runCLI(t, f, args...); code != exitUsage || len(ran(f)) != 0 || errOut == "" {
				t.Errorf("%v: exit %d, sent %v, stderr %q", args, code, f.sent, errOut)
			}
		}
		f := newFake()
		if code, _, _ := runCLI(t, f, "mail", "write", "a@example.org"); code != exitDone || f.sent[0].Params["to"] != "a@example.org" {
			t.Errorf("the first required option is taken from a word: %v", f.sent)
		}
	}) {
		return
	}

	if !t.Run("the version and job control are the command line's own", func(t *testing.T) {
		was := Version
		Version = "9.8.7"
		defer func() { Version = was }()
		if code, out, _, modes := runCLIModes(t, newFake(), "--version"); code != 0 || !strings.Contains(out, "9.8.7") || len(modes) != 0 {
			t.Errorf("--version: exit %d, %q, dialed %v", code, out, modes)
		}
		for _, args := range [][]string{{"daemon", "jobs"}, {"daemon", "attach", "j1"}, {"daemon", "cancel", "j1"}} {
			if _, _, _, modes := runCLIModes(t, newFake(), args...); len(modes) != 1 || modes[0] != dialJobControl {
				t.Errorf("%v dialed %v", args, modes)
			}
		}
		for _, args := range [][]string{{"jobs"}, {"attach", "j1"}, {"cancel", "j1"}} {
			if code, _, _ := runCLI(t, newFake(), args...); code != exitUsage {
				t.Errorf("%v: exit %d", args, code)
			}
		}
		if _, _, _, modes := runCLIModes(t, newFake(), "about"); len(modes) != 1 || modes[0] != dialCommand {
			t.Errorf("a command dialed %v", modes)
		}
	}) {
		return
	}

	if !t.Run("help names the groups, a group lists its commands, a command its options and words, and runs nothing", func(t *testing.T) {
		for _, c := range []struct {
			args      []string
			in, notIn []string
		}{
			{nil, []string{"accounts", "mail", "calendar", "accounts add", "event new"}, []string{"accounts addresses add", "accounts set"}},
			{[]string{"help", "accounts"}, []string{"accounts add", "accounts set", "accounts addresses add"}, []string{"event new"}},
			{[]string{"mail", "--help"}, []string{"read", "folders add", "Reply to a message."}, []string{"accounts add"}},
			{[]string{"folders", "--help"}, []string{"folders add", "The account whose folders to list"}, []string{"accounts add"}},
			{[]string{"accounts", "addresses", "add", "--help"},
				[]string{"The account: its address or name", "The other address, such as sales@example.org"}, nil},
			{[]string{"reply", "--help"}, []string{"Reply to a message."}, nil},
			{[]string{"settings", "--help"}, []string{"settings"}, nil},
		} {
			f := grouped()
			code, out, errOut := runCLI(t, f, c.args...)
			if code != exitDone || len(f.sent) != 0 {
				t.Errorf("%v: exit %d, sent %v, stderr %q", c.args, code, f.sent, errOut)
			}
			for _, s := range c.in {
				if !strings.Contains(out, s) {
					t.Errorf("%v: %q not in\n%s", c.args, s, out)
				}
			}
			for _, s := range c.notIn {
				if strings.Contains(out, "  "+s+" ") {
					t.Errorf("%v: %q listed\n%s", c.args, s, out)
				}
			}
		}
		for _, args := range [][]string{{"help", "contacts", "edit"}, {"contacts", "edit", "-h"}} {
			_, out, _ := runCLI(t, presenting(), args...)
			if !strings.Contains(out, "--first-name") || strings.Contains(out, "given_name") {
				t.Errorf("%v lists the protocol's names:\n%s", args, out)
			}
		}
		if code, _, _ := runCLI(t, grouped(), "accounts"); code != exitDone {
			t.Errorf("a group's word that is a command runs it: exit %d", code)
		}
		f := grouped()
		_, _, errOut := runCLI(t, f, "folders", "add", "Receipts")
		if !strings.Contains(errOut, "The account to make it in") || len(ran(f)) != 0 {
			t.Errorf("a missing option says what to write: %q", errOut)
		}
	}) {
		return
	}

	if !t.Run("lists are rows and columns, accounts are numbered, and --json is the payload with its ids", func(t *testing.T) {
		_, out, _ := runCLI(t, grouped(), "accounts")
		if strings.Contains(out, workID) || !lineWith(out, "1", "me@example.org") || !lineWith(out, "2", "me@example.net") {
			t.Errorf("accounts:\n%s", out)
		}
		if _, out, _ = runCLI(t, grouped(), "--json", "accounts"); !strings.Contains(out, workID) {
			t.Errorf("--json:\n%s", out)
		}
		var p map[string]string
		if code, out, _ := runCLI(t, newFake(), "--json", "about"); code != 0 || json.Unmarshal([]byte(out), &p) != nil || p["version"] != "0.3.0" {
			t.Errorf("--json about: exit %d, %q", code, out)
		}
	}) {
		return
	}

	if !t.Run("a change command says its sentence and no more", func(t *testing.T) {
		code, out, _ := runCLI(t, newFake(), "mail", "write", "--to", "a@example.org", "--send")
		if code != exitDone || !strings.Contains(out, "Done.") || strings.Contains(out, "working") {
			t.Errorf("exit %d, %q", code, out)
		}
	}) {
		return
	}

	if !t.Run("a list is the last week unless since says otherwise, filters are flags, and pages are read to the end", func(t *testing.T) {
		f := dated(t)
		_, out, _ := runCLI(t, f, "mail")
		if !strings.Contains(out, "m2") || strings.Contains(out, "m3") || len(f.sent) != 3 {
			t.Errorf("by default: sent %d, %q", len(f.sent), out)
		}
		if _, out, _ = runCLI(t, dated(t), "mail", "--since", "all"); !strings.Contains(out, "m3") {
			t.Errorf("--since all: %q", out)
		}
		if _, out, _ = runCLI(t, dated(t), "mail", "--since", "2026-11-22"); !strings.Contains(out, "m1") || strings.Contains(out, "m2") {
			t.Errorf("--since a day: %q", out)
		}
		for flag, want := range map[string]string{"--unread": "unread", "--flagged": "flagged", "--attachments": "attachments"} {
			f := dated(t)
			runCLI(t, f, "mail", flag)
			if got := f.sent[0].Params["filter"]; got != want {
				t.Errorf("%s sent filter %q", flag, got)
			}
		}
		p := paging()
		_, out, _ = runCLI(t, p, "search", "invoice")
		if len(p.sent) != 3 || !strings.Contains(out, "3 messages.") || strings.Index(out, "m3") < strings.Index(out, "m1") {
			t.Errorf("every page: sent %d, %q", len(p.sent), out)
		}
		p = paging()
		if _, out, _ = runCLI(t, p, "search", "invoice", "--limit", "2"); len(p.sent) != 2 || strings.Contains(out, "m3") {
			t.Errorf("--limit 2: sent %d, %q", len(p.sent), out)
		}
	}) {
		return
	}

	if !t.Run("names become ids, and what is ambiguous or unknown is listed safely and runs nothing", func(t *testing.T) {
		for _, c := range []struct {
			args    []string
			command string
			params  map[string]string
		}{
			{[]string{"mark", "12", "13", "--read"}, "mail.mark", map[string]string{"ids": "12,13", "read": "yes"}},
			{[]string{"mark", "12", "--unread"}, "mail.mark", map[string]string{"ids": "12", "read": "no"}},
			{[]string{"mark", "12", "--flag"}, "mail.mark", map[string]string{"ids": "12", "flagged": "yes"}},
			{[]string{"reply", "7", "--to", "a@example.org"}, "mail.write", map[string]string{"kind": "reply", "id": "7", "to": "a@example.org"}},
			{[]string{"contacts", "edit", "c1", "--phone", "1", "--phone", "2", "--first-name", "Anna"}, "contacts.update",
				map[string]string{"id": "c1", "phones": "1,2", "given_name": "Anna"}},
			{[]string{"contacts", "resolve", "c1", "--keep", "server"}, "contacts.resolve", map[string]string{"id": "c1", "keep": "theirs"}},
			{[]string{"accounts", "check", "me@example.net"}, "accounts.check", map[string]string{"id": "a2"}},
			{[]string{"accounts", "check", "work"}, "accounts.check", map[string]string{"id": "a1"}},
			{[]string{"move", "12", "--to", "receipts"}, "mail.move", map[string]string{"ids": "12", "folder": "f3"}},
			{[]string{"move", "12", "--to", "Archive", "--account", "me@example.net"}, "mail.move",
				map[string]string{"ids": "12", "folder": "f2", "account": "a2"}},
			{[]string{"events", "--calendar", "Work", "--calendar", "home"}, "calendar.events", map[string]string{"calendars": "c1,c2"}},
			{[]string{"event", "new", "Lunch", "with", "Anna", "--calendar", "Work", "--start", "friday", "10:00", "--reminder", "1h"},
				"calendar.create", map[string]string{"title": "Lunch with Anna", "calendar": "c1", "start": "2026-11-27T10:00:00", "reminder": "60"}},
			{[]string{"event", "new", "Lunch", "--start=friday", "10:00"}, "calendar.create",
				map[string]string{"title": "Lunch", "start": "2026-11-27T10:00:00"}},
			{[]string{"event", "new", "Lunch", "--start", "tomorrow"}, "calendar.create", map[string]string{"title": "Lunch", "start": "2026-11-25"}},
		} {
			f := presenting()
			if code, _, errOut := runCLI(t, f, c.args...); code != exitDone {
				t.Errorf("%v: exit %d, %s", c.args, code, errOut)
			} else if got := last(t, f); got.Command != c.command || !maps.Equal(got.Params, c.params) {
				t.Errorf("%v: sent %s %v, want %s %v", c.args, got.Command, got.Params, c.command, c.params)
			}
		}
		for _, args := range [][]string{
			{"contacts", "resolve", "c1", "c2", "--keep", "mine"}, {"contacts", "edit", "c1", "--given_name", "Anna"}, {"write", "--whole"},
			{"move", "12", "--to", "Archive"}, {"move", "12", "--to", "Nowhere"}, {"accounts", "check", "me@example.com"},
			{"send", "--to", "a@example.org", "--no-send"},
		} {
			f := presenting()
			if code, _, errOut := runCLI(t, f, args...); code != exitUsage || len(ran(f)) != 0 || errOut == "" {
				t.Errorf("%v: exit %d, ran %v, stderr %q", args, code, ran(f), errOut)
			}
		}
		f := grouped()
		for word, want := range map[string]string{"1": workID, "hm": homeID, "work": workID, workID: workID} {
			if code, _, _ := runCLI(t, f, "accounts", "check", word); code != exitDone || last(t, f).Params["id"] != want {
				t.Errorf("%q: exit %d, sent %+v", word, code, last(t, f))
			}
		}
		// Names someone else gave reach the terminal on one line, ambiguity lists what tells them apart.
		f = presenting()
		inner := f.answer
		f.answer = func(req protocol.CommandRequest) protocol.Event {
			switch req.Command {
			case "mail.folders":
				return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(
					`{"folders":[{"id":"f1","account":"a1","name":"Team\u001b]0;evil\u0007","path":"Team"},` +
						`{"id":"f2","account":"a1","name":"Team\u001b]0;evil\u0007","path":"Old/Team"}]}`)}
			case "calendar.list":
				return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"calendars":[{"id":"c9","account":"a1","name":"Bills, 2026"}]}`)}
			}
			return inner(req)
		}
		if code, _, errOut := runCLI(t, f, "move", "12", "--to", "Team\x1b]0;evil\x07"); code != exitUsage ||
			strings.ContainsAny(errOut, "\x1b\x07") || !strings.Contains(errOut, "f1") || !strings.Contains(errOut, "f2") {
			t.Errorf("ambiguous: exit %d, stderr %q", code, errOut)
		}
		if code, _, _ := runCLI(t, f, "events", "--calendar", "Bills, 2026"); code != exitDone || last(t, f).Params["calendars"] != "c9" {
			t.Errorf("a name with a comma: exit %d, %v", code, last(t, f).Params)
		}
	}) {
		return
	}

	if !t.Run("an event's command goes to the meeting's where it should, and a decline stops there", func(t *testing.T) {
		for _, c := range []struct {
			args []string
			sent []protocol.CommandRequest
		}{
			{[]string{"event", "new", "Lunch"}, []protocol.CommandRequest{{Command: "calendar.create", Params: map[string]string{"title": "Lunch"}}}},
			{[]string{"event", "new", "Lunch", "--guests", "bo@example.org", "--as", "me@example.org"},
				[]protocol.CommandRequest{{Command: "calendar.create_meeting", Params: map[string]string{"title": "Lunch", "guests": "bo@example.org", "from": "me@example.org"}}}},
			{[]string{"event", "edit", "e1", "--title", "Later"}, []protocol.CommandRequest{
				{Command: "calendar.update", Params: map[string]string{"id": "e1", "title": "Later"}},
				{Command: "calendar.update_meeting", Params: map[string]string{"id": "e1", "title": "Later"}}}},
			{[]string{"event", "edit", "e1", "--add-guest", "cy@example.org"},
				[]protocol.CommandRequest{{Command: "calendar.update_meeting", Params: map[string]string{"id": "e1", "invite": "cy@example.org"}}}},
		} {
			f := routing(false)
			if code, _, errOut := runCLI(t, f, c.args...); code != exitDone || len(f.sent) != len(c.sent) {
				t.Errorf("%v: exit %d, sent %v, %s", c.args, code, f.sent, errOut)
				continue
			}
			for i, want := range c.sent {
				if got := f.sent[i]; got.Command != want.Command || !maps.Equal(got.Params, want.Params) {
					t.Errorf("%v: sent %s %v, want %s %v", c.args, got.Command, got.Params, want.Command, want.Params)
				}
			}
		}
		f := routing(true)
		if code, _, _ := runCLI(t, f, "event", "edit", "e1", "--title", "Later"); code != exitDeclined || len(f.sent) != 2 {
			t.Errorf("declined route: exit %d, sent %v", code, f.sent)
		}
	}) {
		return
	}

	if !t.Run("a secret is asked for on the terminal, never taken from the arguments, and a chosen one is asked twice", func(t *testing.T) {
		f := withAdd(newFake())
		code, errOut := runWithInput(t, f, "hunter2 with spaces\r\nnext line\n", "accounts", "add", "a@example.org", "--name", "Anna")
		if p := f.sent[0].Params; code != 0 || len(f.sent) != 1 || p["password"] != "hunter2 with spaces" || p["name"] != "Anna" {
			t.Errorf("exit %d, %q, sent %v", code, errOut, f.sent)
		}
		for _, args := range [][]string{{"accounts", "add", "a@example.org", "--password", "hunter2"}, {"accounts", "add", "a@example.org", "--password=hunter2"}} {
			f := withAdd(newFake())
			if code, errOut := runWithInput(t, f, "typed\n", args...); code != exitUsage || len(f.sent) != 0 || strings.Contains(errOut, "hunter2") {
				t.Errorf("%v: exit %d, %q, sent %v", args, code, errOut, f.sent)
			}
		}
		if code, _ := runWithInput(t, withAdd(newFake()), "", "accounts", "add", "a@example.org"); code == exitDone {
			t.Errorf("no input to read a password from still added")
		}
		// A provider that signs in in the browser reads no password; servers given by hand do.
		f = withSignIn(newFake())
		code, errOut = runWithInput(t, f, "", "accounts", "add", "a@example.org")
		if got := f.sent[len(f.sent)-1]; code != 0 || got.Command != "accounts.signin" || got.Params["provider"] != "browser-test" || got.Params["password"] != "" {
			t.Errorf("browser sign-in: exit %d, %q, sent %v", code, errOut, f.sent)
		}
		f = withSignIn(newFake())
		if code, _ := runWithInput(t, f, "hunter2\n", "accounts", "add", "a@example.org", "--imap", "imap.example.org"); code != 0 || f.sent[0].Command != "accounts.add" {
			t.Errorf("servers by hand: exit %d, sent %v", code, f.sent)
		}
		cat := protocol.Catalog{Commands: []protocol.Command{{Name: "keys.export", CLIPath: "keys export", Class: protocol.ClassAccounts,
			Available: true, Params: []protocol.Param{{Name: "passphrase", Kind: protocol.KindString, Secret: true, Required: true, Twice: true}}}}}
		f = newFakeWith(cat)
		if code, _ := runWithInput(t, f, "horse battery\nhorse battery\n", "keys", "export"); code != exitDone || f.sent[0].Params["passphrase"] != "horse battery" {
			t.Errorf("twice: exit %d, sent %v", code, f.sent)
		}
		f = newFakeWith(cat)
		if code, _ := runWithInput(t, f, "horse battery\nhorse batery\n", "keys", "export"); code == exitDone || len(f.sent) != 0 {
			t.Errorf("a mismatch: exit %d, sent %v", code, f.sent)
		}
	}) {
		return
	}

	if !t.Run("the terminal answers the setup questions from its input", func(t *testing.T) {
		var shown bytes.Buffer
		ask := terminalAsk(strings.NewReader("y\n\ny\nk\nu\nc\ny\nn\n"), &shown)
		ctx := context.Background()
		list, err := ask(ctx, setupAsk(t, listReport, protocol.AnswerUse, protocol.AnswerCancel))
		if err != nil || list.Text != protocol.AnswerUse || len(list.LeaveOff) != 1 || list.LeaveOff[0] != "bo@example.org" {
			t.Fatalf("list %+v %v", list, err)
		}
		options := []string{protocol.AnswerUse, protocol.AnswerKeep, protocol.AnswerCancel}
		for _, want := range []string{protocol.AnswerKeep, protocol.AnswerUse, protocol.AnswerCancel} {
			if a, err := ask(ctx, setupAsk(t, differenceReport, options...)); err != nil || a.Text != want {
				t.Fatalf("got %+v %v, want %s", a, err, want)
			}
		}
		for _, want := range []string{protocol.AnswerUse, protocol.AnswerCancel} {
			if a, err := ask(ctx, setupAsk(t, sendReport, protocol.AnswerUse, protocol.AnswerCancel)); err != nil || a.Text != want {
				t.Fatalf("send: got %+v %v, want %s", a, err, want)
			}
		}
		if strings.ContainsRune(shown.String(), '‮') {
			t.Error("a direction override from the setup reached the terminal")
		}
		if a, err := ask(ctx, setupAsk(t, differenceReport, options...)); err == nil && a.Text != protocol.AnswerCancel {
			t.Errorf("at the end of the input: %+v", a)
		}
	}) {
		return
	}

	if !t.Run("text comes from a pipe or a file, never from a device or a socket left open", func(t *testing.T) {
		for _, c := range []struct {
			input string
			args  []string
			want  string
		}{
			{"Hello\n", []string{"mail", "write", "--to", "a@example.org"}, "Hello\n"},
			{"Hello\n", []string{"mail", "write", "--to", "a@example.org", "--text", "Hi"}, "Hi"},
			{"Hello\n", []string{"mail", "write", "--to", "a@example.org", "--text", "-"}, "Hello\n"},
			{"", []string{"mail", "write", "--to", "a@example.org"}, ""},
		} {
			f := composed(t)
			if code, errOut := runWithInput(t, f, c.input, c.args...); code != exitDone || last(t, f).Params["text"] != c.want {
				t.Errorf("%v with %q: exit %d, %s, text %q", c.args, c.input, code, errOut, last(t, f).Params["text"])
			}
		}
		for _, args := range [][]string{{"mail", "read", "m5"}, {"--json", "mail", "read", "m5"}} {
			f := composed(t)
			if code, _, _ := runCLI(t, f, args...); code != exitDone {
				t.Fatalf("%v: exit %d", args, code)
			}
			var read, marked bool
			for _, r := range f.sent {
				read = read || r.Command == "mail.read"
				marked = marked || r.Command == "mail.mark" && r.Params["ids"] == "m5" && r.Params["read"] == "yes"
			}
			if !read || !marked {
				t.Errorf("%v: reading did not mark read: %v", args, f.sent)
			}
		}
		leftOpenInputGivesNoText(t)
	}) {
		return
	}

	if !t.Run("an error is words, or JSON with every field under --json, and its pointers are the command line's", func(t *testing.T) {
		if _, _, errOut := runCLI(t, failing(), "mark", "12", "--read"); strings.Contains(errOut, "has_guests") {
			t.Errorf("stderr %q", errOut)
		}
		code, _, errOut := runCLI(t, failing(), "--json", "mark", "12", "--read")
		lines := strings.Split(strings.TrimSpace(errOut), "\n")
		var got protocol.Event
		if code != exitFailed || json.Unmarshal([]byte(lines[len(lines)-1]), &got) != nil || got.Code != "has_guests" || got.Use != "contacts.update" || got.Param != "given_name" {
			t.Errorf("exit %d, stderr %q", code, errOut)
		}
		cat, _ := presenting().Catalog(t.Context())
		if commandPath(cat, "contacts.update") != "outwright contacts edit" || commandPath(cat, "accounts.list") != "" ||
			paramOption(cat, "contacts.update", "given_name") != "--first-name" || paramOption(cat, "calendar.create", "title") != "title" {
			t.Error("a pointer is not said in the command line's terms")
		}
		for code, want := range map[string]int{protocol.CodeDeclined: 3, protocol.CodeRefused: 3, "mail.write_failed": 1} {
			f := newFake()
			f.answer = func(protocol.CommandRequest) protocol.Event {
				return protocol.Event{Type: protocol.TypeError, JobID: "j1", Code: code, Msg: "no"}
			}
			if got, _, _ := runCLI(t, f, "mail", "write", "--to", "a@example.org"); got != want {
				t.Errorf("%s: exit %d, want %d", code, got, want)
			}
		}
	}) {
		return
	}

	t.Run("settings are read and set in words, and an account's are set with the account", func(t *testing.T) {
		f := fakeSettings(newFake())
		f.answer = func(protocol.CommandRequest) protocol.Event {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(`{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"}]}`)}
		}
		code, out, _ := runCLI(t, f, "settings", "get")
		if code != 0 || !lineWith(out, "focused", "on") || !lineWith(out, "sync_window_days", "90 days") || strings.Contains(out, "gate") {
			t.Fatalf("exit %d, %q", code, out)
		}
		if _, out, _ = runCLI(t, f, "--json", "settings", "get", "focused"); strings.TrimSpace(out) != "true" {
			t.Errorf("--json: %q", out)
		}
		if code, _, _ := runCLI(t, f, "settings", "get", "nope"); code != exitFailed {
			t.Errorf("an unknown key: exit %d", code)
		}
		sentValue := func() string { return string(f.settingsSent[len(f.settingsSent)-1].Value) }
		for word, want := range map[string]string{"off": "false", "30 Days": `"30"`, "2026-12-04 17:00": ""} {
			key := "focused"
			switch want {
			case `"30"`:
				key = "sync_window_days"
			case "":
				key = "do_not_disturb"
			}
			runCLI(t, f, "settings", "set", key, word)
			if got := sentValue(); want != "" && got != want || want == "" && !strings.Contains(got, "2026-12-04T17:00:00") {
				t.Errorf("%q went as %s", word, got)
			}
		}
		if code, _, errOut := runCLI(t, f, "settings", "set", "sync_window_days", "11"); code != exitUsage || !strings.Contains(errOut, "90 days") {
			t.Errorf("a value outside the choices: exit %d, %q", code, errOut)
		}
		if code, _, errOut := runCLI(t, f, "settings", "set", "gate.me@example.org.send", "always"); code != exitUsage || !strings.Contains(errOut, "accounts set") {
			t.Errorf("an account's setting: exit %d, %q", code, errOut)
		}
		runCLI(t, f, "settings", "set", "default_signature", "me@example.org")
		if sentValue() != `"me@example.org"` {
			t.Errorf("an address given to a text setting is text: %s", sentValue())
		}
		for _, args := range [][]string{{"settings"}, {"settings", "set", "focused"}, {"settings", "get", "a", "b"}} {
			if code, _, _ := runCLI(t, f, args...); code != exitUsage {
				t.Errorf("%v: exit %d", args, code)
			}
		}
		g := fakeSettings(composed(t))
		if code, _, _ := runCLI(t, g, "accounts", "set", "work", "signature", "Best, J"); code != exitDone || g.settingsSent[len(g.settingsSent)-1].Key != "signature.a1" {
			t.Errorf("an account's setting: exit %d, %+v", code, g.settingsSent)
		}
		if code, _, _ := runCLI(t, g, "accounts", "set", "work", "gate.send", "always"); code != exitDeclined {
			t.Errorf("a gate rule the owner declines: exit %d", code)
		}
		if _, out, _ := runCLI(t, g, "accounts", "get", "work"); !lineWith(out, "Signature", "Hi") {
			t.Errorf("accounts get:\n%s", out)
		}
		g = fakeSettings(composed(t))
		runCLI(t, g, "accounts", "set", "work", "name", "Ann")
		if len(g.settingsSent) != 0 || last(t, g).Command != "accounts.set" {
			t.Errorf("an account's own setting went to the settings: %v", g.settingsSent)
		}
	})
}
