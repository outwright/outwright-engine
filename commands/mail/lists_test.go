// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// list is the first page of mail.list with these params.
func (f *fixture) list(params map[string]string) mailcmd.ListAnswer {
	f.t.Helper()
	a, _ := answer[mailcmd.ListAnswer](f, "mail.list", params, "")
	return a
}

func (f *fixture) inboxID() string {
	f.t.Helper()
	return f.env.Folder(f.t, f.account.ID, model.FolderInbox).ID.Wire()
}

func listSubjects(rows []mailcmd.ListRow) string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.Subject)
	}
	return strings.Join(out, ",")
}

// mail.list lists a folder, or every account's Inbox, newest first, each thread one row: its
// newest message there, with how many of the thread's messages the folder holds.
func TestListShowsEachThreadOnceNewestFirst(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans@example.org"})
	f.deliver(letter{subject: "Lunch"})
	f.deliver(letter{subject: "Re: Plans", id: "re@example.org", inReplyTo: "plans@example.org"})
	f.connect()

	for _, params := range []map[string]string{nil, {"folder": f.inboxID()}} {
		a := f.list(params)
		if got := listSubjects(a.Messages); got != "Re: Plans,Lunch" {
			t.Fatalf("%v: the list is %q", params, got)
		}
		thread, single := a.Messages[0], a.Messages[1]
		if thread.ThreadCount != 2 || single.ThreadCount != 1 {
			t.Errorf("thread counts %d and %d", thread.ThreadCount, single.ThreadCount)
		}
		if thread.Thread != f.list(nil).Messages[0].Thread || !strings.HasPrefix(thread.Thread, "t") {
			t.Errorf("thread id %q", thread.Thread)
		}
		if thread.Folder != f.inboxID() || thread.Account != string(f.account.ID) {
			t.Errorf("ids %+v", thread.Row)
		}
	}
	if _, err := f.run("mail.list", map[string]string{"folder": "f999"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a folder no one has: %v", err)
	}
}

// A list's pages follow on without a gap or a repeat, sent back alone.
func TestListPagesWithoutGapsOrRepeats(t *testing.T) {
	f := newFixture(t)
	for i := range 7 {
		f.deliver(letter{subject: fmt.Sprintf("Message %d", i)})
	}
	f.connect()

	var subjects []string
	cursor := ""
	params := map[string]string{"folder": f.inboxID(), "limit": "3"}
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("the pages never end")
		}
		page, res := answer[mailcmd.ListAnswer](f, "mail.list", params, cursor)
		for _, r := range page.Messages {
			subjects = append(subjects, r.Subject)
		}
		if res.Next == "" {
			break
		}
		cursor, params = res.Next, nil
	}
	want := "Message 6,Message 5,Message 4,Message 3,Message 2,Message 1,Message 0"
	if got := strings.Join(subjects, ","); got != want {
		t.Errorf("the pages hold %q", got)
	}
	if _, err := f.run("mail.list", nil, "garbage"); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a cursor no list gave: %v", err)
	}
}

// A filter keeps the rows it asks for; Focused and Other sort the Inbox while Focused is on, and
// with it off either keeps everything.
func TestListFiltersAndFocus(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "News", from: "News <news@example.org>"})
	f.deliver(letter{subject: "Read", flags: []string{`\Seen`}})
	f.deliver(letter{subject: "Flagged", flags: []string{`\Flagged`, `\Seen`}})
	f.connect()
	st := f.env.Accounts.Store
	if err := st.SetOverride(ctx, "news@example.org", model.InboxOther); err != nil {
		t.Fatal(err)
	}
	if err := st.SetOverride(ctx, "bo@example.org", model.InboxFocused); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		params map[string]string
		want   string
	}{
		{map[string]string{"filter": "unread"}, "News"},
		{map[string]string{"filter": "flagged"}, "Flagged"},
		{map[string]string{"focus": "other"}, "News"},
		{map[string]string{"focus": "focused"}, "Flagged,Read"},
		{map[string]string{"focus": "focused", "filter": "flagged"}, "Flagged"},
	}
	for _, c := range cases {
		if got := listSubjects(f.list(c.params).Messages); got != c.want {
			t.Errorf("%v: %q, want %q", c.params, got, c.want)
		}
	}
	if row := f.list(map[string]string{"focus": "other"}).Messages[0]; row.Focus != "other" {
		t.Errorf("an Other row says %q", row.Focus)
	}
	if err := st.SetFocused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := listSubjects(f.list(map[string]string{"focus": "other"}).Messages); got != "Flagged,Read,News" {
		t.Errorf("Focused off, Other lists %q", got)
	}
}

