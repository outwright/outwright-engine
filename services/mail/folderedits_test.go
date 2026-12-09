// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The owner's folder changes through the coordinator: made here at once, told with every folder
// they moved, and carried to the server.

// A rename takes the folder's subfolders with it and tells each of them changed; a move puts the
// folder under another keeping its name; both reach the server.
func TestARenameAndAMoveTakeTheSubfoldersAlong(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.AddFolder("Work/2026", "")
	h.imap.AddFolder("Archive", "")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	work, year, archive := h.folderAt("Work"), h.folderAt("Work/2026"), h.folderAt("Archive")

	before := len(r.foldersTold())
	renamed, err := c.RenameFolder(ctx(), work.ID, "Jobs")
	must(t, err)
	if renamed.ID != work.ID || renamed.Path != "Jobs" {
		t.Fatalf("renamed %+v", renamed)
	}
	told := r.foldersTold()[before:]
	if len(told) != 1 || !sameIDs(told[0].changed, []model.FolderID{work.ID, year.ID}) {
		t.Fatalf("told %+v", told)
	}
	if got, err := h.store.Folder(ctx(), year.ID); err != nil || got.Path != "Jobs/2026" {
		t.Fatalf("the subfolder %+v, %v", got, err)
	}
	// A second folder change queues behind the first, which still waits for the server.
	moved, err := c.MoveFolder(ctx(), work.ID, &archive.ID)
	must(t, err)
	if moved.Name != "Jobs" || moved.Path != "Archive/Jobs" {
		t.Fatalf("moved %+v", moved)
	}
	accounts, refused, err := c.FolderChanges(ctx(), "")
	must(t, err)
	if !slices.Equal(accounts, []model.AccountID{h.account.ID}) || len(refused) != 0 {
		t.Fatalf("changes waiting %v, refused %v", accounts, refused)
	}
	c.RefreshAll(ctx())
	if accounts, _, err := c.FolderChanges(ctx(), ""); err != nil || len(accounts) != 0 {
		t.Fatalf("still waiting after a refresh: %v, %v", accounts, err)
	}
	if got := h.serverPaths(); !slices.Contains(got, "Archive/Jobs/2026") || slices.Contains(got, "Work") {
		t.Fatalf("server %q", got)
	}
	// Back to the top.
	top, err := c.MoveFolder(ctx(), work.ID, nil)
	must(t, err)
	if top.Path != "Jobs" {
		t.Fatalf("moved to the top %+v", top)
	}
}

// sameIDs is whether a and b hold the same ids, in any order.
func sameIDs(a, b []model.FolderID) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// The store's refusals come through as themselves: a name taken, a protected folder, no such
// folder.
func TestAFolderChangeRefusedHereIsItsKind(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.AddFolder("Home", "")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	work := h.folderAt("Work")
	if _, err := c.RenameFolder(ctx(), work.ID, "Home"); !errors.Is(err, ErrFolderTaken) {
		t.Errorf("a name taken: %v", err)
	}
	if _, err := c.RenameFolder(ctx(), h.folder(model.FolderInbox).ID, "Post"); !errors.Is(err, ErrFolderProtected) {
		t.Errorf("the Inbox renamed: %v", err)
	}
	if _, err := c.RenameFolder(ctx(), 99999, "X"); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder renamed: %v", err)
	}
	if _, err := c.MoveFolder(ctx(), 99999, nil); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder moved: %v", err)
	}
	if err := c.DeleteFolder(ctx(), 99999); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("no such folder deleted: %v", err)
	}
	if _, err := c.FolderDeletion(ctx(), 99999); !errors.Is(err, ErrNoSuchFolder) {
		t.Errorf("the deletion of no such folder: %v", err)
	}
	if _, err := c.CreateFolder(ctx(), h.account.ID, "  ", nil); !errors.Is(err, ErrFolderName) {
		t.Errorf("a blank name: %v", err)
	}
}

