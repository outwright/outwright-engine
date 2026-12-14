// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The folder changes of Tests/OutwrightSyncTests (ActionRunner+Folders): carried to the server in
// order with the other changes; one refused for good is undone here.

// serverPaths is the folders the fake server has, sorted.
func (h *harness) serverPaths() []string {
	h.t.Helper()
	c := h.side("INBOX")
	folders, err := c.ListFolders(ctx())
	must(h.t, err)
	var out []string
	for _, f := range folders {
		out = append(out, f.Path)
	}
	slices.Sort(out)
	return out
}

func (h *harness) makeFolder(name string, parent *model.FolderID) model.Folder {
	h.t.Helper()
	made, err := h.store.CreateFolder(ctx(), h.account.ID, name, name, parent, "")
	must(h.t, err)
	return made
}

func TestCreateReachesTheServerSubscribed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.makeFolder("Receipts", nil)
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "Receipts") {
		t.Fatalf("server %q", got)
	}
	if got := h.imap.Subscribed(); !slices.Contains(got, "Receipts") {
		t.Fatalf("subscribed %q", got)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
}

func TestANonASCIIFolderIsMadeOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	_, err := h.store.CreateFolder(ctx(), h.account.ID, "Ränta", "R&AOQ-nta", nil, "")
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "R&AOQ-nta") {
		t.Fatalf("server %q, want R&AOQ-nta once encoded", got)
	}
}

func TestRenameWhileSelectedLeavesTheFolderFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(mail("w"), "Work")
	s := h.synced()
	work := h.folderAt("Work")
	must(t, s.SyncFolder(ctx(), work.ID))
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "Jobs") || slices.Contains(got, "Work") {
		t.Fatalf("server %q", got)
	}
	must(t, s.SyncFolder(ctx(), work.ID))
	if n := len(h.rowsIn(work.ID)); n != 1 {
		t.Fatalf("the renamed folder holds %d", n)
	}
}

func TestRenameMovesSubscriptions(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.AddFolder("Work/2026", "")
	s := h.synced()
	side := h.side("INBOX")
	must(t, side.Subscribe(ctx(), "Work"))
	must(t, side.Subscribe(ctx(), "Work/2026"))
	_, err := h.store.RenameFolder(ctx(), h.folderAt("Work").ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	must(t, s.RunActions(ctx()))
	got := h.imap.Subscribed()
	if !slices.Contains(got, "Jobs") || !slices.Contains(got, "Jobs/2026") || slices.Contains(got, "Work") || slices.Contains(got, "Work/2026") {
		t.Fatalf("subscribed %q", got)
	}
}

func TestDeleteGoesDeepestFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	h.imap.AddFolder("Old/Deep", "")
	h.imap.AddFolder("Old/Deep/Deeper", "")
	s := h.synced()
	must(t, h.store.DeleteFolder(ctx(), h.folderAt("Old").ID))
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); slices.ContainsFunc(got, func(p string) bool { return p == "Old" || len(p) > 3 && p[:4] == "Old/" }) {
		t.Fatalf("server %q", got)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
}

func TestDeleteTakesAnUnlistedSubfolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	s := h.synced()
	old := h.folderAt("Old")
	// Another client makes a subfolder the daemon never listed.
	h.imap.AddFolder("Old/Theirs", "")
	must(t, h.store.DeleteFolder(ctx(), old.ID))
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); slices.Contains(got, "Old") || slices.Contains(got, "Old/Theirs") {
		t.Fatalf("server %q", got)
	}
}