// With threads, a list answers only the rows of those threads still in it, so a client fetches
// again the rows a mail broadcast names and nothing else.
func TestListOfThreadsAnswersOnlyThoseRows(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "One"})
	f.deliver(letter{subject: "Two"})
	f.deliver(letter{subject: "Three"})
	f.connect()
	all := f.list(nil).Messages
	one, three := all[2], all[0]

	got := f.list(map[string]string{"threads": three.Thread + "," + one.Thread}).Messages
	if listSubjects(got) != "Three,One" {
		t.Errorf("the threads named list %q", listSubjects(got))
	}
	if got := f.list(map[string]string{"threads": three.Thread, "filter": "flagged"}).Messages; len(got) != 0 {
		t.Errorf("a thread the filter leaves out lists %q", listSubjects(got))
	}
	if got := f.list(map[string]string{"threads": "t99999"}).Messages; len(got) != 0 {
		t.Errorf("a thread no message names lists %q", listSubjects(got))
	}
	if _, err := f.run("mail.list", map[string]string{"threads": "m1"}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a message's id as a thread: %v", err)
	}
}

// A threads parameter naming no thread at all (only commas) is refused like a malformed one,
// never listed as an empty page of the whole folder.
func TestListThreadsOnlyCommas(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "One"})
	f.connect()
	for _, threads := range []string{",", " , ,"} {
		if _, err := f.run("mail.list", map[string]string{"threads": threads}, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("threads %q: %v", threads, err)
		}
	}
}

// Each row says what the list shows of it: an invitation, a protected message, a draft refused.
func TestARowSaysWhatTheListShows(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plain"})
	f.connect()
	row := f.list(nil).Messages[0]
	if row.Invitation || row.Protected || row.Decrypted || row.NotSent != "" || row.Focus == "" {
		t.Errorf("a plain row %+v", row)
	}
}

// mail.thread answers a thread's rows oldest first, and with a folder only those in it.
func TestThreadAnswersItsRows(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans@example.org"})
	f.deliverTo("Archive", letter{subject: "Re: Plans", id: "re@example.org", inReplyTo: "plans@example.org"})
	f.deliver(letter{subject: "Re: Re: Plans", id: "re2@example.org", inReplyTo: "re@example.org"})
	f.connect()
	f.env.Sync(t)
	thread := f.list(nil).Messages[0].Thread

	all, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": thread}, "")
	if got := strings.Join(subjectsOfRows(all.Messages), ","); got != "Plans,Re: Plans,Re: Re: Plans" {
		t.Errorf("the thread is %q", got)
	}
	in, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": thread, "folder": f.inboxID()}, "")
	if got := strings.Join(subjectsOfRows(in.Messages), ","); got != "Plans,Re: Re: Plans" {
		t.Errorf("the thread in the Inbox is %q", got)
	}
	if _, err := f.run("mail.thread", map[string]string{"thread": "t99999"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a thread no one has: %v", err)
	}
}

// mail.thread with the message opened answers the messages to show: those in Deleted and Junk
// only when the opened one is in one of them (it itself always).
func TestThreadShowsTrashOnlyWhenOpenedThere(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans@example.org"})
	f.deliverTo("Trash", letter{subject: "Re: Plans", id: "re@example.org", inReplyTo: "plans@example.org"})
	f.deliverTo("Junk", letter{subject: "Re: Re: Plans", id: "re2@example.org", inReplyTo: "re@example.org"})
	f.deliver(letter{subject: "Re: Re: Re: Plans", id: "re3@example.org", inReplyTo: "re2@example.org"})
	f.connect()
	f.env.Sync(t)
	thread := f.list(nil).Messages[0].Thread
	shown := func(opened string) []string {
		t.Helper()
		a, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": thread, "opened": f.idOf(opened)}, "")
		return subjectsOfRows(a.Messages)
	}
	all := []string{"Plans", "Re: Plans", "Re: Re: Plans", "Re: Re: Re: Plans"}
	for _, c := range []struct {
		opened string
		want   []string
	}{
		{"Plans", []string{"Plans", "Re: Re: Re: Plans"}},
		{"Re: Plans", all},
		{"Re: Re: Plans", all},
	} {
		if got := shown(c.opened); !slices.Equal(got, c.want) {
			t.Errorf("opened %q: shows %q, want %q", c.opened, got, c.want)
		}
	}
	// Without it, every message, as before.
	every, _ := answer[mailcmd.ThreadAnswer](f, "mail.thread", map[string]string{"thread": thread}, "")
	if got := len(every.Messages); got != len(all) {
		t.Errorf("without opened: %d messages", got)
	}
	f.deliver(letter{subject: "Elsewhere"})
	f.env.Sync(t)
	if _, err := f.run("mail.thread", map[string]string{"thread": thread, "opened": f.idOf("Elsewhere")}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a message of another conversation opened: %v", err)
	}
}

func subjectsOfRows(rows []mailcmd.Row) []string {
	return subjectsOf(rows)
}

// mail.rows answers the rows of the messages named that are still held, in the order given.
func TestRowsAnswersTheMessagesNamed(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "One"})
	f.deliver(letter{subject: "Two"})
	f.connect()
	one, two := f.idOf("One"), f.idOf("Two")
	a, _ := answer[mailcmd.SearchAnswer](f, "mail.rows", map[string]string{"ids": two + ",m99999," + one}, "")
	if got := strings.Join(subjectsOf(a.Messages), ","); got != "Two,One" {
		t.Errorf("the rows are %q", got)
	}
}

