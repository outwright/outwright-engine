// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Every folder's sync mode and alerts come in one read, each as FolderSyncMode and FolderAlerts
// give it.
func TestFolderSyncsGivesEveryFolderInOneRead(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetFolderSyncMode(ctx, f.trash.ID, ModeKept))
	f.must(f.s.SetFolderAlerts(ctx, f.archive.ID, true))
	got, err := f.s.FolderSyncs(ctx, f.account.ID)
	f.must(err)
	folders := f.folders(f.account.ID)
	if len(got) != len(folders) {
		t.Fatalf("%d folders read, the account has %d", len(got), len(folders))
	}
	for _, folder := range folders {
		mode, err := f.s.FolderSyncMode(ctx, folder.ID)
		f.must(err)
		alerts, err := f.s.FolderAlerts(ctx, folder.ID)
		f.must(err)
		if want := (FolderSync{Mode: mode, Alerts: alerts}); got[folder.ID] != want {
			t.Errorf("%s: %+v, want %+v", folder.Kind, got[folder.ID], want)
		}
	}
	if got[f.inbox.ID] != (FolderSync{Mode: ModeKept, Alerts: true}) || got[f.trash.ID].Mode != ModeKept || !got[f.archive.ID].Alerts {
		t.Errorf("syncs %v", got)
	}
}

// FolderAlerts is whether the owner is told of new mail in the folder (the Inbox always is).
func (s *Store) FolderAlerts(ctx context.Context, folder model.FolderID) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, `SELECT alerts != 0 OR kind = ? FROM folder WHERE id = ?`,
		string(model.FolderInbox), int64(folder)).Scan(&on)
	if err != nil {
		return false, notFound(err, ErrNoSuchFolder)
	}
	return on, nil
}