func TestARefusedRenameGetsItsOldPathBack(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	s := h.synced()
	work := h.folderAt("Work")
	h.imap.Refuse("RENAME", "Work", "NO", 0)
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	err = s.RunActions(ctx())
	var se *SyncError
	if !errors.As(err, &se) || se.Code() != "folder_change_refused" {
		t.Fatalf("err %v, want the folder change refused", err)
	}
	f, err := h.store.Folder(ctx(), work.ID)
	must(t, err)
	if f.Path != "Work" || f.Name != "Work" {
		t.Fatalf("folder %+v", f)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
}

func TestARefusedCreateReturnsItsMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("file me"), "INBOX")
	s := h.synced()
	inbox := h.folder(model.FolderInbox)
	row := h.rows(model.FolderInbox)[0]
	box := h.makeFolder("Box", nil)
	h.enqueue(model.MoveTo(row.ID, box.ID))
	h.imap.Refuse("CREATE", "Box", "NO", 0)
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	back, ok := h.message(row.ID)
	if !ok || back.Folder != inbox.ID {
		t.Fatalf("the message: %+v %v", back, ok)
	}
	if _, err := h.store.Folder(ctx(), box.ID); !errors.Is(err, store.ErrNoSuchFolder) {
		t.Fatalf("the refused folder: %v", err)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
	if got := h.imap.Messages("INBOX"); len(got) != 1 {
		t.Fatalf("the server's Inbox holds %d", len(got))
	}
}

func TestARefusedSubscribeIsNoFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.makeFolder("Receipts", nil)
	h.imap.Refuse("SUBSCRIBE", "Receipts", "NO", 0)
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "Receipts") {
		t.Fatalf("server %q", got)
	}
}

func TestAnUndoneFolderChangeIsBroadcast(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	var told [][3][]model.FolderID
	s := h.syncerWithFolders(func(added, changed, removed []model.FolderID) {
		told = append(told, [3][]model.FolderID{added, changed, removed})
	})
	must(t, s.SyncFolders(ctx()))
	work := h.folderAt("Work")
	h.imap.Refuse("RENAME", "Work", "NO", 0)
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	before := len(told)
	_ = s.RunActions(ctx())
	if len(told) == before || !slices.Contains(told[len(told)-1][1], work.ID) {
		t.Fatalf("told %v", told[before:])
	}
}

func TestOfflineCreateThenMoveIntoItReachesTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("file me"), "INBOX")
	s := h.synced()
	row := h.rows(model.FolderInbox)[0]
	box := h.makeFolder("Box", nil)
	h.enqueue(model.MoveTo(row.ID, box.ID))
	must(t, s.RunActions(ctx()))
	if got := h.imap.Messages("Box"); len(got) != 1 {
		t.Fatalf("the server's Box holds %d", len(got))
	}
	if got := h.imap.Messages("INBOX"); len(got) != 0 {
		t.Fatalf("the server's Inbox holds %d", len(got))
	}
}

func TestAMoveQueuedBeforeARenameFindsTheServersFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(mail("file me"), "INBOX")
	s := h.synced()
	work := h.folderAt("Work")
	row := h.rows(model.FolderInbox)[0]
	h.enqueue(model.MoveTo(row.ID, work.ID))
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := h.imap.Messages("Jobs"); len(got) != 1 {
		t.Fatalf("the renamed folder on the server holds %d (server %q)", len(got), h.serverPaths())
	}
}

func TestARenameReachesTheServerAndTheSubfolderSyncs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Projects", "")
	h.imap.AddFolder("Projects/2026", "")
	h.imap.Deliver(mail("plans"), "Projects/2026")
	s := h.synced()
	parent, child := h.folderAt("Projects"), h.folderAt("Projects/2026")
	must(t, s.SyncFolder(ctx(), child.ID))
	_, err := h.store.RenameFolder(ctx(), parent.ID, "Work", "Work", nil, "")
	must(t, err)
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), child.ID))
	if n := len(h.rowsIn(child.ID)); n != 1 {
		t.Fatalf("the subfolder holds %d", n)
	}
	if got := h.serverPaths(); !slices.Contains(got, "Work/2026") {
		t.Fatalf("server %q", got)
	}
}

func TestAnINBOXPrefixServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{imap: imapserver.Options{}})
	h.imap.KeepFoldersUnderInbox(true)
	s := h.synced()
	_, err := h.store.CreateFolder(ctx(), h.account.ID, "Receipts", "Receipts", nil, "INBOX.")
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "INBOX.Receipts") {
		t.Fatalf("server %q", got)
	}
}

// syncerWithFolders is a syncer of the account telling folders to told.
func (h *harness) syncerWithFolders(told func(added, changed, removed []model.FolderID)) *Syncer {
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal, FoldersChanged: told})
	h.t.Cleanup(s.Retire)
	return s
}

// A folder change the server keeps putting off (UNAVAILABLE, LIMIT, INUSE: a passing refusal) is
// tried on each run and never given up, however long it lasts: the change waits, and goes once the
// server takes it (#274).
func TestAFolderChangeTheServerKeepsPuttingOffIsNeverGivenUp(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"UNAVAILABLE", "LIMIT", "INUSE"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			now := fixedNow
			s := h.clockedSyncer(&now)
			box := h.makeFolder("Box", nil)
			h.imap.Refuse("CREATE", "Box", "NO ["+code+"]", 4*maxAttempts*lastingNo)
			for run := range 4 * maxAttempts {
				_ = s.RunActions(ctx())
				if len(h.pending()) != 1 {
					t.Fatalf("run %d, %v on: given up", run, now.Sub(fixedNow))
				}
				now = now.Add(2 * time.Minute)
			}
			if _, err := h.store.Folder(ctx(), box.ID); err != nil {
				t.Fatalf("the folder went: %v", err)
			}
			must(t, s.RunActions(ctx()))
			if got := h.serverPaths(); !slices.Contains(got, "Box") {
				t.Fatalf("the server has %q", got)
			}
			if n := len(h.pending()); n != 0 {
				t.Fatalf("%d still queued", n)
			}
		})
	}
}

// A folder change the server keeps failing (SERVERBUG: often lasting, a maildir it may not write)
// counts once an hour, and is given up and undone after maxAttempts such counts: the account's
// later folder changes are never held for good behind it.
func TestAFolderChangeTheServerKeepsFailingIsGivenUpAfterHourlyTries(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	now := fixedNow
	s := h.clockedSyncer(&now)
	box := h.makeFolder("Box", nil)
	h.imap.Refuse("CREATE", "Box", "NO [SERVERBUG]", 0)
	// Every ten minutes for the hours of all its counts but the last.
	for run := range 6 * (maxAttempts - 1) {
		_ = s.RunActions(ctx())
		if len(h.pending()) != 1 {
			t.Fatalf("run %d, %v on: given up early", run, now.Sub(fixedNow))
		}
		now = now.Add(10 * time.Minute)
	}
	_ = s.RunActions(ctx())
	if _, err := h.store.Folder(ctx(), box.ID); !errors.Is(err, store.ErrNoSuchFolder) {
		t.Fatalf("never given up, the folder stays: %v", err)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
	if got, _ := h.store.FolderRefusals(ctx(), h.account.ID); len(got) != 1 || got[0].Name != "Box" || !got[0].GaveUp {
		t.Fatalf("refusals %+v, want Box given up", got)
	}
}

// A NO the server marks as for now without asking to wait (OVERQUOTA; INUSE and LIMIT ask to wait,
// so they are passing) is no refusal for good: the rename keeps its tries, a minute apart, and is
// undone only after maxAttempts of them.
func TestARenameRefusedForNowKeepsItsTries(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	now := fixedNow
	s := h.clockedSyncer(&now)
	work := h.folderAt("Work")
	h.imap.Refuse("RENAME", "Work", "NO [OVERQUOTA]", 0)
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	for try := 1; try < maxAttempts; try++ {
		_ = s.RunActions(ctx())
		if f, err := h.store.Folder(ctx(), work.ID); err != nil || f.Path != "Jobs" || len(h.pending()) != 1 {
			t.Fatalf("try %d: undone early: %+v %v", try, f, err)
		}
		now = now.Add(2 * time.Minute)
	}
	_ = s.RunActions(ctx())
	if f, err := h.store.Folder(ctx(), work.ID); err != nil || f.Path != "Work" || len(h.pending()) != 0 {
		t.Fatalf("not undone after its tries: %+v %v", f, err)
	}
}

// A delete waiting for an earlier change to mail in its folder is no failure of the server's: its
// tries count a minute apart as before, and it is given up after maxAttempts of them.
func TestADeleteWaitingBehindAChangeInItsFolderIsGivenUpAfterItsTries(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	h.imap.Deliver(mail("keep me"), "Old")
	now := fixedNow
	s := h.clockedSyncer(&now)
	old := h.folderAt("Old")
	must(t, s.SyncFolder(ctx(), old.ID))
	row := h.rowsIn(old.ID)[0]
	h.imap.Refuse("SELECT", "Old", "NO [UNAVAILABLE]", 0)
	h.enqueue(model.MoveTo(row.ID, h.folder(model.FolderInbox).ID))
	must(t, h.store.DeleteFolder(ctx(), old.ID))
	for try := 1; try < maxAttempts; try++ {
		_ = s.RunActions(ctx())
		if len(h.pending()) != 2 {
			t.Fatalf("try %d: given up early", try)
		}
		now = now.Add(2 * time.Minute)
	}
	_ = s.RunActions(ctx())
	if _, err := h.store.Folder(ctx(), old.ID); err != nil || len(h.pending()) != 1 {
		t.Fatalf("the delete never given up: %v, %d queued", err, len(h.pending()))
	}
}

// clockedSyncer is a syncer on the clock at now, the folders read.
func (h *harness) clockedSyncer(now *time.Time) *Syncer {
	h.t.Helper()
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return *now }, Journal: h.journal})
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	return s
}