// mail.favorite makes a folder a favourite or not, which mail.folders then says.
func TestFavoriteMarksAFolder(t *testing.T) {
	f := newFixture(t)
	f.connect()
	inbox := f.inboxID()
	row := f.folderCmd("mail.favorite", map[string]string{"folder": inbox, "on": "yes"})
	if !row.Favorite || row.ID != inbox {
		t.Errorf("the folder made a favourite: %+v", row)
	}
	for _, r := range f.folderRows() {
		if (r.ID == inbox) != r.Favorite {
			t.Errorf("folder %s favourite %v", r.Name, r.Favorite)
		}
	}
	if row := f.folderCmd("mail.favorite", map[string]string{"folder": inbox, "on": "no"}); row.Favorite {
		t.Errorf("a favourite no more: %+v", row)
	}
	if _, err := f.run("mail.favorite", map[string]string{"folder": "f999", "on": "yes"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a folder no one has: %v", err)
	}
}

// mail.fetch_older brings older mail of a list from the servers, a page at a time, and says
// whether they hold more.
func TestFetchOlderBringsOlderMail(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.deliver(letter{subject: "This week", at: now.Add(-48 * time.Hour)})
	f.deliver(letter{subject: "Last year", at: now.AddDate(-1, 0, 0)})
	f.connect()
	if got := listSubjects(f.list(nil).Messages); got != "This week" {
		t.Fatalf("before: %q", got)
	}
	for range 10 {
		a, _ := answer[mailcmd.OlderAnswer](f, "mail.fetch_older", map[string]string{"folder": f.inboxID()}, "")
		if !a.More {
			break
		}
	}
	if got := listSubjects(f.list(nil).Messages); got != "This week,Last year" {
		t.Errorf("after: %q", got)
	}
	if a, _ := answer[mailcmd.OlderAnswer](f, "mail.fetch_older", nil, ""); a.More {
		t.Error("more after everything")
	}
}

// mail.suggest completes the last word typed from the words of the mail held.
func TestSuggestCompletesAWord(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Quarterly report", body: "The quarterly numbers"})
	f.deliver(letter{subject: "Quartz"})
	f.connect()
	a, _ := answer[mailcmd.SuggestAnswer](f, "mail.suggest", map[string]string{"text": "the quar"}, "")
	if !slices.Contains(a.Words, "quarterly") || !slices.Contains(a.Words, "quartz") {
		t.Errorf("suggested %v", a.Words)
	}
	if a, _ := answer[mailcmd.SuggestAnswer](f, "mail.suggest", map[string]string{"text": "q"}, ""); len(a.Words) != 0 {
		t.Errorf("one letter suggests %v", a.Words)
	}
}

// With server, mail.search asks the servers first for mail not held that matches, which it then
// finds.
func TestSearchOnTheServersFindsOlderMail(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Budget long ago", from: "Eva <eva@example.org>", at: time.Now().AddDate(-2, 0, 0)})
	f.deliver(letter{subject: "Budget now"})
	f.connect()
	if got := subjectsOf(f.search("budget").Messages); !slices.Equal(got, []string{"Budget now"}) {
		t.Fatalf("held: %v", got)
	}
	a, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"query": "from:eva", "server": "yes"}, "")
	if got := subjectsOf(a.Messages); !slices.Equal(got, []string{"Budget long ago"}) {
		t.Errorf("on the servers: %v", got)
	}
}

