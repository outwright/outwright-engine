// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The folder edits of Tests/OutwrightStoreTests (MailStore+FolderEdits): made here at once, queued
// for the server in the order made.

// done completes every queued change, as the server taking them would.
func (f *fixture) done() {
	f.t.Helper()
	for _, p := range f.pending() {
		f.must(f.s.Complete(ctx, p.ID))
	}
}

func (f *fixture) create(name string, parent *model.FolderID) model.Folder {
	f.t.Helper()
	made, err := f.s.CreateFolder(ctx, f.account.ID, name, name, parent, "")
	f.must(err)
	return made
}

func TestCreateUnderAParent(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	if work.Path != "Work" || work.Kind != model.FolderOther || work.UIDValidity != 0 {
		t.Fatalf("made %+v", work)
	}
	p := f.pending()
	if len(p) != 1 || !reflectEqual(p[0].Action, model.CreateFolder(work.ID)) || p[0].SourceFolder != work.ID || p[0].SourceUID != 0 {
		t.Fatalf("queued %+v", p)
	}
	f.done()
	year := f.create("2026", &work.ID)
	if year.Path != "Work/2026" {
		t.Fatalf("under Work: %q", year.Path)
	}
}

func TestCreateAtTheTopUsesThePrefix(t *testing.T) {
	f := newFixture(t)
	made, err := f.s.CreateFolder(ctx, f.account.ID, "Kvitton", "Kvitton", nil, "INBOX.")
	f.must(err)
	if made.Path != "INBOX.Kvitton" {
		t.Fatalf("path %q", made.Path)
	}
}

func TestABadNameIsRefused(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"", "  ", "Work/2026", "A\x01B"} {
		if _, err := f.s.CreateFolder(ctx, f.account.ID, name, name, nil, ""); !errors.Is(err, ErrFolderName) {
			t.Errorf("%q: %v", name, err)
		}
	}
	if n := len(f.pending()); n != 0 {
		t.Fatalf("%d queued", n)
	}
}

func TestASiblingsNameIsRefused(t *testing.T) {
	f := newFixture(t)
	if _, err := f.s.CreateFolder(ctx, f.account.ID, "Archive", "Archive", nil, ""); !errors.Is(err, ErrFolderTaken) {
		t.Fatalf("a sibling's name: %v", err)
	}
	if _, err := f.s.CreateFolder(ctx, f.account.ID, "inbox", "inbox", nil, ""); !errors.Is(err, ErrFolderTaken) {
		t.Fatalf("the Inbox in other letters: %v", err)
	}
}

func TestRenameRepathsTheSubtreeKeepingIDs(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	year := f.create("2026", &work.ID)
	f.done()
	renamed, err := f.s.RenameFolder(ctx, work.ID, "Jobs", "Jobs", nil, "")
	f.must(err)
	if renamed.ID != work.ID || renamed.Path != "Jobs" || renamed.Name != "Jobs" {
		t.Fatalf("renamed %+v", renamed)
	}
	if got := f.folder(year.ID); got.Path != "Jobs/2026" {
		t.Fatalf("the subfolder: %q", got.Path)
	}
	p := f.pending()
	if len(p) != 1 || !reflectEqual(p[0].Action, model.RenameFolder(work.ID, "Work", "Jobs")) {
		t.Fatalf("queued %+v", p)
	}
}

func TestAMoveKeepsTheNameAndTakesTheNewParent(t *testing.T) {
	f := newFixture(t)
	work, home := f.create("Work", nil), model.Folder{}
	f.done()
	home = f.create("Home", nil)
	f.done()
	moved, err := f.s.RenameFolder(ctx, work.ID, work.Name, "Work", &home.ID, "")
	f.must(err)
	if moved.Path != "Home/Work" || moved.Name != "Work" {
		t.Fatalf("moved %+v", moved)
	}
}

