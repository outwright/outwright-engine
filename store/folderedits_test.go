// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"github.com/outwright/outwright-engine/model"
)

// The folder edits of Tests/OutwrightStoreTests (MailStore+FolderEdits): made here at once, queued
// for the server in the order made.

// done completes every queued change, as the server taking them would.
func (f *fixture) done() {
	f.t.Helper()
	for _, p := range f.pending() {
		f.must(f.s.Complete(ctx, p.ID))
	}
}

func (f *fixture) create(name string, parent *model.FolderID) model.Folder {
	f.t.Helper()
	made, err := f.s.CreateFolder(ctx, f.account.ID, name, name, parent, "")
	f.must(err)
	return made
}