// A search on the servers says what it brought in; mail.forget_found lets it go again when the
// search is done with, as Search closing did on main.
func TestWhatASearchOnTheServersBroughtInIsForgottenAgain(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Budget long ago", from: "Eva <eva@example.org>", at: time.Now().AddDate(-2, 0, 0)})
	f.deliver(letter{subject: "Budget now", from: "Eva <eva@example.org>"})
	f.connect()
	a, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"query": "from:eva", "server": "yes"}, "")
	if len(a.BroughtIn) != 1 || subjectsOf(a.Messages)[1] != "Budget long ago" || a.BroughtIn[0] != a.Messages[1].ID {
		t.Fatalf("brought in %v of %v", a.BroughtIn, subjectsOf(a.Messages))
	}
	held := a.Messages[0].ID
	forgot, _ := answer[mailcmd.ForgottenAnswer](f, "mail.forget_found", map[string]string{"ids": a.BroughtIn[0] + "," + held}, "")
	if !slices.Equal(forgot.Forgotten, a.BroughtIn) {
		t.Errorf("forgotten %v", forgot.Forgotten)
	}
	if got := subjectsOf(f.search("from:eva").Messages); !slices.Equal(got, []string{"Budget now"}) {
		t.Errorf("held after: %v", got)
	}
	// A search that brings nothing in says so with an empty list.
	again, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"query": "budget now", "server": "yes"}, "")
	if len(again.BroughtIn) != 0 {
		t.Errorf("brought in again: %v", again.BroughtIn)
	}
}

// #170: an account that does not answer a search on the servers within its time limit is named
// in the answer, beside what it found before the limit; an account that answers is not.
func TestASearchOnTheServersNamesTheAccountsThatTimedOut(t *testing.T) {
	limit := &searchLimit{}
	f := newFixture(t, options{searchLimit: limit})
	f.deliver(letter{subject: "Budget long ago", from: "Eva <eva@example.org>", at: time.Now().AddDate(-2, 0, 0)})
	f.connect()
	a, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"query": "from:eva", "server": "yes"}, "")
	if len(a.TimedOut) != 0 {
		t.Errorf("timed out %v, though the server answered", a.TimedOut)
	}
	// Sent's search is held at the server, the Inbox's answered: the limit runs out meanwhile.
	f.imap.HoldSearchesIn("Sent")
	searched := make(chan mailcmd.SearchAnswer, 1)
	go func() {
		a, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"query": "from:eva budget", "server": "yes"}, "")
		searched <- a
	}()
	wait.Until(t, "Sent's search to reach the server", func() bool { return f.imap.Held() == 1 })
	limit.runOut()
	a = wait.Recv(t, "the search", searched)
	f.imap.ReleaseSearches()
	if !slices.Equal(a.TimedOut, []string{string(f.account.ID)}) {
		t.Errorf("timed out %v, want %v", a.TimedOut, f.account.ID)
	}
	if got := subjectsOf(a.Messages); !slices.Equal(got, []string{"Budget long ago"}) {
		t.Errorf("found %v", got)
	}
}