func TestMoveUnderItselfIsRefused(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	year := f.create("2026", &work.ID)
	f.done()
	for _, under := range []model.FolderID{work.ID, year.ID} {
		if _, err := f.s.RenameFolder(ctx, work.ID, "Work", "Work", ptr(under), ""); !errors.Is(err, ErrFolderParent) {
			t.Errorf("under %d: %v", under, err)
		}
	}
	other := f.addAccount("Bo", "bo@example.org", 1)
	elsewhere := f.folderOf(other.ID, model.FolderArchive)
	if _, err := f.s.RenameFolder(ctx, work.ID, "Work", "Work", &elsewhere.ID, ""); !errors.Is(err, ErrFolderParent) {
		t.Errorf("to another account: %v", err)
	}
}

func TestTheSpecialFoldersCannotBeChanged(t *testing.T) {
	f := newFixture(t)
	for _, special := range []model.Folder{f.inbox, f.archive, f.trash, f.sent} {
		if _, err := f.s.RenameFolder(ctx, special.ID, "X", "X", nil, ""); !errors.Is(err, ErrFolderProtected) {
			t.Errorf("rename %s: %v", special.Path, err)
		}
		if err := f.s.DeleteFolder(ctx, special.ID); !errors.Is(err, ErrFolderProtected) {
			t.Errorf("delete %s: %v", special.Path, err)
		}
	}
	// A subfolder can go under any of them.
	if _, err := f.s.CreateFolder(ctx, f.account.ID, "2026", "2026", &f.archive.ID, ""); err != nil {
		t.Fatalf("under the Archive: %v", err)
	}
}

func TestDeleteRemovesTheSubtreeAndItsMail(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	year := f.create("2026", &work.ID)
	f.done()
	mail := f.upsert(year.ID, msg{uid: 1, subject: "Budget"})
	f.must(f.s.DeleteFolder(ctx, work.ID))
	if _, ok := f.message(mail[0]); ok {
		t.Fatal("the subfolder's mail stays")
	}
	if got := f.search("Budget"); len(got) != 0 {
		t.Fatalf("still found %+v", got)
	}
	for _, id := range []model.FolderID{work.ID, year.ID} {
		if _, err := f.s.Folder(ctx, id); !errors.Is(err, ErrNoSuchFolder) {
			t.Errorf("folder %d: %v", id, err)
		}
	}
	p := f.pending()
	want := model.DeleteFolder(work.ID, []model.FolderPath{{ID: work.ID, Path: "Work"}, {ID: year.ID, Path: "Work/2026"}})
	if len(p) != 1 || !reflectEqual(p[0].Action, want) {
		t.Fatalf("queued %+v, want %+v", p, want)
	}
}

func TestDeleteDropsQueuedChangesOnItsMail(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	mail := f.upsert(work.ID, msg{uid: 1})
	f.enqueue(model.SetRead(mail[0], true))
	f.must(f.s.DeleteFolder(ctx, work.ID))
	for _, p := range f.pending() {
		if p.Action.Kind == model.ActionSetRead {
			t.Fatalf("a change on its mail stays: %+v", p)
		}
	}
}

// #44: a folder change while another waits for the server is queued behind it, in the order made.
func TestASecondFolderChangeQueuesBehindTheFirst(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	home, err := f.s.CreateFolder(ctx, f.account.ID, "Home", "Home", nil, "")
	f.must(err)
	_, err = f.s.RenameFolder(ctx, work.ID, "Jobs", "Jobs", nil, "")
	f.must(err)
	f.must(f.s.DeleteFolder(ctx, home.ID))
	var kinds []model.ActionKind
	for _, p := range f.pending() {
		kinds = append(kinds, p.Action.Kind)
	}
	want := []model.ActionKind{model.ActionCreateFolder, model.ActionCreateFolder, model.ActionRenameFolder, model.ActionDeleteFolder}
	if !slices.Equal(kinds, want) {
		t.Errorf("queued %v, want %v", kinds, want)
	}
}

func TestMailChangesQueueAroundAFolderChange(t *testing.T) {
	f := newFixture(t)
	mail := f.upsert(f.inbox.ID, msg{uid: 1})
	f.create("Work", nil)
	if id := f.enqueue(model.SetRead(mail[0], true)); id == 0 {
		t.Fatal("a mail change didn't queue while a folder change waits")
	}
}