// A refusal is kept for the owner, named as the change named the folder.
func TestARefusedFolderChangeIsKeptForTheOwner(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	s := h.synced()
	work := h.folderAt("Work")
	h.imap.Refuse("RENAME", "Work", "NO", 0)
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	_ = s.RunActions(ctx())
	got, err := h.store.FolderRefusals(ctx(), h.account.ID)
	must(t, err)
	if len(got) != 1 || got[0].Name != "Jobs" || got[0].GaveUp || got[0].Account != h.account.ID {
		t.Fatalf("refusals %+v", got)
	}
}

// A folder change the server took is told too: the account's folders are free for the next.
func TestAFolderChangeReachingTheServerIsBroadcast(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	var told [][3][]model.FolderID
	s := h.syncerWithFolders(func(added, changed, removed []model.FolderID) {
		told = append(told, [3][]model.FolderID{added, changed, removed})
	})
	must(t, s.SyncFolders(ctx()))
	box := h.makeFolder("Box", nil)
	before := len(told)
	must(t, s.RunActions(ctx()))
	if len(told) == before || !slices.Contains(told[len(told)-1][1], box.ID) {
		t.Fatalf("told %v", told[before:])
	}
}

// A server whose personal namespace is under the Inbox (RFC 2342) gets a new top folder there,
// though it lists nothing but the Inbox yet (no guess can see it), offline too once synced.
func TestATopFolderGoesWhereTheNamespaceSays(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.KeepFoldersUnderInbox(true)
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	h.imap.StopAnswering()
	made, err := c.CreateFolder(ctx(), h.account.ID, "Receipts", nil)
	must(t, err)
	if made.Path != "INBOX.Receipts" {
		t.Fatalf("made at %q", made.Path)
	}
}

// A runner leaves whatever its connection has selected (a sync's folder before it began) before a
// rename or delete, so a server that refuses a folder in use renames it.
func TestARenameLeavesAFolderTheLastSyncSelected(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.RefuseInUse()
	s := h.synced()
	work := h.folderAt("Work")
	must(t, s.SyncFolder(ctx(), work.ID))
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "Jobs") || slices.Contains(got, "Work") {
		t.Fatalf("server %q", got)
	}
}

