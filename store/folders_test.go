// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func (f *fixture) folder(id model.FolderID) model.Folder {
	f.t.Helper()
	folder, err := f.s.Folder(ctx, id)
	f.must(err)
	return folder
}

func TestAFolderRemembersItsModSeq(t *testing.T) {
	f := newFixture(t)
	if f.folder(f.inbox.ID).HighestModSeq != 0 {
		t.Fatal("a mod-sequence before one was set")
	}
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 1, math.MaxUint64-1))
	if got := f.folder(f.inbox.ID); got.HighestModSeq != math.MaxUint64-1 || got.UIDValidity != 1 {
		t.Fatalf("got %+v", got)
	}
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, math.MaxUint32, 0))
	if got := f.folder(f.inbox.ID); got.HighestModSeq != 0 || got.UIDValidity != math.MaxUint32 {
		t.Fatalf("got %+v", got)
	}
	if err := f.s.SetFolderState(ctx, 999, 1, 1); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("got %v", err)
	}
}

func TestARenumberedFolderForgetsItsModSeq(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 1, 42))
	f.must(f.s.DropFolderMessages(ctx, f.inbox.ID, 9))
	if f.folder(f.inbox.ID).HighestModSeq != 0 {
		t.Fatal("the mod-sequence stayed")
	}
}

func TestAFolderListRefreshKeepsTheModSeq(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 1, 42))
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, f.folders(f.account.ID)))
	if f.folder(f.inbox.ID).HighestModSeq != 42 {
		t.Fatal("a refresh lost the mod-sequence")
	}
}

func TestAMessageForgetsItsFoldersModSeq(t *testing.T) {
	f := newFixture(t)
	held := f.upsert(f.inbox.ID, msg{uid: 3})[0]
	f.must(f.s.SetFolderState(ctx, f.inbox.ID, 1, 42))
	f.must(f.s.SetFolderState(ctx, f.sent.ID, 1, 7))
	f.must(f.s.ForgetHighestModSeq(ctx, held))
	if f.folder(f.inbox.ID).HighestModSeq != 0 || f.folder(f.sent.ID).HighestModSeq != 7 {
		t.Fatal("the wrong folder forgot")
	}
}

func TestAnEmptyFolderListRemovesTheFoldersThatHoldNothingUnsent(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, nil))
	if len(f.folders(f.account.ID)) != 0 || len(f.list(allInboxes)) != 0 || len(f.search("preview")) != 0 {
		t.Fatal("folders or mail stayed")
	}
}

func TestAFolderMissingFromTheListKeepsWhatTheServerHasNotGot(t *testing.T) {
	f := newFixture(t)
	draft := f.upsert(f.sent.ID, msg{uid: 0, header: "d@example.org"})[0]
	flagged := f.upsert(f.trash.ID, msg{uid: 4})[0]
	f.enqueue(model.SetFlagged(flagged, true))
	f.upsert(f.inbox.ID, msg{uid: 1})
	// Only Archive is listed: Inbox goes, Sent (an unsaved row) and Trash (a queued change) stay.
	var archive []model.Folder
	for _, folder := range standardFolders(f.account.ID) {
		if folder.Kind == model.FolderArchive {
			archive = append(archive, folder)
		}
	}
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, archive))
	var kinds []model.FolderKind
	for _, folder := range f.folders(f.account.ID) {
		kinds = append(kinds, folder.Kind)
	}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []model.FolderKind{model.FolderArchive, model.FolderSent, model.FolderTrash}) {
		t.Fatalf("got %v", kinds)
	}
	if _, ok := f.message(draft); !ok {
		t.Fatal("the draft went")
	}
	if _, ok := f.message(flagged); !ok {
		t.Fatal("the flagged message went")
	}
	if len(f.pending()) != 1 {
		t.Fatal("the queued change went")
	}
}

func TestARefreshKeepsTheFavouriteMarkMadeMeanwhile(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFavorite(ctx, f.sent.ID, true))
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, standardFolders(f.account.ID)))
	if !f.folder(f.sent.ID).IsFavorite {
		t.Fatal("a refresh lost the mark")
	}
}

