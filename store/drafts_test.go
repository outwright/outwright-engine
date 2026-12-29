// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"github.com/outwright/outwright-engine/model"
)

// keep keeps a draft in the archive (any folder stands for Drafts here) and queues then with it.
func (f *fixture) keep(d Draft) (model.MessageID, error) {
	f.t.Helper()
	if d.Row.Folder == 0 {
		d.Row.Folder = f.archive.ID
	}
	if d.Row.Thread == "" {
		d.Row.Thread, d.Row.Subject, d.Row.InboxClass = "d1", "Plans", model.InboxFocused
	}
	return f.s.KeepDraft(ctx, d)
}
