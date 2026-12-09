// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// TestMessagePhishingRoundTrips: the phishing mark a sync stores, and one set later, read back.
func TestMessagePhishingRoundTrips(t *testing.T) {
	f := newFixture(t)
	row := msg{uid: 1}.row()
	row.IsPhishing = true
	ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{row})
	f.must(err)
	id := ids[0]
	if m, _ := f.message(id); !m.IsPhishing {
		t.Fatal("stored marked, read unmarked")
	}
	row.IsPhishing = false
	_, err = f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{row})
	f.must(err)
	if m, _ := f.message(id); m.IsPhishing {
		t.Fatal("stored again unmarked, read marked")
	}
	f.must(f.s.SetPhishing(ctx, id, true))
	if m, _ := f.message(id); !m.IsPhishing {
		t.Fatal("SetPhishing did not mark it")
	}
	if rows := f.list(ListQuery{Folder: f.inbox.ID}); len(rows) != 1 || !rows[0].IsPhishing {
		t.Fatalf("the list reads %+v", rows)
	}
}

// TestEnqueueReportSetsPhishing: Report phishing marks an IMAP message at once and Not junk
// clears it; a junk report leaves it; a Microsoft message is never marked.
func TestEnqueueReportSetsPhishing(t *testing.T) {
	f := newFixture(t)
	f.withJunk()
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]

	f.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing))
	if m, _ := f.message(id); !m.IsPhishing {
		t.Fatal("reported phishing, not marked")
	}
	f.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportJunk))
	if m, _ := f.message(id); !m.IsPhishing {
		t.Fatal("a junk report cleared the mark")
	}
	f.enqueue(model.MoveReported(id, model.FolderInbox, model.ReportNotJunk))
	if m, _ := f.message(id); m.IsPhishing {
		t.Fatal("not junk left the mark")
	}

	// Not junk on a marked message already in the Inbox clears it without a move.
	other := f.upsert(f.inbox.ID, msg{uid: 2})[0]
	f.must(f.s.SetPhishing(ctx, other, true))
	f.enqueue(model.MoveReported(other, model.FolderInbox, model.ReportNotJunk))
	if m, _ := f.message(other); m.IsPhishing || m.Folder != f.inbox.ID {
		t.Fatalf("not junk in the Inbox: %+v", m)
	}

	f.graphFolders()
	g := f.graphMessage(f.inbox.ID, "GGG", "c1", msg{subject: "graph"})
	f.enqueue(model.MoveReported(g, model.FolderJunk, model.ReportPhishing))
	if m, _ := f.message(g); m.IsPhishing {
		t.Fatal("a Microsoft message was marked")
	}
}

// TestAGraphAccountsMessageIsNeverMarked: on an account whose mail comes over Graph, a message
// whose Graph id is not mapped yet is not marked either.
func TestAGraphAccountsMessageIsNeverMarked(t *testing.T) {
	f := newFixture(t)
	a := makeAccount("Bo", "bo@example.org", 1)
	a.MailVia = model.MailViaGraph
	f.must(f.s.SaveAccount(ctx, a))
	f.must(f.s.ReplaceFolders(ctx, a.ID, append(standardFolders(a.ID),
		model.Folder{Account: a.ID, Path: "Junk", Name: "Junk", Kind: model.FolderJunk, UIDValidity: 1})))
	inbox := f.folderOf(a.ID, model.FolderInbox)
	id := f.upsert(inbox.ID, msg{uid: 1})[0]
	f.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing))
	if m, _ := f.message(id); m.IsPhishing {
		t.Fatal("a Graph account's message was marked")
	}
}