// Leaving a folder by selecting the Inbox (no UNSELECT) that the server refuses is no refusal of
// the folder change: it waits for the next run, undone by nothing.
func TestAFolderChangeWaitsWhenTheInboxCantBeSelected(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.WithholdUnselect()
	s := h.synced()
	work := h.folderAt("Work")
	must(t, s.SyncFolder(ctx(), work.ID))
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	h.imap.Refuse("SELECT", "INBOX", "NO", 1)
	_ = s.RunActions(ctx())
	f, err := h.store.Folder(ctx(), work.ID)
	must(t, err)
	if f.Path != "Jobs" || len(h.pending()) != 1 {
		t.Fatalf("folder %+v, %d queued", f, len(h.pending()))
	}
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "Jobs") {
		t.Fatalf("server %q", got)
	}
}

// A rename the server already did (its answer lost to a dropped connection) completes, and the
// folder ends subscribed under its new name.
func TestARenameAlreadyDoneEndsSubscribed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	s := h.synced()
	work := h.folderAt("Work")
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	must(t, h.side("INBOX").Rename(ctx(), "Work", "Jobs"))
	must(t, s.RunActions(ctx()))
	if got := h.imap.Subscribed(); !slices.Contains(got, "Jobs") {
		t.Fatalf("subscribed %q", got)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
}

// A message moved into a folder and then flagged, the folder renamed between, all in one run: the
// flag finds the message at the folder's new name.
func TestAFlagAfterAMoveAndARenameInOneRun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(mail("file me"), "INBOX")
	s := h.synced()
	work := h.folderAt("Work")
	row := h.rows(model.FolderInbox)[0]
	h.enqueue(model.MoveTo(row.ID, work.ID))
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	h.enqueue(model.SetFlagged(row.ID, true))
	must(t, s.RunActions(ctx()))
	got := h.imap.Messages("Jobs")
	if len(got) != 1 || !slices.Contains(got[0].Flags, `\Flagged`) {
		t.Fatalf("the server's Jobs: %+v", got)
	}
}

// A delete the server refuses brings the folder back under its own name, decoded.
func TestARefusedDeleteBringsTheFolderBackByName(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("R&AOQ-nta", "")
	s := h.synced()
	f := h.folderAt("R&AOQ-nta")
	must(t, h.store.DeleteFolder(ctx(), f.ID))
	h.imap.Refuse("DELETE", "R&AOQ-nta", "NO", 0)
	_ = s.RunActions(ctx())
	back, err := h.store.Folder(ctx(), f.ID)
	must(t, err)
	if back.Name != "Ränta" || back.Path != "R&AOQ-nta" {
		t.Fatalf("restored %+v", back)
	}
}

// A move out of a folder given up (its message never found) leaves the message maybe still in the
// folder on the server, so a delete of that folder queued behind it is refused and undone, never
// done a run later with the message in it (ActionRunner+Folders.swift's givenUpIn).
func TestADeleteBehindAGivenUpMoveIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	h.imap.Deliver(msg{subject: "keep me"}.bytes(), "Old")
	h.keepUpToDate("Old")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	old, inbox := h.folderAt("Old"), h.folder(model.FolderInbox)
	row := h.rowsIn(old.ID)[0]
	_, err := c.Queue().Do(ctx(), model.MoveTo(row.ID, inbox.ID))
	must(t, err)
	// The server numbers the folder anew: without a Message-ID the move can't find its message.
	h.imap.Renumber("Old", 99)
	run := func() { _ = c.Queue().Run(ctx(), h.account.ID) }
	run()
	run()
	must(t, c.DeleteFolder(ctx(), old.ID))
	for range maxAttempts {
		run()
	}
	if _, err := h.store.Folder(ctx(), old.ID); err != nil {
		t.Fatalf("the folder is gone here: %v", err)
	}
	if got := h.serverPaths(); !slices.Contains(got, "Old") || len(h.imap.Messages("Old")) != 1 {
		t.Fatalf("the folder or its message went from the server: %q", got)
	}
}

