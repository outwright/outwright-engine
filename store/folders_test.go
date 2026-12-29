// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"github.com/outwright/outwright-engine/model"
)

func (f *fixture) folder(id model.FolderID) model.Folder {
	f.t.Helper()
	folder, err := f.s.Folder(ctx, id)
	f.must(err)
	return folder
}
