// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/client/cli"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/protocol"
)

// cliJSON runs the CLI with --json against the daemon in home: its exit code, what it printed and
// what it wrote to its standard error.
func cliJSON(t *testing.T, home string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("OUTWRIGHT_HOME", home)
	var out, errOut bytes.Buffer
	code := cli.Main(append([]string{"--json"}, args...), strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

// ids is the message ids of a list's JSON.
func ids(t *testing.T, out string) []string {
	t.Helper()
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatalf("not a list: %v\n%s", err, out)
	}
	var list []string
	for _, m := range page.Messages {
		list = append(list, m.ID)
	}
	return list
}

// The command line walks a person's mail against a real daemon: a search finds a message, read
// opens it, mark flags it, a folder made by its name takes a message moved to it by that name in
// other letters, the Inbox comes whole or capped by --limit, and what the daemon refuses comes back with the
// command to use instead and the exit codes the CLI promises.
func TestThePersonsWalkThroughTheCommandLine(t *testing.T) {
	d := newDaemonOnFakes(t, true)
	d.env.Sync(t)
	home := d.home

	code, out, errOut := cliJSON(t, home, "mail", "search", `subject:"Message 3"`)
	found := ids(t, out)
	if code != 0 || len(found) != 1 {
		t.Fatalf("search: exit %d, %v: %s", code, found, errOut)
	}
	id := found[0]

	if code, said := cliIn(t, home, "mail", "read", id); code != 0 {
		t.Fatalf("read: exit %d: %s", code, said)
	}

	if code, said := cliIn(t, home, "mail", "mark", id, "--flag"); code != 0 {
		t.Fatalf("mark: exit %d: %s", code, said)
	}
	if code, out, errOut := cliJSON(t, home, "mail", "search", "is:flagged"); code != 0 || !slices.Equal(ids(t, out), []string{id}) {
		t.Fatalf("flagged: exit %d, %s %s", code, out, errOut)
	}

	if code, said := cliIn(t, home, "mail", "folders", "add", "Receipts", "--account", imapserver.User); code != 0 {
		t.Fatalf("folders add: exit %d: %s", code, said)
	}
	if code, said := cliIn(t, home, "mail", "move", id, "--to", "receipts"); code != 0 {
		t.Fatalf("move: exit %d: %s", code, said)
	}
	if code, out, errOut := cliJSON(t, home, "mail", "search", "folder:Receipts"); code != 0 || !slices.Equal(ids(t, out), []string{id}) {
		t.Fatalf("in Receipts: exit %d, %s %s", code, out, errOut)
	}

	code, first, errOut := cliJSON(t, home, "mail", "--since", "all", "--limit", "3")
	if code != 0 || len(ids(t, first)) != 3 {
		t.Fatalf("mail --limit 3: exit %d, %s %s", code, first, errOut)
	}
	// The whole Inbox comes as one list, every page of it, none twice (the fakes' mail is older than the
	// week `mail` shows by default).
	code, whole, errOut := cliJSON(t, home, "mail", "--since", "all")
	all := ids(t, whole)
	if code != 0 || len(all) <= 3 || len(slices.Compact(slices.Sorted(slices.Values(all)))) != len(all) {
		t.Fatalf("mail: exit %d, %v %s", code, all, errOut)
	}
	second := whole
	others := ids(t, second)
	code, _, errOut = cliJSON(t, home, "mail", "move", others[0], "--to", "Trash")
	var refused struct{ Code, Use string }
	if code != 1 || json.Unmarshal([]byte(errOut), &refused) != nil || refused.Use != "mail.delete" {
		t.Fatalf("move to Trash: exit %d, %s", code, errOut)
	}

	if code, said := cliIn(t, home, "mail", "read", "m999999"); code != 1 {
		t.Fatalf("read of no message: exit %d: %s", code, said)
	}
	if code, said := cliIn(t, home, "mail", "mark", id, "--no-such-option"); code != 2 {
		t.Fatalf("an unknown option: exit %d: %s", code, said)
	}
	if end := d.run(t, "about", nil); end.Type != protocol.TypeResult {
		t.Errorf("the daemon after the walk: %+v", end)
	}
}
