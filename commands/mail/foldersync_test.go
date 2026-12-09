// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// mail.folder_sync sets how a folder is synced and whether its new mail is told; mail.folders
// says both.
func TestFolderSyncSetsModeAndAlerts(t *testing.T) {
	f := newFixture(t)
	f.connect()
	inbox := f.inboxID()
	var sent string
	for _, r := range f.folderRows() {
		if r.ID == inbox && (r.Sync != "kept" || !r.Alerts) {
			t.Errorf("the Inbox by default: %+v", r)
		}
		if r.Kind == string(model.FolderSent) {
			sent = r.ID
		}
	}
	row := f.folderCmd("mail.folder_sync", map[string]string{"folder": sent, "mode": "none", "alerts": "yes"})
	if row.Sync != "none" || !row.Alerts || row.ID != sent {
		t.Fatalf("the folder set: %+v", row)
	}
	for _, r := range f.folderRows() {
		if r.ID == sent && (r.Sync != "none" || !r.Alerts) {
			t.Errorf("mail.folders says %+v", r)
		}
	}
	if _, err := f.run("mail.folder_sync", map[string]string{"folder": sent, "mode": "sometimes"}, ""); code(err) == "" {
		t.Error("a mode that is none of the three was taken")
	}
	if _, err := f.run("mail.folder_sync", map[string]string{"folder": "f999", "mode": "kept"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a folder no one has: %v", err)
	}
}

// mail.list of a folder makes it its account's folder on screen.
func TestListMarksTheFolderShown(t *testing.T) {
	f := newFixture(t)
	f.connect()
	inbox := f.inboxID()
	if _, err := f.run("mail.list", map[string]string{"folder": inbox}, ""); err != nil {
		t.Fatal(err)
	}
	shown, ok := f.env.Coordinator.ShownFolder(f.account.ID)
	if !ok || shown.Wire() != inbox {
		t.Errorf("the folder on screen: %v, %v", shown, ok)
	}
}

// The Inbox is always kept up to date and its new mail always told: another mode or alerts off on
// it is refused (special_folder), and it stays as it was.
func TestTheInboxIsAlwaysSyncedAndTold(t *testing.T) {
	f := newFixture(t)
	f.connect()
	inbox := f.inboxID()
	for _, params := range []map[string]string{{"folder": inbox, "mode": "none"}, {"folder": inbox, "mode": "on_open"},
		{"folder": inbox, "alerts": "no"}} {
		if _, err := f.run("mail.folder_sync", params, ""); code(err) != "special_folder" {
			t.Errorf("%v on the Inbox: %v", params, err)
		}
	}
	for _, r := range f.folderRows() {
		if r.ID == inbox && (r.Sync != "kept" || !r.Alerts) {
			t.Errorf("the Inbox after refusals: %+v", r)
		}
	}
	if row := f.folderCmd("mail.folder_sync", map[string]string{"folder": inbox, "mode": "kept", "alerts": "yes"}); row.Sync != "kept" || !row.Alerts {
		t.Errorf("the Inbox set as it is: %+v", row)
	}
}

// A mail.folder_sync that changes nothing (neither mode nor alerts) is refused as invalid input,
// as accounts.set refuses one, and keeps nothing.
func TestAFolderSyncThatChangesNothingIsRefused(t *testing.T) {
	f := newFixture(t)
	f.connect()
	var sent string
	for _, r := range f.folderRows() {
		if r.Kind == string(model.FolderSent) {
			sent = r.ID
		}
	}
	if _, err := f.run("mail.folder_sync", map[string]string{"folder": sent}, ""); code(err) != protocol.CodeInvalidInput {
		t.Errorf("%v, want invalid_input", err)
	}
}