// What deleting a folder takes counts the folder and every folder under it, the mail held here
// and the mail on the server; it is the same while nothing changes, and no longer once mail came.
func TestAFolderDeletionCountsWhatItTakes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	h.imap.AddFolder("Old/Deep", "")
	h.imap.AddFolder("Older", "")
	h.imap.Deliver(mail("one"), "Old")
	h.imap.Deliver(mail("two"), "Old/Deep")
	h.imap.Deliver(mail("three"), "Old/Deep")
	h.imap.Deliver(mail("elsewhere"), "Older")
	h.keepUpToDate("Old", "Old/Deep", "Older")
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	c.RefreshAll(ctx())
	old, deep := h.folderAt("Old"), h.folderAt("Old/Deep")
	d, err := c.FolderDeletion(ctx(), old.ID)
	must(t, err)
	want := []model.FolderPath{{ID: old.ID, Path: "Old"}, {ID: deep.ID, Path: "Old/Deep"}}
	if !slices.Equal(d.Folders, want) || d.Held != 3 || !d.Counted || d.Server != 3 {
		t.Fatalf("deletion %+v", d)
	}
	again, err := c.FolderDeletion(ctx(), old.ID)
	must(t, err)
	if !again.Same(d) || !d.Same(Deletion{Folders: want, Held: 3}) {
		t.Fatalf("the same deletion differs: %+v", again)
	}
	h.imap.Deliver(mail("four"), "Old/Deep")
	later, err := c.FolderDeletion(ctx(), old.ID)
	must(t, err)
	if later.Same(d) || later.Server != 4 {
		t.Fatalf("mail came on the server, still the same: %+v", later)
	}
	if (Deletion{Folders: want, Held: 3}).Same(d) {
		t.Error("a deletion not counted matches one counted")
	}

	must(t, c.DeleteFolder(ctx(), old.ID))
	for _, id := range []model.FolderID{old.ID, deep.ID} {
		if _, err := h.store.Folder(ctx(), id); !errors.Is(err, store.ErrNoSuchFolder) {
			t.Errorf("folder %d left: %v", id, err)
		}
	}
}

// While the server cannot be reached, the server's count is not known, and the deletion says so.
func TestAFolderDeletionWithoutTheServerIsNotCounted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	h.imap.Deliver(mail("one"), "Old")
	h.synced()
	must(t, h.syncer().SyncFolder(ctx(), h.folderAt("Old").ID))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	h.account.IMAP.Port = uint16(l.Addr().(*net.TCPAddr).Port)
	must(t, l.Close())
	must(t, h.store.SaveAccount(ctx(), h.account))
	c, _ := h.coordinator()
	d, err := c.FolderDeletion(ctx(), h.folderAt("Old").ID)
	must(t, err)
	if d.Counted || d.Held != 1 {
		t.Fatalf("deletion %+v", d)
	}
	if n, ok := c.FolderMessages(ctx(), 99999); ok || n != 0 {
		t.Errorf("no such folder counted %d, %v", n, ok)
	}
}

// A folder change the server refused is kept until the owner has seen it, then dismissed once.
func TestARefusedFolderChangeIsKeptUntilDismissed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	h.imap.Refuse("RENAME", "Work", "NO", 0)
	_, err := c.RenameFolder(ctx(), h.folderAt("Work").ID, "Jobs")
	must(t, err)
	c.RefreshAll(ctx())
	waiting, refused, err := c.FolderChanges(ctx(), h.account.ID)
	must(t, err)
	if len(waiting) != 0 || len(refused) != 1 || refused[0].Account != h.account.ID {
		t.Fatalf("waiting %v, refused %+v", waiting, refused)
	}
	must(t, c.DismissFolderRefusal(ctx(), refused[0].Change))
	if err := c.DismissFolderRefusal(ctx(), refused[0].Change); !errors.Is(err, ErrNoSuchRefusal) {
		t.Fatalf("dismissed twice: %v", err)
	}
	if _, refused, _ := c.FolderChanges(ctx(), ""); len(refused) != 0 {
		t.Fatalf("still refused %+v", refused)
	}
}

