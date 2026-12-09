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

// mail.mark marks read and flags, here at once and on the server through the queue.
func TestMarkReachesTheServer(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "One"})
	f.deliver(letter{subject: "Two"})
	f.connect()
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
}

// mail.move moves to a folder by its id or by its kind, and mail.archive to the Archive.
func TestMoveAndArchiveReachTheServer(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "To junk"})
	f.deliver(letter{subject: "To folder"})
	f.deliver(letter{subject: "To archive"})
	f.imap.AddFolder("Projects", "")
	f.imap.AddFolder("Junk", `\Junk`)
	f.connect()
	var projects string
	folders, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", nil, "")
	for _, row := range folders.Folders {
		if row.Name == "Projects" {
			projects = row.ID
		}
	}

	junk, folder, archive := f.idOf("To junk"), f.idOf("To folder"), f.idOf("To archive")
	allOK(t, f.change("mail.move", []string{junk}, map[string]string{"kind": "junk"}), []string{junk})
	allOK(t, f.change("mail.move", []string{folder}, map[string]string{"folder": projects}), []string{folder})
	allOK(t, f.change("mail.archive", []string{archive}, nil), []string{archive})
	f.flush()
	for path, want := range map[string][]string{"INBOX": nil, "Junk": {"To junk"}, "Projects": {"To folder"}, "Archive": {"To archive"}} {
		if got := f.subjectsOn(path); !slices.Equal(got, want) {
			t.Errorf("%s holds %q, want %q", path, got, want)
		}
	}
	for _, params := range []map[string]string{{}, {"kind": "junk", "folder": projects}, {"kind": "nowhere"}} {
		params["ids"] = archive
		if _, err := f.run("mail.move", params, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a move %v: %v", params, err)
		}
	}
}

// #140: a conversation opened from a folder (a label holding the same mail as the Inbox, one id
// across folders) holds the copies there, the row opened among them, so a move or an archive of
// it acts on those; the Inbox's copies stay where they are.
func TestAChangeFromAFolderActsOnTheCopyThere(t *testing.T) {
	f := newFixture(t)
	f.imap.OfferObjectID()
	f.imap.AddFolder("Projects", "")
	f.imap.AddFolder("Done", "")
	for _, l := range []letter{{subject: "Plan", id: "plan@example.org"}, {subject: "Budget", id: "budget@example.org"}} {
		f.imap.AddLabel("INBOX", f.deliverTo("INBOX", l), "Projects")
	}
	f.connect()
	f.env.Sync(t)
	ids := map[string]string{}
	folders, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", nil, "")
	for _, row := range folders.Folders {
		ids[row.Name] = row.ID
	}
	// Each row of Projects opened as the app opens it: its row read again, then its thread.
	opened := map[string]string{}
	for _, r := range f.list(map[string]string{"folder": ids["Projects"]}).Messages {
		read, _ := answer[mailcmd.SearchAnswer](f, "mail.rows", map[string]string{"ids": r.ID}, "")
		if len(read.Messages) != 1 {
			t.Fatalf("mail.rows of %s: %+v", r.ID, read.Messages)
		}
		conversation, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": read.Messages[0].Thread}, "")
		for _, m := range conversation.Messages {
			if m.Folder == ids["Projects"] {
				opened[m.Subject] = m.ID
			}
		}
		if opened[r.Subject] != r.ID {
			t.Errorf("the conversation of %q opened from Projects holds %q, not the row opened %q", r.Subject, opened[r.Subject], r.ID)
		}
	}
	plan, budget := opened["Plan"], opened["Budget"]
	if plan == "" || budget == "" {
		t.Fatalf("opened from Projects: %v", opened)
	}

	allOK(t, f.change("mail.archive", []string{plan}, nil), []string{plan})
	allOK(t, f.change("mail.move", []string{budget}, map[string]string{"folder": ids["Done"]}), []string{budget})
	f.flush()
	for path, want := range map[string][]string{"INBOX": {"Budget", "Plan"}, "Projects": nil, "Done": {"Budget"}, "Archive": {"Plan"}} {
		if got := f.subjectsOn(path); !slices.Equal(got, want) {
			t.Errorf("%s holds %q, want %q", path, got, want)
		}
	}
}

