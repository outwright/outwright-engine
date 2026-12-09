// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"maps"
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
// itself, as Gmail does: by the time it answers the send (a copy filed later is
// TestGmailSentFiledAfterAMomentIsFoundNotAppended's).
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

// The copy Gmail files a moment after it took the message is looked for again until it is there,
// and then not appended: Sent Mail holds the one copy, filed here.
func TestGmailSentFiledAfterAMomentIsFoundNotAppended(t *testing.T) {
	t.Parallel()
	h := bareGmail(t)
	var mu sync.Mutex
	var taken []byte
	h.smtp.OnAccepted(func(data []byte) {
		mu.Lock()
		defer mu.Unlock()
		taken = data
	})
	var appended []string
	h.imap.OnAppend(func(path string, _ []byte) {
		mu.Lock()
		defer mu.Unlock()
		appended = append(appended, path)
	})
	s := h.synced()
	// Each wait between two looks is the test's to end.
	waits, ends := make(chan time.Duration, 1), make(chan time.Time)
	s.sentWait = func(d time.Duration) <-chan time.Time {
		waits <- d
		return ends
	}
	id := h.draft(0)
	h.enqueue(model.Send(id))
	ran := make(chan error, 1)
	go func() { ran <- s.RunActions(ctx()) }()
	// Looked once, not there yet; then once more after a wait, still not there.
	wait.Recv(t, "the first wait for Gmail's copy", waits)
	ends <- time.Time{}
	wait.Recv(t, "the second wait for Gmail's copy", waits)
	mu.Lock()
	data := taken
	mu.Unlock()
	h.imap.Deliver(data, imapserver.GmailSentMail, `\Seen`)
	ends <- time.Time{}
	must(t, wait.Recv(t, "the send", ran))
	mu.Lock()
	defer mu.Unlock()
	if len(appended) != 0 {
		t.Errorf("appended to %v", appended)
	}
	if n := len(h.imap.Messages(imapserver.GmailSentMail)); n != 1 || !h.inSent(id) {
		t.Errorf("%d in Sent Mail, filed here: %v", n, h.inSent(id))
	}
}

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

func TestGmailAllMailIsTheArchive(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.synced()
	if got := h.folder(model.FolderArchive); got.Path != imapserver.GmailAllMail {
		t.Errorf("archive %q", got.Path)
	}
	paths := h.paths()
	for _, hidden := range []string{"[Gmail]/Starred", "[Gmail]/Important", "Archive"} {
		if slices.Contains(paths, hidden) {
			t.Errorf("%q kept: %v", hidden, paths)
		}
	}
}

func TestGmailArchiveMovesToAllMail(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.imap.Deliver(mail("Keep"), "INBOX")
	s := h.synced()
	row := h.rows(model.FolderInbox)[0]
	h.enqueue(model.Move(row.ID, model.FolderArchive))
	must(t, s.RunActions(ctx()))
	if n, a := len(h.imap.Messages("INBOX")), len(h.imap.Messages(imapserver.GmailAllMail)); n != 0 || a != 1 {
		t.Errorf("%d in INBOX, %d in All Mail", n, a)
	}
	if paths := h.serverPaths(); slices.Contains(paths, "Archive") {
		t.Errorf("an Archive was made: %v", paths)
	}
}

func TestAllWithoutGmailIsAnOrdinaryFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Everything", `\All`)
	h.synced()
	if got := h.folderAt("Everything"); got.Kind != model.FolderOther {
		t.Errorf("kind %q", got.Kind)
	}
	if got := h.folder(model.FolderArchive); got.Path != "Archive" {
		t.Errorf("archive %q", got.Path)
	}
}

func TestGmailSentIsFiledByGmailNotAppended(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	var mu sync.Mutex
	var appended []string
	h.imap.OnAppend(func(path string, _ []byte) {
		mu.Lock()
		defer mu.Unlock()
		appended = append(appended, path)
	})
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(appended, imapserver.GmailSentMail) {
		t.Errorf("appended to Sent Mail: %v", appended)
	}
	if n := len(h.imap.Messages(imapserver.GmailSentMail)); n != 1 || !h.inSent(id) {
		t.Errorf("%d in Sent Mail, filed here: %v", n, h.inSent(id))
	}
}

