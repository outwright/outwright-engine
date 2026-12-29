// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// gmailHarness is a harness on a fake Gmail, which files what is sent through it in Sent Mail
// itself, as Gmail does, by the time it answers the send.
func gmailHarness(t *testing.T) *harness {
	t.Helper()
	h := bareGmail(t)
	h.smtp.OnAccepted(func(data []byte) { h.imap.Deliver(data, imapserver.GmailSentMail, `\Seen`) })
	return h
}

// bareGmail is a harness on a fake Gmail that files nothing itself.
func bareGmail(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.BeGmail()
	return h
}

// paths is every folder path the account holds.
func (h *harness) paths() []string {
	h.t.Helper()
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(h.t, err)
	var out []string
	for _, f := range folders {
		out = append(out, f.Path)
	}
	return out
}

// TestAGmailAccountsFolders is Gmail's mail as the owner expects it: All Mail is the Archive,
// labels are folders, a mail in the Inbox and in All Mail is shown once, a search and a send find
// the one copy, and what is done from a label is done to the label's copy.
func TestAGmailAccountsFolders(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	// Its mail kept without its body (fetching ahead off), so search finds it by what is stored.
	must(t, h.store.SetDeviceFetchAheadOn(ctx(), false))
	h.imap.AddFolder("Archive", "")
	h.imap.AddFolder("Trash", "")
	h.imap.AddFolder("Done", "")
	h.imap.Deliver(msg{subject: "Kvitto", id: "once@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Biljett", id: "label@example.org"}.bytes(), "Resor")
	h.imap.Deliver(mail("Keep"), "INBOX")
	s := h.synced()
	inbox, archive := h.folder(model.FolderInbox).ID, h.folder(model.FolderArchive).ID
	rowOf := func(kind model.FolderKind, subject string) model.MessageRow {
		t.Helper()
		for _, r := range h.rows(kind) {
			if r.Subject == subject {
				return r
			}
		}
		t.Fatalf("no %q in %s", subject, kind)
		return model.MessageRow{}
	}

	if !t.Run("All Mail is the Archive, Gmail's own views are hidden, and a label named Archive or Trash is a label", func(t *testing.T) {
		if got := h.folder(model.FolderArchive); got.Path != imapserver.GmailAllMail {
			t.Errorf("archive %q", got.Path)
		}
		if got := h.folder(model.FolderTrash); got.Path != imapserver.GmailBin {
			t.Errorf("trash %q", got.Path)
		}
		paths := h.paths()
		for _, hidden := range []string{"[Gmail]/Starred", "[Gmail]/Important"} {
			if slices.Contains(paths, hidden) {
				t.Errorf("%q kept: %v", hidden, paths)
			}
		}
		for _, path := range []string{"Archive", "Trash"} {
			if got := h.folderAt(path); got.Kind != model.FolderOther {
				t.Errorf("%s is %q", path, got.Kind)
			}
		}
	}) {
		return
	}

	if !t.Run("archiving moves a mail to All Mail and makes no Archive folder", func(t *testing.T) {
		row := rowOf(model.FolderInbox, "Keep")
		h.enqueue(model.Move(row.ID, model.FolderArchive))
		must(t, s.RunActions(ctx()))
		if a := h.imap.Messages(imapserver.GmailAllMail); !slices.ContainsFunc(a, func(m imapserver.Message) bool { return strings.Contains(string(m.Data), "Subject: Keep") }) {
			t.Errorf("Keep is not in All Mail")
		}
		for _, m := range h.imap.Messages("INBOX") {
			if strings.Contains(string(m.Data), "Subject: Keep") {
				t.Errorf("Keep is still in the Inbox")
			}
		}
		if paths := h.serverPaths(); slices.Contains(paths, "Archive/Keep") {
			t.Errorf("a folder was made: %v", paths)
		}
	}) {
		return
	}

	if !t.Run("a mail in the Inbox and in All Mail is shown once, by the conversation, the store's search and the app's search", func(t *testing.T) {
		must(t, s.SyncFolder(ctx(), archive))
		if n := len(h.rows(model.FolderArchive)); n == 0 {
			t.Fatalf("nothing in All Mail")
		}
		row := rowOf(model.FolderInbox, "Kvitto")
		thread, err := h.store.Thread(ctx(), h.account.ID, row.Thread, 0)
		must(t, err)
		if len(thread) != 1 || thread[0].ID != row.ID {
			t.Errorf("conversation %+v", thread)
		}
		found, err := h.store.Search(ctx(), h.account.ID, "kvitto", storeFilter(), 10)
		must(t, err)
		if len(found) != 1 || found[0].ID != row.ID {
			t.Errorf("search %+v", found)
		}
		must(t, s.SyncFolder(ctx(), h.folderAt("Resor").ID))
		c, _ := h.coordinator()
		shown, err := c.Find(ctx(), Query{Text: "kvitto"}, Page{}, 10)
		must(t, err)
		if len(shown) != 1 || shown[0].Row.Folder != inbox || shown[0].Row.ThreadCount != 1 {
			t.Errorf("found %+v", shown)
		}
		shown, err = c.Find(ctx(), Query{Text: "biljett", Folder: "Resor"}, Page{}, 10)
		must(t, err)
		if len(shown) != 1 || shown[0].Row.Folder != h.folderAt("Resor").ID {
			t.Errorf("in the label: %+v", shown)
		}
	}) {
		return
	}

	if !t.Run("a server search asks the Inbox and All Mail alone and finds a mail in each once, an Inbox mail as its Inbox copy", func(t *testing.T) {
		h.imap.Deliver(msg{subject: "Zebra in", date: daysAgo(200), id: "in@example.org"}.bytes(), "INBOX")
		h.imap.Deliver(msg{subject: "Zebra archived", date: daysAgo(210), id: "archived@example.org"}.bytes(), imapserver.GmailAllMail)
		h.imap.Deliver(msg{subject: "Zebra labelled", date: daysAgo(220), id: "label2@example.org"}.bytes(), "Resor")
		h.imap.Deliver(msg{subject: "Zebra sent", from: "jk@example.org", to: "bo@example.org", date: daysAgo(230),
			id: "sent2@example.org"}.bytes(), imapserver.GmailSentMail)
		h.imap.ForgetServedCommands()
		found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}}, 10)
		must(t, err)
		for _, line := range h.imap.ServedCommands() {
			if (strings.Contains(line, "SELECT") || strings.Contains(line, "EXAMINE")) &&
				(strings.Contains(line, "RESOR") || strings.Contains(line, "SENT MAIL")) {
				t.Errorf("asked %s", line)
			}
		}
		bySubject := map[string]model.MessageRow{}
		for _, id := range found {
			row, ok := h.message(id)
			if !ok {
				t.Fatalf("found %d, not held", id)
			}
			if _, twice := bySubject[row.Subject]; twice {
				t.Errorf("%q found twice", row.Subject)
			}
			bySubject[row.Subject] = row
		}
		if len(bySubject) != 4 {
			t.Fatalf("found %v", found)
		}
		if got := bySubject["Zebra in"].Folder; got != inbox {
			t.Errorf("the Inbox mail found in folder %d", got)
		}
		if got := bySubject["Zebra archived"].Folder; got != archive {
			t.Errorf("the archived mail found in folder %d", got)
		}
	}) {
		return
	}

	if !t.Run("a server search in one label answers the label's copy", func(t *testing.T) {
		uid := h.imap.Deliver(msg{subject: "Okapi crossing", date: daysAgo(2), body: "stripes"}.bytes(), "INBOX")
		h.imap.AddLabel("INBOX", uid, "Resor")
		must(t, s.SyncFolders(ctx()))
		must(t, s.SyncFolder(ctx(), inbox))
		label := h.folderAt("Resor")
		found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"okapi"}, Folders: []model.FolderID{label.ID}}, 5)
		must(t, err)
		if len(found) != 1 {
			t.Fatalf("found %v", found)
		}
		if row, ok := h.message(found[0]); !ok || row.Folder != label.ID {
			t.Errorf("found %+v", row)
		}
	}) {
		return
	}

	if !t.Run("a move from a label acts on the label's copy: only the label is taken away, the Inbox keeps the mail", func(t *testing.T) {
		first := h.imap.Deliver(msg{subject: "Plan", id: "plan@example.org"}.bytes(), "INBOX")
		h.imap.AddLabel("INBOX", first, "Work")
		second := h.imap.Deliver(msg{subject: "Budget", id: "budget@example.org"}.bytes(), "INBOX")
		h.imap.AddLabel("INBOX", second, "Work")
		must(t, s.SyncFolders(ctx()))
		must(t, s.SyncFolder(ctx(), inbox))
		work := h.folderAt("Work")
		must(t, s.SyncFolder(ctx(), work.ID))
		c, _ := h.coordinator()
		q := &Queue{Store: h.store, Syncers: SyncerMap{h.account.ID: s}}
		listed, err := c.List(ctx(), List{Folder: work.ID}, Page{}, 10)
		must(t, err)
		// Each conversation opened from the label, as the app opens it: by its row's thread.
		opened := map[string]model.MessageID{}
		for _, l := range listed {
			rows, err := c.ThreadOf(ctx(), l.Thread)
			must(t, err)
			for _, r := range rows {
				if r.Folder == work.ID {
					opened[r.Subject] = r.ID
				}
			}
		}
		if len(opened) != 2 {
			t.Fatalf("opened from Work: %v", opened)
		}
		before := len(h.rows(model.FolderInbox))
		for _, a := range []model.Action{model.Move(opened["Plan"], model.FolderArchive), model.MoveTo(opened["Budget"], h.folderAt("Done").ID)} {
			if _, err := q.Do(ctx(), a); err != nil {
				t.Fatal(err)
			}
		}
		must(t, q.Run(ctx(), h.account.ID))
		inInbox := 0
		for _, m := range h.imap.Messages("INBOX") {
			if strings.Contains(string(m.Data), "Subject: Plan") || strings.Contains(string(m.Data), "Subject: Budget") {
				inInbox++
			}
		}
		if inInbox != 2 || len(h.imap.Messages("Work")) != 0 || len(h.imap.Messages("Done")) != 1 || len(h.rows(model.FolderInbox)) != before {
			t.Errorf("%d of the two in the Inbox, %d in Work, %d in Done, %d held in the Inbox (was %d)", inInbox,
				len(h.imap.Messages("Work")), len(h.imap.Messages("Done")), len(h.rows(model.FolderInbox)), before)
		}
	}) {
		return
	}

	if !t.Run("a mail sent is filed by Gmail, never appended, and found once by a server search with or without Sent synced", func(t *testing.T) {
		var mu sync.Mutex
		var appended []string
		h.imap.OnAppend(func(path string, _ []byte) {
			mu.Lock()
			defer mu.Unlock()
			appended = append(appended, path)
		})
		for _, sentSynced := range []bool{false, true} {
			if sentSynced {
				must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
			}
			id := h.fresh()
			h.enqueue(model.Send(id))
			must(t, s.RunActions(ctx()))
			mu.Lock()
			if slices.Contains(appended, imapserver.GmailSentMail) {
				t.Errorf("appended to Sent Mail: %v", appended)
			}
			mu.Unlock()
			if !h.inSent(id) {
				t.Fatalf("Sent synced %v: not filed in Sent", sentSynced)
			}
			found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"plans"}}, 10)
			must(t, err)
			times := 0
			for _, f := range found {
				if f == id {
					times++
				}
			}
			if times != 1 {
				t.Errorf("Sent synced %v: found %v, the Sent copy %d not once", sentSynced, found, id)
			}
			shown, err := h.store.Search(ctx(), h.account.ID, "plans", storeFilter(), 20)
			must(t, err)
			seen := map[model.MessageID]int{}
			for _, r := range shown {
				seen[r.ID]++
			}
			if seen[id] != 1 {
				t.Errorf("Sent synced %v: search shows it %d times", sentSynced, seen[id])
			}
		}
	}) {
		return
	}

	if !t.Run("a copy Gmail files a moment after it took the message is looked for again, then not appended", func(t *testing.T) {
		b := bareGmail(t)
		var mu sync.Mutex
		var taken []byte
		var appended []string
		b.smtp.OnAccepted(func(data []byte) {
			mu.Lock()
			defer mu.Unlock()
			taken = data
		})
		b.imap.OnAppend(func(path string, _ []byte) {
			mu.Lock()
			defer mu.Unlock()
			appended = append(appended, path)
		})
		bs := b.synced()
		// Each wait between two looks is the test's to end.
		waits, ends := make(chan time.Duration, 1), make(chan time.Time)
		bs.sentWait = func(d time.Duration) <-chan time.Time {
			waits <- d
			return ends
		}
		id := b.draft(0)
		b.enqueue(model.Send(id))
		ran := make(chan error, 1)
		go func() { ran <- bs.RunActions(ctx()) }()
		// Looked once, not there yet; then once more after a wait, still not there.
		wait.Recv(t, "the first wait for Gmail's copy", waits)
		ends <- time.Time{}
		wait.Recv(t, "the second wait for Gmail's copy", waits)
		mu.Lock()
		data := taken
		mu.Unlock()
		b.imap.Deliver(data, imapserver.GmailSentMail, `\Seen`)
		ends <- time.Time{}
		must(t, wait.Recv(t, "the send", ran))
		mu.Lock()
		defer mu.Unlock()
		if len(appended) != 0 {
			t.Errorf("appended to %v", appended)
		}
		if n := len(b.imap.Messages(imapserver.GmailSentMail)); n != 1 || !b.inSent(id) {
			t.Errorf("%d in Sent Mail, filed here: %v", n, b.inSent(id))
		}
	}) {
		return
	}

	if !t.Run("mail kept before Gmail's ids were read is fetched again, and an All folder elsewhere is ordinary", func(t *testing.T) {
		o := newHarness(t, harnessOptions{bare: true})
		uid := o.imap.Deliver(msg{subject: "Kvitto", id: "old@example.org"}.bytes(), "INBOX")
		o.synced()
		o.imap.BeGmail()
		o.imap.AddLabel("INBOX", uid, imapserver.GmailAllMail)
		os := o.synced()
		must(t, os.SyncFolder(ctx(), o.folder(model.FolderArchive).ID))
		row := o.rows(model.FolderInbox)[0]
		thread, err := o.store.Thread(ctx(), o.account.ID, row.Thread, 0)
		must(t, err)
		if len(thread) != 1 {
			t.Errorf("conversation %+v", thread)
		}
		p := newHarness(t)
		p.imap.AddFolder("Everything", `\All`)
		p.synced()
		if got := p.folderAt("Everything"); got.Kind != model.FolderOther {
			t.Errorf("kind %q", got.Kind)
		}
		if got := p.folder(model.FolderArchive); got.Path != "Archive" {
			t.Errorf("archive %q", got.Path)
		}
	}) {
		return
	}
}
