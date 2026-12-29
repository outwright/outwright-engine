// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/protocol"
)

// composed is a daemon whose catalog is the open build's own, so the command line is held to the
// declarations the commands really make; its lists answer two accounts and three folders.
func composed(t *testing.T) *fakeConn {
	t.Helper()
	f := newFakeWith(compose.Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open"))
	f.answer = func(req protocol.CommandRequest) protocol.Event {
		lists := map[string]string{
			"accounts.list": `{"accounts":[{"id":"a1","name":"Work","address":"me@example.org"},{"id":"a2","name":"Home","address":"me@example.net"}]}`,
			"mail.folders": `{"folders":[{"id":"f1","account":"a1","name":"Archive","path":"Archive"},` +
				`{"id":"f2","account":"a2","name":"Archive","path":"Archive"},{"id":"f3","account":"a1","name":"Receipts","path":"Money/Receipts"}]}`,
		}
		if list, ok := lists[req.Command]; ok && len(req.Params) == 0 {
			return protocol.Event{Type: protocol.TypeResult, Payload: json.RawMessage(list)}
		}
		return protocol.Event{Type: protocol.TypeResult, Answer: "Done.", Payload: json.RawMessage(`{}`)}
	}
	return f
}

// The commands only an app or an agent has a use for are not offered at the command line.
func TestTheAppsOwnCommandsHaveNoCommandLinePath(t *testing.T) {
	cat := composed(t).catalog
	for _, name := range []string{"commands", "about", "accounts.provider", "accounts.dav_confirm", "accounts.addresses.suggest"} {
		for _, c := range cat.Commands {
			if c.Name == name && (c.CLIPath != "" || len(c.CLIAliases) > 0) {
				t.Errorf("%s has the path %q and aliases %v", name, c.CLIPath, c.CLIAliases)
			}
		}
	}
	for _, path := range []string{"commands", "about", "accounts provider", "accounts dav-confirm", "accounts addresses suggest"} {
		words := strings.Fields(path)
		if at := find(cat, words); at.cmd != nil && at.words == len(words) {
			t.Errorf("%q runs %s", path, at.cmd.Name)
		}
	}
}

// Every path and alias of the open build runs its command with the params a person means.
func TestTheCommandLineRunsTheOpenBuildsCommands(t *testing.T) {
	for _, c := range []struct {
		args    []string
		command string
		params  map[string]string
	}{
		{[]string{"mail"}, "mail.list", map[string]string{}},
		{[]string{"mail", "receipts"}, "mail.list", map[string]string{"folder": "f3"}},
		{[]string{"mail", "unread"}, "mail.unread_count", map[string]string{}},
		{[]string{"mail", "mark", "all"}, "mail.mark_all_read", map[string]string{}},
		{[]string{"mail", "outbox"}, "mail.pending", map[string]string{}},
		{[]string{"mail", "outbox", "retry", "p4"}, "mail.pending_retry", map[string]string{"id": "p4"}},
		{[]string{"mail", "outbox", "discard", "p4"}, "mail.pending_discard", map[string]string{"id": "p4"}},
		{[]string{"mail", "thread", "t5"}, "mail.thread", map[string]string{"thread": "t5"}},
		{[]string{"refresh"}, "sync.refresh", map[string]string{}},
		{[]string{"refresh", "me@example.net"}, "sync.refresh", map[string]string{"account": "a2"}},
		{[]string{"mail", "send", "--to", "a@example.org", "--text", "hi"}, "mail.write",
			map[string]string{"send": "yes", "to": "a@example.org", "text": "hi"}},
		{[]string{"mail", "send", "a@example.org", "--text", "hi"}, "mail.write",
			map[string]string{"send": "yes", "to": "a@example.org", "text": "hi"}},
		{[]string{"mail", "reply", "7"}, "mail.write", map[string]string{"kind": "reply", "id": "7"}},
		{[]string{"mail", "reply-all", "7"}, "mail.write", map[string]string{"kind": "replyAll", "id": "7"}},
		{[]string{"mail", "forward", "7", "--to", "a@example.org"}, "mail.write", map[string]string{"kind": "forward", "id": "7", "to": "a@example.org"}},
		{[]string{"mail", "draft", "7", "--send"}, "mail.write", map[string]string{"kind": "draft", "id": "7", "send": "yes"}},
		{[]string{"mail", "write", "--to", "a@example.org", "--subject", "Hi"}, "mail.write", map[string]string{"to": "a@example.org", "subject": "Hi"}},
		{[]string{"mail", "mark", "12", "13", "--unread"}, "mail.mark", map[string]string{"ids": "12,13", "read": "no"}},
		{[]string{"mail", "mark", "12", "--flag"}, "mail.mark", map[string]string{"ids": "12", "flagged": "yes"}},
		{[]string{"mail", "mark", "12", "--unflag"}, "mail.mark", map[string]string{"ids": "12", "flagged": "no"}},
		{[]string{"mail", "search", "from:bo", "invoice"}, "mail.search", map[string]string{"query": "from:bo invoice"}},
		{[]string{"mail", "search", "invoice", "--on-server"}, "mail.search", map[string]string{"query": "invoice", "server": "yes"}},
		{[]string{"mail", "read", "m5"}, "mail.read", map[string]string{"id": "m5"}},
		{[]string{"mail", "move", "12", "13", "--to", "Receipts"}, "mail.move", map[string]string{"ids": "12,13", "folder": "Receipts"}},
		// A folder two accounts have goes as its name: each message's own account's.
		{[]string{"mail", "move", "12", "--to", "Archive"}, "mail.move", map[string]string{"ids": "12", "folder": "Archive"}},
		{[]string{"mail", "move", "12", "--kind", "archive"}, "mail.move", map[string]string{"ids": "12", "kind": "archive"}},
		{[]string{"mail", "archive", "12", "13"}, "mail.archive", map[string]string{"ids": "12,13"}},
		{[]string{"mail", "delete", "12"}, "mail.delete", map[string]string{"ids": "12"}},
		{[]string{"mail", "report", "junk", "12", "13"}, "mail.report", map[string]string{"ids": "12,13"}},
		{[]string{"mail", "report", "phishing", "12", "13"}, "mail.report", map[string]string{"ids": "12,13", "phishing": "yes"}},
		{[]string{"mail", "report", "not-junk", "12"}, "mail.report", map[string]string{"ids": "12", "notJunk": "yes"}},
		{[]string{"mail", "block", "12", "13"}, "mail.block", map[string]string{"ids": "12,13"}},
		{[]string{"mail", "unblock", "--account", "work", "bo@example.org"}, "mail.unblock", map[string]string{"account": "a1", "address": "bo@example.org"}},
		{[]string{"mail", "blocked"}, "mail.blocked", map[string]string{}},
		{[]string{"accounts", "autoreplies", "work"}, "accounts.autoreplies", map[string]string{"account": "a1"}},
		{[]string{"accounts", "autoreplies", "set", "work", "--enabled", "--message", "Away"}, "accounts.autoreplies.set",
			map[string]string{"account": "a1", "enabled": "yes", "message": "Away"}},
		{[]string{"mail", "write", "7", "--kind", "reply-all"}, "mail.write", map[string]string{"kind": "replyAll", "id": "7"}},
		{[]string{"mail", "folders", "work"}, "mail.folders", map[string]string{"account": "a1"}},
		{[]string{"mail", "folders", "add", "Bills", "--under", "receipts"}, "mail.folder_create", map[string]string{"name": "Bills", "parent": "f3"}},
		{[]string{"mail", "folders", "rename", "receipts", "Bills"}, "mail.folder_rename", map[string]string{"id": "f3", "name": "Bills"}},
		{[]string{"mail", "folders", "move", "receipts"}, "mail.folder_move", map[string]string{"id": "f3"}},
		{[]string{"mail", "folders", "delete", "Money/Receipts"}, "mail.folder_delete", map[string]string{"id": "f3"}},
		{[]string{"accounts", "list"}, "accounts.list", map[string]string{}},
		{[]string{"accounts", "check", "me@example.org"}, "accounts.check", map[string]string{"id": "a1"}},
		{[]string{"accounts", "get", "home"}, "accounts.get", map[string]string{"id": "a2"}},
		{[]string{"accounts", "set", "work", "name", "Ann", "Smith"}, "accounts.set",
			map[string]string{"account": "a1", "name": "Ann Smith"}},
		{[]string{"accounts", "set", "work", "sender-name", "Ann"}, "accounts.set", map[string]string{"account": "a1", "sender_name": "Ann"}},
		{[]string{"accounts", "set", "work", "username", "ann"}, "accounts.set", map[string]string{"account": "a1", "user": "ann"}},
		{[]string{"accounts", "set", "work", "imap", "imap.example.org:993"}, "accounts.set",
			map[string]string{"account": "a1", "imap": "imap.example.org:993"}},
		{[]string{"accounts", "set", "work", "calendar-address", "https://dav.example.org/"}, "accounts.set",
			map[string]string{"account": "a1", "caldav": "https://dav.example.org/"}},
		{[]string{"accounts", "set", "me@example.net", "contacts-address", ""}, "accounts.set",
			map[string]string{"account": "a2", "carddav": ""}},
		// The password is asked for, and only for the password.
		{[]string{"accounts", "set", "work", "password"}, "accounts.set",
			map[string]string{"account": "a1", "password": "secret"}},
		{[]string{"accounts", "addresses", "work"}, "accounts.addresses", map[string]string{"id": "a1"}},
		{[]string{"accounts", "addresses", "remove", "work", "sales@example.org"}, "accounts.addresses.remove",
			map[string]string{"id": "a1", "address": "sales@example.org"}},
		{[]string{"accounts", "add", "me@example.org", "--username", "me", "--calendar-address", "https://dav.example.org/",
			"--imap", "imap.example.org", "--no-calendars"}, "accounts.add",
			map[string]string{"email": "me@example.org", "user": "me", "caldav": "https://dav.example.org/", "imap": "imap.example.org",
				"calendars": "no", "password": "secret"}},
		{[]string{"setup", "preview"}, "setup.items", map[string]string{}},
		{[]string{"setup", "receive"}, "setup.pair", map[string]string{"code": "secret"}},
		{[]string{"event", "new", "Review", "--start", "2026-12-01 10:00", "--zone", "Europe/Stockholm", "--repeat", "weekly, 10 times"}, "calendar.create",
			map[string]string{"title": "Review", "start": "2026-12-01T10:00:00", "zone": "Europe/Stockholm", "repeat": "weekly, 10 times"}},
		{[]string{"event", "edit", "e1", "--start", "2026-12-04 14:00", "--drop-changes"}, "calendar.update",
			map[string]string{"id": "e1", "start": "2026-12-04T14:00:00", "drop_changes": "yes"}},
	} {
		f := composed(t)
		// The input answers a password or code asked for; a message's text would take it too.
		input := ""
		if c.params["password"] != "" || c.params["code"] != "" {
			input = "secret\n"
		}
		code, errOut := runWithInput(t, f, input, c.args...)
		if code != exitDone {
			t.Errorf("%v: exit %d, %s", c.args, code, errOut)
			continue
		}
		got := last(t, f)
		for _, sent := range f.sent {
			if sent.Command == c.command {
				got = sent
			}
		}
		if params := withoutDefaults(f.catalog, got); got.Command != c.command || !maps.Equal(params, c.params) {
			t.Errorf("%v: sent %s %v, want %s %v", c.args, got.Command, params, c.command, c.params)
		}
	}
}

// withoutDefaults is the params sent, those the command's declaration defaults left out.
func withoutDefaults(cat protocol.Catalog, req protocol.CommandRequest) map[string]string {
	out := maps.Clone(req.Params)
	for _, c := range cat.Commands {
		if c.Name != req.Command {
			continue
		}
		for _, p := range c.Params {
			if v, ok := out[p.Name]; ok && p.Default != "" && v == p.Default {
				delete(out, p.Name)
			}
		}
	}
	return out
}

// The paths that are gone, and the options renamed, are usage errors: nothing runs.
func TestTheOldNamesAreGone(t *testing.T) {
	for _, args := range [][]string{
		{"folder-create", "--name", "Bills"},
		{"setup", "items"},
		{"diagnostics", "journal"},
		{"search", "--server", "invoice"},
		{"move", "12", "--folder", "f3"},
		{"write", "--attachments", "a.pdf"},
		{"accounts", "add", "me@example.org", "--user", "me"},
		{"accounts", "signin", "me@example.org", "--provider", "microsoft"},
		{"accounts", "addresses", "add", "work", "sales@example.org", "--from_server"},
		{"write", "--html", "<p>hi</p>"},
	} {
		f := composed(t)
		code, errOut := runWithInput(t, f, "secret\n", args...)
		ran := 0
		for _, r := range f.sent {
			if r.Command != "accounts.list" && r.Command != "mail.folders" {
				ran++
			}
		}
		if code != exitUsage || ran != 0 {
			t.Errorf("%v: exit %d, ran %d, stderr %q", args, code, ran, errOut)
		}
	}
}

// A password written after accounts set <account> password is refused before anything is asked for
// or sent: it is asked for apart, never given in the command.
func TestAPasswordWrittenInAccountsSetIsRefused(t *testing.T) {
	f := composed(t)
	code, errOut := runWithInput(t, f, "typed\n", "accounts", "set", "work", "password", "hunter2")
	if code != exitUsage || strings.Contains(errOut, "hunter2") {
		t.Errorf("exit %d, %q", code, errOut)
	}
	for _, req := range f.sent {
		if req.Command == "accounts.set" {
			t.Errorf("sent %v", req)
		}
	}
}

// An empty answer when accounts set <account> password asks for the password sends nothing: an
// account needs one.
func TestAnEmptyPasswordInAccountsSetSendsNothing(t *testing.T) {
	f := composed(t)
	if code, _ := runWithInput(t, f, "\n", "accounts", "set", "work", "password"); code == exitDone {
		t.Errorf("exit %d", code)
	}
	for _, req := range f.sent {
		if req.Command == "accounts.set" {
			t.Errorf("sent %v", req)
		}
	}
}

// A setting that is none, or one with no value, is a usage error: nothing is asked for or sent.
func TestAccountsSetNeedsASettingAndItsValue(t *testing.T) {
	for _, args := range [][]string{
		{"accounts", "set", "work"}, {"accounts", "set", "work", "colour", "red"}, {"accounts", "set", "work", "name"},
	} {
		f := composed(t)
		if code, _ := runWithInput(t, f, "typed\n", args...); code != exitUsage {
			t.Errorf("%v: exit %d", args, code)
		}
		for _, req := range f.sent {
			if req.Command == "accounts.set" {
				t.Errorf("%v: sent %v", args, req)
			}
		}
	}
}

// Once the setting is named, what follows is its value, whatever it looks like: a value may begin with
// two dashes, and a password written there is refused without being printed back.
func TestAccountsSetTakesEverythingAfterTheSettingAsItsValue(t *testing.T) {
	f := composed(t)
	if code, errOut := runWithInput(t, f, "", "accounts", "set", "work", "name", "--Ann", "Smith"); code != exitDone {
		t.Fatalf("exit %d, %s", code, errOut)
	}
	if got := last(t, f); got.Command != "accounts.set" || got.Params["name"] != "--Ann Smith" {
		t.Errorf("sent %v", got)
	}
	f = composed(t)
	code, errOut := runWithInput(t, f, "typed\n", "accounts", "set", "work", "password", "--Tr0ub4dor")
	if code != exitUsage || strings.Contains(errOut, "Tr0ub4dor") {
		t.Errorf("exit %d, %q", code, errOut)
	}
	for _, req := range f.sent {
		if req.Command == "accounts.set" {
			t.Errorf("sent %v", req)
		}
	}
}

// After the setting word the rest is the value, whatever it is: a value that is --json or --help, or
// ends in either, is the value and no flag. The flags before the setting word still are.
func TestAccountsSetTakesFlagLikeWordsAfterTheSettingLiterally(t *testing.T) {
	for _, c := range []struct {
		args []string
		name string
	}{
		{[]string{"accounts", "set", "work", "name", "--json"}, "--json"},
		{[]string{"accounts", "set", "work", "name", "Ann", "--help"}, "Ann --help"},
		{[]string{"accounts", "set", "work", "name", "-h"}, "-h"},
		{[]string{"accounts", "set", "--json", "work", "name", "Ann"}, "Ann"},
	} {
		f := composed(t)
		if code, errOut := runWithInput(t, f, "", c.args...); code != exitDone {
			t.Errorf("%v: exit %d, %s", c.args, code, errOut)
			continue
		}
		if got := last(t, f); got.Command != "accounts.set" || got.Params["name"] != c.name {
			t.Errorf("%v: sent %v", c.args, got)
		}
	}
	// A flag before the setting word is still a flag: --help asks for the help, and sends nothing.
	f := composed(t)
	if code, _ := runWithInput(t, f, "", "accounts", "set", "--help", "work", "name", "Ann"); code != exitDone {
		t.Errorf("exit %d", code)
	}
	for _, req := range f.sent {
		if req.Command == "accounts.set" {
			t.Errorf("sent %v", req)
		}
	}
}

// Every command starts with its group's word (an event's with event or events), so the overview's
// groups are what a person types; refresh alone stands at the top. Each group's help, and a
// command's, is there to see.
func TestEveryCommandStartsWithItsGroup(t *testing.T) {
	cat := composed(t).catalog
	for _, g := range groups(cat) {
		for _, c := range g.commands {
			paths := []string{c.CLIPath}
			for _, a := range c.CLIAliases {
				paths = append(paths, a.Path)
			}
			for _, path := range paths {
				first, _, _ := strings.Cut(path, " ")
				if first != g.word() && !(g.word() == "events" && first == "event") && path != "refresh" {
					t.Errorf("%s: %q is not under %s", c.Name, path, g.word())
				}
			}
		}
	}
	for _, args := range [][]string{{"mail"}, {"mail", "send", "--help"}, {"mail", "folders", "add", "--help"}, {"setup", "import", "--help"},
		{"mail", "--help"}} {
		if code, _, errOut := runCLI(t, composed(t), args...); code != exitDone {
			t.Errorf("%v: exit %d, %s", args, code, errOut)
		}
	}
	if at := find(cat, []string{"diagnostics", "log"}); at.cmd != nil && at.words == 2 {
		t.Error("diagnostics log is still a command")
	}
}

// A choice that is the app's own (refresh's shown, what is on its screen) is not offered at the
// command line, and given there is a usage error that sends nothing.
func TestAnAppsChoiceIsNotTaken(t *testing.T) {
	f := composed(t)
	if code, _, _ := runCLI(t, f, "refresh", "--area", "shown"); code != exitUsage || len(f.sent) != 0 {
		t.Errorf("exit %d, sent %v", code, f.sent)
	}
	if _, out, _ := runCLI(t, composed(t), "refresh", "--help"); strings.Contains(out, "shown") {
		t.Errorf("help offers shown:\n%s", out)
	}
}

// A path that takes its own words fills those params from them, in order.
func TestAnAliasTakesItsOwnWords(t *testing.T) {
	f := newFakeWith(protocol.Catalog{Commands: []protocol.Command{{Name: "keys.delete", CLIPath: "keys delete", Class: protocol.ClassChange,
		Available: true, Params: []protocol.Param{{Name: "account", Kind: protocol.KindString, Positional: 1},
			{Name: "address", Kind: protocol.KindString}, {Name: "fingerprint", Kind: protocol.KindString}},
		CLIAliases: []protocol.CLIAlias{{Path: "keys forget", Words: []string{"address", "fingerprint"}}}}}})
	if code, _, errOut := runCLI(t, f, "keys", "forget", "bo@example.org", "3F2A9C1D"); code != exitDone {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if p := last(t, f).Params; p["address"] != "bo@example.org" || p["fingerprint"] != "3F2A9C1D" || p["account"] != "" {
		t.Errorf("sent %v", p)
	}
	if _, _, _ = runCLI(t, f, "keys", "delete", "me@example.org"); last(t, f).Params["account"] != "me@example.org" {
		t.Errorf("delete sent %v", last(t, f).Params)
	}
}

// A word a command needs is needed: refused when missing, before anything is sent; an attachment
// is counted from 1.
func TestNeededWordsAreNeeded(t *testing.T) {
	for _, args := range [][]string{{"mail", "reply"}, {"mail", "forward"}, {"mail", "draft"}, {"mail", "folders", "add"},
		{"mail", "folders", "rename", "receipts"}, {"mail", "folders", "delete"}, {"mail", "attachment", "m5", "0"}, {"mail", "report", "m5"}} {
		f := composed(t)
		if code, _, _ := runCLI(t, f, args...); code != exitUsage || len(f.sent) != 0 && last(t, f).Command != "accounts.list" && last(t, f).Command != "mail.folders" {
			t.Errorf("%v: exit %d, sent %v", args, code, f.sent)
		}
	}
}

// An attachment is counted from 1 at the command line: the first goes as the daemon's 0.
func TestAttachmentsCountFromOne(t *testing.T) {
	t.Chdir(t.TempDir())
	f := composed(t)
	runCLI(t, f, "mail", "attachment", "m5", "1")
	if p := last(t, f).Params; last(t, f).Command != "mail.attachment" || p["index"] != "0" {
		t.Errorf("sent %v", f.sent)
	}
}