// A top folder goes where the server keeps them: the prefix the last folder sync found, else under
// the Inbox when every other folder is, else the top.
func TestATopFolderGoesWhereTheServerKeepsThem(t *testing.T) {
	t.Parallel()
	t.Run("under the Inbox", func(t *testing.T) {
		h := newHarness(t, harnessOptions{bare: true})
		h.imap.AddFolder("INBOX/Sent", `\Sent`)
		h.imap.AddFolder("INBOX/Work", "")
		c, _ := h.coordinator()
		h.synced()
		made, err := c.CreateFolder(ctx(), h.account.ID, "Receipts", nil)
		must(t, err)
		if made.Path != "INBOX/Receipts" {
			t.Fatalf("made at %q", made.Path)
		}
	})
	t.Run("at the top", func(t *testing.T) {
		h := newHarness(t)
		c, _ := h.coordinator()
		h.synced()
		made, err := c.CreateFolder(ctx(), h.account.ID, "Receipts", nil)
		must(t, err)
		if made.Path != "Receipts" {
			t.Fatalf("made at %q", made.Path)
		}
	})
	t.Run("the prefix kept", func(t *testing.T) {
		h := newHarness(t)
		c, _ := h.coordinator()
		h.synced()
		must(t, h.store.SetAccountSetting(ctx(), h.account.ID, store.SettingFolderPrefix, `"Mail/"`))
		made, err := c.CreateFolder(ctx(), h.account.ID, "Receipts", nil)
		must(t, err)
		if made.Path != "Mail/Receipts" {
			t.Fatalf("made at %q", made.Path)
		}
	})
	t.Run("nothing synced yet", func(t *testing.T) {
		h := newHarness(t)
		c, _ := h.coordinator()
		made, err := c.CreateFolder(ctx(), h.account.ID, "Receipts", nil)
		if err == nil && made.Path != "Receipts" {
			t.Fatalf("made at %q", made.Path)
		}
	})
}

// A folder's path as the owner reads it is each part decoded; ParentOf finds the folder directly
// above among those given.
func TestAShownPathIsDecodedAndItsParentFound(t *testing.T) {
	t.Parallel()
	f := model.Folder{ID: 3, Path: "R&AOQ-nta/2026", Delimiter: "/"}
	if got := ShownPath(f); got != "Ränta/2026" {
		t.Errorf("shown %q", got)
	}
	if got := ShownPath(model.Folder{Path: "R&AOQ-nta"}); got != "Ränta" {
		t.Errorf("shown without a delimiter %q", got)
	}
	if got := ShownPath(model.Folder{Path: "&bad", Delimiter: "/"}); got != "&bad" {
		t.Errorf("a part that is no modified UTF-7 %q", got)
	}
	all := []model.Folder{{ID: 1, Path: "R&AOQ-nta", Delimiter: "/"}, f}
	if id, ok := ParentOf(f, all); !ok || id != 1 {
		t.Errorf("parent %d, %v", id, ok)
	}
	for _, orphan := range []model.Folder{
		{Path: "Top", Delimiter: "/"},
		{Path: "/Lead", Delimiter: "/"},
		{Path: "Gone/Child", Delimiter: "/"},
		{Path: "Flat"},
	} {
		if _, ok := ParentOf(orphan, all); ok {
			t.Errorf("%q has a parent", orphan.Path)
		}
	}
}

// shownPathSeeds are FuzzShownPath's seeds, run as unit cases by TestShownPathSeeds.
func shownPathSeeds(_ testing.TB, add func(path string, delimiter string)) {
	add("R&AOQ-nta/2026", "/")
	add("&", ".")
	add("", "")
}

func TestShownPathSeeds(t *testing.T) {
	t.Parallel()
	shownPathSeeds(t, func(path string, delimiter string) { checkShownPath(t, path, delimiter) })
}

func checkShownPath(t *testing.T, path string, delimiter string) {
	folder := model.Folder{Path: path, Delimiter: delimiter}
	_ = ShownPath(folder)
	_, _ = ParentOf(folder, []model.Folder{folder})
	_ = lastPart(path, delimiter)
}
