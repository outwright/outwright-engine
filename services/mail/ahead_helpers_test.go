// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// storeOf is a real syncer's store.
func storeOf(s mailSyncer) *store.Store {
	switch x := s.(type) {
	case *Syncer:
		return x.store
	case *GraphSyncer:
		return x.store
	}
	return nil
}

// fetchOneAhead fetches one message's body ahead through the seam (FetchAhead), and is what it
// was told of it.
func fetchOneAhead(s mailSyncer, id model.MessageID, limit int) (kept, error) {
	row, err := storeOf(s).Message(ctx(), id)
	if err != nil {
		return kept{}, err
	}
	var k kept
	var told error
	asked := false
	_, err = s.FetchAhead(ctx(), row.Folder, []model.MessageID{id}, aheadAsk{Limit: limit,
		Each: func(got model.MessageID, gk kept, gerr error) bool {
			if got == id {
				k, told, asked = gk, gerr, true
			}
			return true
		}})
	if !asked {
		return kept{}, err
	}
	return k, told
}

// keepUpToDate reads the account's folders and keeps those at paths up to date (store.ModeKept),
// so a refresh syncs them: any folder but the Inbox, Sent and Archive is synced only when opened
// otherwise.
func (h *harness) keepUpToDate(paths ...string) {
	h.t.Helper()
	must(h.t, h.syncer().SyncFolders(ctx()))
	for _, p := range paths {
		must(h.t, h.store.SetFolderSyncMode(ctx(), h.folderAt(p).ID, store.ModeKept))
	}
}