// #140: a conversation of a label's list, read with the label's folder as the list reads it to
// act on its rows, is every copy of it the label holds, not only the row itself: the Inbox's
// copies of the same mail do not take their places. The thread may be named from another folder.
func TestAFoldersConversationIsTheCopiesThere(t *testing.T) {
	f := newFixture(t)
	f.imap.OfferObjectID()
	f.imap.AddFolder("Projects", "")
	for _, l := range []letter{{subject: "Plan", id: "plan@example.org"}, {subject: "Re: Plan", id: "re@example.org", inReplyTo: "plan@example.org"}} {
		f.imap.AddLabel("INBOX", f.deliverTo("INBOX", l), "Projects")
	}
	f.connect()
	f.env.Sync(t)
	projects := ""
	folders, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", nil, "")
	for _, row := range folders.Folders {
		if row.Name == "Projects" {
			projects = row.ID
		}
	}
	listed := f.list(map[string]string{"folder": projects}).Messages
	inbox := f.list(map[string]string{"folder": f.inboxID()}).Messages
	if len(listed) != 1 || len(inbox) != 1 {
		t.Fatalf("Projects lists %+v, the Inbox %+v", listed, inbox)
	}
	for _, thread := range []string{listed[0].Thread, inbox[0].Thread} {
		in, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": thread, "folder": projects}, "")
		var got []string
		for _, m := range in.Messages {
			if m.Folder == projects {
				got = append(got, m.Subject)
			}
		}
		if !slices.Equal(got, []string{"Plan", "Re: Plan"}) {
			t.Errorf("thread %s in Projects holds %q", thread, got)
		}
	}
}

// A move to the Trash is a delete, which the owner's delete rule governs: mail.move takes no
// Trash, by kind, by a folder's id or by its name, and points to mail.delete; nothing is moved.
func TestAMoveToTheTrashIsRefused(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Stays"})
	f.connect()
	var trash string
	folders, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", nil, "")
	for _, row := range folders.Folders {
		if row.Kind == string(model.FolderTrash) {
			trash = row.ID
		}
	}
	id := f.idOf("Stays")
	if _, err := f.run("mail.move", map[string]string{"ids": id, "kind": "trash"}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a move by kind to the Trash: %v", err)
	}
	_, err := f.run("mail.move", map[string]string{"ids": id, "folder": trash}, "")
	var fail *commands.Failure
	if code(err) != mailcmd.CodeUseDelete || !errors.As(err, &fail) || fail.Use != "mail.delete" {
		t.Errorf("a move to the Trash's id: %v", err)
	}
	// By its name, the Trash of every message's account refuses the move as a whole, as by its id.
	_, err = f.run("mail.move", map[string]string{"ids": id, "folder": "Trash"}, "")
	if code(err) != mailcmd.CodeUseDelete || !errors.As(err, &fail) || fail.Use != "mail.delete" {
		t.Errorf("a move to the Trash's name: %v", err)
	}
	f.flush()
	if got := f.subjectsOn("INBOX"); !slices.Equal(got, []string{"Stays"}) {
		t.Errorf("the server's Inbox holds %q", got)
	}
	if got := f.search("folder:trash").Messages; len(got) != 0 {
		t.Errorf("the Trash here holds %d", len(got))
	}
}

// A move to a folder the account does not have, or to a kind it has none of, fails for that id
// with no_folder; an archive where there is no Archive with no_archive.
func TestAMoveWithNowhereToGoAnswersPerID(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Stays"})
	f.connect()
	f.env.DropFolders(t, f.account.ID, model.FolderArchive, model.FolderJunk)
	id := f.idOf("Stays")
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
	if got := subjectsOf(f.search("folder:inbox").Messages); !slices.Equal(got, []string{"Stays"}) {
		t.Errorf("the Inbox holds %q", got)
	}
}

// mail.delete on ten ids, two of them gone: eight are deleted, here and on the server, and each
// of the two answers not_found.
func TestDeleteOfTenWithTwoGoneAnswersEach(t *testing.T) {
	f := newFixture(t)
	for i := range 10 {
		f.deliver(letter{subject: fmt.Sprintf("Message %d", i)})
	}
	f.connect()
	var ids []string
	for i := range 10 {
		ids = append(ids, f.idOf(fmt.Sprintf("Message %d", i)))
	}
	for _, gone := range []string{ids[3], ids[7]} {
		id, _ := model.ParseMessageID(gone)
		f.env.Forget(t, id)
	}

	results := f.change("mail.delete", ids, nil)
	if len(results) != 10 {
		t.Fatalf("%d outcomes", len(results))
	}
	for i, r := range results {
		want := mailcmd.Outcome{ID: ids[i], Outcome: mailcmd.OutcomeOK}
		if i == 3 || i == 7 {
			want = mailcmd.Outcome{ID: ids[i], Outcome: mailcmd.OutcomeFailed, Code: protocol.CodeNotFound}
		}
		if r != want {
			t.Errorf("%d: %+v, want %+v", i, r, want)
		}
	}
	f.flush()
	if got := f.subjectsOn("INBOX"); !slices.Equal(got, []string{"Message 3", "Message 7"}) {
		t.Errorf("the server's Inbox holds %q", got)
	}
	if got := f.subjectsOn("Trash"); len(got) != 8 {
		t.Errorf("the server's Trash holds %q", got)
	}
	if got := f.search("folder:trash").Messages; len(got) != 8 {
		t.Errorf("the Trash here holds %d", len(got))
	}
}

