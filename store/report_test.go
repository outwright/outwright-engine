// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// withJunk gives the fixture's account a Junk folder.
func (f *fixture) withJunk() model.Folder {
	f.t.Helper()
	folders := append(standardFolders(f.account.ID),
		model.Folder{Account: f.account.ID, Path: "Junk", Name: "Junk", Kind: model.FolderJunk, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	for _, folder := range f.folders(f.account.ID) {
		if folder.Kind == model.FolderJunk {
			return folder
		}
	}
	f.t.Fatal("no Junk")
	return model.Folder{}
}

// TestAMoveIntoOrOutOfJunkIsReported: whatever made the move, into Junk is junk, out of Junk to
// anywhere but the Trash is not junk, and a report given is kept.
func TestAMoveIntoOrOutOfJunkIsReported(t *testing.T) {
	cases := []struct {
		name string
		from string
		move func(f *fixture, id model.MessageID, junk model.Folder) model.Action
		want model.Report
	}{
		{"to Junk by kind", "inbox", func(_ *fixture, id model.MessageID, _ model.Folder) model.Action {
			return model.Move(id, model.FolderJunk)
		}, model.ReportJunk},
		{"to Junk by folder", "inbox", func(_ *fixture, id model.MessageID, junk model.Folder) model.Action {
			return model.MoveTo(id, junk.ID)
		}, model.ReportJunk},
		{"Junk to the Inbox", "junk", func(_ *fixture, id model.MessageID, _ model.Folder) model.Action {
			return model.Move(id, model.FolderInbox)
		}, model.ReportNotJunk},
		{"Junk to Archive", "junk", func(f *fixture, id model.MessageID, _ model.Folder) model.Action {
			return model.MoveTo(id, f.archive.ID)
		}, model.ReportNotJunk},
		{"Junk to the Trash", "junk", func(_ *fixture, id model.MessageID, _ model.Folder) model.Action {
			return model.Delete(id)
		}, ""},
		{"Inbox to Archive", "inbox", func(_ *fixture, id model.MessageID, _ model.Folder) model.Action {
			return model.Move(id, model.FolderArchive)
		}, ""},
		{"phishing given", "inbox", func(_ *fixture, id model.MessageID, _ model.Folder) model.Action {
			return model.MoveReported(id, model.FolderJunk, model.ReportPhishing)
		}, model.ReportPhishing},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			junk := f.withJunk()
			from := f.inbox.ID
			if c.from == "junk" {
				from = junk.ID
			}
			id := f.upsert(from, msg{uid: 1})[0]
			if f.enqueue(c.move(f, id, junk)) == 0 {
				t.Fatal("nothing queued")
			}
			if got := f.pending()[0].Action.Report; got != c.want {
				t.Fatalf("report %q, want %q", got, c.want)
			}
		})
	}
}

// TestAReportWhereTheMailAlreadyIsIsQueued: phishing on a mail in Junk is still told, and the row
// stays as it is; a plain move to where it is still queues nothing.
func TestAReportWhereTheMailAlreadyIsIsQueued(t *testing.T) {
	f := newFixture(t)
	junk := f.withJunk()
	id := f.upsert(junk.ID, msg{uid: 7})[0]
	if f.enqueue(model.Move(id, model.FolderJunk)) != 0 {
		t.Fatal("a plain move to where it is was queued")
	}
	if f.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing)) == 0 {
		t.Fatal("the report was not queued")
	}
	p := f.pending()
	if len(p) != 1 || p[0].Action.Report != model.ReportPhishing || p[0].SourceFolder != junk.ID || p[0].SourceUID != 7 {
		t.Fatalf("got %+v", p)
	}
	if m, _ := f.message(id); m.UID != 7 || m.Folder != junk.ID {
		t.Fatalf("row %+v", m)
	}
}

// TestARedirectedMoveKeepsItsReport: a queued move whose folder is redirected (a folder made here
// found on the server, a stale folder merged) still tells the server its report.
func TestARedirectedMoveKeepsItsReport(t *testing.T) {
	for _, way := range []string{"redirect", "retarget"} {
		t.Run(way, func(t *testing.T) {
			f := newFixture(t)
			junk := f.withJunk()
			id := f.upsert(junk.ID, msg{uid: 3})[0]
			f.enqueue(model.MoveTo(id, f.inbox.ID))
			f.must(f.s.write(ctx, "test", func(tx execer) error {
				if way == "redirect" {
					return redirectQueued(ctx, tx, f.inbox.ID, f.archive.ID)
				}
				return retargetMoves(ctx, tx, string(f.account.ID), f.inbox.ID, f.archive.ID)
			}))
			a := f.pending()[0].Action
			if a.ToFolder != f.archive.ID || a.Report != model.ReportNotJunk {
				t.Fatalf("got %+v", a)
			}
		})
	}
}