func TestANewFolderTakesTheFavouriteMarkGiven(t *testing.T) {
	f := newFixture(t)
	folders := append(standardFolders(f.account.ID), model.Folder{Path: "Projects", Name: "Projects", Kind: model.FolderOther, UIDValidity: 1, IsFavorite: true})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	for _, folder := range f.folders(f.account.ID) {
		if folder.Path == "Projects" && !folder.IsFavorite {
			t.Fatal("the mark was not taken")
		}
	}
}

func TestSetFavoriteChangesOneFolderOnly(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFavorite(ctx, f.sent.ID, true))
	var favorites []model.FolderID
	for _, folder := range f.folders(f.account.ID) {
		if folder.IsFavorite {
			favorites = append(favorites, folder.ID)
		}
	}
	if !slices.Equal(favorites, []model.FolderID{f.sent.ID}) {
		t.Fatalf("got %v", favorites)
	}
	f.must(f.s.SetFavorite(ctx, f.sent.ID, false))
	if f.folder(f.sent.ID).IsFavorite {
		t.Fatal("the mark stayed")
	}
	if err := f.s.SetFavorite(ctx, 999, true); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("got %v", err)
	}
}

func TestAFolderKeepsItsHierarchyDelimiter(t *testing.T) {
	f := newFixture(t)
	folders := append(standardFolders(f.account.ID), model.Folder{Path: "Projects/Old", Name: "Old", Kind: model.FolderOther, UIDValidity: 1, Delimiter: "/"})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	delimiter := func() string {
		for _, folder := range f.folders(f.account.ID) {
			if folder.Path == "Projects/Old" {
				return folder.Delimiter
			}
		}
		return "missing"
	}
	if delimiter() != "/" {
		t.Fatalf("got %q", delimiter())
	}
	folders[len(folders)-1].Delimiter = "."
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	if delimiter() != "." {
		t.Fatalf("got %q", delimiter())
	}
}

// TestAFolderGivingWayTakesItsMessagesAndChangesAlong: a move queued to it included.
func TestAFolderGivingWayTakesItsMessagesAndChangesAlong(t *testing.T) {
	f := newFixture(t)
	folders := append(standardFolders(f.account.ID), model.Folder{Path: "Kept", Name: "Kept", Kind: model.FolderOther})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	var made model.Folder
	for _, folder := range f.folders(f.account.ID) {
		if folder.Path == "Kept" {
			made = folder
		}
	}
	message := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.enqueue(model.MoveTo(message, made.ID))
	f.must(f.s.AdoptFolder(ctx, made.ID, f.archive.Path))
	if _, err := f.s.Folder(ctx, made.ID); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("the folder stayed: %v", err)
	}
	if m, _ := f.message(message); m.Folder != f.archive.ID {
		t.Fatalf("the message is in %d", m.Folder)
	}
	p := f.pending()
	if len(p) != 1 || !reflect.DeepEqual(p[0].Action, model.MoveTo(message, f.archive.ID)) {
		t.Fatalf("got %+v", p)
	}
}

func TestAFolderGivingWayToAPathNotHeldTakesIt(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.AdoptFolder(ctx, f.archive.ID, "Arkiv"))
	if got := f.folder(f.archive.ID); got.Path != "Arkiv" {
		t.Fatalf("got %q", got.Path)
	}
	if err := f.s.AdoptFolder(ctx, 999, "x"); !errors.Is(err, ErrNoSuchFolder) {
		t.Fatalf("got %v", err)
	}
}

func TestReplaceFoldersRefusesAnUnknownKind(t *testing.T) {
	f := newFixture(t)
	folders := append(standardFolders(f.account.ID), model.Folder{Path: "X", Name: "X", Kind: "attic"})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	for _, folder := range f.folders(f.account.ID) {
		if folder.Path == "X" && folder.Kind != model.FolderOther {
			t.Fatalf("got %q", folder.Kind)
		}
	}
}
