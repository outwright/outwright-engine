// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// flush sends the account's queue to the server.
func (f *fixture) flush() {
	f.t.Helper()
	if err := f.env.Coordinator.Queue().Run(ctx, f.account.ID); err != nil {
		f.t.Fatalf("the queue: %v", err)
	}
}

// change runs a change command on ids and answers each id's outcome.
func (f *fixture) change(command string, ids []string, params map[string]string) []mailcmd.Outcome {
	f.t.Helper()
	p := map[string]string{"ids": strings.Join(ids, ",")}
	for k, v := range params {
		p[k] = v
	}
	a, _ := answer[mailcmd.OutcomesAnswer](f, command, p, "")
	return a.Results
}

func allOK(t *testing.T, results []mailcmd.Outcome, ids []string) {
	t.Helper()
	if len(results) != len(ids) {
		t.Fatalf("%d outcomes for %d ids", len(results), len(ids))
	}
	for i, r := range results {
		if r.ID != ids[i] || r.Outcome != mailcmd.OutcomeOK || r.Code != "" {
			t.Errorf("outcome %+v for %s", r, ids[i])
		}
	}
}

// subjectsOn is the subjects of a folder on the server.
func (f *fixture) subjectsOn(path string) []string {
	f.t.Helper()
	var out []string
	for _, m := range f.imap.Messages(path) {
		for _, line := range strings.Split(string(m.Data), "\r\n") {
			if s, ok := strings.CutPrefix(line, "Subject: "); ok {
				out = append(out, s)
			}
		}
	}
	slices.Sort(out)
	return out
}

func (f *fixture) flagsOn(path, subject string) []string {
	f.t.Helper()
	for _, m := range f.imap.Messages(path) {
		if strings.Contains(string(m.Data), "Subject: "+subject+"\r\n") {
			return m.Flags
		}
	}
	f.t.Fatalf("no %q in %s", subject, path)
	return nil
}