// A mail in the Inbox is in All Mail too on Gmail: its conversation and a search show it once,
// the Inbox's copy.
func TestGmailConversationShowsAMailOnce(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	// Its mail kept without its body (fetching ahead off), so search finds it by what is stored.
	must(t, h.store.SetFetchAheadOn(ctx(), false))
	h.imap.Deliver(msg{subject: "Kvitto", id: "once@example.org"}.bytes(), "INBOX")
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
	if n := len(h.rows(model.FolderArchive)); n != 1 {
		t.Fatalf("%d in All Mail", n)
	}
	row := h.rows(model.FolderInbox)[0]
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
}

// A server search on Gmail finds an older mail in the Inbox and in All Mail: it answers it once.
func TestGmailServerSearchFindsAMailOnce(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.imap.Deliver(msg{subject: "Zebra crossing", date: daysAgo(200), body: "stripes"}.bytes(), "INBOX")
	s := h.synced()
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}}, 5)
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != h.folder(model.FolderInbox).ID {
		t.Errorf("found %+v", row)
	}
	// The All Mail copy it brought in and left out is let go again.
	if n := len(h.rows(model.FolderArchive)); n != 0 {
		t.Errorf("%d kept in All Mail", n)
	}
}

// #170: a server search on Gmail asks the Inbox and All Mail alone (every mail in Sent and the
// labels is in All Mail too, and Gmail answers per folder): it finds a mail in each once, an Inbox
// mail as its Inbox copy, and asks no label or Sent Mail.
func TestGmailServerSearchAsksTheInboxAndAllMailAlone(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.imap.Deliver(msg{subject: "Zebra in", date: daysAgo(200), id: "in@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Zebra archived", date: daysAgo(210), id: "archived@example.org"}.bytes(), imapserver.GmailAllMail)
	h.imap.Deliver(msg{subject: "Zebra labelled", date: daysAgo(220), id: "label@example.org"}.bytes(), "Resor")
	h.imap.Deliver(msg{subject: "Zebra sent", from: "jk@example.org", to: "bo@example.org", date: daysAgo(230),
		id: "sent@example.org"}.bytes(), imapserver.GmailSentMail)
	s := h.synced()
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
		t.Fatalf("found %v", slices.Collect(maps.Keys(bySubject)))
	}
	if got := bySubject["Zebra in"].Folder; got != h.folder(model.FolderInbox).ID {
		t.Errorf("the Inbox mail found in folder %d", got)
	}
	if got := bySubject["Zebra archived"].Folder; got != h.folder(model.FolderArchive).ID {
		t.Errorf("the archived mail found in folder %d", got)
	}
}

// #187: a mail just sent on Gmail is held in Sent before Sent's sync has read its id across
// folders; a server search that brings in its All Mail copy still answers it once, as the Sent
// copy, and the app's search shows it once: with Sent synced before, and with Sent not opened yet.
func TestGmailServerSearchFindsAMailJustSentOnce(t *testing.T) {
	t.Parallel()
	for _, sentSynced := range []bool{true, false} {
		h := gmailHarness(t)
		s := h.synced()
		if sentSynced {
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
		}
		id := h.draft(0)
		h.enqueue(model.Send(id))
		must(t, s.RunActions(ctx()))
		if !h.inSent(id) {
			t.Fatal("not filed in Sent")
		}
		found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"plans"}}, 5)
		must(t, err)
		if len(found) != 1 || found[0] != id {
			t.Errorf("Sent synced %v: found %v, want the Sent copy %d", sentSynced, found, id)
		}
		shown, err := h.store.Search(ctx(), h.account.ID, "plans", storeFilter(), 10)
		must(t, err)
		if len(shown) != 1 || shown[0].ID != id {
			t.Errorf("Sent synced %v: search %+v", sentSynced, shown)
		}
	}
}

