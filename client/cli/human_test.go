// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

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

// outwright alone, and outwright help, name every group with its everyday commands and how to
// see the rest, without listing every command: the others are left to the group's own help.
func TestTheTopLevelNamesTheGroupsNotEveryCommand(t *testing.T) {
	for _, args := range [][]string{{}, {"help"}, {"--help"}} {
		f := grouped()
		code, out, errOut := runCLI(t, f, args...)
		if code != exitDone || len(f.sent) != 0 {
			t.Errorf("%v: exit %d, sent %v, stderr %q", args, code, f.sent, errOut)
			continue
		}
		for _, group := range []string{"accounts", "mail", "calendar"} {
			if !strings.Contains(out, group) {
				t.Errorf("%v: group %s not named:\n%s", args, group, out)
			}
		}
		if !strings.Contains(out, "--help") {
			t.Errorf("%v: no way to a group's help:\n%s", args, out)
		}
		if !strings.Contains(out, "accounts add") || !strings.Contains(out, "event new") {
			t.Errorf("%v: an everyday command not named:\n%s", args, out)
		}
		if strings.Contains(out, "accounts addresses add") || strings.Contains(out, "accounts set") {
			t.Errorf("%v: every command listed:\n%s", args, out)
		}
	}
}

// A group's help lists every command in it and none of another group's, asked as outwright
// <group> --help, outwright help <group>, or the group's word alone when it is no command.
func TestAGroupsHelpListsEveryCommandInIt(t *testing.T) {
	for _, c := range []struct {
		args      []string
		in, notIn []string
	}{
		{[]string{"accounts", "--help"}, []string{"accounts add", "accounts set", "accounts addresses add"}, []string{"read", "event new"}},
		{[]string{"help", "accounts"}, []string{"accounts add", "accounts addresses add"}, []string{"event new"}},
		{[]string{"mail", "--help"}, []string{"read", "folders add", "Reply to a message."}, []string{"accounts add", "event new"}},
		{[]string{"help", "Mail"}, []string{"read", "folders add"}, []string{"accounts add"}},
		{[]string{"mail"}, []string{"read", "folders add"}, []string{"accounts add"}},
		{[]string{"calendar"}, []string{"event new"}, []string{"read"}},
		{[]string{"folders", "--help"}, []string{"folders add"}, []string{"read", "accounts add"}},
	} {
		f := grouped()
		code, out, errOut := runCLI(t, f, c.args...)
		if code != exitDone || len(f.sent) != 0 {
			t.Errorf("%v: exit %d, sent %v, stderr %q", c.args, code, f.sent, errOut)
			continue
		}
		for _, path := range c.in {
			if !strings.Contains(out, path) {
				t.Errorf("%v: %q not listed:\n%s", c.args, path, out)
			}
		}
		for _, path := range c.notIn {
			if strings.Contains(out, "  "+path+" ") {
				t.Errorf("%v: %q of another group listed:\n%s", c.args, path, out)
			}
		}
	}
}

// outwright accounts is still the list of accounts, and a command of one word its own help.
func TestAGroupsWordThatIsACommandStillRunsIt(t *testing.T) {
	f := grouped()
	if code, _, errOut := runCLI(t, f, "accounts"); code != exitDone || len(f.sent) != 1 || f.sent[0].Command != "accounts.list" {
		t.Fatalf("exit %d, sent %v, stderr %q", code, f.sent, errOut)
	}
	f = grouped()
	code, out, _ := runCLI(t, f, "read", "--help")
	if code != exitDone || !strings.Contains(out, "The message, by the id search shows") || strings.Contains(out, "folders add") {
		t.Errorf("read --help: exit %d:\n%s", code, out)
	}
}

// A command's help says what each word given without an option is, as it does for its options.
func TestACommandsHelpSaysWhatEachWordIs(t *testing.T) {
	code, out, _ := runCLI(t, grouped(), "accounts", "addresses", "add", "--help")
	if code != exitDone {
		t.Fatalf("exit %d", code)
	}
	for _, help := range []string{"The account: its address or name, such as me@example.org", "The other address, such as sales@example.org"} {
		if !strings.Contains(out, help) {
			t.Errorf("%q not in the help:\n%s", help, out)
		}
	}
}