// mail.unread_count is the unread mail of every Inbox, only Focused while Focused is on.
func TestUnreadCountIsTheBadge(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "News", from: "News <news@example.org>"})
	f.deliver(letter{subject: "Hello"})
	f.deliver(letter{subject: "Seen", flags: []string{`\Seen`}})
	f.connect()
	st := f.env.Accounts.Store
	if err := st.SetOverride(ctx, "news@example.org", model.InboxOther); err != nil {
		t.Fatal(err)
	}
	if err := st.SetOverride(ctx, "bo@example.org", model.InboxFocused); err != nil {
		t.Fatal(err)
	}
	if a, _ := answer[mailcmd.UnreadAnswer](f, "mail.unread_count", nil, ""); a.Unread != 1 {
		t.Errorf("Focused on: %d unread", a.Unread)
	}
	if err := st.SetFocused(ctx, false); err != nil {
		t.Fatal(err)
	}
	if a, _ := answer[mailcmd.UnreadAnswer](f, "mail.unread_count", nil, ""); a.Unread != 2 {
		t.Errorf("Focused off: %d unread", a.Unread)
	}
}

// mail.mark_all_read marks every unread message of a folder read, not only a page of it, here
// and on the server.
func TestMarkAllReadMarksTheWholeFolder(t *testing.T) {
	f := newFixture(t)
	for i := range 3 {
		f.deliver(letter{subject: fmt.Sprintf("Unread %d", i)})
	}
	f.connect()
	a, _ := answer[mailcmd.MarkedAnswer](f, "mail.mark_all_read", map[string]string{"folder": f.inboxID()}, "")
	if a.Marked != 3 {
		t.Errorf("%d marked", a.Marked)
	}
	if got := f.list(map[string]string{"filter": "unread"}).Messages; len(got) != 0 {
		t.Errorf("still unread: %q", listSubjects(got))
	}
	f.flush()
	if flags := f.flagsOn("INBOX", "Unread 1"); !slices.Contains(flags, `\Seen`) {
		t.Errorf("the server has %v", flags)
	}
	if a, _ := answer[mailcmd.MarkedAnswer](f, "mail.mark_all_read", nil, ""); a.Marked != 0 {
		t.Errorf("again: %d marked", a.Marked)
	}
}

// mail.files lists the files of the mail a search finds whose bodies are held, never fetching one.
func TestFilesListsTheAttachmentsHeld(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Report", attachment: "report.pdf"})
	f.deliver(letter{subject: "Other report", attachment: "other.pdf"})
	f.connect()
	if _, err := f.run("mail.read", map[string]string{"id": f.idOf("Report")}, ""); err != nil {
		t.Fatal(err)
	}
	a, _ := answer[mailcmd.FilesAnswer](f, "mail.files", map[string]string{"query": "report"}, "")
	if len(a.Files) != 1 {
		t.Fatalf("files %+v", a.Files)
	}
	file := a.Files[0]
	if file.Name != "report.pdf" || file.Type != "application/pdf" || file.Message.Subject != "Report" || file.Size == 0 {
		t.Errorf("the file %+v", file)
	}
	if f.env.HasBody(t, mustMessageID(t, f.idOf("Other report"))) {
		t.Error("listing files fetched a body")
	}
}