// #44: folder changes queue behind one another. A folder made under one whose create the server
// refuses for good is undone with it, never made on the server alone.
func TestAFolderUnderARefusedOneIsRefusedToo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	box := h.makeFolder("Box", nil)
	year := h.makeFolder("2026", &box.ID)
	h.imap.Refuse("CREATE", "Box", "NO", 0)
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("no refusal said")
	}
	for _, id := range []model.FolderID{box.ID, year.ID} {
		if _, err := h.store.Folder(ctx(), id); !errors.Is(err, store.ErrNoSuchFolder) {
			t.Errorf("folder %d stays: %v", id, err)
		}
	}
	if got := h.serverPaths(); slices.Contains(got, "Box/2026") || slices.Contains(got, "Box") {
		t.Errorf("server %q", got)
	}
	if n := len(h.pending()); n != 0 {
		t.Errorf("%d still queued", n)
	}
	if got, _ := h.store.FolderRefusals(ctx(), h.account.ID); len(got) != 1 || got[0].Name != "Box" {
		t.Errorf("refusals %+v, want Box", got)
	}
}

// #44: a folder change behind one the server puts off waits for it, so they reach the server in
// the order made.
func TestAFolderChangeBehindOneThatWaitsWaitsToo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.makeFolder("Box", nil)
	h.makeFolder("Home", nil)
	h.imap.Refuse("CREATE", "Box", "NO [UNAVAILABLE]", lastingNo)
	_ = s.RunActions(ctx())
	if got := h.serverPaths(); slices.Contains(got, "Home") || slices.Contains(got, "Box") {
		t.Fatalf("server %q after the first run", got)
	}
	if n := len(h.pending()); n != 2 {
		t.Fatalf("%d queued after the first run", n)
	}
	must(t, s.RunActions(ctx()))
	if got := h.serverPaths(); !slices.Contains(got, "Home") || !slices.Contains(got, "Box") {
		t.Fatalf("server %q after the second run", got)
	}
	if n := len(h.pending()); n != 0 {
		t.Fatalf("%d still queued", n)
	}
}

// A folder under one whose create was refused, when the daemon stopped between the two, is still
// refused with it in the next run: it is never made on the server under a parent the server lacks.
func TestAFolderUnderARefusedOneIsRefusedAfterARestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	box := h.makeFolder("Box", nil)
	h.makeFolder("2026", &box.ID)
	queued := h.pending()
	if len(queued) != 2 {
		t.Fatalf("%d queued", len(queued))
	}
	// The first run refused Box and stopped before its subfolder.
	must(t, h.store.UndoFolderCreate(ctx(), box.ID, queued[0].ID, &store.FolderRefusal{Change: queued[0].ID, Account: h.account.ID, Name: "Box"}))
	_ = s.RunActions(ctx())
	if got := h.serverPaths(); slices.Contains(got, "Box/2026") || slices.Contains(got, "Box") {
		t.Errorf("server %q", got)
	}
	if n := len(h.pending()); n != 0 {
		t.Errorf("%d still queued", n)
	}
}

// A top folder under the server's personal namespace is made, though the namespace is no folder
// held: its parent is the namespace, not a folder gone.
func TestATopFolderUnderTheNamespaceIsMade(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	must(t, h.store.SetAccountSetting(ctx(), h.account.ID, store.SettingFolderPrefix, `"Personal/"`))
	box, err := h.store.CreateFolder(ctx(), h.account.ID, "Box", "Box", nil, "Personal/")
	must(t, err)
	if !strings.HasPrefix(box.Path, "Personal/") {
		t.Fatalf("made at %q", box.Path)
	}
	_ = s.RunActions(ctx())
	if got := h.serverPaths(); !slices.Contains(got, "Personal/Box") {
		t.Errorf("server %q", got)
	}
}