// The app's search (Find) shows a Gmail mail once, though it is in the Inbox and All Mail, and its
// conversation counts it once; searched in a label alone, the label's copy is found.
func TestGmailFindShowsAMailOnce(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	// Its mail kept without its body (fetching ahead off), so search finds it by what is stored.
	must(t, h.store.SetFetchAheadOn(ctx(), false))
	h.imap.Deliver(msg{subject: "Kvitto", id: "once@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "Biljett", id: "label@example.org"}.bytes(), "Resor")
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
	must(t, s.SyncFolder(ctx(), h.folderAt("Resor").ID))
	c, _ := h.coordinator()
	found, err := c.Find(ctx(), Query{Text: "kvitto"}, Page{}, 10)
	must(t, err)
	if len(found) != 1 || found[0].Row.Folder != h.folder(model.FolderInbox).ID || found[0].Row.ThreadCount != 1 {
		t.Errorf("found %+v", found)
	}
	found, err = c.Find(ctx(), Query{Text: "biljett", Folder: "Resor"}, Page{}, 10)
	must(t, err)
	if len(found) != 1 || found[0].Row.Folder != h.folderAt("Resor").ID {
		t.Errorf("in the label: %+v", found)
	}
}

// A server search in one label on Gmail answers the label's copy, not the Inbox's held one.
func TestGmailServerSearchInALabelKeepsItsCopy(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	uid := h.imap.Deliver(msg{subject: "Zebra crossing", date: daysAgo(2), body: "stripes"}.bytes(), "INBOX")
	h.imap.AddLabel("INBOX", uid, "Resor")
	s := h.synced()
	label := h.folderAt("Resor")
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}, Folders: []model.FolderID{label.ID}}, 5)
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != label.ID {
		t.Errorf("found %+v", row)
	}
}

// On Gmail only the special-use flags say what a folder is for: a label named Archive or Trash
// is a label.
func TestGmailLabelsNamedLikeFoldersAreLabels(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.imap.AddFolder("Archive", "")
	h.imap.AddFolder("Trash", "")
	h.synced()
	for _, path := range []string{"Archive", "Trash"} {
		if got := h.folderAt(path); got.Kind != model.FolderOther {
			t.Errorf("%s is %q", path, got.Kind)
		}
	}
	if got := h.folder(model.FolderArchive); got.Path != imapserver.GmailAllMail {
		t.Errorf("archive %q", got.Path)
	}
	if got := h.folder(model.FolderTrash); got.Path != imapserver.GmailBin {
		t.Errorf("trash %q", got.Path)
	}
}

// A Gmail account whose mail was kept before Outwright read Gmail's ids (added as the own server)
// fetches its folders again, so a mail in the Inbox and All Mail is still shown once.
func TestGmailMailKeptWithoutIDsIsFetchedAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	uid := h.imap.Deliver(msg{subject: "Kvitto", id: "old@example.org"}.bytes(), "INBOX")
	h.synced()
	h.imap.BeGmail()
	h.imap.AddLabel("INBOX", uid, imapserver.GmailAllMail)
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
	row := h.rows(model.FolderInbox)[0]
	thread, err := h.store.Thread(ctx(), h.account.ID, row.Thread, 0)
	must(t, err)
	if len(thread) != 1 {
		t.Errorf("conversation %+v", thread)
	}
}

// #140: a conversation opened from a label holds the label's copy of each mail, so archiving or
// moving it from there takes away only that label, as Gmail does: the Inbox keeps it.
func TestGmailAMoveFromALabelActsOnTheLabelsCopy(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	first := h.imap.Deliver(msg{subject: "Plan", id: "plan@example.org"}.bytes(), "INBOX")
	h.imap.AddLabel("INBOX", first, "Work")
	second := h.imap.Deliver(msg{subject: "Budget", id: "budget@example.org"}.bytes(), "INBOX")
	h.imap.AddLabel("INBOX", second, "Work")
	h.imap.AddFolder("Done", "")
	s := h.synced()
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

	for _, a := range []model.Action{model.Move(opened["Plan"], model.FolderArchive), model.MoveTo(opened["Budget"], h.folderAt("Done").ID)} {
		if _, err := q.Do(ctx(), a); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(h.rows(model.FolderInbox)); n != 2 {
		t.Errorf("%d held in the Inbox", n)
	}
	must(t, q.Run(ctx(), h.account.ID))

	if n := len(h.imap.Messages("INBOX")); n != 2 {
		t.Errorf("%d in the Inbox on the server", n)
	}
	if n := len(h.imap.Messages("Work")); n != 0 {
		t.Errorf("%d still in Work on the server", n)
	}
	if n := len(h.imap.Messages("Done")); n != 1 {
		t.Errorf("%d in Done on the server", n)
	}
	if n := len(h.rows(model.FolderInbox)); n != 2 {
		t.Errorf("%d held in the Inbox after the run", n)
	}
}
