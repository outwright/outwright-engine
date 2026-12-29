// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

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

// makeFolder is a folder the owner made, queued for the server.
func (h *harness) makeFolder(name string, parent *model.FolderID) model.Folder {
	h.t.Helper()
	made, err := h.store.CreateFolder(ctx(), h.account.ID, name, name, parent, "")
	must(h.t, err)
	return made
}

// folderTold is each folder change a syncer told, in order.
type folderTold struct {
	mu   sync.Mutex
	told [][3][]model.FolderID
}

func (f *folderTold) tell(added, changed, removed []model.FolderID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.told = append(f.told, [3][]model.FolderID{added, changed, removed})
}

// changed is every folder told changed so far.
func (f *folderTold) changed() []model.FolderID {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.FolderID
	for _, t := range f.told {
		out = append(out, t[1]...)
	}
	return out
}

// clockedSyncer is a syncer on the clock at now, the folders read; the folder changes it makes are
// told to told when that is not nil.
func (h *harness) clockedSyncer(now *time.Time, told ...*folderTold) *Syncer {
	h.t.Helper()
	cfg := Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return *now }, Journal: h.journal}
	if len(told) > 0 {
		cfg.FoldersChanged = told[0].tell
	}
	s := NewSyncer(cfg)
	h.t.Cleanup(s.Retire)
	must(h.t, s.SyncFolders(ctx()))
	return s
}

// clocked is a JMAP syncer of the account on the clock now, its folders read.
func (j *jmapMail) clocked(now *time.Time) *JMAPSyncer {
	j.t.Helper()
	s := NewJMAPSyncer(Config{Account: j.account, Store: j.store, Accounts: j.accounts, Lock: j.lock,
		Now: func() time.Time { return *now }, Journal: j.journal})
	j.t.Cleanup(s.Retire)
	must(j.t, s.SyncFolders(ctx()))
	return s
}

// gaveUpNote is the journal's note of a message change given up, folderGaveUpNote a folder
// change's.
var (
	gaveUpNote       = AreaMail + ":" + ErrActionAbandoned.Code()
	folderGaveUpNote = AreaMail + ":" + (&SyncError{Kind: KindFolderChangeRefused}).Code()
)

// saidGivenUp fails the test unless the journal noted note, a change given up.
func (j *journal) saidGivenUp(t *testing.T, note string) {
	t.Helper()
	if got := j.givenUp(); !slices.Contains(got, note) {
		t.Fatalf("journal %q, want %q", got, note)
	}
}

// noneLeft fails the test when anything is still queued.
func (h *harness) noneLeft() {
	h.t.Helper()
	if p := h.pending(); len(p) != 0 {
		h.t.Fatalf("still queued %+v", p)
	}
}

// folderAt is a listed or held folder of the kind a folder list is projected from.
func folderAt(id model.FolderID, path, name string, validity uint32) model.Folder {
	if name == "" {
		name = path
	}
	return model.Folder{ID: id, Path: path, Name: name, Kind: model.FolderOther, UIDValidity: validity, Delimiter: "/"}
}
