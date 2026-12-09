// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// The folder queue of Tests/OutwrightSyncTests/FolderQueueTests.swift.

func folderAt(id model.FolderID, path, name string, validity uint32) model.Folder {
	if name == "" {
		name = path
	}
	return model.Folder{ID: id, Path: path, Name: name, Kind: model.FolderOther, UIDValidity: validity, Delimiter: "/"}
}

func pathsOf(fs []model.Folder) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Path)
	}
	return out
}

func TestAQueuedRenameKeepsTheNewPath(t *testing.T) {
	t.Parallel()
	listed := []model.Folder{folderAt(0, "INBOX", "", 1), folderAt(0, "Projects", "", 1), folderAt(0, "Projects/2026", "", 1),
		folderAt(0, "ProjectsOld", "", 1)}
	known := []model.Folder{folderAt(7, "Work", "", 5), folderAt(8, "Work/2026", "2026", 6)}
	got := project(listed, known, []model.Action{model.RenameFolder(7, "Projects", "Work")})
	if want := []string{"INBOX", "Work", "Work/2026", "ProjectsOld"}; !slices.Equal(pathsOf(got), want) {
		t.Fatalf("paths %q, want %q", pathsOf(got), want)
	}
	for _, f := range got {
		switch f.Path {
		case "Work":
			if f.UIDValidity != 5 || f.Name != "Work" {
				t.Errorf("Work %+v", f)
			}
		case "Work/2026":
			if f.UIDValidity != 6 {
				t.Errorf("Work/2026 %+v", f)
			}
		}
	}
}

func TestAQueuedDeleteKeepsTheFolderAway(t *testing.T) {
	t.Parallel()
	listed := []model.Folder{folderAt(0, "INBOX", "", 1), folderAt(0, "Old", "", 1), folderAt(0, "Old/Deep", "", 1),
		folderAt(0, "Older", "", 1)}
	got := project(listed, nil, []model.Action{model.DeleteFolder(3, []model.FolderPath{{ID: 3, Path: "Old"}})})
	if want := []string{"INBOX", "Older"}; !slices.Equal(pathsOf(got), want) {
		t.Fatalf("paths %q, want %q", pathsOf(got), want)
	}
}

func TestAQueuedCreateKeepsItsFolder(t *testing.T) {
	t.Parallel()
	made := folderAt(9, "Receipts", "", 0)
	got := project([]model.Folder{folderAt(0, "INBOX", "", 1)}, []model.Folder{made}, []model.Action{model.CreateFolder(9)})
	if want := []string{"INBOX", "Receipts"}; !slices.Equal(pathsOf(got), want) {
		t.Fatalf("unlisted: %q", pathsOf(got))
	}
	listed := project([]model.Folder{folderAt(0, "INBOX", "", 1), folderAt(0, "Receipts", "", 1)}, []model.Folder{made},
		[]model.Action{model.CreateFolder(9)})
	if want := []string{"INBOX", "Receipts"}; !slices.Equal(pathsOf(listed), want) {
		t.Fatalf("listed: %q", pathsOf(listed))
	}
}

func TestNothingQueuedChangesNothing(t *testing.T) {
	t.Parallel()
	listed := []model.Folder{folderAt(0, "INBOX", "", 1), folderAt(0, "Work", "", 1)}
	if got := project(listed, nil, []model.Action{model.SetRead(4, true)}); !slices.Equal(pathsOf(got), pathsOf(listed)) {
		t.Fatalf("paths %q", pathsOf(got))
	}
}

func TestAFolderWaitsWhileItsCreateOrARenameAboveItIsQueued(t *testing.T) {
	t.Parallel()
	queued := []model.Action{model.CreateFolder(9), model.RenameFolder(7, "Projects", "Work")}
	if !waits(folderAt(9, "Receipts", "", 0), queued) {
		t.Error("a folder whose create waits doesn't wait")
	}
	if !waits(folderAt(8, "Work/2026", "", 1), queued) {
		t.Error("a folder under a renamed one doesn't wait")
	}
	if waits(folderAt(4, "Workshop", "", 1), queued) {
		t.Error("a folder beside the renamed one waits")
	}
}

// A rename of a parent that waits for the server survives folder syncs: the folders keep their new
// paths and the subfolder its mail. (Its messages sync once the rename has reached the server:
// TestARenameReachesTheServerAndTheSubfolderSyncs, with the queue.)
func TestASyncDuringARenameKeepsTheNewName(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Projects", "")
	h.imap.AddFolder("Projects/2026", "")
	h.imap.Deliver(mail("plans"), "Projects/2026")
	s := h.synced()
	parent, child := h.folderAt("Projects"), h.folderAt("Projects/2026")
	must(t, s.SyncFolder(ctx(), child.ID))
	if n := len(h.rowsIn(child.ID)); n != 1 {
		t.Fatalf("%d held", n)
	}
	_, err := h.store.RenameFolder(ctx(), parent.ID, "Work", "Work", nil, "")
	must(t, err)
	// Two folder syncs while the rename waits: the server still lists the old paths.
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolders(ctx()))
	after, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	byID := map[model.FolderID]string{}
	for _, f := range after {
		byID[f.ID] = f.Path
	}
	if byID[parent.ID] != "Work" || byID[child.ID] != "Work/2026" {
		t.Fatalf("paths %v", byID)
	}
	if slices.ContainsFunc(after, func(f model.Folder) bool { return f.Path == "Projects" || f.Path == "Projects/2026" }) {
		t.Fatalf("the old paths came back: %q", pathsOf(after))
	}
	if n := len(h.rowsIn(child.ID)); n != 1 {
		t.Fatalf("the subfolder holds %d", n)
	}
}
