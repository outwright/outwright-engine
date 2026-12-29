// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The IMAP extensions where the server offers them: NOTIFY watches the watch set in place of
// polling, COMPRESS=DEFLATE goes on every connection the broker opens, BINARY brings an open's
// text parts decoded.

// alertFolders adds Family and Work with alerts on, synced once as folders.
func alertFolders(h *harness) (family, work model.Folder) {
	h.t.Helper()
	h.imap.AddFolder("Family", "")
	h.imap.AddFolder("Work", "")
	must(h.t, h.syncer().SyncFolders(ctx()))
	family, work = h.folderAt("Family"), h.folderAt("Work")
	must(h.t, h.store.SetFolderAlerts(ctx(), family.ID, true, time.Now()))
	must(h.t, h.store.SetFolderAlerts(ctx(), work.ID, true, time.Now()))
	return family, work
}

func selectsOf(served []string, path string) int {
	return countServed(served, "SELECT "+strings.ToUpper(path)) + countServed(served, `SELECT "`+strings.ToUpper(path)+`"`)
}