// Changing mail: marking, moving, archiving and deleting, here at once and on the server through
// the queue, each id answered for itself.
func TestChangingMail(t *testing.T) {
	push, events := &tellings{}, &told{}
	f := newFixture(t, options{push: push, events: events})
	f.imap.OfferObjectID()
	f.imap.AddFolder("Projects", "")
	f.imap.AddFolder("Projects/Done", "")
	f.imap.AddFolder("Receipts", "")
	f.imap.AddFolder("Labelled", "")
	f.imap.AddFolder("Junk", `\Junk`)
	for _, name := range []string{"Tree", "Tree/Leaf", "Big", "Big/Sub", "Tmp", "Taxes", "Offline"} {
		f.imap.AddFolder(name, "")
	}
	for i := range 11 {
		f.imap.AddFolder(fmt.Sprintf("Rules/%02d", i), "")
	}
	for range 3 {
		f.deliverTo("Big", letter{subject: "b"})
	}
	for range 2 {
		f.deliverTo("Big/Sub", letter{subject: "s"})
	}
	f.deliver(letter{subject: "Kim one", from: "Kim <kim@example.org>"})
	f.deliver(letter{subject: "Kim two", from: "Kim <kim@example.org>"})
	f.deliver(letter{subject: "Block one", from: "A <A@example.org>"})
	f.deliver(letter{subject: "Block two", from: "a@example.org"})
	f.deliver(letter{subject: "Block three", from: "b@example.org"})
	f.deliver(letter{subject: "Block four", from: "c@example.org"})
	f.deliver(letter{subject: "Hostile", from: `"a\"b"@example.org`})
	f.deliver(letter{subject: "Junk me"})
	f.deliver(letter{subject: "Phish me"})
	f.deliver(letter{subject: "Phish me too"})
	f.deliverTo("Archive", letter{subject: "Archived", flags: []string{"$Phishing"}})
	f.deliverTo("Junk", letter{subject: "In Junk", flags: []string{"$Junk", "$Phishing"}})
	f.deliverTo("Projects", letter{subject: "Filed", flags: []string{"$Phishing"}})
	f.deliver(letter{subject: "List mail", from: "news@example.org", headers: f.listHeaders("List-Unsubscribe: <mailto:leave@example.org>")})
	f.deliver(letter{subject: "List page", from: "news@example.org", headers: f.listHeaders("List-Unsubscribe: <https://example.org/leave>")})
	for _, s := range []string{"One", "Two", "To junk", "To folder", "To archive", "Stays", "Keeps its id", "In the first", "Kept 1", "Kept 2"} {
		f.deliver(letter{subject: s})
	}
	for _, l := range []letter{{subject: "Plan", id: "plan@example.org"}, {subject: "Budget", id: "budget@example.org"}} {
		f.imap.AddLabel("INBOX", f.deliverTo("INBOX", l), "Labelled")
	}
	for i := range 10 {
		f.deliver(letter{subject: fmt.Sprintf("Message %d", i)})
	}
	for _, s := range []string{"Binned 1", "Binned 2", "Binned 3"} {
		f.deliverTo("Trash", letter{subject: s})
	}
	// The other accounts' servers belong to the scenario: a step's own t would stop them with the step.
	other := imapserver.Start(t, imapserver.Options{})
	other.AddFolder("Receipts", "")
	other.Deliver([]byte("From: bo@example.org\r\nTo: cy@example.org\r\nSubject: In the second\r\n\r\nHello\r\n"), "INBOX")
	third := imapserver.Start(t, imapserver.Options{})
	third.Deliver([]byte("From: bo@example.org\r\nTo: di@example.org\r\nSubject: In the third\r\n\r\nHello\r\n"), "INBOX")
	f.connect()
	f.env.Sync(t)
	folderID := func(name string) string {
		folders, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", nil, "")
		for _, row := range folders.Folders {
			if row.Account == string(f.account.ID) && (row.Name == name || row.Kind == name) {
				return row.ID
			}
		}
		t.Fatalf("no folder %q", name)
		return ""
	}

	if !t.Run("marking reads and flags here at once and on the server, and a mark of nothing is refused", func(t *testing.T) {
		ids := []string{f.idOf("One"), f.idOf("Two")}
		allOK(t, f.change("mail.mark", ids, map[string]string{"read": "yes", "flagged": "yes"}), ids)
		if got := subjectsOf(f.search("is:read is:flagged").Messages); len(got) != 2 {
			t.Errorf("marked here: %q", got)
		}
		f.flush()
		for _, s := range []string{"One", "Two"} {
			if flags := f.flagsOn("INBOX", s); !slices.Contains(flags, `\Seen`) || !slices.Contains(flags, `\Flagged`) {
				t.Errorf("%s on the server: %v", s, flags)
			}
		}
		allOK(t, f.change("mail.mark", ids[:1], map[string]string{"read": "no"}), ids[:1])
		f.flush()
		if flags := f.flagsOn("INBOX", "One"); slices.Contains(flags, `\Seen`) || !slices.Contains(flags, `\Flagged`) {
			t.Errorf("marked unread, kept flagged: %v", flags)
		}
		if _, err := f.run("mail.mark", map[string]string{"ids": ids[0]}, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a mark of nothing: %v", err)
		}
	}) {
		return
	}
	if !t.Run("a message keeps its id when it moves, is reported as junk and comes back, here and once the server has answered", func(t *testing.T) {
		id := f.idOf("Keeps its id")
		readIn := func(step, kind, name string) {
			t.Helper()
			a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
			if len(a.Messages) != 1 || a.Messages[0].ID != id || a.Messages[0].Subject != "Keeps its id" ||
				(kind != "" && a.Messages[0].FolderKind != kind) || (name != "" && a.Messages[0].FolderName != name) {
				t.Fatalf("%s: %s reads %+v", step, id, a.Messages)
			}
		}
		readIn("in the Inbox", string(model.FolderInbox), "")
		allOK(t, f.change("mail.move", []string{id}, map[string]string{"folder": "Receipts"}), []string{id})
		readIn("moved here", "", "Receipts")
		f.flush()
		f.env.Sync(t)
		readIn("moved on the server", "", "Receipts")
		allOK(t, f.change("mail.report", []string{id}, nil), []string{id})
		f.flush()
		f.env.Sync(t)
		readIn("reported", string(model.FolderJunk), "")
		allOK(t, f.change("mail.report", []string{id}, map[string]string{"notJunk": "yes"}), []string{id})
		f.flush()
		f.env.Sync(t)
		readIn("not junk", string(model.FolderInbox), "")
		allOK(t, f.change("mail.archive", []string{id}, nil), []string{id})
		allOK(t, f.change("mail.move", []string{id}, map[string]string{"kind": "inbox"}), []string{id})
		allOK(t, f.change("mail.report", []string{id}, nil), []string{id})
		allOK(t, f.change("mail.report", []string{id}, map[string]string{"notJunk": "yes"}), []string{id})
		allOK(t, f.change("mail.report", []string{id}, nil), []string{id})
		f.flush()
		f.env.Sync(t)
		readIn("in Junk again at once", string(model.FolderJunk), "")
	}) {
		return
	}
	if !t.Run("a move goes to a folder by id, kind or name and an archive to the Archive, all reaching the server, and a move that names nowhere or two places is refused", func(t *testing.T) {
		junk, folder, archive := f.idOf("To junk"), f.idOf("To folder"), f.idOf("To archive")
		allOK(t, f.change("mail.move", []string{junk}, map[string]string{"kind": "junk"}), []string{junk})
		allOK(t, f.change("mail.move", []string{folder}, map[string]string{"folder": folderID("Projects")}), []string{folder})
		allOK(t, f.change("mail.archive", []string{archive}, nil), []string{archive})
		f.flush()
		for path, want := range map[string][]string{"Junk": {"To junk"}, "Projects": {"To folder"}, "Archive": {"To archive"}} {
			if got := f.subjectsOn(path); !slices.Contains(got, want[0]) {
				t.Errorf("%s holds %q, want %q", path, got, want)
			}
		}
		for _, params := range []map[string]string{{}, {"kind": "junk", "folder": folderID("Projects")}, {"kind": "nowhere"}} {
			params["ids"] = archive
			if _, err := f.run("mail.move", params, ""); code(err) != protocol.CodeResolveFailed {
				t.Errorf("a move %v: %v", params, err)
			}
		}
		id := f.idOf("In the first")
		f.env.AddAccount(t, "Cy", imapserver.User, imapserver.Password,
			mailtest.Loopback(other.Host(), other.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
		f.env.AddAccount(t, "Di", imapserver.User, imapserver.Password,
			mailtest.Loopback(third.Host(), third.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
		ids := []string{id, f.idOf("In the second"), f.idOf("In the third")}
		got := f.change("mail.move", ids, map[string]string{"folder": "receipts"})
		if len(got) != 3 || got[0].Outcome != mailcmd.OutcomeOK || got[1].Outcome != mailcmd.OutcomeOK ||
			got[2].Outcome != mailcmd.OutcomeFailed || got[2].Code != mailcmd.CodeNoFolder || got[2].ID != ids[2] {
			t.Fatalf("outcomes %+v", got)
		}
		f.env.SendChanges(t)
		if got := f.subjectsOn("Receipts"); !slices.Equal(got, []string{"In the first"}) || len(other.Messages("Receipts")) != 1 || len(third.Messages("INBOX")) != 1 {
			t.Errorf("Receipts holds %q, the second's %d, the third's Inbox %d", got, len(other.Messages("Receipts")), len(third.Messages("INBOX")))
		}
		allOK(t, f.change("mail.move", ids[:1], map[string]string{"folder": "Projects/Done"}), ids[:1])
		f.flush()
		if got := f.subjectsOn("Projects/Done"); !slices.Equal(got, []string{"In the first"}) {
			t.Errorf("Projects/Done holds %q", got)
		}
		if got := f.change("mail.move", []string{"m999999"}, map[string]string{"folder": "Receipts"}); len(got) != 1 || got[0].Code != protocol.CodeNotFound {
			t.Errorf("a move of a message not there: %+v", got)
		}
		for _, name := range []string{"mail.mark", "mail.move", "mail.archive", "mail.delete"} {
			spec, ok := f.registry.Lookup(name)
			if !ok || spec.Accounts == nil {
				t.Fatalf("%s names no accounts", name)
			}
			accounts, err := spec.Accounts(ctx, commands.Request{Params: map[string]string{"ids": strings.Join(append(ids, id, "m999999"), ",")}})
			if err != nil || len(accounts) != 3 || accounts[0] != f.account.ID {
				t.Errorf("%s: %v %v", name, accounts, err)
			}
		}
	}) {
		return
	}
	if !t.Run("a change from a folder acts on the copy there and the Inbox's copies stay", func(t *testing.T) {
		labelled := folderID("Labelled")
		opened := map[string]string{}
		for _, r := range f.list(map[string]string{"folder": labelled}).Messages {
			read, _ := answer[mailcmd.SearchAnswer](f, "mail.rows", map[string]string{"ids": r.ID}, "")
			conversation, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": read.Messages[0].Thread}, "")
			for _, m := range conversation.Messages {
				if m.Folder == labelled {
					opened[m.Subject] = m.ID
				}
			}
			if opened[r.Subject] != r.ID {
				t.Errorf("the conversation of %q opened from the label holds %q, not the row opened %q", r.Subject, opened[r.Subject], r.ID)
			}
		}
		plan, budget := opened["Plan"], opened["Budget"]
		if plan == "" || budget == "" {
			t.Fatalf("opened from the label: %v", opened)
		}
		allOK(t, f.change("mail.archive", []string{plan}, nil), []string{plan})
		allOK(t, f.change("mail.move", []string{budget}, map[string]string{"folder": folderID("Receipts")}), []string{budget})
		f.flush()
		inbox := f.subjectsOn("INBOX")
		if !slices.Contains(inbox, "Plan") || !slices.Contains(inbox, "Budget") {
			t.Errorf("the Inbox holds %q", inbox)
		}
		if got := f.subjectsOn("Archive"); !slices.Contains(got, "Plan") {
			t.Errorf("Archive holds %q", got)
		}
	}) {
		return
	}
	if !t.Run("a delete answers each id, counts in its question what goes for good, refuses too many or bad ids and changes an id given twice once", func(t *testing.T) {
		var ids []string
		for i := range 10 {
			ids = append(ids, f.idOf(fmt.Sprintf("Message %d", i)))
		}
		for _, gone := range []string{ids[3], ids[7]} {
			id, _ := model.ParseMessageID(gone)
			f.env.Forget(t, id)
		}
		results := f.change("mail.delete", ids, nil)
		for i, r := range results {
			want := mailcmd.Outcome{ID: ids[i], Outcome: mailcmd.OutcomeOK}
			if i == 3 || i == 7 {
				want = mailcmd.Outcome{ID: ids[i], Outcome: mailcmd.OutcomeFailed, Code: protocol.CodeNotFound}
			}
			if len(results) != 10 || r != want {
				t.Errorf("%d: %+v, want %+v (%d outcomes)", i, r, want, len(results))
			}
		}
		f.flush()
		if got := f.subjectsOn("INBOX"); !slices.Contains(got, "Message 3") || slices.Contains(got, "Message 0") {
			t.Errorf("the server's Inbox holds %q", got)
		}
		if got := f.subjectsOn("Trash"); len(got) != 11 {
			t.Errorf("the server's Trash holds %q", got)
		}
		spec, _ := f.registry.Lookup("mail.delete")
		binned := []string{f.idOf("Kept 1"), f.idOf("Binned 1"), f.idOf("Kept 2"), f.idOf("Binned 2"), f.idOf("Binned 3")}
		for _, c := range []struct {
			ids       []string
			permanent int
		}{{binned, 3}, {binned[:1], 0}} {
			ask := spec.Confirm(commands.Request{Params: map[string]string{"ids": strings.Join(c.ids, ",")}})
			var report struct {
				Messages  int `json:"messages"`
				Permanent int `json:"permanent"`
			}
			if err := json.Unmarshal(ask.Report, &report); err != nil || report.Messages != len(c.ids) || report.Permanent != c.permanent {
				t.Errorf("report %s, want %d of %d for good", ask.Report, c.permanent, len(c.ids))
			}
			want := []string{strconv.Itoa(len(c.ids))}
			if c.permanent > 0 {
				want = append(want, strconv.Itoa(c.permanent))
			}
			if counts := regexp.MustCompile(`\d+`).FindAllString(ask.Text, -1); !slices.Equal(counts, want) {
				t.Errorf("%q states %v, want %v", ask.Text, counts, want)
			}
		}
		many := make([]string, 501)
		for i := range many {
			many[i] = fmt.Sprintf("m%d", i+1)
		}
		for _, bad := range [][]string{many, {binned[0], "f3"}, {binned[0], ""}} {
			if _, err := f.run("mail.delete", map[string]string{"ids": strings.Join(bad, ",")}, ""); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%d ids: %v", len(bad), err)
			}
		}
		once := f.change("mail.delete", []string{binned[0], binned[0]}, nil)
		if len(once) != 1 || once[0].Outcome != mailcmd.OutcomeOK {
			t.Errorf("results %+v", once)
		}
	}) {
		return
	}
	for _, step := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"folders are made, renamed, moved and deleted here and on the server in order, refused with codes, and what waits or was refused is told", f.foldersStep},
		{"a folder delete always asks, counts the subtree, and is of what the owner was asked about", f.folderDeleteStep},
		{"folder sync sets mode and alerts, the Inbox is always synced, push is told, and too many alerts are refused", func(t *testing.T) { f.folderSyncStep(t, push) }},
		{"focus sorts a sender and their mail and tells the lists", func(t *testing.T) { f.focusStep(t, events) }},
		{"blocking sends a sender's mail to Junk, unblocking is the owner's, and a full list refuses one more", f.blocksStep},
		{"a report reaches the server as junk, phishing or not junk", f.reportStep},
		{"unsubscribing asks, sends and refuses a page", f.unsubscribeStep},
		{"new mail is announced once, with who sent it, only while notifications are on", f.noticesStep},
	} {
		if !t.Run(step.name, step.run) {
			return
		}
	}
	if !t.Run("a move to the Trash is refused and points to the delete, and a move with nowhere to go answers for each id", func(t *testing.T) {
		id := f.idOf("Stays")
		if _, err := f.run("mail.move", map[string]string{"ids": id, "kind": "trash"}, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a move by kind to the Trash: %v", err)
		}
		for _, folder := range []string{folderID("trash"), "Trash"} {
			var fail *commands.Failure
			_, err := f.run("mail.move", map[string]string{"ids": id, "folder": folder}, "")
			if code(err) != mailcmd.CodeUseDelete || !errors.As(err, &fail) || fail.Use != "mail.delete" {
				t.Errorf("a move to the Trash %q: %v", folder, err)
			}
		}
		f.flush()
		if got := f.subjectsOn("INBOX"); !slices.Contains(got, "Stays") {
			t.Errorf("the server's Inbox holds %q", got)
		}
		f.env.DropFolders(t, f.account.ID, model.FolderArchive, model.FolderJunk)
		for _, c := range []struct {
			command string
			params  map[string]string
			want    string
		}{
			{"mail.archive", nil, mailcmd.CodeNoArchive},
			{"mail.move", map[string]string{"kind": "junk"}, mailcmd.CodeNoFolder},
			{"mail.move", map[string]string{"folder": "f999999"}, mailcmd.CodeNoFolder},
		} {
			got := f.change(c.command, []string{id}, c.params)
			if len(got) != 1 || got[0].Outcome != mailcmd.OutcomeFailed || got[0].Code != c.want {
				t.Errorf("%s %v: %+v, want %s", c.command, c.params, got, c.want)
			}
		}
		if got := f.change("mail.report", []string{id}, nil); len(got) != 1 || got[0].Outcome != mailcmd.OutcomeFailed || got[0].Code != mailcmd.CodeNoFolder {
			t.Errorf("no Junk: %+v", got)
		}
	}) {
		return
	}
	if !t.Run("a folder change the server refuses is told until the owner dismisses it", f.folderRefusalStep) {
		return
	}
	t.Run("a folder delete with the server gone still asks, without a count", f.folderDeleteOfflineStep)
}