func mustMessageID(t *testing.T, wire string) model.MessageID {
	t.Helper()
	id, err := model.ParseMessageID(wire)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// A list's cursor given with another folder, focus or filter is refused; the same list, or none,
// goes on (#160).
func TestAListCursorForAnotherListIsRefused(t *testing.T) {
	f := newFixture(t)
	for i := range 3 {
		f.deliver(letter{subject: fmt.Sprintf("Message %d", i)})
	}
	f.connect()
	params := map[string]string{"folder": f.inboxID(), "limit": "1"}
	_, res := answer[mailcmd.ListAnswer](f, "mail.list", params, "")
	if res.Next == "" {
		t.Fatal("no next page")
	}
	for _, other := range []map[string]string{
		{"limit": "1"}, // every Inbox: no folder given is not another list
		{"folder": f.inboxID(), "filter": "unread", "limit": "1"},
		{"folder": f.inboxID(), "focus": "other", "limit": "1"},
	} {
		_, err := f.run("mail.list", other, res.Next)
		if other["folder"] == "" {
			if err != nil {
				t.Errorf("%v: %v", other, err)
			}
			continue
		}
		if code(err) != protocol.CodeResolveFailed {
			t.Errorf("%v: %v", other, err)
		}
	}
	if page, _ := answer[mailcmd.ListAnswer](f, "mail.list", params, res.Next); len(page.Messages) != 1 {
		t.Errorf("the same list: %d messages", len(page.Messages))
	}
}

// Listing files opens nothing for the owner, and nor does an agent's read: a body they read can
// still make room; one the owner read in the app cannot (it is spared once opened).
func TestAListingMarksNothingOpenedAndAReadDoes(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Report", attachment: "report.pdf"})
	f.connect()
	id := mustMessageID(t, f.idOf("Report"))
	if err := f.env.Coordinator.FetchBody(ctx, id); err != nil {
		t.Fatal(err)
	}
	answer[mailcmd.FilesAnswer](f, "mail.files", map[string]string{"query": "report"}, "")
	spared := time.Now().Add(-time.Hour)
	if !f.env.DropsABody(t, f.account.ID, spared) {
		t.Fatal("a body only listed was spared")
	}
	if err := f.env.Coordinator.FetchBody(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("mail.read", map[string]string{"id": f.idOf("Report")}, ""); err != nil {
		t.Fatal(err)
	}
	// What a read marks is written after it answers.
	f.env.Coordinator.Wait()
	if !f.env.DropsABody(t, f.account.ID, spared) {
		t.Fatal("a body an agent read was spared")
	}
	if err := f.env.Coordinator.FetchBody(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runOwners("mail.read", map[string]string{"id": f.idOf("Report")}); err != nil {
		t.Fatal(err)
	}
	f.env.Coordinator.Wait()
	if f.env.DropsABody(t, f.account.ID, spared) {
		t.Fatal("a body the owner read was dropped")
	}
}

// A cursor no list or search gave, one whose fields are not what a list could have given (a focus
// or filter not among the choices, a limit out of range), is refused like any cursor
// no list gave, never taken as another list.
func TestMailCursorBounds(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Message"})
	f.connect()
	cursor := func(prefix, body string) string {
		return prefix + base64.RawURLEncoding.EncodeToString([]byte(body))
	}
	for name, c := range map[string]string{
		"focus":     cursor("l1.", `{"c":"bogus","n":3,"d":1,"i":1}`),
		"filter":    cursor("l1.", `{"x":"bogus","n":3,"d":1,"i":1}`),
		"limit":     cursor("l1.", `{"n":-5,"d":1,"i":1}`),
		"search":    cursor("s1.", `{"q":"x","n":0,"d":1,"i":1}`),
		"long text": cursor("s1.", `{"q":"`+strings.Repeat("x", 5000)+`","n":3,"d":1,"i":1}`),
	} {
		command := "mail.list"
		if strings.Contains(name, "search") || strings.Contains(name, "text") {
			command = "mail.search"
		}
		if _, err := f.run(command, nil, c); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Starting a reply keeps the original as opened only for the owner's own call: an agent's reply
// marks nothing, as its read does not.
func TestAnAgentsReplyMarksNothingOpened(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans"})
	f.connect()
	id := mustMessageID(t, f.idOf("Plans"))
	spared := time.Now().Add(-time.Hour)
	if err := f.env.Coordinator.FetchBody(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("mail.compose", map[string]string{"kind": "reply", "id": f.idOf("Plans")}, ""); err != nil {
		t.Fatal(err)
	}
	// What a reply marks is written after it answers.
	f.env.Coordinator.Wait()
	if !f.env.DropsABody(t, f.account.ID, spared) {
		t.Fatal("an original an agent replied to was spared")
	}
	if err := f.env.Coordinator.FetchBody(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runOwners("mail.compose", map[string]string{"kind": "reply", "id": f.idOf("Plans")}); err != nil {
		t.Fatal(err)
	}
	f.env.Coordinator.Wait()
	if f.env.DropsABody(t, f.account.ID, spared) {
		t.Fatal("an original the owner replied to was dropped")
	}
}