func TestUndoFolderCreateReturnsItsMail(t *testing.T) {
	f := newFixture(t)
	mail := f.upsert(f.inbox.ID, msg{uid: 7})
	box := f.create("Box", nil)
	created := f.pending()[0].ID
	f.enqueue(model.MoveTo(mail[0], box.ID))
	if row, _ := f.message(mail[0]); row.Folder != box.ID {
		t.Fatalf("not moved: %+v", row)
	}
	f.must(f.s.UndoFolderCreate(ctx, box.ID, created, nil))
	row, _ := f.message(mail[0])
	if row.Folder != f.inbox.ID || row.UID != 7 {
		t.Fatalf("not back in the Inbox: %+v", row)
	}
	if p := f.pending(); len(p) != 0 {
		t.Fatalf("still queued %+v", p)
	}
	if _, err := f.s.Folder(ctx, box.ID); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("the refused folder stays: %v", err)
	}
}

func TestUndoFolderRenameTakesTheOldPathBack(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	year := f.create("2026", &work.ID)
	f.done()
	_, err := f.s.RenameFolder(ctx, work.ID, "Jobs", "Jobs", nil, "")
	f.must(err)
	renamed := f.pending()[0].ID
	f.must(f.s.UndoFolderRename(ctx, work.ID, "Work", "Jobs", "Work", renamed, nil))
	if got := f.folder(work.ID); got.Path != "Work" || got.Name != "Work" {
		t.Fatalf("the folder: %+v", got)
	}
	if got := f.folder(year.ID); got.Path != "Work/2026" {
		t.Fatalf("the subfolder: %q", got.Path)
	}
	if p := f.pending(); len(p) != 0 {
		t.Fatalf("still queued %+v", p)
	}
}

func reflectEqual(a, b model.Action) bool { return sameActions([]model.Action{a}, []model.Action{b}) }

func TestRestoreFoldersBringsThemBack(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	f.must(f.s.DeleteFolder(ctx, work.ID))
	deleted := f.pending()[0]
	f.must(f.s.RestoreFolders(ctx, f.account.ID, deleted.Action.Paths, nil, deleted.ID, nil))
	got, err := f.s.Folder(ctx, work.ID)
	f.must(err)
	if got.Path != "Work" || got.Kind != model.FolderOther {
		t.Fatalf("restored %+v", got)
	}
	if p := f.pending(); len(p) != 0 {
		t.Fatalf("still queued %+v", p)
	}
}

// A folder whose path another took while its refused delete waited is not brought back: what was
// queued for it goes to the folder at its path now.
func TestARestoredPathTakenRepointsWhatWaitsOnIt(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	f.must(f.s.DeleteFolder(ctx, work.ID))
	deleted := f.pending()[0]
	res, err := f.s.db.ExecContext(ctx, `INSERT INTO folder (account, path, name, kind, uid_validity, is_favorite, delimiter)
		VALUES (?, 'Work', 'Work', 'other', 7, 0, '/')`, string(f.account.ID))
	f.must(err)
	taken, err := res.LastInsertId()
	f.must(err)
	data, err := encodeAction(model.MoveTo(99, work.ID))
	f.must(err)
	_, err = f.s.db.ExecContext(ctx, `INSERT INTO pending_action (account, action, source_folder, source_uid) VALUES (?, ?, ?, 3)`,
		string(f.account.ID), data, int64(work.ID))
	f.must(err)
	f.must(f.s.RestoreFolders(ctx, f.account.ID, deleted.Action.Paths, nil, deleted.ID, nil))
	if _, err := f.s.Folder(ctx, work.ID); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("the old folder came back beside the new: %v", err)
	}
	p := f.pending()
	if len(p) != 1 || p[0].Action.ToFolder != model.FolderID(taken) || p[0].SourceFolder != model.FolderID(taken) {
		t.Fatalf("queued %+v, want it at folder %d", p, taken)
	}
}

