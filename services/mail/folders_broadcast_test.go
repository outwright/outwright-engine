// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// foldersEvent is one Folders told.
type foldersEvent struct {
	account                 model.AccountID
	added, changed, removed []model.FolderID
}

func (r *recorder) Folders(account model.AccountID, added, changed, removed []model.FolderID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.folders = append(r.folders, foldersEvent{account: account, added: added, changed: changed, removed: removed})
}

func (r *recorder) foldersTold() []foldersEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.folders)
}

// A folder the server gained is told added.
func TestAFolderMadeOnTheServerIsBroadcast(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	before := len(r.foldersTold())
	h.imap.AddFolder("Projects", "")
	c.RefreshAll(ctx())
	told := r.foldersTold()[before:]
	if len(told) != 1 || !slices.Equal(told[0].added, []model.FolderID{h.folderAt("Projects").ID}) ||
		len(told[0].changed)+len(told[0].removed) != 0 || told[0].account != h.account.ID {
		t.Fatalf("told %+v", told)
	}
}

// A folder whose special use changed on the server keeps its id and is told changed; becoming the
// Archive, it takes the place of the Archive made here while the server had none, which goes.
func TestAFolderChangedOnTheServerIsChanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Box", "")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	box, made := h.folderAt("Box").ID, h.folder(model.FolderArchive).ID
	before := len(r.foldersTold())
	h.imap.AddFolder("Box", `\Archive`)
	c.RefreshAll(ctx())
	told := r.foldersTold()[before:]
	if len(told) != 1 || !slices.Equal(told[0].changed, []model.FolderID{box}) || len(told[0].added) != 0 ||
		!slices.Equal(told[0].removed, []model.FolderID{made}) {
		t.Fatalf("told %+v (Box %d, the made Archive %d)", told, box, made)
	}
}

// A folder the server no longer lists is told removed.
func TestAFolderDeletedOnTheServerIsRemoved(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	old := h.folderAt("Old").ID
	before := len(r.foldersTold())
	h.imap.LeaveOutOfList("Old")
	c.RefreshAll(ctx())
	told := r.foldersTold()[before:]
	if len(told) != 1 || !slices.Equal(told[0].removed, []model.FolderID{old}) || len(told[0].added)+len(told[0].changed) != 0 {
		t.Fatalf("told %+v", told)
	}
}

// A folder list that didn't change tells nothing.
func TestAnUnchangedFolderListSendsNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	before := len(r.foldersTold())
	c.RefreshAll(ctx())
	if told := r.foldersTold()[before:]; len(told) != 0 {
		t.Fatalf("told %+v", told)
	}
}

// An account now signed in to another mailbox (another user name or IMAP host) has every folder told
// changed: what was held of the old mailbox went with the change, and the lists shown are read again.
// A change of the port alone tells nothing.
func TestAnAccountOnAnotherMailboxHasItsFoldersToldChanged(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	edit := func(change func(*model.Account)) []foldersEvent {
		t.Helper()
		before := len(r.foldersTold())
		if err := h.store.ChangeAccount(ctx(), h.account.ID, func(a model.Account) (model.Account, error) {
			change(&a)
			return a, nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := c.AccountsChanged(ctx()); err != nil {
			t.Fatal(err)
		}
		return r.foldersTold()[before:]
	}
	if told := edit(func(a *model.Account) { a.IMAP.Port++ }); len(told) != 0 {
		t.Errorf("the same mailbox told %+v", told)
	}
	folders, err := h.store.Folders(ctx(), h.account.ID)
	if err != nil || len(folders) == 0 {
		t.Fatalf("folders %v, %v", folders, err)
	}
	told := edit(func(a *model.Account) { a.User = "someone-else" })
	if len(told) != 1 || told[0].account != h.account.ID || len(told[0].changed) != len(folders) {
		t.Fatalf("told %+v of %d folders", told, len(folders))
	}
}