// A missing word or option says what to write for it, from its help, and runs nothing.
func TestAMissingValueSaysWhatToWrite(t *testing.T) {
	for _, c := range []struct {
		args []string
		help string
	}{
		{[]string{"accounts", "addresses", "add", "1"}, "The other address, such as sales@example.org"},
		{[]string{"accounts", "addresses", "add"}, "The account: its address or name, such as me@example.org"},
		{[]string{"folders", "add", "Receipts"}, "The account to make it in"},
	} {
		f := grouped()
		code, _, errOut := runCLI(t, f, c.args...)
		if code != exitUsage || len(sentOtherThan(f, "accounts.list")) != 0 {
			t.Errorf("%v: exit %d, sent %v", c.args, code, f.sent)
		}
		if !strings.Contains(errOut, c.help) {
			t.Errorf("%v: %q not said:\n%s", c.args, c.help, errOut)
		}
	}
}

// An account is named by its number in the list of accounts, its initials, its name or its
// address, never only by its id; a number past the list is refused and runs nothing.
func TestAnAccountIsNamedByItsNumber(t *testing.T) {
	for word, want := range map[string]string{"1": workID, "2": homeID, "hm": homeID, "work": workID, "me@example.net": homeID, workID: workID} {
		f := grouped()
		code, _, errOut := runCLI(t, f, "accounts", "check", word)
		last := f.sent[len(f.sent)-1]
		if code != exitDone || last.Command != "accounts.check" || last.Params["id"] != want {
			t.Errorf("%q: exit %d, sent %+v, stderr %q", word, code, last, errOut)
		}
	}
	for _, word := range []string{"0", "3"} {
		f := grouped()
		if code, _, _ := runCLI(t, f, "accounts", "check", word); code != exitUsage || len(sentOtherThan(f, "accounts.list")) != 0 {
			t.Errorf("%q: exit %d, sent %v", word, code, f.sent)
		}
	}
}

// The list of accounts numbers them, the numbers an account is named by, and shows no id; the
// ids stay in --json.
func TestTheListOfAccountsNumbersThem(t *testing.T) {
	_, out, _ := runCLI(t, grouped(), "accounts")
	if strings.Contains(out, workID) || strings.Contains(out, homeID) {
		t.Errorf("an id is shown:\n%s", out)
	}
	rows := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if number, rest, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			rows[number] = rest
		}
	}
	if !strings.Contains(rows["1"], "me@example.org") || !strings.Contains(rows["2"], "me@example.net") {
		t.Errorf("not numbered in order:\n%s", out)
	}
	if _, out, _ := runCLI(t, grouped(), "--json", "accounts"); !strings.Contains(out, workID) {
		t.Errorf("--json without the ids:\n%s", out)
	}
}

// A command whose word also names its group, or starts other commands, shows the group's list
// and its own options: neither is out of reach.
func TestAGroupsCommandKeepsItsOwnHelp(t *testing.T) {
	for _, args := range [][]string{{"folders", "--help"}, {"help", "folders"}} {
		code, out, _ := runCLI(t, grouped(), args...)
		if code != exitDone || !strings.Contains(out, "folders add") || !strings.Contains(out, "The account whose folders to list") {
			t.Errorf("%v: exit %d:\n%s", args, code, out)
		}
	}
}

// Outwright's own commands, which the top level names with the groups, have a help of their own
// too, and asking for it stops nothing.
func TestTheDaemonsAndSettingsHelpAreThere(t *testing.T) {
	for _, args := range [][]string{{"daemon", "--help"}, {"help", "daemon"}, {"settings", "--help"}, {"help", "settings"}} {
		stopped := false
		var out, errOut strings.Builder
		f := grouped()
		env := env{dial: func(context.Context, dialMode) (Conn, error) { return f, nil }, stop: func(bool, bool) error { stopped = true; return nil }}
		code := env.main(args, strings.NewReader(""), &out, &errOut)
		if code != exitDone || stopped || out.Len() == 0 || len(f.sent) != 0 || len(f.settingsSent) != 0 {
			t.Errorf("%v: exit %d, stopped %v, sent %v, stdout %q, stderr %q", args, code, stopped, f.sent, out.String(), errOut.String())
		}
	}
}

// An alias's help says what the alias does, not only what its command does.
func TestAnAliasesHelpIsItsOwn(t *testing.T) {
	if code, out, _ := runCLI(t, grouped(), "reply", "--help"); code != exitDone || !strings.Contains(out, "Reply to a message.") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}