// A folder change the server puts off counts a try at most once a minute, however often the queue
// runs, so it is given up after its tries' time, not after a burst of commands.
func TestAFolderTryCountsOnceAMinute(t *testing.T) {
	f := newFixture(t)
	f.create("Work", nil)
	id := f.pending()[0].ID
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	for i, at := range []time.Duration{0, 10 * time.Second, 59 * time.Second, 61 * time.Second, 30 * time.Second} {
		n, err := f.s.NoteFolderTry(ctx, id, now.Add(at), "unavailable")
		f.must(err)
		want := []int{1, 1, 1, 2, 3}[i] // the clock going back counts, as the phone's
		if n != want {
			t.Fatalf("try %d at +%v: %d attempts, want %d", i, at, n, want)
		}
	}
}

// A refused folder change is kept for the owner with its undo, one per account, the newest; a
// dismissal takes only the refusal it names.
func TestARefusalIsKeptWithItsUndoUntilDismissed(t *testing.T) {
	f := newFixture(t)
	box := f.create("Box", nil)
	created := f.pending()[0].ID
	f.must(f.s.UndoFolderCreate(ctx, box.ID, created, &FolderRefusal{Change: created, Account: f.account.ID, Name: "Box"}))
	got, err := f.s.FolderRefusals(ctx, "")
	f.must(err)
	if len(got) != 1 || got[0] != (FolderRefusal{Change: created, Account: f.account.ID, Name: "Box"}) {
		t.Fatalf("refusals %+v", got)
	}
	work := f.create("Work", nil)
	f.done()
	_, err = f.s.RenameFolder(ctx, work.ID, "Jobs", "Jobs", nil, "")
	f.must(err)
	renamed := f.pending()[0].ID
	newer := FolderRefusal{Change: renamed, Account: f.account.ID, Name: "Jobs", GaveUp: true}
	f.must(f.s.UndoFolderRename(ctx, work.ID, "Work", "Jobs", "Work", renamed, &newer))
	if gone, err := f.s.DismissFolderRefusal(ctx, created); err != nil || gone {
		t.Fatalf("the older refusal dismissed: %v %v", gone, err)
	}
	if got, _ := f.s.FolderRefusals(ctx, f.account.ID); len(got) != 1 || got[0] != newer {
		t.Fatalf("refusals %+v, want the newer", got)
	}
	if got, _ := f.s.FolderRefusals(ctx, "someone-else"); len(got) != 0 {
		t.Fatalf("another account's refusals %+v", got)
	}
	if gone, err := f.s.DismissFolderRefusal(ctx, renamed); err != nil || !gone {
		t.Fatalf("dismissed %v %v", gone, err)
	}
	if got, _ := f.s.FolderRefusals(ctx, ""); len(got) != 0 {
		t.Fatalf("refusals %+v after the dismissal", got)
	}
}

func TestARestoreKeepsItsRefusal(t *testing.T) {
	f := newFixture(t)
	work := f.create("Work", nil)
	f.done()
	f.must(f.s.DeleteFolder(ctx, work.ID))
	deleted := f.pending()[0]
	told := FolderRefusal{Change: deleted.ID, Account: f.account.ID, Name: "Work"}
	f.must(f.s.RestoreFolders(ctx, f.account.ID, deleted.Action.Paths, nil, deleted.ID, &told))
	if got, _ := f.s.FolderRefusals(ctx, ""); len(got) != 1 || got[0] != told {
		t.Fatalf("refusals %+v", got)
	}
}

func TestTheAccountsWithAFolderChangeWaiting(t *testing.T) {
	f := newFixture(t)
	if got, err := f.s.FolderChangesWaiting(ctx, ""); err != nil || len(got) != 0 {
		t.Fatalf("waiting %v %v", got, err)
	}
	f.enqueue(model.SetRead(f.upsert(f.inbox.ID, msg{uid: 7})[0], true))
	f.create("Work", nil)
	if got, _ := f.s.FolderChangesWaiting(ctx, ""); len(got) != 1 || got[0] != f.account.ID {
		t.Fatalf("waiting %v", got)
	}
	if got, _ := f.s.FolderChangesWaiting(ctx, "someone-else"); len(got) != 0 {
		t.Fatalf("another account waiting %v", got)
	}
	f.done()
	if got, _ := f.s.FolderChangesWaiting(ctx, f.account.ID); len(got) != 0 {
		t.Fatalf("waiting %v once done", got)
	}
}