// A change takes at most 500 ids, and text that is no message's id does nothing at all.
func TestAChangeRefusesTooManyOrBadIDs(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Kept"})
	f.connect()
	id := f.idOf("Kept")
	many := make([]string, 501)
	for i := range many {
		many[i] = fmt.Sprintf("m%d", i+1)
	}
	for _, ids := range [][]string{many, {id, "f3"}, {id, ""}} {
		if _, err := f.run("mail.delete", map[string]string{"ids": strings.Join(ids, ",")}, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%d ids: %v", len(ids), err)
		}
	}
	if got := subjectsOf(f.search("folder:inbox").Messages); !slices.Equal(got, []string{"Kept"}) {
		t.Errorf("the Inbox holds %q", got)
	}
}

// The same id twice is changed once and answered once.
func TestAnIDGivenTwiceIsChangedOnce(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Once"})
	f.connect()
	id := f.idOf("Once")
	results := f.change("mail.delete", []string{id, id}, nil)
	if len(results) != 1 || results[0].Outcome != mailcmd.OutcomeOK {
		t.Errorf("results %+v", results)
	}
	if got := f.search("folder:trash").Messages; len(got) != 1 {
		t.Errorf("the Trash holds %d", len(got))
	}
}

// Each change names the accounts its ids belong to, each once, for the gate to apply their rules;
// an id no message has names none.
func TestAChangeNamesTheAccountsOfItsIDs(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "In the first"})
	f.connect()
	other := imapserver.Start(t, imapserver.Options{})
	other.Deliver([]byte("From: bo@example.org\r\nTo: cy@example.org\r\nSubject: In the second\r\n\r\nHello\r\n"), "INBOX")
	second := f.env.AddAccount(t, "Cy", imapserver.User, imapserver.Password,
		mailtest.Loopback(other.Host(), other.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
	ids := strings.Join([]string{f.idOf("In the first"), f.idOf("In the second"), f.idOf("In the first"), "m999999"}, ",")
	for _, name := range []string{"mail.mark", "mail.move", "mail.archive", "mail.delete"} {
		spec, ok := f.registry.Lookup(name)
		if !ok || spec.Accounts == nil {
			t.Fatalf("%s names no accounts", name)
		}
		got, err := spec.Accounts(ctx, commands.Request{Params: map[string]string{"ids": ids}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, []model.AccountID{f.account.ID, second.ID}) {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A delete's question says how many of its messages are already in the Trash, and so go for good;
// the report carries the count. One with none in the Trash says nothing of it.
func TestTheDeleteQuestionCountsWhatGoesForGood(t *testing.T) {
	f := newFixture(t)
	for _, s := range []string{"Kept 1", "Kept 2"} {
		f.deliver(letter{subject: s})
	}
	for _, s := range []string{"Binned 1", "Binned 2", "Binned 3"} {
		f.deliverTo("Trash", letter{subject: s})
	}
	f.connect()
	spec, ok := f.registry.Lookup("mail.delete")
	if !ok || spec.Confirm == nil {
		t.Fatal("mail.delete asks nothing")
	}
	ids := []string{f.idOf("Kept 1"), f.idOf("Binned 1"), f.idOf("Kept 2"), f.idOf("Binned 2"), f.idOf("Binned 3")}
	for _, c := range []struct {
		ids       []string
		permanent int
	}{{ids, 3}, {ids[:1], 0}} {
		ask := spec.Confirm(commands.Request{Params: map[string]string{"ids": strings.Join(c.ids, ",")}})
		var report struct {
			Messages  int `json:"messages"`
			Permanent int `json:"permanent"`
		}
		if err := json.Unmarshal(ask.Report, &report); err != nil || report.Messages != len(c.ids) || report.Permanent != c.permanent {
			t.Errorf("report %s, want %d of %d for good", ask.Report, c.permanent, len(c.ids))
		}
		counts := regexp.MustCompile(`\d+`).FindAllString(ask.Text, -1)
		want := []string{strconv.Itoa(len(c.ids))}
		if c.permanent > 0 {
			want = append(want, strconv.Itoa(c.permanent))
		}
		if !slices.Equal(counts, want) {
			t.Errorf("%q states %v, want %v", ask.Text, counts, want)
		}
	}
}

// #42: mail.move's folder may be a folder's name or path, looked for in each message's own
// account: messages of two accounts moved to "Receipts" each land in their own account's
// Receipts; one whose account has no such folder fails with no_folder and the others still move.
func TestAMoveFindsTheFolderInItsAccount(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "In the first"})
	f.imap.AddFolder("Receipts", "")
	f.imap.AddFolder("Projects", "")
	f.imap.AddFolder("Projects/Done", "")
	f.connect()
	second := imapserver.Start(t, imapserver.Options{})
	second.AddFolder("Receipts", "")
	second.Deliver([]byte("From: bo@example.org\r\nTo: cy@example.org\r\nSubject: In the second\r\n\r\nHello\r\n"), "INBOX")
	f.env.AddAccount(t, "Cy", imapserver.User, imapserver.Password,
		mailtest.Loopback(second.Host(), second.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
	third := imapserver.Start(t, imapserver.Options{})
	third.Deliver([]byte("From: bo@example.org\r\nTo: di@example.org\r\nSubject: In the third\r\n\r\nHello\r\n"), "INBOX")
	f.env.AddAccount(t, "Di", imapserver.User, imapserver.Password,
		mailtest.Loopback(third.Host(), third.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))

	ids := []string{f.idOf("In the first"), f.idOf("In the second"), f.idOf("In the third")}
	got := f.change("mail.move", ids, map[string]string{"folder": "receipts"})
	if len(got) != 3 || got[0].Outcome != mailcmd.OutcomeOK || got[1].Outcome != mailcmd.OutcomeOK ||
		got[2].Outcome != mailcmd.OutcomeFailed || got[2].Code != mailcmd.CodeNoFolder || got[2].ID != ids[2] {
		t.Fatalf("outcomes %+v", got)
	}
	f.env.SendChanges(t)
	if got := f.subjectsOn("Receipts"); !slices.Equal(got, []string{"In the first"}) {
		t.Errorf("the first account's Receipts holds %q", got)
	}
	if n := len(second.Messages("Receipts")); n != 1 {
		t.Errorf("the second account's Receipts holds %d", n)
	}
	if n := len(third.Messages("INBOX")); n != 1 {
		t.Errorf("the third account's Inbox holds %d", n)
	}

	// A path names a folder under another.
	allOK(t, f.change("mail.move", ids[:1], map[string]string{"folder": "Projects/Done"}), ids[:1])
	f.flush()
	if got := f.subjectsOn("Projects/Done"); !slices.Equal(got, []string{"In the first"}) {
		t.Errorf("Projects/Done holds %q", got)
	}
	if got := f.change("mail.move", []string{"m999999"}, map[string]string{"folder": "Receipts"}); len(got) != 1 || got[0].Code != protocol.CodeNotFound {
		t.Errorf("a move by name of a message not there: %+v", got)
	}
}

// #43: a message keeps its id when it moves, here and once the server has answered and the
// account has synced: moved to a folder, reported as junk and back, it is read by its first id in
// its new folder each time.
func TestAMovedMessageKeepsItsID(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Keeps its id"})
	f.imap.AddFolder("Receipts", "")
	f.imap.AddFolder("Junk", `\Junk`)
	f.connect()
	id := f.idOf("Keeps its id")
	readIn := func(step, kind, name string) {
		t.Helper()
		a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
		if len(a.Messages) != 1 || a.Messages[0].ID != id || a.Messages[0].Subject != "Keeps its id" ||
			(kind != "" && a.Messages[0].FolderKind != kind) || (name != "" && a.Messages[0].FolderName != name) {
			t.Fatalf("%s: %s reads %+v", step, id, a.Messages)
		}
		// Junk is never searched.
		want := 1
		if kind == string(model.FolderJunk) {
			want = 0
		}
		if got := f.search(`subject:"Keeps its id"`).Messages; len(got) != want || want == 1 && got[0].ID != id {
			t.Fatalf("%s: found %+v", step, got)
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

	// Moves queued at once, before the server has any of them, the last into a folder an earlier
	// one took it to (as the hand test did: m21794 became m21802).
	allOK(t, f.change("mail.archive", []string{id}, nil), []string{id})
	allOK(t, f.change("mail.move", []string{id}, map[string]string{"kind": "inbox"}), []string{id})
	allOK(t, f.change("mail.report", []string{id}, nil), []string{id})
	allOK(t, f.change("mail.report", []string{id}, map[string]string{"notJunk": "yes"}), []string{id})
	f.flush()
	f.env.Sync(t)
	readIn("back in the Inbox at once", string(model.FolderInbox), "")
	allOK(t, f.change("mail.report", []string{id}, nil), []string{id})
	allOK(t, f.change("mail.report", []string{id}, map[string]string{"notJunk": "yes"}), []string{id})
	allOK(t, f.change("mail.report", []string{id}, nil), []string{id})
	f.flush()
	f.env.Sync(t)
	readIn("in Junk again at once", string(model.FolderJunk), "")
}
